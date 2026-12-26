"""The batch pipeline (guide §4.3): how a piece's CAS move batches are committed.

  - pessimistic: publish_batch, which waits for the commit ack.
  - optimistic (the default): the batch is sent and play goes on. A cell written
    by an un-acked batch has no known sequence, so on a shared board the next
    batch expects the PREDICTED one: a batch's N messages take N consecutive
    sequences after the stream's end. On our own competitive board we are the
    only writer, so such a cell carries no expectation.

A lost batch breaks the pipeline: whatever was sent behind it was computed on a
false premise, so the agent drains the acks, refetches the board, vacates its
stray cells and re-plans. Every other write (a spawn, a lock, a transform) settles
the pipeline first, so that its expectations are exact.
"""

from contextlib import suppress

from . import aio, jsx
from .consts import PUB_OPTIMISTIC, PUB_PESSIMISTIC
from .wire import CASError, CellUpd, log, order_cells, payload_bytes, rand_id

# At the limit the next move batch waits for a slot.
MAX_INFLIGHT_BATCHES = 1

# Seconds before a batch without a commit ack counts as lost.
BATCH_ACK_TIMEOUT = 10.0


def parse_publish_mode(s):
    modes = {"pessimistic": PUB_PESSIMISTIC, "optimistic": PUB_OPTIMISTIC}
    if s not in modes:
        raise ValueError(f'unknown publish mode "{s}" (want pessimistic or optimistic)')
    return modes[s]


class PipelineMixin:
    def note_stream_seq(self, seq):
        """Raise our high-water mark of the stream's end, which predictions start
        from."""
        self.stream_seq_seen = max(self.stream_seq_seen, seq)

    async def publish_batch_async(self, cells, flash_cells):
        """Send one CAS move batch without waiting for its ack; with the limit in
        flight, wait for a slot first. False means the pipeline is broken: the
        caller must settle. Caller holds mu."""
        if not cells:
            return True
        order_cells(cells)
        n = len(cells)
        while self.inflight >= MAX_INFLIGHT_BATCHES and not self.pipe_broken:
            await self.pipe_cond.wait()
        if self.pipe_broken or self.is_ended():
            return False
        base = max(self.stream_seq_seen, self.pipe_predicted_end)
        batch_id = rand_id(22)
        nc = self.a.nc
        keys = [u.at for u in cells]
        inbox = nc.new_inbox()
        try:
            ack_sub = await nc.subscribe(inbox, max_msgs=1)
            for i, u in enumerate(cells):
                last = i == n - 1
                h = {jsx.H_BATCH_ID: batch_id, jsx.H_BATCH_SEQ: str(i + 1)} if n > 1 else {}
                if u.at not in self.inflight_seq:
                    h[jsx.H_EXPECT_LAST] = str(self.seqs.get(u.at, 0))
                elif self.shared():
                    h[jsx.H_EXPECT_LAST] = str(self.inflight_seq[u.at])
                if last and n > 1:
                    h[jsx.H_BATCH_COMMIT] = "1"
                await nc.publish(self.cell_subject(u.at), payload_bytes(u.c), reply=inbox if last else "",
                                 headers=h or None)
        except Exception as e:
            # Messages before the commit may already be staged server-side.
            log.info("pipelined publish: %s", e)
            self.pipe_broken = True
            self.pipe_cond.notify_all()
            return False
        for i, k in enumerate(keys):
            self.inflight_cells[k] = self.inflight_cells.get(k, 0) + 1
            self.inflight_seq[k] = base + i + 1
        self.pipe_predicted_end = base + n
        self.inflight += 1
        self.note_own_writes(cells)  # a lost batch resyncs
        aio.spawn(self.tasks, self.await_batch(ack_sub, keys, flash_cells))
        return True

    async def await_batch(self, ack_sub, keys, flash_cells):
        """Wait for a batch's commit ack: write the cells' actual sequences
        through, or break the pipeline."""
        seq, cas, why = 0, False, None
        try:
            resp = await ack_sub.next_msg(timeout=BATCH_ACK_TIMEOUT)
            seq, err = jsx.parse_ack(resp.data)
            status = (resp.headers or {}).get("Status")
            if err:
                cas = jsx.is_cas_conflict(err)
                why = None if cas else err.get("description", err)
            elif status or seq <= 0:
                # A status reply (503: nobody took the commit) is not an ack.
                seq, why = 0, f"no commit ack (status {status or 'none'})"
        except Exception:
            why = f"no commit ack within {BATCH_ACK_TIMEOUT:g}s"
        finally:  # a cancelled wait is a lost batch too
            with suppress(Exception):
                await ack_sub.unsubscribe()
            async with self.mu:
                flash = self.resolve_batch(keys, seq, cas)
        if why is not None:
            log.info("pipelined batch: %s", why)
        if flash:
            await self.flash(flash_cells)

    def resolve_batch(self, keys, seq, cas):
        """Take a batch out of flight: written up to the sequence seq, or lost
        (0). Returns whether to flash the loss. Caller holds mu."""
        self.inflight -= 1
        for k in keys:
            self.inflight_cells[k] -= 1
            if not self.inflight_cells[k]:
                del self.inflight_cells[k]
                self.inflight_seq.pop(k, None)
        first_loss = seq <= 0 and not self.pipe_broken
        if seq > 0:
            self.note_stream_seq(seq)
            for k, s in zip(keys, range(seq - len(keys) + 1, seq + 1), strict=True):
                self.seqs[k] = max(s, self.seqs.get(k, 0))
        else:
            self.pipe_broken = True
        if self.inflight == 0:
            self.pipe_predicted_end = 0  # predict from the stream's observed end again
        self.pipe_cond.notify_all()
        return first_loss and cas  # not the tail the loss poisoned

    async def settle_pipeline(self):
        """Wait until no batch is in flight and repair the board if one was lost,
        so that the caller's write has exact expectations. Returns whether a repair
        ran (re-plan). Caller holds mu."""
        while self.inflight > 0:
            await self.pipe_cond.wait()
        if not self.pipe_broken:
            return False
        self.pipe_broken = False
        self.pipe_predicted_end = 0
        await self.repair_pipeline()
        return True

    async def settle_for_lock(self, p):
        """Settle before a lock-in, and return whether to re-plan instead: a lost
        batch was repaired, or a transform moved the piece meanwhile. Caller holds
        mu."""
        return await self.settle_pipeline() or self.piece != p

    async def repair_pipeline(self):
        """Recover from a lost batch: adopt the committed board, and vacate the
        stray cells of ours that the batches behind the loss left on it. Caller
        holds mu, with nothing in flight."""
        for _ in range(3):
            try:
                snap = await self.fetch_board()
                before = self.piece.row if self.piece is not None else -1
                self.fold_snapshot(snap)
                if self.piece is not None and before > self.piece.row:
                    # The lost batches held rows of gravity: owed again.
                    self.gravity_debt += before - self.piece.row
                own = self.active_cells()
                strays = [CellUpd(at) for at, (_, wc) in snap.items() if wc.a and wc.pi == self.idx and at not in own]
                if strays:
                    await self.publish_batch(strays, True)
                    log.info("pipeline repaired: %d stray cell(s) vacated", len(strays))
                return
            except CASError:
                continue
            except Exception as e:
                log.info("repair: %s", e)
                return
        log.info("repair: gave up after 3 attempts, the next resync converges")
