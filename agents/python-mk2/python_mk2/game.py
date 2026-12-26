"""One game: this agent's engine for its own board (guide §4).

There is no game server: every peer is the engine for the pieces it plays. Board
state is guarded by `mu`, held across the round trips that must see a board nobody
else changes meanwhile, and not reentrant: never take it in a method documented
"caller holds mu".
"""

import asyncio
import random
import time
from collections import Counter
from contextlib import suppress
from itertools import product
from typing import NamedTuple

from . import aio, jsx
from .blackboard import (ECHO_TIMEOUT, PHASE_LOCKED, PHASE_PLANNED, BlackboardMixin, Claim, Coordinator, NextClaim,
                         board_name, claim_key)
from .consts import (ARCHIVE_SUBJECT, CHAT_STREAM, HEADROOM, MODE_COMPETITIVE, MODE_COOPERATIVE, MODE_TEAMS,
                     PUB_PESSIMISTIC, game_stream_name, meta_subject)
from .coord import (CONFLICT_OVERLAP, MAX_BLOCKED_PLANS, MAX_HOLE_REPLANS, MAX_NEXT_CLAIMS, PLAN_STALE,
                    REPLAN_BLOCKED, REPLAN_COLLAPSE, REPLAN_DEP_TIMEOUT, REPLAN_DROP_ROW, REPLAN_HOLES,
                    REPLAN_LOCK_DROPPED, REPLAN_STALE, REPLAN_UNREACHABLE, RETHINK_DELAY, CoordMixin, well_ready)
from .engine import Grid
from .path import Active
from .pieces import PIECE_NAMES, SPAWN_COL, SPAWN_ROW, WIDTH
from .pipeline import PipelineMixin
from .planner import (Placement, Projection, choose, lookahead, lookahead_job, plan_finish, plan_placements,
                      plan_roots, revealed_pieces, simulate_lock)
from .replay import maybe_archive_replay
from .rng import BAG_SINGLE, bag_label, normalize_bag, piece_at_bag, piece_set_for
from .rules import (MAX_GARBAGE_HOLES, MIN_SURVIVAL_HOLES, extra_columns, extra_rows, normalize_survival,
                    normalize_team_count)
from .scoring import ClearInfo, drop_points
from .shared import (STANDARD_HEIGHT, SharedMixin, level_of, parse_cell_subject, shared_height, shared_width,
                     team_letter)
from .stats import CoordStats, StatsMixin
from .survival import SurvivalMixin, survival_holes
from .sweep import PeerCell, SpawnBlocker, SweepMixin
from .wire import (EMPTY_CELL, CASError, CellUpd, WireCell, active_cell, dumps, garbage_payload, garbage_reg, log,
                   merge_cells, moved_cells, now_rfc, o_bool, o_int, o_str, order_cells, parse_cell, parse_event,
                   parse_rfc, payload_bytes, players_of, rand_id, to_obj, txn_payload)

# Subjects per multi-subject direct get: the server answers at most 1024, unpaged.
FETCH_CHUNK = 512

# Tries of a lock's CAS on a shared board.
LOCK_RETRIES = 5

# Seconds after the finish before the game stream and listing are deleted, so that
# every peer receives the final events.
ARCHIVE_GRACE = 5.0

# What a turn of execute comes to.
_CONTINUE, _LOCKED, _DONE = range(3)


class _Exec:
    """execute's account of the piece it is driving."""

    def __init__(self, plan):
        self.plan = plan
        self.last_progress = time.monotonic()
        self.last_pos = None
        self.stale_since = None    # when the plan first read as stale
        self.waiting_since = None  # the current wait on a crewmate's piece, for the stats
        self.blocked_since = None  # since when crewmates' pieces have blocked us


class PendingClaim(NamedTuple):
    """A claim posted and not yet confirmed, with what confirm_plan needs to
    yield it: the plan's grid, projection and ranking."""

    c: Claim
    rev: int
    ranked: list
    proj: Projection
    gr: Grid


def ration_names(ration):
    return " ".join(PIECE_NAMES[pt] for pt in ration)


class Game(SharedMixin, PipelineMixin, BlackboardMixin, CoordMixin, SweepMixin, SurvivalMixin, StatsMixin):
    def __init__(self, a, game_id, idx):
        self.a = a
        self.id = game_id
        self.idx = idx

        self.mode = MODE_COMPETITIVE
        self.team = 0          # 0 = A, 1 = B, …
        self.team_count = 0
        self.team_slot = 0     # section index on the team board
        self.w = WIDTH
        self.h = STANDARD_HEIGHT  # headroom included: the top rows, so a taller board grows down
        self.spawn_c = SPAWN_COL  # our spawn column, refreshed on every roster change
        self.extra = 0         # the extra columns per seat of a shared board
        self.pub = a.pub

        self.mu = asyncio.Lock()
        self.locked = {}        # the stack and the garbage: (r, c) → WireCell
        self.seqs = {}          # each cell's last stream sequence, its CAS expectation
        self.piece = None       # the falling piece we hold (Active)
        self.own_act = {}       # our active cells on the stream → the Active each carries
        self.others_act = {}    # other players' active cells → owner's seat
        self.others_piece = {}  # other players' pieces by seat
        self.piece_idx = 0
        self.score = 0          # our own, cumulative
        self.lines = 0          # our own, cumulative
        self.combo_run = 0  # consecutive locks that cleared lines
        self.b2b_chain = False  # the last clear was a difficult one

        self.shared_score = 0     # cooperative: the crew's
        self.individual = False   # cooperative: every seat scored on its own
        self.total_lines = 0      # cooperative: the crew's
        self.team_scores = []
        self.team_lines = []
        self.sender_totals = {}   # last cumulative (score, lines) folded per sender
        self.sender_teams = {}    # for the line goal's count per playfield
        self.sender_stats = {}    # player → PlayerStats
        self.sender_pieces = {}   # player → piece count, as last announced
        self.out_at = {}          # when each player's game_over landed (the stream's time)
        self.line_goal = 0        # 0: none
        self.survival = ""        # the rising floor's tier, "" for none
        self.goal_decided = False  # the verdict is in goal_won
        self.goal_won = False
        self.goal_by = None        # competitive: the player who reached the goal
        self.goal_team = -1        # teams: the team that did

        self.eliminated = {}
        self.results = {}
        self.roster = []
        self.had_rivals = False   # the roster once held someone besides us
        self.peer_ended = False   # a crewmate's top-out ended the game
        self.pause_alone = False  # the listing's agents_pause_alone

        self.attack_rotor = 0  # rotates our attacks over the opposing teams

        self.garbage_owed = 0
        self.garbage_by = 0
        self.garbage_seq = 0       # the garbage register's last stream sequence
        self.survival_raises = 0   # the register's count of raises
        self.survival_kick = asyncio.Event()  # a raise landed: the clock re-arms from it
        self.txn_applied = 0
        self.txn_seq = 0
        # The teammate's transform being folded in (note_transform_batch).
        self.transform_open, self.transform_open_at = "", 0.0

        self.next_gravity = 0.0  # when the piece's next row falls due
        self.gravity_debt = 0  # rows a lost batch did not deliver
        self.think_lag = 0.0  # what a plan takes beyond its think pause, smoothed

        self.peer_cells = {}
        self.spawn_block = SpawnBlocker()
        self.spawn_deferred_at = None

        self.soft_dropped = 0      # rows the piece in play soft-dropped: a point each
        self.resting_since = None  # since when the stack has held the piece up
        self.plan_shift = 0        # rows a collapse moved the piece down since it was planned
        self.replan = None         # why the plan is no longer the thing to do (a REPLAN_*)

        self.st = CoordStats()

        self.coord = None
        self.claims = {}
        self.bb_rev = 0
        self.bb_notify = asyncio.Event()
        self.plan_holes = 0        # covered cells the plan expects its landing to add
        self.blocked_replan = False  # plan only for what the piece can walk to now
        self.blocked_plans = 0     # plans the piece had while blocked
        self.hole_replans = 0      # its re-plans for covering more than planned
        self.my_claim = None
        self.my_prio = 0           # our claim's place in the right of way
        self.hurry = None          # the Event that cuts a think pause short (pause)
        self.post_tail = None      # the last post_async, which the next waits for
        self.my_next = ()          # our tentative placements for our NEXT pieces
        self.my_intent = None      # the one for the piece in play or about to be
        self.bb_logged = False
        self.deps = []             # the claims that must land before the piece in play
        self.dep_since = None      # since when it has waited for them
        self.ignored_claims = {}   # seat → the place of a claim we stopped waiting for

        self.meta_seed = 0
        self.player_count = 0
        self.next_count = 0
        self.holes = 0             # in every garbage row this board raises
        self.random_holes = False  # each garbage row draws its own
        self.guideline = False     # attacks follow the Modern table
        self.ration = []           # the piece types this seat draws from, [] for all
        self.split = False         # the types are dealt among the seatmates
        self.seats_on_pf = 0
        self.present_pf = None     # the slots the last deal was made among, None for all
        self.bag = BAG_SINGLE
        self.dead = False

        self.inflight = 0
        self.inflight_cells = {}
        self.inflight_seq = {}
        self.pipe_predicted_end = 0
        self.pipe_broken = False
        self.pipe_cond = asyncio.Condition(self.mu)
        self.stream_seq_seen = 0

        self.stream = game_stream_name(game_id)
        self.started = asyncio.Event()
        self.ended = asyncio.Event()
        self.subs = []
        self.tasks = set()

    def mark_ended(self):
        self.ended.set()

    def is_ended(self):
        return self.ended.is_set()

    async def wait(self, seconds):
        """Sleep, unless the game or the agent ends first: False then."""
        if seconds <= 0:
            seconds = 0.001
        return await aio.wait_any([self.ended, self.a.stop_ev], seconds) < 0

    def playfield(self):
        """The subject prefix of our own board."""
        owner = {MODE_COOPERATIVE: "", MODE_TEAMS: f".team.{self.team}"}.get(self.mode, f".player.{self.a.name}")
        return f"jetris.game.{self.id}{owner}.playfield"

    def cell_subject(self, at):
        return f"{self.playfield()}.cell.{at[0]}.{at[1]}"

    def garbage_subject(self, pid):
        return f"jetris.game.{self.id}.player.{pid}.playfield.garbage"

    def team_garbage_subject(self, t):
        return f"jetris.game.{self.id}.team.{t}.playfield.garbage"

    def own_garbage_subject(self):
        """Our board's garbage register (guide §4.4)."""
        return self.playfield() + ".garbage"

    def txn_subject(self):
        return self.playfield() + ".txn"

    def garbage_hole_columns(self):
        """Draw a garbage row's hole columns, leaving it at least one solid cell."""
        n = max(min(self.holes, self.w - 1), 0)
        return set(random.sample(range(self.w), n))

    def can_place(self, cells):
        h, w, locked = self.h, self.w, self.locked
        for at in cells:
            r, c = at
            if r < 0 or r >= h or c < 0 or c >= w or at in locked:
                return False
        return True

    def drop_row_locked(self, p):
        while self.can_place((down := p._replace(row=p.row + 1)).cells()):
            p = down
        return p.row

    async def publish_batch(self, cells, cas):
        """Publish cell updates as ONE atomic batch, with cas each at the sequence we
        hold: a mismatch drops them all (CASError)."""
        if cells:
            order_cells(cells)
            await self._commit([self._cell_msg(u, cas) for u in cells], cells, batched=len(cells) > 1)

    async def publish_gated_batch(self, txn, cells):
        """Publish a bulk transform (garbage, a collapse) as one atomic batch
        behind the txn register's CAS: a stale gate drops it all (CASError).

        On a shared board every cell carries its own expectation too: the gate
        orders transforms against each other, but a teammate's lock moves no gate
        (guide §4.3)."""
        order_cells(cells)
        gate = self.txn_subject(), dumps(txn), {jsx.H_EXPECT_LAST: str(self.txn_seq)}
        seq = await self._commit([gate] + [self._cell_msg(u, self.shared()) for u in cells], cells)
        self.txn_seq, self.txn_applied = seq - len(cells), txn["applied"]

    async def publish_transform(self, op, cells):
        """Publish a change to cells that others may write: behind the txn gate, or
        on a crew's board without one as a plain CAS batch."""
        if self.shared() and not self.gated():
            await self.publish_batch(cells, True)
        else:
            await self.publish_gated_batch(txn_payload(self.txn_applied, op, self.idx), cells)

    def _cell_msg(self, u, cas):
        """A cell's message: (subject, payload, the expectation it asserts)."""
        h = {}
        if u.for_txn:
            h = {jsx.H_EXPECT_LAST: str(self.txn_seq), jsx.H_EXPECT_SUBJ: self.txn_subject()}
        elif cas:
            h = {jsx.H_EXPECT_LAST: str(self.seqs.get(u.at, 0))}
        return self.cell_subject(u.at), payload_bytes(u.c), h

    async def _commit(self, msgs, cells, batched=True):
        """Publish the messages, the last of them those of `cells`, and write what
        was stored through to our view. Returns the last one's sequence."""
        batch_id, seq = rand_id(22), 0
        for i, (subject, payload, h) in enumerate(msgs, 1):
            last = i == len(msgs)
            if batched:
                h = {jsx.H_BATCH_ID: batch_id, jsx.H_BATCH_SEQ: str(i), **h}
                if last:
                    h[jsx.H_BATCH_COMMIT] = "1"
            if i == 1 or last:  # the first (flow control) and the commit are requests
                seq, conflict = await jsx.cas_request(self.a.nc, subject, payload, h)
                if conflict:
                    raise CASError()
            else:
                await self.a.nc.publish(subject, payload, headers=h)
        self.note_stream_seq(seq)
        for s, u in enumerate(cells, seq - len(cells) + 1):  # a batch takes consecutive sequences
            self.seqs[u.at] = s
        # A raise that lifts our piece must not leave its old cells ours, or the
        # next write would vacate the stack risen into them.
        self.note_own_writes(cells)
        return seq

    def note_own_writes(self, cells):
        """Write a batch of ours through to own_act. Caller holds mu."""
        for u in cells:
            c = u.c
            if c is not None and c.a and c.pi == self.idx:
                self.own_act[u.at] = Active(c.t, c.r, c.ar, c.ac)
            else:
                self.own_act.pop(u.at, None)

    def own_active_cells(self):
        """Every active cell of ours on the stream, for a write of the piece to
        vacate what it leaves."""
        return self.active_cells() + self.stray_own_cells()

    def stray_own_cells(self):
        """Our active cells on the stream that are no part of the piece we hold: a
        copy a stale collapse stranded. An un-acked batch's cells are not strays."""
        own = self.active_cells()
        # Never sweep a cell our view gives to the stack or to a crewmate.
        for at in [at for at in self.own_act if at not in own and (at in self.locked or at in self.others_act)]:
            del self.own_act[at]
        return sorted(at for at in self.own_act if at not in own and at not in self.inflight_cells)

    def best_own_piece(self):
        """The piece our active cells on the stream make: the anchor most of them
        carry, ties to the top-most, or None. Caller holds mu."""
        counts = Counter(self.own_act.values())
        return min(counts, key=lambda p: (-counts[p], p.row, p.col), default=None)

    async def flash(self, cells):
        """Show spectators a dropped write (core NATS, never the stream), and count
        it."""
        with suppress(Exception):
            await self.a.nc.publish(f"jetris.flash.{self.id}.{self.a.name}", dumps({"pi": self.idx, "c": cells}))
        self.st.cas_losses += 1

    async def fetch_board(self):
        """Our board as the stream has it: (r, c) → (seq, WireCell) for every cell
        ever written. A fetch of several chunks is bound to the stream's last
        sequence, so that the snapshot is of one point in it."""
        subjects = [self.cell_subject(at) for at in self.board_cells()]
        up_to = 0
        if len(subjects) > FETCH_CHUNK:
            up_to = (await self.a.js.stream_info(self.stream)).state.last_seq
        out = {}
        for start in range(0, len(subjects), FETCH_CHUNK):
            for m in await jsx.get_last_msgs_for(self.a.nc, self.a.js, self.stream,
                                                 subjects[start:start + FETCH_CHUNK], up_to_seq=up_to):
                at = parse_cell_subject(m.subject)
                if at is not None:
                    self.note_stream_seq(m.seq)
                    out[at] = (m.seq, parse_cell(m.data) or EMPTY_CELL)
        return out

    def board_cells(self):
        return product(range(self.h), range(self.w))

    async def resync(self):
        """Refetch our board after a dropped write; a failed fetch leaves it as it
        is."""
        try:
            snap = await self.fetch_board()
        except Exception as e:
            log.info("resync: %s", e)
            return
        self.fold_snapshot(snap)

    def fold_snapshot(self, snap):
        """Replace the local board state with a snapshot of the stream. Caller holds
        mu."""
        self.locked, self.seqs, self.own_act = {}, {}, {}
        self.others_act, self.others_piece = {}, {}
        old_clocks, self.peer_cells = self.peer_cells, {}
        now = time.monotonic()
        for at, (seq, wc) in snap.items():
            self.seqs[at] = seq
            p = Active(wc.t, wc.r, wc.ar, wc.ac)
            if wc.a and (wc.pi == self.idx or not self.shared()):
                self.own_act[at] = p
            elif wc.a:
                self.others_act[at] = wc.pi
                self.others_piece[wc.pi] = p
                # An unchanged cell keeps its idle clock (sweep.py).
                was = old_clocks.get(at)
                since = was.at if was is not None and was.seq == seq else now
                self.peer_cells[at] = PeerCell(pi=wc.pi, p=p, seq=seq, at=since)
            elif wc.o:
                self.locked[at] = wc
        self.piece = self.best_own_piece()

    async def _last(self, subject):
        """The last message on a subject of the game stream, or None."""
        with suppress(Exception):
            return await jsx.get_last_msg(self.a.js, self.stream, subject)

    async def refresh_registers(self):
        if self.shared() and not self.gated():
            return  # this board has no registers
        raw = await self._last(self.txn_subject())
        self.txn_seq, self.txn_applied = (raw.seq, o_int(to_obj(raw.data), "applied")) if raw is not None else (0, 0)
        raw = await self._last(self.own_garbage_subject())
        if raw is not None:
            self.fold_garbage_register(to_obj(raw.data), raw.seq)

    def fold_garbage_register(self, reg, seq):
        """Fold our board's garbage register. Caller holds mu."""
        self.garbage_owed = max(self.garbage_owed, o_int(reg, "total"))
        self.garbage_by = o_int(reg, "by")
        if seq > self.garbage_seq:
            self.garbage_seq, self.survival_raises = seq, o_int(reg, "raises")

    async def publish_piece_move(self, to):
        """Batch the piece's move to `to`. Optimistic, a loss surfaces later and
        settles the pipeline; pessimistic, it flashes and resyncs here."""
        cells, old = self.move_batch(to)
        if self.pub != PUB_PESSIMISTIC:
            if not await self.publish_batch_async(cells, old):
                await self.settle_pipeline()
                return False
            self.piece = to  # the ack reconciles the sequences
            return True
        try:
            await self.publish_batch(cells, True)
            self.piece = to
            return True
        except CASError:
            await self.flash(old)
        except Exception as e:
            log.info("move: %s", e)
        await self.resync()
        return False

    def move_batch(self, to):
        """The batch that moves our piece to `to`, and the cells it leaves, which are
        what flashes if it is lost. Caller holds mu."""
        old = self.own_active_cells()
        cells = [CellUpd(c, active_cell(to, self.idx)) for c in to.cells()]
        return cells + [CellUpd(c) for c in old if c not in to.cells()], old

    def active_cells(self):
        return list(self.piece.cells()) if self.piece is not None else []

    def piece_at(self, index):
        """The piece type at an index of THIS seat's sequence."""
        return piece_at_bag(self.meta_seed, self.ration, self.bag, index)

    async def spawn(self):
        """Publish a fresh piece. Returns (spawn time, on the board, topped out).
        Covered by locked cells it tops out; covered by another player's falling piece
        alone it is deferred, for the caller to retry (gameplays §3). Caller holds
        mu."""
        await self.settle_pipeline()
        if self.piece is not None:
            # Adopted from a transform or a resync: a spawn over it would orphan its
            # cells, so resume it.
            return time.monotonic(), True, False
        pt = self.piece_at(self.piece_idx)
        n = Active(pt, 0, SPAWN_ROW, self.spawn_c)
        cs = n.cells()
        if not self.can_place(cs):
            return 0.0, False, True
        if self.shared_blocked(cs):
            return 0.0, False, False  # a falling piece is crossing our spawn
        cells = [CellUpd(c, active_cell(n, self.idx)) for c in cs] + [CellUpd(c) for c in self.stray_own_cells()]
        try:
            await self.publish_batch(cells, True)
        except Exception as e:
            if isinstance(e, CASError):
                await self.flash(cs)
            else:
                log.info("spawn: %s", e)
            await self.resync()
            return time.monotonic(), self.piece is not None, False
        self.piece = n
        spawn_t = time.monotonic()
        self.trace("spawned %s at col %d", PIECE_NAMES[pt], self.spawn_c)
        self.next_gravity, self.gravity_debt = spawn_t + self.gravity_now(), 0
        self.soft_dropped, self.resting_since, self.replan, self.plan_shift = 0, None, None, 0
        self.hole_replans, self.plan_holes, self.blocked_replan, self.blocked_plans = 0, 0, False, 0
        self.my_claim, self.my_prio = None, 0
        self.deps, self.dep_since, self.ignored_claims = [], None, {}
        return spawn_t, True, False

    def footing(self, dest):
        """The settled cell right under the landing that a shared-board lock rewrites
        as it is, so that it races every clear beneath it: such a clear leaves the
        landing's own cells empty, and the piece would settle in the air. None on a
        board of our own and for a landing on the floor. Caller holds mu."""
        under = [(r + 1, c) for r, c in dest]
        if not self.shared() or any(r >= self.h for r, _ in under):
            return None
        return max((at for at in under if at in self.locked and at not in dest), key=lambda at: at[0], default=None)

    def rests(self, dest):
        """Whether the landing stands on the floor or a settled cell. Caller holds
        mu."""
        return any(r + 1 >= self.h or ((r + 1, c) in self.locked and (r + 1, c) not in dest) for r, c in dest)

    def landable(self, dest):
        """Whether a piece can settle at dest: its cells free, and something under
        it. Caller holds mu."""
        return not any(c in self.locked or c in self.others_act for c in dest) and self.rests(dest)

    async def lock_piece(self, dest):
        """Settle the piece at dest, and run the lock's consequences.

        A competitive board's lock carries no CAS: nobody else writes there. On a
        shared one a rejected batch is retried on the refetched board while the
        landing still stands; otherwise the lock is DROPPED (False) and the caller
        re-plans. Caller holds mu."""
        gated = self.gated()
        if gated and self.transform_in_part():
            # Not a board to settle on, and the txn register the lock would assert is
            # in already.
            return False
        before = self.piece
        fell = max(dest.row - before.row - self.soft_dropped, 0) if before is not None else 0
        txn = self.txn_seq  # the transforms the landing was decided after
        dest_cells = dest.cells()
        if not self.landable(dest_cells):
            # The board changed while the pipeline settled, and the sequences the lock
            # would assert are the new board's: nothing on the wire would refuse it.
            self.st.locks_dropped += 1
            return False
        settled = WireCell(o=True, t=dest.pt, pi=self.idx)
        for attempt in range(1, LOCK_RETRIES + 1):
            cells = [CellUpd(c, settled) for c in dest_cells]
            cells += [CellUpd(c) for c in self.own_active_cells() if c not in dest_cells]
            foot = self.footing(dest_cells)
            if foot is not None:
                # Behind the gate the footing asserts the txn register: a raise may change
                # none of the cells the lock names, yet rise into the piece's way down.
                cells.append(CellUpd(foot, self.locked[foot], for_txn=gated))
            try:
                await self.publish_batch(cells, self.shared())
                break
            except CASError:
                pass
            except Exception as e:
                log.info("lock: %s", e)
                await self.resync()
                return False
            await self.flash(dest_cells)
            self.st.lock_retries += 1
            # Before the board: a transform in between must leave the register behind,
            # never ahead.
            await self.refresh_registers()
            await self.resync()
            gone = self.piece is None or self.piece != before or (gated and self.txn_seq != txn)
            if attempt == LOCK_RETRIES:
                log.info("lock: dropped after %d CAS losses", LOCK_RETRIES)
            if attempt == LOCK_RETRIES or gone or not self.landable(dest_cells):
                self.st.locks_dropped += 1
                return False
            await asyncio.sleep(min((attempt + self.idx) * 0.0002, 0.002))
        holes_before = self.to_grid_projected().holes()
        self.locked.update(dict.fromkeys(dest_cells, settled))
        made = self.to_grid_projected().holes() - holes_before
        self.st.holes_made += max(made, 0)
        self.st.holes_planned += max(self.plan_holes, 0)
        self.trace("locked at rot %d col %d row %d after %d attempt(s): holes %+d (the plan expected %+d)",
                   dest.orient, dest.col, dest.row, self.st.lock_retries, made, self.plan_holes)
        self.plan_holes = 0
        self.st.reach_cols += abs(dest.col - self.spawn_c)
        self.piece = None
        if self.coord is not None:
            # Teammates project these cells until the lock's echo reaches them.
            lc = self.claim_for(dest, Placement(orient=dest.orient, col=dest.col, dest=dest_cells), PHASE_LOCKED, 0.0)
            lc.next = self.my_next
            self.post_async(lc)
            if self.my_intent is not None and self.my_intent.piece == self.piece_idx:
                self.st.intents_made += 1
                self.st.intents_kept += (self.my_intent.rot, self.my_intent.col) == (dest.orient, dest.col)
            follows = self.my_next and self.my_next[0].piece == self.piece_idx + 1
            self.my_intent = self.my_next[0] if follows else None
            self.my_claim, self.deps = None, []
            self.end_dep_wait(time.monotonic())
        done = self.completed_rows_shared()
        if done:
            await self.clear_rows(done, fell)
        else:
            await self.score_lock(0, fell, None)
        self.piece_idx += 1
        if self.mode == MODE_COMPETITIVE:
            await self.bump_meta_piece_idx()  # on a shared board the field stays the creator's
        return True

    def completed_rows(self):
        """The full rows with at least one cell of the stack's: a solid garbage row
        is permanent (gameplays §4)."""
        out = []
        for r in range(self.h):
            row = [self.locked.get((r, c)) for c in range(self.w)]
            if None not in row and not all(cell.g for cell in row):
                out.append(r)
        return out

    async def clear_rows(self, rows, fell):
        """Collapse the completed rows, then score the clear, announce it and route
        the attack. Caller holds mu."""
        cleared = await self.collapse_rows(rows)
        if cleared == 0:
            return
        c = await self.score_lock(cleared, fell, rows)
        owed = c.attack_rows(self.guideline)
        if owed > 0 and self.mode == MODE_COMPETITIVE:
            await self.bump_victim_ledgers(owed)
        elif owed > 0 and self.mode == MODE_TEAMS:
            # ONE opposing team, so that an attack weighs the same however many there are.
            await self._bump_ledger(self.team_garbage_subject(self.next_garbage_target()), owed, "team ledger bump")

    async def score_lock(self, lines, fell, cleared_rows):
        """Score the lock that just settled, a clear of `lines` rows or none
        (gameplays § Scoring): the clear's points at the level before it, plus the
        drop's (fell: the rows it hard-dropped). On a shared board every lock that
        scored is announced, so that every peer's shared score converges; in
        competitive only a clear is. Caller holds mu."""
        level = self.level()  # before the clear
        c = ClearInfo()
        if lines > 0:
            self.combo_run += 1
            c = ClearInfo(lines=lines, combo=self.combo_run - 1, perfect=not self.locked)
            c.back_to_back = self.b2b_chain and c.difficult()
            self.b2b_chain = c.difficult()
        else:
            self.combo_run = 0
        pts = c.points(level) + drop_points(self.soft_dropped, fell)
        self.soft_dropped = 0
        if self.mode == MODE_COOPERATIVE:
            self.shared_score += pts
            self.total_lines += lines
        elif self.mode == MODE_TEAMS:
            self.team_scores[self.team] += pts
            self.team_lines[self.team] += lines
        self.score += pts
        self.lines += lines
        if lines > 0 or (pts > 0 and self.shared()):
            self.stats_for(self.a.name).tally(c, int(c.spin), self.mode != MODE_COOPERATIVE, self.guideline)
            await self.publish_line_clear(c, pts, cleared_rows)
        return c

    async def _bump_ledger(self, subject, lines, what):
        """CAS-add `lines` to one garbage register: a cumulative total, so
        concurrent attackers converge."""
        for _ in range(20):
            raw = await self._last(subject)
            total, seq = (o_int(to_obj(raw.data), "total"), raw.seq) if raw is not None else (0, 0)
            try:
                _, conflict = await jsx.cas_request(self.a.nc, subject, dumps(garbage_reg(total + lines, self.idx)),
                                                    {jsx.H_EXPECT_LAST: str(seq)})
            except Exception as e:
                log.info("%s: %s", what, e)
                return
            if not conflict:
                return

    def diff_cells(self, new_locked):
        """The cell updates that turn self.locked into new_locked."""
        changed = {at for at, _ in self.locked.items() ^ new_locked.items()}
        return [CellUpd(at, new_locked.get(at)) for at in sorted(changed)]

    async def bump_victim_ledgers(self, lines):
        """Attack every surviving opponent."""
        for pid in [p["player_id"] for p in self.roster]:
            if pid != self.a.name and not self.eliminated.get(pid):
                await self._bump_ledger(self.garbage_subject(pid), lines, f"ledger bump {pid}")

    async def bump_meta_piece_idx(self):
        with suppress(Exception):
            meta, seq = await self.a.fetch_meta(self.id)
            meta["piece_idx"] = self.piece_idx
            await self.a.meta_publish(self.id, meta, seq)

    async def apply_owed_garbage(self):
        """Apply the garbage owed as one gated transform: shift the stack up, fill
        the bottom rows, and lift every falling piece as little as clears the risen
        stack. A piece pushed off the top eliminates its owner; locked cells pushed
        past row 0 eliminate the whole board."""
        async with self.mu:
            await self.settle_pipeline()
            for _ in range(3):
                n = self.garbage_owed - self.txn_applied
                if n <= 0 or self.dead:
                    return
                causer = self.garbage_by
                board_full = any(r < n for r, _ in self.locked)
                new_locked = {(r - n, c): v for (r, c), v in self.locked.items() if r >= n}
                if self.survival:
                    # The holes follow the seed and the rows' ordinals, so the well moves
                    # every four rows whichever raises they came in, and a recompute after
                    # a lost gate draws the same.
                    holes = survival_holes(self.w, self.holes, self.txn_applied, n, self.random_holes, self.meta_seed)
                elif self.random_holes:
                    holes = [self.garbage_hole_columns() for _ in range(n)]
                else:
                    holes = [self.garbage_hole_columns()] * n
                for r, gaps in enumerate(holes, self.h - n):
                    new_locked.update({(r, c): garbage_payload(causer) for c in range(self.w) if c not in gaps})
                # Lifts cascade, the lowest first: a lifted piece is in the way of those
                # above it (gameplays §5).
                pieces = [(self.idx, self.piece)] if self.piece is not None else []
                pieces += sorted(self.others_piece.items())
                pieces.sort(key=lambda owned: -owned[1].row)
                lifted, taken = {}, set()
                for owner, p in pieces:
                    to = lifted[owner] = self.lift(p, new_locked, taken)
                    taken.update(to.cells() if to else ())
                topped = [owner for owner, to in lifted.items() if to is None]
                diff = self.diff_cells(new_locked)
                for owner, p in pieces:
                    # An untouched teammate's piece is written again as it is: a move of
                    # theirs meanwhile rejects the batch instead of being buried.
                    if owner != self.idx or lifted[owner] != p:
                        diff += moved_cells(p, lifted[owner], owner, new_locked)
                txn = txn_payload(self.garbage_owed, "shrink", self.idx, topped, board_full)
                try:
                    await self.publish_gated_batch(txn, merge_cells(diff))
                except CASError:
                    await self.refresh_registers()
                    await self.resync()
                    continue
                except Exception as e:
                    log.info("garbage: %s", e)
                    return
                self.locked = new_locked
                self.piece = lifted.pop(self.idx, None)
                self.others_piece = {owner: to for owner, to in lifted.items() if to is not None}
                self.reindex_others()
                log.info("garbage: +%d row(s) from player %d", n, causer)
                if self.idx in topped or board_full:
                    self.dead = True
                return

    def lift(self, p, stack, taken):
        """The piece raised as little as clears the stack and the cells taken, None
        once off the top."""
        while True:
            cs = p.cells()
            if min(r for r, _ in cs) < 0:
                return None
            if all(0 <= c < self.w and r < self.h and (r, c) not in stack and (r, c) not in taken for r, c in cs):
                return p
            p = p._replace(row=p.row - 1)

    async def start_consumers(self):
        async def on_meta(m):
            st = o_str(to_obj(m.data), "status")
            if st == "in_progress":
                self.started.set()
            if st in ("finished", "archived", "cancelled"):
                self.mark_ended()

        async def on_event(m):
            ev = parse_event(m.data)
            if ev["kind"] == "line_clear":
                await self.fold_line_clear(ev)
                await self.check_line_goal(ev)
            elif ev["kind"] == "game_over":
                # The server's stamp ends the sender's time played.
                with suppress(Exception):
                    self.out_at[ev["player_id"]] = m.metadata.timestamp
                await self.on_game_over(ev)

        async def on_garbage(m):
            reg = to_obj(m.data)
            async with self.mu:
                self.fold_garbage_register(reg, m.metadata.sequence.stream)
                need = self.garbage_owed > self.txn_applied and not self.dead
            if need:
                await self.apply_owed_garbage()

        await self.consume(meta_subject(self.id), on_meta)
        await self.consume(f"jetris.game.{self.id}.events.>", on_event)
        if self.shared():
            await self.consume(self.playfield() + ".>", self.handle_board_msg)
        else:
            await self.consume(self.garbage_subject(self.a.name), on_garbage)
        # A consumer whose stream is deleted goes quiet instead of failing.
        aio.spawn(self.tasks, self._stream_probe())

    async def consume(self, subject, handler):
        """Attach an ordered consumer to a subject, from the stream's start."""

        async def cb(m):
            try:
                await handler(m)
            except Exception as e:  # one bad delivery must not stop the consumer
                log.info("consumer %s: %r", subject, e)

        self.subs.append(await self.a.js.subscribe(subject, stream=self.stream, cb=cb, ordered_consumer=True))

    async def _stream_probe(self):
        misses = 0
        while not self.is_ended() and not self.a.stopping():
            if not await self.wait(5.0):
                return
            try:
                await self.a.js.stream_info(self.stream)
                misses = 0
            except jsx.NotFoundError:
                misses += 1
                if misses >= 2:
                    self.mark_ended()
                    return
            except Exception:
                pass

    async def stop_consumers(self):
        for sub in self.subs:
            with suppress(Exception):
                await sub.unsubscribe()
        self.subs = []
        for t in list(self.tasks):
            t.cancel()

    def opponent_names(self):
        names = []
        for p in self.roster:
            if p["player_id"] != self.a.name:
                team = f" (team {team_letter(p['team'])})" if self.mode == MODE_TEAMS else ""
                names.append((p["name"] or p["player_id"]) + team)
        return ", ".join(names) or "nobody else"

    async def run(self):
        try:
            meta, _ = await self.a.fetch_meta(self.id)
        except Exception as e:
            log.info("fetch meta: %s", e)
            return False
        self.meta_seed = o_int(meta, "seed")
        self.mode = o_int(meta, "mode")
        self.player_count = o_int(meta, "player_count")
        self.individual = (self.mode == MODE_COOPERATIVE and self.player_count > 1
                           and o_str(meta, "scoring") == "individual")
        self.line_goal = max(o_int(meta, "line_goal"), 0)
        if self.line_goal > 0:
            log.info("line goal: the first playfield to clear %d lines wins", self.line_goal)
        if self.mode == MODE_COOPERATIVE:
            self.survival = normalize_survival(o_str(meta, "survival"))
        if self.survival:
            log.info("survival: the floor rises on the %s tier until the crew tops out", self.survival)
        if self.individual:
            log.info("scoring: every seat on its own, the top score wins")
        self.team_count = normalize_team_count(o_int(meta, "team_count"))
        self.next_count = o_int(meta, "next_count")
        self.holes = min(max(o_int(meta, "garbage_holes"), 0), MAX_GARBAGE_HOLES)
        if self.survival:
            self.holes = max(self.holes, MIN_SURVIVAL_HOLES)  # a raised row must be clearable
        self.random_holes = o_bool(meta, "random_garbage_holes") and self.holes > 0
        self.guideline = o_bool(meta, "guideline_garbage")
        self.bag = normalize_bag(o_str(meta, "bag"))
        if self.bag != BAG_SINGLE:
            log.info("bag rule: %s", bag_label(self.bag))
        listing = self.a.listings.get(self.id, {})
        self.roster = players_of(listing)
        # Only an open game's roster can dwindle to us alone (guide §5).
        self.pause_alone = o_bool(listing, "agents_pause_alone") and not o_bool(listing, "invite_only")
        if self.pause_alone:
            log.info("agents pause when alone: left as the only player, we wait for company")
        extra = extra_columns(o_int(meta, "extra_columns"))
        extra_r = extra_rows(o_int(meta, "extra_rows"))
        if self.mode == MODE_TEAMS:
            self.team_scores, self.team_lines = [0] * self.teams(), [0] * self.teams()
            for p in self.roster:
                if p["player_id"] == self.a.name:
                    self.team, self.team_slot = p["team"], p["team_slot"]
        if self.shared():
            seats = self.team_size() if self.mode == MODE_TEAMS else self.player_count
            self.extra, self.seats_on_pf = extra, seats
            self.w, self.h = shared_width(seats, extra), shared_height(seats, extra_r)
            self.spawn_c = self.spawn_column(self.present_slots(self.roster))
            if o_bool(meta, "split_pieces") and seats > 1:
                self.split = True
                self.ration = piece_set_for(self.meta_seed, seats, self.my_slot())
                log.info("split pieces: %s %d holds %s", "slot" if self.mode == MODE_TEAMS else "seat",
                         self.my_slot(), ration_names(self.ration))
        else:
            self.piece_idx = o_int(meta, "piece_idx")
        if min(self.next_count, self.a.tn.lookahead) >= 2:
            self.a.plan_pool.warm()  # up before the first piece
        # Coordinate where there is a team to do it with (guide §1.4).
        if self.a.coordinate and self.a.bb is not None:
            b = board_name(self.mode, self.team, self.individual, self.seats_on_pf)
            key = claim_key(self.id, b, self.idx)
            if key:
                self.coord = Coordinator(board=b, key=key, watch=f"{self.id}.{b}.*")
                log.info("coordinating with the %s board's agents on the blackboard (%s)", b, key)
        try:
            return await self._run()
        finally:
            await self.stop_consumers()
            with suppress(Exception):
                await asyncio.wait_for(self.drop_claim(), 3.0)

    async def _run(self):
        try:
            await self.start_consumers()
        except Exception as e:
            log.info("consumers: %s", e)
            return False
        if self.coord is not None:
            aio.spawn(self.tasks, self.claim_watch())

        if await self.a.toggle_ready(self.id):
            log.info("all ready, running the countdown")
            await self.a.run_countdown(self.id)
        which = await aio.wait_any([self.started, self.ended, self.a.stop_ev], self.a.wait)
        if which < 0:
            log.info("game %s did not start within %ss, un-joining", self.id, self.a.wait)
            await self.a.unjoin_game(self.id)
            return False
        if which != 0:
            return False
        pl = players_of(self.a.listings.get(self.id, {}))
        if pl:
            self.roster = pl
        log.info("game started with %s", self.opponent_names())
        async with self.mu:
            self.st.started = time.monotonic()
        if self.survival:
            aio.spawn(self.tasks, self.run_survival_clock())
        if self.shared() and self.seats_on_pf > 1:
            aio.spawn(self.tasks, self.sweep_loop())

        won = await self.play_pieces()
        async with self.mu:
            log.info("%s", self.stats_line())
        if self.a.stopping() and not self.is_ended():
            # Leave the board clean and the seat free (guide §5).
            await self.leave_running()
            return False
        async with self.mu:
            finish = won or self.goal_decided or self.peer_ended
        if finish:
            # The CAS makes finishing idempotent, so every winner may; and every player
            # finishes a goal-ended game, or a crew's that a crewmate's top-out ended,
            # never waiting on one client.
            await self.transition_finished_and_archive()
        else:
            await self.wait_for_end()
        return won

    async def play_pieces(self):
        deferrals = 0
        rethinking = False  # the piece in play is planned again from where it stands
        while not self.is_ended():
            async with self.mu:
                dead = self.dead
            if dead:
                return await self.top_out()
            if not await self.pause_while_alone():
                break
            async with self.mu:
                spawn_t, placed, over = await self.spawn()
            if over:
                return await self.top_out()
            if not placed:
                # A teammate's falling piece is crossing our spawn cells, or our batch lost
                # its CAS: retry shortly (gameplays §3). A blocker nobody moves is vacated
                # (note_spawn_blocked); the board is refetched now and then in case it is a
                # lock we mistracked.
                deferrals += 1
                async with self.mu:
                    now = time.monotonic()
                    if self.spawn_deferred_at is None:
                        self.spawn_deferred_at = now
                        self.st.deferred_spawns += 1
                    if self.piece is None:
                        await self.note_spawn_blocked(self.spawn_cells(), now)
                    strays = self.stray_own_cells()
                    if strays:
                        # They hold a crewmate's spawn box too: do not wait for our next
                        # write.
                        try:
                            await self.publish_batch([CellUpd(c) for c in strays], True)
                        except CASError:
                            await self.resync()
                        except Exception:
                            pass
                    if deferrals % 30 == 0:
                        await self.settle_pipeline()
                        await self.resync()
                if not await self.wait(0.1):
                    break
                continue
            deferrals = 0
            async with self.mu:
                if self.spawn_deferred_at is not None:
                    self.st.deferred_ms += int((time.monotonic() - self.spawn_deferred_at) * 1000)
                    self.spawn_deferred_at = None
                self.spawn_block = SpawnBlocker()
            # The plan is made and claimed BEFORE the think pause, so that the teammates
            # have it for all of the pause.
            delay = self.think_pause()
            if rethinking:
                delay, rethinking = RETHINK_DELAY, False
            async with self.mu:
                piece = self.piece
            if piece is None:
                continue  # the spawn lost its CAS
            think_t = time.monotonic()
            plan, pending = await self.plan(piece, delay)
            if plan is None:
                return await self.top_out()
            if not await self.pause(delay):
                break
            plan = await self.confirm_plan(piece, plan, pending)
            async with self.mu:
                self.note_think_lag(time.monotonic() - think_t - delay)
            await self.execute(plan, spawn_t)
            async with self.mu:
                dead = self.dead
                if self.piece is not None and self.replan:
                    log.info("re-planning: %s", self.replan)
                    self.replan, rethinking = None, True
            if dead:
                return await self.top_out()
            if await self.win_check():
                return True
        return not self.dead and await self.win_check()

    async def plan(self, p, pause):
        """Choose the piece's placement and, on a coordinated board, claim it on the
        projection of the teammates' claims (guide §1.4); confirm_plan checks it
        against theirs after the think pause, which the echo's round trip overlaps.
        pause is that pause's length. Returns (placement, pending claim), the
        placement None with nowhere to put the piece: a top-out. The search and the
        claim's round trip run without mu."""
        began = time.monotonic()
        async with self.mu:
            proj = None
            if self.coord is None:
                gr = self.to_grid()
            else:
                gr, proj = self.build_projection()
                if self.blocked_replan:
                    proj.route, proj.route_now = self.route_costs_now(p), True
                    self.blocked_replan = False
                else:
                    # The walk starts where gravity will have the piece by then.
                    start = self.fallen_at(p, began + pause + self.think_lag)
                    proj.route, proj.route_now = self.route_costs(start, began, pause), start != p
            piece_idx, spawn_c = self.piece_idx, self.spawn_c
        tn = self.a.tn
        upcoming = revealed_pieces(self.meta_seed, self.ration, self.bag, piece_idx, self.next_count, tn.lookahead)
        ranked = await self._search(gr, p, spawn_c, upcoming, proj)
        pl = choose(ranked, tn, self.a.rng)
        if pl is None and proj is not None:
            # A claimed landing may be what walls the piece in: the board alone tells a
            # top-out.
            proj = None
            async with self.mu:
                gr = self.to_grid()
            ranked = await self._search(gr, p, spawn_c, upcoming, None)
            pl = choose(ranked, tn, self.a.rng)
        took = int((time.monotonic() - began) * 1000)
        if pl is None:
            self.trace("no placement at all (%d candidates)", len(ranked))
            return None, None
        self.plan_holes = gr.holes_added(pl.dest)
        if proj is None:
            self.trace("planned rot %d col %d row %d (score %.1f, %d candidates, %dms)", pl.orient, pl.col,
                       pl.drop_row, pl.score, len(ranked), took)
            return pl, None
        self.trace("planned rot %d col %d row %d (score %.1f, %d candidates, wait on %s, well %d on %s high %s "
                   "ready %d, lines %d, %dms)", pl.orient, pl.col, pl.drop_row, pl.score, len(ranked), pl.wait_on,
                   proj.well, proj.well_on, proj.well_high, well_ready(gr, proj.well), pl.lines, took)
        c = self.claim_for(p, pl, PHASE_PLANNED, pause + tn.move_delay + 0.05)
        # Our own preview's placements (guide §1.4), which the search has already for
        # the placements of its beam.
        if upcoming:
            line = pl.pv
            if line is None:
                search = simulate_lock(gr, pl.dest)[0], spawn_c, upcoming, proj.well_spec()
                _, line = lookahead(*search) if len(upcoming) < 2 else await asyncio.to_thread(lookahead, *search)
            c.next = tuple(NextClaim(piece=piece_idx + 1 + i, type=upcoming[i], rot=o, col=col)
                           for i, (o, col) in enumerate(line[:MAX_NEXT_CLAIMS]))
        self.my_next = c.next
        try:
            rev = await self.post_claim(c)
        except Exception as e:
            self.bb_log_once(e)
            return pl, None  # uncoordinated, for this piece
        return pl, PendingClaim(c, rev, ranked, proj, gr)

    async def _search(self, gr, p, spawn_c, upcoming, proj):
        """The planner's search. A deep one runs off the event loop, so that the
        consumers keep running: in the worker processes, or else in a thread."""
        search = gr, p.pt, p.row, p.col, spawn_c, upcoming, proj, p.orient
        if len(upcoming) < 2:
            return plan_placements(*search)
        pool = self.a.plan_pool.get()
        if pool is not None:
            out, order, jobs = plan_roots(*search)
            loop = asyncio.get_running_loop()
            try:
                answers = await asyncio.gather(*(loop.run_in_executor(pool, lookahead_job, *job) for job in jobs))
                return plan_finish(out, order, answers, proj)
            except Exception as e:
                self.a.plan_pool.failed(e)
        return await asyncio.to_thread(plan_placements, *search)

    async def confirm_plan(self, p, pl, pc):
        """Check a claimed placement against every claim made before it, once our
        own echo is in. Overlapped by an earlier one it yields to the next in the
        ranking clear of them, three times at most: then the wire decides. Returns
        the placement to execute, and sets the waits it takes (deps)."""
        if pc is None:
            return pl
        c, rev, ranked = pc.c, pc.rev, pc.ranked
        tn = self.a.tn
        attempt = 0
        while True:
            ok, timed_out = await self.await_rev(rev, ECHO_TIMEOUT)
            if not ok:
                self.st.echo_timeouts += timed_out and attempt == 0
                return pl
            async with self.mu:
                mine = self.claims.get(self.idx)
                prio = mine.order() if mine is not None and mine.rev == rev else rev
                kind, more, taken = self.classify(p, pl, prio)
                if kind != CONFLICT_OVERLAP or attempt == 2:
                    self.my_claim, self.my_prio = c, prio
                    self.deps = self.merge_deps(pl, pc.proj, more)
                    self.trace("claimed at rev %d: %s, %d dep(s)", rev, kind, len(self.deps))
                    return pl
                self.st.claims_yielded += 1
                self.trace("yielding at rev %d: an earlier claim overlaps", rev)
            ranked = [r for r in ranked if taken.isdisjoint(r.dest)]
            nxt = choose(ranked, tn, self.a.rng)
            if nxt is None:
                return pl  # the wire decides
            pl = nxt
            self.plan_holes = pc.gr.holes_added(pl.dest)
            c = self.claim_for(p, pl, PHASE_PLANNED, tn.move_delay + 0.05)
            self.my_next = ()  # they followed the landing we gave up
            try:
                rev = await self.post_claim(c)
            except Exception:
                return pl
            attempt += 1

    def to_grid(self):
        """The settled board for the planner, with other players' falling pieces as
        obstacles (3) that never complete a row. Caller holds mu."""
        gr = self.to_grid_projected()
        gr.fill(self.others_act, 3)
        return gr

    async def execute(self, plan, spawn_t):
        """Drive the piece to its plan: the rows gravity owes first, then the path,
        the hard drop and the lock in one batch where the way is clear (with
        --soft-drop the piece goes down a row a turn instead). Another player's
        falling piece only makes us wait, where the path search says (gameplays §3).
        Returns once the piece has locked, the plan is stale (self.replan says why)
        or the game or the agent stops."""
        async with self.mu:
            if not self.next_gravity:
                # Adopted before any spawn of ours set the clock.
                self.next_gravity = spawn_t + self.gravity_now()
        ex = _Exec(plan)
        move_delay = self.a.tn.move_delay
        while True:
            async with self.mu:
                now = time.monotonic()
                verdict = await self._execute_turn(ex, now)
                if verdict == _DONE:
                    self._end_walk_wait(ex, now)
            if verdict != _CONTINUE:
                return
            if not await self.wait(move_delay):
                return

    def _note_walk_wait(self, ex, now):
        if ex.waiting_since is None:
            ex.waiting_since = now
            self.st.walk_waits += 1

    def _end_walk_wait(self, ex, now):
        if ex.waiting_since is not None:
            self.st.walk_wait_ms += int((now - ex.waiting_since) * 1000)
            ex.waiting_since = None
        ex.blocked_since = None

    def _blocked(self, ex, now, seats):
        """Account a turn spent behind the seats' pieces and return its verdict:
        announce the wait as it starts, and past our patience plan again among what
        the piece can reach."""
        self._note_walk_wait(ex, now)
        if not seats:
            return _CONTINUE
        if ex.blocked_since is None:
            ex.blocked_since = now
            self.announce_wait(seats)
        if self.blocked_plans < MAX_BLOCKED_PLANS and now - ex.blocked_since > self.block_patience(seats, now):
            return self._replan_blocked()
        return _CONTINUE

    def _replan(self, why):
        self.request_replan(why)
        return _DONE

    def _replan_blocked(self):
        self.blocked_plans += 1
        self.blocked_replan = True
        return self._replan(REPLAN_BLOCKED)

    async def _execute_turn(self, ex, now):
        """One turn of execute: _DONE (the plan is over), _LOCKED or _CONTINUE.
        Caller holds mu."""
        if self.dead or self.is_ended():
            return _DONE
        if self.plan_shift != 0 and self.piece is not None:
            # A crewmate's clear moved the piece down. If the landing moved as far, the
            # plan stands; otherwise the stack in its columns changed too, and the plan
            # is made again.
            was, shift = ex.plan.drop_row, self.plan_shift
            ex.plan = self.reland_plan(self.piece, ex.plan)
            self.plan_shift = 0
            self.trace("collapse: the piece moved %d row(s), the landing %d → %d", shift, was, ex.plan.drop_row)
            if ex.plan.drop_row != was + shift:
                return self._replan(REPLAN_COLLAPSE)
        if self.pipe_broken:
            await self.settle_pipeline()
            return _DONE
        if self.piece is None or self.replan:
            return _DONE
        p, plan = self.piece, ex.plan
        if ex.waiting_since is not None:
            self.trace("waiting %dms at rot %d col %d row %d", int((now - ex.waiting_since) * 1000),
                       p.orient, p.col, p.row)
        if p != ex.last_pos:
            ex.last_pos, ex.last_progress = p, now
        elif self.shared() and now - ex.last_progress > 3.0:
            # A live piece falls away in well under a second: this is a ghost. Rebuild
            # from the stream.
            await self.settle_pipeline()
            await self.resync()
            return self._replan(REPLAN_STALE)
        if self.check_plan(plan) == PLAN_STALE:
            # Only when stale twice running: a collapse folded halfway reads as a
            # landing with nothing under it.
            if ex.stale_since is not None:
                self.trace("plan stale: landing %s (placeable %s)", plan.dest, self.can_place(plan.dest))
                return self._replan(REPLAN_DROP_ROW)
            ex.stale_since = now
            return _CONTINUE
        ex.stale_since = None
        at_target = p.orient == plan.orient and p.col == plan.col
        if self.gravity_debt > 0 or now >= self.next_gravity:
            # What a lost batch did not deliver, and a row per interval gone by: one
            # batch, the schedule keeping its phase.
            owed = self.gravity_debt
            self.gravity_debt = 0
            if now >= self.next_gravity:
                step = self.gravity_now()
                ticks = min(1 + int((now - self.next_gravity) / step), self.h)
                owed += ticks
                self.next_gravity += ticks * step
            to, fell, transient = self.fall_rows(p, owed)
            self.trace("gravity owes %d: fell %d, transient %s", owed, fell, transient)
            if fell > 0:
                if await self.publish_piece_move(to):
                    # The walk follows in this same turn: at a level whose rows come
                    # faster than the turns, waiting for one without a fall would last
                    # until the piece stood on the stack.
                    p = to
                else:
                    self.gravity_debt += fell
                self.resting_since = None
                self._end_walk_wait(ex, now)
            elif transient:
                # The lock delay never starts on a falling piece (gameplays §3).
                if self._blocked(ex, now, self.owners_under(p)) == _DONE:
                    return _DONE
            else:
                # On the stack or the floor. Off its column on a shared board, the
                # piece gets the lock delay: the crewmate in its way may fall away.
                if self.resting_since is None:
                    self.resting_since = now
                if at_target or not self.shared() or now - self.resting_since >= self.lock_delay_now():
                    if not at_target and self.blocked_plans < MAX_BLOCKED_PLANS:
                        # Plan again among what it can reach, rather than lock it here.
                        return self._replan_blocked()
                    if await self.settle_for_lock(p):
                        return _DONE
                    if at_target and self.spoils(p):
                        return self._replan(REPLAN_HOLES)
                    if not await self.lock_piece(p):
                        return self._replan(REPLAN_LOCK_DROPPED)
                    self.st.stand_locks += not at_target
                    return _LOCKED
        if self.piece != p:
            return _CONTINUE
        if at_target:
            return await self._drop_turn(ex, p, now)
        return await self._walk_turn(ex, p, now)

    async def _walk_turn(self, ex, p, now):
        """The turn of a piece away from its column: walk there, and drop and lock in
        the same batch where the way is clear."""
        plan = ex.plan
        res = self.find_path(p, plan, self.teammate_boxes(), self.keep_out())
        pending = self.deps_pending()
        self.trace("path to rot %d col %d: reached %s, %d move(s) to rot %d col %d row %d, transient %s, "
                   "deps pending %s", plan.orient, plan.col, res.reached, len(res.moves), res.end.orient,
                   res.end.col, res.end.row, bool(res.blockers), pending)
        if not res.reached:
            if res.end != p:
                await self._walk(res)
            elif not res.blockers:
                return self._replan(REPLAN_UNREACHABLE)  # walled off by the stack
            return self._blocked(ex, now, res.blockers) if res.blockers else _CONTINUE
        if pending:
            return await self._wait_for_deps(ex, p, now)
        dr, clear = self.drop_clear_at(res.end)
        if not clear:
            # The drop would rest on a falling piece: wait at the column.
            if res.end != p:
                await self._walk(res)
            return self._blocked(ex, now, self.owners_under(res.end))
        if dr != plan.drop_row:
            return self._replan(REPLAN_DROP_ROW)  # an overhang, or a collapse
        if self.a.soft_drop:
            await self._walk(res)
            self._end_walk_wait(ex, now)
            return _CONTINUE
        if await self.settle_for_lock(p):
            return _DONE
        # The board may have changed while the pipeline settled: take another turn if
        # the walk or the landing did.
        again = self.find_path(p, plan, self.teammate_boxes(), self.keep_out())
        if (not again.reached or again.end != res.end or self.drop_clear_at(again.end) != (dr, True)
                or self.deps_pending()):
            return _CONTINUE
        return await self._lock_turn(ex, res.end._replace(row=dr), now, res.downs)

    async def _drop_turn(self, ex, p, now):
        """The turn of a piece at its column: drop it and lock it."""
        plan = ex.plan
        # Settle first, so the drop row comes from converged state.
        if await self.settle_for_lock(p):
            return _DONE
        dr, clear = self.drop_clear_at(p)
        pending = self.deps_pending()
        self.trace("at target: drop row %d (plan %d), clear %s, deps pending %s", dr, plan.drop_row, clear, pending)
        landing = p._replace(row=dr)
        if not clear:
            # The drop rests on another falling piece: go down to it, but stay active.
            if dr != p.row and self.a.soft_drop:
                await self._soft_step(p)
                return _CONTINUE
            if dr != p.row:
                await self.publish_piece_move(landing)
                self.resting_since = None
            return self._blocked(ex, now, self.owners_under(landing))
        if dr > plan.drop_row and pending:
            # An earlier claim has yet to put the landing's support there.
            if p.row > plan.drop_row:
                return self._replan(REPLAN_DEP_TIMEOUT)
            return await self._wait_for_deps(ex, p, now)
        if dr != plan.drop_row:
            return self._replan(REPLAN_DROP_ROW)
        if self.a.soft_drop and dr > p.row:
            await self._soft_step(p)
            self._end_walk_wait(ex, now)
            return _CONTINUE
        return await self._lock_turn(ex, landing, now)

    async def _walk(self, res):
        await self.publish_piece_move(res.end)
        self.soft_dropped += res.downs
        self.resting_since = None

    async def _soft_step(self, p):
        if await self.publish_piece_move(p._replace(row=p.row + 1)):
            self.soft_dropped += 1
        self.resting_since = None

    async def _wait_for_deps(self, ex, p, now):
        """A claim we wait on lands first, most likely through these very columns:
        wait out of them."""
        aside, moved = self.dep_aside(p)
        if moved:
            await self.publish_piece_move(aside)
            self.resting_since = None
        if self.await_deps(now):
            return self._replan(REPLAN_DEP_TIMEOUT)
        self._note_walk_wait(ex, now)
        return _CONTINUE

    async def _lock_turn(self, ex, landing, now, downs=0):
        if self.spoils(landing):
            return self._replan(REPLAN_HOLES)
        self.soft_dropped += downs
        if not await self.lock_piece(landing):
            return self._replan(REPLAN_LOCK_DROPPED)
        self._end_walk_wait(ex, now)
        return _LOCKED

    def spoils(self, dest):
        """Whether locking at dest would now cover more empty cells than the plan
        expected, having been made on a projection: a reason to plan again, at most
        MAX_HOLE_REPLANS times a piece. Shared boards only. Caller holds mu."""
        if (not self.shared() or self.hole_replans >= MAX_HOLE_REPLANS
                or self.to_grid_projected().holes_added(dest.cells()) <= max(self.plan_holes, 0)):
            return False
        self.hole_replans += 1
        return True

    def drop_clear_at(self, a):
        """The hard-drop row of a piece at a, and whether it would LOCK there: not on
        another player's falling piece. Caller holds mu."""
        dr = self.drop_row_shared(a)
        return dr, not self.can_place(a._replace(row=dr + 1).cells())

    def fall_rows(self, p, n):
        """The piece p fallen up to n rows, how many it fell, and whether another
        player's falling piece is what stopped it. Caller holds mu."""
        to = p._replace(row=min(p.row + n, self.drop_row_shared(p)))
        fell = to.row - p.row
        return to, fell, fell < n and not self.drop_clear_at(to)[1]

    async def win_check(self):
        async with self.mu:
            if self.goal_decided:
                return self.goal_won
            if self.mode == MODE_COOPERATIVE:
                # The crew's shared run has no winner; a board scored per seat crowns its
                # top scorers, the topper among them.
                return self.individual and self.is_ended() and self.individual_winner_locked()
            if self.dead:
                return False
            if self.mode == MODE_TEAMS:
                return self.others_dead()
            rivals = [p["player_id"] for p in self.roster if p["player_id"] != self.a.name]
            # In an open game, rivals who left are out too (guide §5).
            return all(self.eliminated.get(pid) for pid in rivals) if rivals else self.had_rivals

    async def pause_while_alone(self):
        """In a game that asks for it (agents_pause_alone, guide §5), hold still
        while we are the only player on the roster. Returns False when the game or the
        agent stops."""
        if not self.pause_alone:
            return True
        paused = False
        while True:
            async with self.mu:
                alone = self.alone_locked()
            if not alone:
                if paused:
                    log.info("company arrived, playing on")
                return True
            if not paused:
                paused = True
                log.info("alone in the game, pausing until someone joins")
            if not await self.wait(0.25):
                return False

    def alone_locked(self):
        """Whether nobody but us holds a seat on the roster. Caller holds mu."""
        return all(p["player_id"] == self.a.name for p in self.roster)

    def on_roster(self, players):
        """Take an open game's changed roster, for the spawn point, the deal and the
        verdict. Called from the lobby watch, so the fold waits for mu in a task."""
        aio.spawn(self.tasks, self._on_roster(players))

    async def _on_roster(self, players):
        async with self.mu:
            self.roster = players
            self.spawn_c = self.spawn_column(self.present_slots(players))
            self.had_rivals = self.had_rivals or not self.alone_locked()
            if self.redeal_locked(self.present_slots(players)):
                log.info("re-dealt among the seats present: we hold %s", ration_names(self.ration))

    def totals_of_locked(self, pid):
        """A player's (score, level, lines, pieces) as this agent knows them. Caller
        holds mu."""
        if pid == self.a.name:
            return self.score, level_of(self.lines), self.lines, self.piece_idx
        ev = self.results.get(pid)
        if ev is not None:
            # Not its `score`, which is the board's on a shared one.
            return ev["total_score"], ev["level"], ev["total_lines"], ev["piece_count"]
        if pid in self.sender_totals:
            # Never topped out: what their line_clears last announced.
            score, lines = self.sender_totals[pid]
            return score, level_of(lines), lines, self.sender_pieces.get(pid, 0)
        return 0, 0, 0, 0

    def top_scorers_locked(self):
        """Everyone on the roster tied at the best score. Caller holds mu."""
        scores = {p["player_id"]: self.totals_of_locked(p["player_id"])[0] for p in self.roster}
        best = max(scores.values(), default=0)
        return {pid for pid, score in scores.items() if score == best}

    def individual_winner_locked(self):
        """Whether we are among the top scorers. Caller holds mu."""
        return self.a.name in self.top_scorers_locked()

    async def top_out(self):
        if self.mode == MODE_COOPERATIVE:
            # Any top-out ends the game for everyone (gameplays §3).
            async with self.mu:
                self.dead = True
                self.eliminated[self.a.name] = True
            await self.publish_game_over()
            if self.individual:
                log.info("topped out, game over (own score %d)", self.score)
            else:
                log.info("topped out, cooperative game over (shared score %d)", self.shared_score)
            await self.transition_finished_and_archive()
            async with self.mu:
                return self.individual and self.individual_winner_locked()
        if self.mode == MODE_TEAMS:
            # Our team plays on (gameplays §5): our dead piece goes, and we stay for the
            # verdict.
            async with self.mu:
                self.dead = True
                await self.vacate_own_piece()
                self.eliminated[self.a.name] = True
            await self.publish_game_over()
            log.info("topped out, team %s plays on", team_letter(self.team))
            return await self.wait_for_verdict()
        async with self.mu:
            self.dead = True
            last = len(self.eliminated.keys() | {self.a.name}) >= self.player_count
        await self.publish_game_over()
        log.info("topped out (score %d)", self.score)
        if last:  # a simultaneous draw: we finish it
            await self.transition_finished_and_archive()
        return False

    async def on_game_over(self, ev):
        """Fold one player's game_over, ours included. It ends a crew's game, which
        a crewmate must then finish too (the topper's client may be gone), and a teams
        game once every opposing team is out."""
        await self.fold_line_clear(ev)
        async with self.mu:
            pid = ev["player_id"]
            self.eliminated[pid] = True
            peer = pid != self.a.name
            if peer:
                self.results[pid] = ev
            if self.mode == MODE_COOPERATIVE and peer:
                self.peer_ended = True
            enemy_dead = self.mode == MODE_TEAMS and self.others_dead()
        if self.mode == MODE_COOPERATIVE or enemy_dead:
            self.mark_ended()

    async def publish_game_over(self):
        # The totals ride along: the drop points of our last locks may never have been
        # announced.
        ev = {"kind": "game_over", "player_id": self.a.name, "player_idx": self.idx, "score": self.score,
              "level": level_of(self.lines), "piece_count": self.piece_idx, "team": self.team,
              "total_score": self.score, "total_lines": self.lines, "lines_cleared": 0, "t_spin": 0,
              "back_to_back": False, "combo": 0, "perfect": False}
        payload = dumps(ev)
        # Every peer's verdict runs on this message: ride out a connection blip.
        for attempt in range(5):
            try:
                await jsx.js_publish(self.a.nc, f"jetris.game.{self.id}.events.game_over.{self.a.name}", payload)
                return
            except Exception as e:
                log.info("game_over: attempt %d failed, retrying: %s", attempt + 1, e)
                await asyncio.sleep((attempt + 1) * 0.25)

    async def transition_finished_and_archive(self):
        if await self.a.transition_meta(self.id, "finished"):
            await self.archive()
        self.mark_ended()

    async def leave_running(self):
        """Leave a game still in progress (guide §5): vacate our falling piece, which
        would block a crewmate until it was swept, drop our claim and free our seat."""
        try:
            await asyncio.wait_for(self._leave_running(), 5.0)
        except Exception as e:
            log.info("leave: %r", e)
        log.info("left game %s", self.id)

    async def _leave_running(self):
        async with self.mu:
            await self.vacate_own_piece()
        await self.drop_claim()
        await self.a.unjoin_game(self.id)

    async def wait_for_end(self):
        await aio.wait_any([self.ended, self.a.stop_ev], 120.0)

    async def archive(self):
        """Archive a finished game (the CAS elects one archiver): the record, the
        replay and, after the grace, the end of the game's resources (guide §5)."""
        finished = time.monotonic()
        try:
            meta, seq = await self.a.fetch_meta(self.id)
        except Exception:
            return
        if o_str(meta, "status") != "finished":
            return
        meta["status"] = "archived"
        try:
            _, conflict = await self.a.meta_publish(self.id, meta, seq)
        except Exception:
            return
        if conflict:
            return  # another player archives it
        started_at = o_str(meta, "started_at") or o_str(meta, "created_at")
        finished_at = o_str(meta, "finished_at") or now_rfc()
        record = {
            # The archive record format.
            "version": 4,
            "game_id": self.id, "mode": self.mode, "player_count": o_int(meta, "player_count"),
            "players": await self.player_results(parse_rfc(o_str(meta, "started_at")), parse_rfc(finished_at)),
            "started_at": started_at,
            "finished_at": finished_at,
            "winning_team": -1,
            "boards": await self.board_pictures(),
        }
        # A replay needs the shared board's geometry.
        for k in ("extra_columns", "extra_rows", "line_goal"):
            if o_int(meta, k) > 0 and (k == "line_goal" or self.shared()):
                record[k] = o_int(meta, k)
        if self.survival:
            record["survival"] = self.survival
        async with self.mu:
            if self.mode == MODE_COOPERATIVE:
                if self.individual:
                    record["scoring"] = "individual"
                else:
                    record["total_score"] = self.shared_score
                    record["final_level"] = level_of(self.total_lines)
            elif self.mode == MODE_TEAMS:
                record["team_count"] = self.teams()
                record["team_size"] = self.team_size()
                record["winning_team"] = self.winning_team()
                record["team_scores"] = list(self.team_scores)
                record["team_levels"] = [level_of(n) for n in self.team_lines]
        payload = dumps(record)
        try:
            await jsx.js_publish(self.a.nc, ARCHIVE_SUBJECT, payload)
        except Exception as e:
            log.info("archive publish: %s", e)
            # An unlisted game could never be ranked or displaced: no replay.
            return
        try:
            await maybe_archive_replay(self.a, payload)
        except Exception as e:
            log.info("replay archive: %r", e)
        wait = ARCHIVE_GRACE - (time.monotonic() - finished)
        if wait > 0:
            await asyncio.sleep(wait)
        for step in (self.a.js.delete_stream(self.stream), self.a.kv.delete("games." + self.id),
                     self.a.js.purge_stream(CHAT_STREAM, subject="jetris.chat." + self.id)):
            with suppress(Exception):
                await step
        log.info("archived game %s", self.id)

    async def player_results(self, started, finished):
        """The record's `players`: every seat's totals, verdict and tally, its time
        played running from `started` to its game_over, or to `finished`. Takes mu."""
        async with self.mu:
            winning_team = self.winning_team() if self.mode == MODE_TEAMS else -1
            winners = self.top_scorers_locked() if self.individual else set()
            out = []
            for p in self.roster:
                pid = p["player_id"]
                score, level, lines, pieces = self.totals_of_locked(pid)
                r = {"player_id": pid, "score": score, "piece_count": pieces}
                if level:
                    r["level"] = level
                if lines:
                    r["lines"] = lines
                have = self.sender_stats.get(pid)
                stats = have.to_json() if have is not None else {}
                if started is not None and finished is not None:
                    end = self.out_at.get(pid) or finished
                    played = int(max((end - started).total_seconds(), 0.0) * 1000)
                    if played:
                        stats["played_ms"] = played
                r["stats"] = stats
                if self.mode == MODE_COOPERATIVE:
                    if self.individual and pid in winners:
                        r["winner"] = True
                elif self.mode == MODE_TEAMS:
                    r["team"] = p["team"]
                    if p["team"] == winning_team:
                        r["winner"] = True
                elif pid == self.goal_by if self.goal_decided else not self.eliminated.get(pid):
                    # Once the goal is reached, the others still standing win nothing (guide
                    # §5).
                    r["winner"] = True
                if p["agent"]:
                    r["agent"] = True
                out.append(r)
            return out

    async def board_pictures(self):
        """The finished boards without their headroom, fetched before the stream is
        deleted: one per player, crew or team."""
        async def snap(label, idx, prefix):
            subjects = [f"{prefix}.{r}.{c}" for r in range(HEADROOM, self.h) for c in range(self.w)]
            cells = []
            for start in range(0, len(subjects), FETCH_CHUNK):
                try:
                    msgs = await jsx.get_last_msgs_for(self.a.nc, self.a.js, self.stream,
                                                       subjects[start:start + FETCH_CHUNK])
                except Exception:
                    continue
                for m in msgs:
                    at = parse_cell_subject(m.subject)
                    d = to_obj(m.data)
                    if at is None or not d:
                        continue
                    cells.append({"r": at[0] - HEADROOM, "c": at[1], "d": d})
            cells.sort(key=lambda x: (x["r"], x["c"]))
            return {"label": label, "idx": idx, "w": self.w, "h": self.h - HEADROOM, "cells": cells or None}

        base = f"jetris.game.{self.id}"
        if self.mode == MODE_COOPERATIVE:
            return [await snap("", -1, f"{base}.playfield.cell")]
        if self.mode == MODE_TEAMS:
            return [await snap("Team " + team_letter(t), t, f"{base}.team.{t}.playfield.cell")
                    for t in range(self.teams())]
        async with self.mu:
            ids = sorted(p["player_id"] for p in self.roster)
        return [await snap(pid, i, f"{base}.player.{pid}.playfield.cell") for i, pid in enumerate(ids)]
