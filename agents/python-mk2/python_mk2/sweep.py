"""The housekeeping every playing peer owes a shared board (guide §5, gameplays
§3): vacating falling pieces nobody plays any more.

Gravity rewrites a live piece every row it falls. One no cell of which has been
rewritten for ten seconds, or whose seat is gone, was left behind by a player who
crashed or walked out, or is a copy a stale collapse stranded; and one that has held
OUR spawn box unmoved for three seconds goes too, so that we can spawn. The clocks
are kept per cell, and the cells grouped by the piece they say they are part of, so
that a seat's live piece never restarts the clock of a stray of its own.
"""

import time
from dataclasses import dataclass, field

from . import aio
from .path import Active
from .pieces import SPAWN_ROW, piece_cells
from .wire import CASError, CellUpd, log

SPAWN_BLOCKED_VACATE_AFTER = 3.0
IDLE_PIECE_VACATE_AFTER = 10.0
SWEEP_EVERY = 0.5


@dataclass
class PeerCell:
    """A foreign active cell: its seat, the piece it says it is part of, its
    sequence, and when that was first seen."""

    pi: int
    p: Active
    seq: int
    at: float


@dataclass
class PeerGroup:
    """One foreign piece, (seat, piece): its cells' sequences, and the newest of
    their clocks."""

    key: tuple
    cells: dict = field(default_factory=dict)
    newest: float = 0.0


@dataclass
class SpawnBlocker:
    """The foreign cells blocking our spawn, at the sequences they hold, and since
    when exactly those have."""

    cells: dict = field(default_factory=dict)
    since: float = 0.0


class SweepMixin:
    def note_peer_cell(self, at, wc, seq, now):
        """Restart the clock of a foreign active cell delivered at a new sequence.
        Caller holds mu."""
        cur = self.peer_cells.get(at)
        if cur is None or cur.seq != seq:
            self.peer_cells[at] = PeerCell(wc.pi, Active(wc.t, wc.r, wc.ar, wc.ac), seq, now)

    def rebuild_peer_cells(self, now):
        """Make the clocks agree with the other-active map after a transform of ours,
        each restarted only where its sequence changed. Caller holds mu."""
        fresh = {}
        for at, pi in self.others_act.items():
            cur, seq = self.peer_cells.get(at), self.seqs.get(at, 0)
            since = cur.at if cur is not None and (cur.seq, cur.pi) == (seq, pi) else now
            fresh[at] = PeerCell(pi, self.others_piece[pi], seq, since)
        self.peer_cells = fresh

    def peer_groups(self):
        """The foreign active cells by the piece each says it is part of, in seat then
        anchor order. Caller holds mu."""
        groups = {}
        for at, pc in self.peer_cells.items():
            grp = groups.setdefault((pc.pi, pc.p), PeerGroup(key=(pc.pi, pc.p)))
            grp.cells[at] = pc.seq
            grp.newest = max(grp.newest, pc.at)
        return sorted(groups.values(), key=lambda g: (g.key[0], g.key[1].row, g.key[1].col))

    def stale_groups(self, now):
        """The foreign pieces any playing peer may vacate. Caller holds mu."""
        return [grp for grp in self.peer_groups()
                if not self.seat_present_locked(grp.key[0]) or now - grp.newest >= IDLE_PIECE_VACATE_AFTER]

    def seat_present_locked(self, seat):
        """Whether the roster, if we have one, holds the seat. Caller holds mu."""
        return not self.roster or any(p["seat"] == seat for p in self.roster)

    async def sweep_loop(self):
        while await aio.wait_any([self.ended, self.a.stop_ev], SWEEP_EVERY) < 0:
            try:
                await self.sweep_peers()
            except Exception as e:
                log.info("sweep: %r", e)

    async def sweep_peers(self):
        """Vacate every stale foreign piece, while we play: a player who is out is a
        spectator, and vacates nothing. After a lost CAS the next tick looks again."""
        async with self.mu:
            if self.dead or self.is_ended():
                return
            now = time.monotonic()
            for grp in self.stale_groups(now):
                seat, p = grp.key
                why = f"idle for {round(now - grp.newest)}s" if self.seat_present_locked(seat) else "its seat is gone"
                log.info("sweep: seat %d's piece at (%d,%d), %d cell(s), %s: vacating it", seat, p.row, p.col,
                         len(grp.cells), why)
                if not await self.vacate_foreign_cells(grp.cells):
                    return
                self.st.idle_vacates += 1

    def spawn_cells(self):
        """Where our next piece appears."""
        return piece_cells(self.piece_at(self.piece_idx), 0, SPAWN_ROW, self.spawn_c)

    async def note_spawn_blocked(self, cells, now):
        """Account a deferred spawn (gameplays §3): the same foreign cells on our spawn
        box at the same sequences for SPAWN_BLOCKED_VACATE_AFTER are a piece nobody is
        moving, which we vacate whole. Returns whether that landed. Caller holds mu."""
        blockers = {c: self.seqs.get(c, 0) for c in cells if c in self.others_act}
        if not blockers or blockers != self.spawn_block.cells:
            self.spawn_block = SpawnBlocker(cells=blockers, since=now)
            return False
        held = now - self.spawn_block.since
        if held < SPAWN_BLOCKED_VACATE_AFTER:
            return False
        vac = {at: seq for grp in self.peer_groups() if not blockers.keys().isdisjoint(grp.cells)
               for at, seq in grp.cells.items()}
        log.info("spawn box held %dms by %d cell(s) nobody has moved: vacating their piece, %d cell(s)",
                 int(held * 1000), len(blockers), len(vac))
        self.spawn_block = SpawnBlocker()
        landed = await self.vacate_foreign_cells(vac)
        self.st.spawn_unblocks += landed
        return landed

    async def vacate_foreign_cells(self, cells):
        """Empty a foreign piece's cells, given with the sequences they were last seen
        at: a piece that moved since, or another sweeper, rejects the batch. Returns
        whether it landed; a loss resyncs. Caller holds mu."""
        if any(self.seqs.get(at, 0) != seq for at, seq in cells.items()):
            return False
        try:
            await self.publish_transform("vacate", [CellUpd(at) for at in cells])
        except CASError:
            await self.refresh_registers()
            await self.resync()
            return False
        except Exception as e:
            log.info("vacate: %s", e)
            return False
        for at in cells:
            self.drop_owner(at)
        return True
