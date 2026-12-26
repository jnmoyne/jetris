"""The JetStream plumbing the protocol needs beyond the client's own calls."""

import asyncio
from contextlib import suppress

import nats.errors
import nats.js.errors
from nats.js import api

from .wire import dumps, o_int, to_obj

H_BATCH_ID = "Nats-Batch-Id"
H_BATCH_SEQ = "Nats-Batch-Sequence"
H_BATCH_COMMIT = "Nats-Batch-Commit"
H_EXPECT_LAST = "Nats-Expected-Last-Subject-Sequence"
# With H_EXPECT_LAST: the expectation is of THIS subject, not the message's own.
H_EXPECT_SUBJ = "Nats-Expected-Last-Subject-Sequence-Subject"
H_TTL = "Nats-TTL"

# Wrong-expected-sequence rejections, of a plain publish and of a batch.
CAS_ERR_CODES = (10071, 10164)

REQUEST_TIMEOUT = 5.0
NO_RESPONDERS_RETRIES = 2
NO_RESPONDERS_WAIT = 0.25

KV_PUT = "PUT"
KV_DEL = "DEL"
KV_PURGE = "PURGE"

NotFoundError = nats.js.errors.NotFoundError


class PublishError(Exception):
    """A publish the server answered with an error that is not a CAS loss."""


def parse_ack(data):
    """A publish ack or error, as (seq, error dict)."""
    body = to_obj(data)
    err = body.get("error")
    return (0, err) if isinstance(err, dict) else (o_int(body, "seq"), None)


def is_cas_conflict(err):
    return bool(err) and err.get("err_code") in CAS_ERR_CODES


async def cas_request(nc, subject, payload, headers=None):
    """Publish one message as a JetStream request; headers may carry a CAS
    expectation or batch markers. Returns (seq, cas_conflict); any other
    failure raises."""
    resp = await nc.request(subject, payload, timeout=REQUEST_TIMEOUT, headers=headers or None)
    seq, err = parse_ack(resp.data)
    if err:
        if is_cas_conflict(err):
            return 0, True
        raise PublishError(f"publish {subject}: {err.get('description', err)}")
    return seq, False


async def js_publish(nc, subject, payload, headers=None, ttl=None):
    """A plain JetStream publish, with an optional TTL in whole seconds. Returns
    the sequence; a rejection raises."""
    hdrs = dict(headers or {})
    if ttl is not None:
        hdrs[H_TTL] = f"{int(ttl)}s"
    attempt = 0
    while True:
        try:
            seq, conflict = await cas_request(nc, subject, payload, hdrs)
            break
        except nats.errors.NoRespondersError:
            # The stream is most likely between leaders.
            attempt += 1
            if attempt > NO_RESPONDERS_RETRIES:
                raise
            await asyncio.sleep(NO_RESPONDERS_WAIT)
    if conflict:
        raise PublishError(f"publish {subject}: wrong last sequence")
    return seq


class RawMsg:
    __slots__ = ("subject", "seq", "data", "headers", "time")

    def __init__(self, subject, seq, data, headers, time=None):
        self.subject, self.seq, self.data, self.headers, self.time = subject, seq, data, headers, time


async def get_last_msg(js, stream, subject):
    """The last message on a subject, by direct get. Raises NotFoundError when
    there is none."""
    try:
        raw = await js.get_last_msg(stream, subject, direct=True)
    except nats.errors.NoRespondersError as e:
        raise NotFoundError() from e
    return RawMsg(raw.subject, raw.seq, raw.data or b"", raw.headers or {}, raw.time)


async def get_last_msgs_for(nc, js, stream, subjects, up_to_seq=0):
    """The last message of every subject given (wildcards allowed), in stream
    order, by one batched direct get."""
    req = {"multi_last": list(subjects)}
    if up_to_seq:
        req["up_to_seq"] = up_to_seq
    inbox = nc.new_inbox()
    sub = await nc.subscribe(inbox)
    out = []
    try:
        # js._prefix is "$JS.API", or "$JS.<domain>.API".
        await nc.publish(f"{js._prefix}.DIRECT.GET.{stream}", dumps(req), reply=inbox)
        while True:
            msg = await sub.next_msg(timeout=REQUEST_TIMEOUT)
            hdrs = msg.headers or {}
            status = hdrs.get("Status")
            if status:
                if status in ("204", "404"):  # the end of the batch, or nothing on any of the subjects
                    break
                raise PublishError(f"direct get {stream}: status {status} {hdrs.get('Description', '')}")
            seq = hdrs.get("Nats-Sequence")
            out.append(RawMsg(hdrs.get("Nats-Subject", ""), int(seq) if seq else 0, msg.data or b"", hdrs))
    except nats.errors.NoRespondersError as e:
        raise NotFoundError() from e
    finally:
        with suppress(Exception):
            await sub.unsubscribe()
    return out


async def ensure_kv(js, bucket, storage, limit_marker_ttl):
    """Create the bucket, or converge an existing one to the config. The
    limit_marker_ttl lets keys carry a TTL and makes an expiry watchable."""
    cfg = api.KeyValueConfig(bucket=bucket, storage=storage, limit_marker_ttl=limit_marker_ttl, direct=True)
    try:
        return await js.create_key_value(cfg)
    except nats.js.errors.BadRequestError:
        pass  # the stream is there under another config: converge it below
    stream = f"KV_{bucket}"
    si = await js.stream_info(stream)
    sc = si.config
    if not sc.allow_msg_ttl or not sc.subject_delete_marker_ttl or not sc.allow_direct:
        sc.allow_msg_ttl = True
        sc.allow_direct = True
        sc.subject_delete_marker_ttl = limit_marker_ttl
        await js.update_stream(sc)
    return await js.key_value(bucket)


async def kv_put_ttl(nc, bucket, key, value, ttl):
    """A KV put with a per-message TTL. Returns the revision."""
    return await js_publish(nc, f"$KV.{bucket}.{key}", value, ttl=ttl)


class KvWatch:
    def __init__(self, watcher):
        self._w = watcher
        self._stopped = False

    @classmethod
    async def start(cls, kv, keys):
        return cls(await kv.watch(keys))

    async def stop(self):
        if self._stopped:
            return
        self._stopped = True
        try:
            await self._w.stop()
        except Exception:
            # The subscription is gone: wake the iterator ourselves.
            with suppress(Exception):
                self._w._updates.put_nowait(self._w.STOP_ITER)

    async def updates(self):
        """Yield (key, value, revision, op) per delivery until the watch is
        stopped, and None once the initial values are in. A TTL expiry arrives
        as a KV_PURGE."""
        async for e in self._w:
            yield None if e is None else (e.key, e.value or b"", e.revision, e.operation or KV_PUT)
