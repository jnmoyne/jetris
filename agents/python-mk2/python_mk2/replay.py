"""The replay archive (guide §5): before a finished game's stream is deleted it is
copied whole into the shared JETRIS_REPLAY stream.

A replay is kept while the game is in the KEEP SET: the top REPLAY_TOP_N of its
(mode, with or without agents) bucket, the REPLAY_RECENT_N most recently finished
games overall, and the pinned ones. The copies go under
"jetris.replay.<gameID>.<original tail>", with their original timestamp in the
Jetris-Ts header (integer nanoseconds), and a "jetris.replay.<gameID>.done" marker
last: its presence is what makes a replay complete.
"""

import asyncio
from contextlib import suppress
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone

from nats.aio.msg import Msg
from nats.js import api

from . import jsx
from .consts import ARCHIVE_STREAM, ARCHIVE_SUBJECT, MODE_COOPERATIVE, MODE_TEAMS, game_stream_name
from .serverlog import create_or_update_stream
from .wire import dumps, log, o_bool, o_int, o_str, parse_rfc, to_obj

REPLAY_TOP_N = 10
REPLAY_RECENT_N = 25
REPLAY_STREAM = "JETRIS_REPLAY"
REPLAY_SUBJECT_PREFIX = "jetris.replay."
REPLAY_TS_HEADER = "Jetris-Ts"
REPLAY_PIN_PREFIX = "pins."  # lobby KV keys of the pinned replays
REPLAY_COPY_CHUNK = 512      # async publishes in flight during a copy
COPY_TIMEOUT = 60.0
DRAIN_TIMEOUT = 10.0

_ZERO_TIME = datetime(1, 1, 1, tzinfo=timezone.utc)


def replay_filter(game_id):
    return REPLAY_SUBJECT_PREFIX + game_id + ".>"


def replay_marker_subject(game_id):
    return REPLAY_SUBJECT_PREFIX + game_id + ".done"


async def ensure_replay_stream(a):
    await create_or_update_stream(a.js, api.StreamConfig(
        name=REPLAY_STREAM,
        subjects=[REPLAY_SUBJECT_PREFIX + ">"],
        storage=api.StorageType.FILE,
        allow_direct=True,
    ))


@dataclass
class ReplayRecord:
    """The slice of an archive record the replay ranking needs."""

    game_id: str = ""
    mode: int = 0
    total_score: int = 0
    team_scores: list = field(default_factory=list)
    started_at: datetime = _ZERO_TIME
    finished_at: datetime = _ZERO_TIME
    players: list = field(default_factory=list)  # (score, agent) per player

    @classmethod
    def from_json(cls, data):
        """Decode an archive record; None when it is not one."""
        o = to_obj(data)
        times = [_ZERO_TIME if o.get(k) is None else parse_rfc(o[k]) for k in ("started_at", "finished_at")]
        if not o or None in times:
            return None
        scores, players = o.get("team_scores"), o.get("players")
        return cls(
            game_id=o_str(o, "game_id"), mode=o_int(o, "mode"), total_score=o_int(o, "total_score"),
            team_scores=[s for s in scores if isinstance(s, int)] if isinstance(scores, list) else [],
            started_at=times[0], finished_at=times[1],
            players=[(o_int(p, "score"), o_bool(p, "agent")) for p in players if isinstance(p, dict)]
            if isinstance(players, list) else [],
        )

    def headline_score(self):
        """The ranking score: the shared total, the best team's or the best player's."""
        if self.mode == MODE_COOPERATIVE:
            return self.total_score
        if self.mode == MODE_TEAMS and self.team_scores:
            return max(0, *self.team_scores)
        return max([0, *(score for score, _ in self.players)])

    def has_agents(self):
        return any(agent for _, agent in self.players)

    def duration(self):
        if self.started_at == _ZERO_TIME or self.finished_at == _ZERO_TIME:
            return timedelta(0)
        return max(self.finished_at - self.started_at, timedelta(0))

    def rank_key(self):
        """The "By score" order, the same for every archiver so that all keep the same
        games: score, shorter game, newer finish, game ID."""
        return -self.headline_score(), self.duration(), *self.recent_key()

    def recent_key(self):
        """The "most recent" order: newer finish, game ID."""
        return _ZERO_TIME - self.finished_at, self.game_id


def replay_keep_set(recs, pinned):
    """The games whose replays are kept, given one record per game, and which of
    them rank."""
    buckets = {}
    for r in recs:
        buckets.setdefault((r.mode, r.has_agents()), []).append(r)
    top = {r.game_id for b in buckets.values() for r in sorted(b, key=ReplayRecord.rank_key)[:REPLAY_TOP_N]}
    recent = {r.game_id for r in sorted(recs, key=ReplayRecord.recent_key)[:REPLAY_RECENT_N]}
    return top | recent | set(pinned or ()), top


async def list_pinned_replays(a):
    """The games with a `pins.<gameID>` key in the lobby KV."""
    pinned = set()
    watcher = await a.kv.watch(REPLAY_PIN_PREFIX + ">", ignore_deletes=True, meta_only=True)
    try:
        while (e := await watcher.updates(timeout=5.0)) is not None:  # None: the current keys are all in
            pinned.add(e.key.removeprefix(REPLAY_PIN_PREFIX))
    finally:
        with suppress(Exception):
            await watcher.stop()
    return pinned


async def maybe_archive_replay(a, rec_json):
    """Apply the retention policy for the record this agent just published, before
    the game stream is deleted. The lobby lists the replays when a marker arrives, so
    the displaced ones are purged first and ours is marked last. Best-effort: a
    failed copy is purged again, and the game has no replay."""
    rec = ReplayRecord.from_json(rec_json)
    if rec is None or not rec.game_id:
        return
    try:
        prior = await fetch_archive_records(a)
    except Exception as e:
        log.info("replay %s: can't read archive records: %s", rec.game_id, e)
        return
    records = {r.game_id: r for r in reversed(prior)}  # the first record of a game counts
    records[rec.game_id] = rec  # whether or not the drain caught it yet
    try:
        pinned = await list_pinned_replays(a)
    except Exception as e:
        # Keep every listed replay rather than risk purging a pinned one.
        log.info("replay %s: can't read the pinned replays, purging nothing: %s", rec.game_id, e)
        pinned = ()
        with suppress(Exception):
            pinned = await list_replay_game_ids(a)
    keep, top = replay_keep_set(records.values(), pinned)

    try:
        ids = await list_replay_game_ids(a)
    except Exception as e:
        log.info("replay %s: displacement check: %s", rec.game_id, e)
        ids = []
    for gid in ids:
        if gid in records and gid not in keep:
            log.info("replay %s: out of the keep set (top %d per bucket, last %d games, or pinned), purging its replay",
                     gid, REPLAY_TOP_N, REPLAY_RECENT_N)
            with suppress(Exception):
                await purge_replay(a, gid)

    try:
        await copy_game_to_replay_stream(a, rec.game_id)
    except Exception as e:
        log.info("replay %s: %r", rec.game_id, e)
        with suppress(Exception):
            await purge_replay(a, rec.game_id)
        return
    why = "pinned" if rec.game_id in pinned else "bucket top" if rec.game_id in top else "recent"
    log.info("replay %s: archived (%s)", rec.game_id, why)


def _timestamp_ns(msg):
    """A delivery's stream timestamp, which msg.metadata rounds to microseconds."""
    tokens = msg.reply.split(".")
    return int(tokens[7 if len(tokens) == 9 else Msg.Ack.Timestamp])


async def copy_game_to_replay_stream(a, game_id):
    """Republish the game stream's messages under the game's replay prefix, without
    their headers, whose CAS expectations are about the game's stream. The marker
    goes last, once every copy is acked."""
    await ensure_replay_stream(a)
    stream = game_stream_name(game_id)
    last_seq = (await a.js.stream_info(stream)).state.last_seq
    if not last_seq:
        raise RuntimeError("empty game stream")
    prefix = "jetris.game." + game_id + "."
    pending, copied, seq = [], 0, 0
    sub = await a.js.subscribe(prefix + ">", stream=stream, ordered_consumer=True)
    try:
        async with asyncio.timeout(COPY_TIMEOUT):
            while seq < last_seq:
                msg = await sub.next_msg(timeout=COPY_TIMEOUT)
                seq = msg.metadata.sequence.stream
                pending.append(await a.js.publish_async(
                    REPLAY_SUBJECT_PREFIX + game_id + "." + msg.subject.removeprefix(prefix), msg.data,
                    headers={REPLAY_TS_HEADER: str(_timestamp_ns(msg))}))
                copied += 1
                if len(pending) >= REPLAY_COPY_CHUNK or seq >= last_seq:
                    await asyncio.gather(*pending)
                    pending = []
    finally:
        for f in pending:
            f.cancel()
        with suppress(Exception):
            await sub.unsubscribe()
    await jsx.js_publish(a.nc, replay_marker_subject(game_id), dumps({"game_id": game_id, "msgs": copied}))


async def purge_replay(a, game_id):
    await a.js.purge_stream(REPLAY_STREAM, subject=replay_filter(game_id))


async def list_replay_game_ids(a):
    """The games whose copy-complete marker is present."""
    info = await a.js.stream_info(REPLAY_STREAM, subjects_filter=replay_marker_subject("*"))
    return [s.removeprefix(REPLAY_SUBJECT_PREFIX).removesuffix(".done") for s in info.state.subjects or {}]


async def fetch_archive_records(a):
    """The archive's records, up to the last one stored as we ask."""
    last_seq = (await a.js.stream_info(ARCHIVE_STREAM)).state.last_seq
    out, seq = [], 0
    if not last_seq:
        return out
    sub = await a.js.subscribe(ARCHIVE_SUBJECT, stream=ARCHIVE_STREAM, ordered_consumer=True)
    try:
        with suppress(Exception):  # a partial read beats no decision
            async with asyncio.timeout(DRAIN_TIMEOUT):
                while seq < last_seq:
                    msg = await sub.next_msg(timeout=DRAIN_TIMEOUT)
                    seq = msg.metadata.sequence.stream
                    rec = ReplayRecord.from_json(msg.data)
                    if rec is not None and rec.game_id:
                        out.append(rec)
    finally:
        with suppress(Exception):
            await sub.unsubscribe()
    return out
