"""Coordination on a shared board: what the agent does with its teammates' claims
(blackboard.py): plan around them, yield to the earlier ones, wait for those it
depends on, and plan again when the plan no longer stands.
"""

from dataclasses import dataclass, field, replace

from .blackboard import DROP_SOFT, PHASE_LOCKED, PHASE_PLANNED
from .consts import HEADROOM, MODE_TEAMS
from .engine import GRID_CLAIMED, Grid
from .path import Active, SpawnBox, find_path, flood
from .pieces import SPAWN_ROW, piece_cells
from .planner import DEP_PENALTY, ROUTE_MOVE, SILENT_LEAVE, Projection, well_under

# Why the piece in play is planned again from where it stands, as the stats name it.
REPLAN_DROP_ROW = "droprow"          # the board no longer gives the plan's landing
REPLAN_DEP_TIMEOUT = "deptimeout"    # the claim we waited on never landed
REPLAN_COLLAPSE = "collapse"         # a clear took rows from around our piece
REPLAN_STALE = "stale"               # no progress for three seconds
REPLAN_UNREACHABLE = "unreachable"   # no path to the plan, and nowhere better to wait
REPLAN_LOCK_DROPPED = "lockdropped"  # the lock lost its CAS for good
REPLAN_BLOCKED = "blocked"           # a crewmate's piece stood in the way past our patience
REPLAN_HOLES = "holes"               # the landing would cover more than planned (spoils)

# Bounds, in seconds, on holding a drop for an earlier claim to land (dep_timeout).
DEP_WAIT_MIN = 0.3
DEP_WAIT_TIMEOUT = 1.5
# A re-plan's think pause: the piece has had its own already.
RETHINK_DELAY = 0.0
# The most seconds a piece on the stack away from its column gets before it locks
# there: a crewmate's piece in its path may fall away (lock_delay_now).
LOCK_DELAY = 0.5
# The most rows gravity may take a fresh piece down during its think pause.
PAUSE_ROWS = 3
# The most seconds a plan is taken to cost beyond its pause (note_think_lag).
THINK_LAG_MAX = 0.2

# How many seconds a piece waits on one nobody has claimed.
BLOCK_PATIENCE_SILENT = 0.6
# How often a piece is planned again for being blocked.
MAX_BLOCKED_PLANS = 4
# How often a piece is planned again for covering more than planned (spoils).
MAX_HOLE_REPLANS = 3
# How many of its NEXT pieces a claim gives a placement for, and a reader heeds.
MAX_NEXT_CLAIMS = 2

# check_plan's verdicts.
(PLAN_OK,
 PLAN_WAIT_DEP,   # an earlier claim will put the landing's support there
 PLAN_STALE,      # the landing is taken, or gone
 ) = range(3)

# classify's verdicts.
(NO_CONFLICT,
 CONFLICT_DEPENDENCY,   # keep the placement, and wait for the earlier claims
 CONFLICT_OVERLAP,      # an earlier claim's landing meets ours: yield
 ) = range(3)


@dataclass
class DepWait:
    """A claim the piece in play must let land first."""

    seat: int
    piece: int = 0
    rev: int = 0
    cells: list = field(default_factory=list)


def columns_meet(p, cols):
    return any(c in cols for _, c in p.cells())


@dataclass
class ForecastPiece:
    """A teammate's falling piece as it will stand when ours moves: the cells it
    holds until then, and when it should have left them."""

    seat: int
    cells: list
    leave_at: float


def well_high(gr, w):
    """Whether the stack beside the column is past half the playing rows."""
    top = next((r for r in range(gr.h) if gr.rows[r] & ~(1 << w)), gr.h)
    return gr.h - top > (gr.h - HEADROOM) // 2


def well_ready(gr, well):
    """How many rows an I piece down the well would clear: those full but for its
    column, from its floor up."""
    bit = 1 << well
    floor = next((r for r in range(gr.h) if gr.rows[r] & bit), gr.h)
    n = 0
    while n < floor and gr.rows[floor - 1 - n] | bit == gr.full:
        n += 1
    return n


class CoordMixin:
    def request_replan(self, why):
        """Ask for a new plan from where the piece stands; the first reason wins.
        Caller holds mu."""
        self.replan = self.replan or why
        self.trace("re-plan requested: %s", why)
        self.st.note_replan(why)

    def check_plan(self, pl):
        """Whether the plan's landing still stands on the live board. Caller holds
        mu."""
        if not self.can_place(pl.dest):
            return PLAN_STALE
        if self.rests(pl.dest):
            return PLAN_OK
        return PLAN_WAIT_DEP if self.deps_pending() else PLAN_STALE

    def ordered_claims(self):
        """The claims of the teammates present, in the right of way: by the revision
        each placement was first claimed at. Caller holds mu."""
        return sorted((c for seat, c in self.claims.items()
                       if seat != self.idx and c.seat == seat and self.seat_present_locked(seat)),
                      key=lambda c: (c.order(), c.rev))

    def to_grid_projected(self):
        """The settled board alone, with nobody's falling piece on it. Caller holds
        mu."""
        gr = Grid(self.h, self.w)
        for at, v in self.locked.items():
            gr.fill((at,), 2 if v.g else 1)
        return gr

    def project_claim(self, gr, c):
        """Where a planned claim's piece settles on the grid, dropped again from where
        the piece is; None if the grid cannot take it. Caller holds mu."""
        op = self.others_piece.get(c.seat)
        row = op.row if op is not None and op.pt == c.type else SPAWN_ROW
        if not gr.can_place(piece_cells(c.type, c.rot, row, c.col)):
            return None
        return piece_cells(c.type, c.rot, gr.drop_row(c.type, c.rot, row, c.col), c.col)

    def landing_of(self, gr, c):
        """project_claim, None too for a claim we stopped waiting on and for an old
        one, whose seat holds another piece by now. Caller holds mu."""
        op = self.others_piece.get(c.seat)
        if (op is not None and op.pt != c.type) or self.ignored_claims.get(c.seat) == c.order():
            return None
        return self.project_claim(gr, c)

    def build_projection(self):
        """The board a coordinated plan is made on: the settled cells plus every
        teammate's claimed landing, in order, each dropped onto the earlier ones. A
        falling piece nobody has claimed only marks its straight drop on the soft map:
        a wall there would keep us out of a gap its owner may not want. Caller holds
        mu."""
        gr = self.to_grid_projected()
        proj = Projection(own_spawn_c=self.spawn_c, boxes=self.teammate_boxes())
        spoken = set()
        for c in self.ordered_claims():
            # A locked claim's cells are on the board or about to be, maybe moved by a
            # collapse since: nothing to stamp, but no ghost for the seat either.
            if c.phase == PHASE_LOCKED:
                spoken.add(c.seat)
            elif c.phase == PHASE_PLANNED and (landing := self.landing_of(gr, c)) is not None:
                spoken.add(c.seat)
                gr.fill(landing, GRID_CLAIMED)
                proj.claimed.update(dict.fromkeys(landing, c.seat))
                proj.dep_eta[c.seat] = c.eta_ms
                proj.pieces[c.seat] = c.piece
        proj.well, proj.well_on, proj.well_high = self.well_for(gr)
        if self.my_intent is not None and self.my_intent.piece == self.piece_idx:
            proj.intent = (self.my_intent.rot, self.my_intent.col)
        self.stamp_tentative(gr, proj)
        # A landing through our own piece must not make its position unplaceable: the
        # planner starts there, and would read that as a top-out.
        for at in self.active_cells():
            if proj.claimed.pop(at, None) is not None:
                gr.set(*at, 0)
        for pi, op in sorted(self.others_piece.items()):
            if pi not in spoken and gr.can_place(op.cells()):
                drop = op._replace(row=gr.drop_row(*op))
                proj.soft.update(dict.fromkeys(drop.cells(), pi))
        return gr, proj

    def classify(self, p, cand, my_prio):
        """Check the piece p, planned at cand, against the claims made before ours, in
        order, each dropped onto the earlier ones. A landing that meets ours is an
        overlap: we yield, and taken is every earlier landing's cells. One that
        changes where ours lands, or that ours would change, is a dependency
        (DepWait). Returns (kind, deps, taken). Caller holds mu."""
        acc = self.to_grid_projected()
        taken, deps = set(), []
        start = Active(p.pt, cand.orient, p.row, cand.col)
        for c in self.ordered_claims():
            if c.phase == PHASE_LOCKED or c.order() >= my_prio:
                continue
            their = self.landing_of(acc, c)
            if their is None:
                continue
            taken.update(their)
            with_theirs, with_ours = acc.clone(), acc.clone()
            with_theirs.fill(their, GRID_CLAIMED)
            with_ours.fill(cand.dest, 1)
            moves_ours = (with_theirs.can_place(start.cells())
                          and with_theirs.drop_row(*start) != acc.drop_row(*start))
            if acc.can_place(start.cells()) and (moves_ours or self.project_claim(with_ours, c) != their):
                deps.append(DepWait(seat=c.seat, piece=c.piece, rev=c.rev, cells=list(their)))
            acc = with_theirs
        if not taken.isdisjoint(cand.dest):
            return CONFLICT_OVERLAP, [], taken
        return CONFLICT_DEPENDENCY if deps else NO_CONFLICT, deps, taken

    def merge_deps(self, pl, proj, more):
        """The piece's waits, one a seat: the claims holding the placement up, and
        those classify ordered it after. Caller holds mu."""
        out = {}
        for seat in pl.wait_on:
            c = self.claims.get(seat)
            out.setdefault(seat, DepWait(seat=seat, piece=proj.pieces.get(seat, 0), rev=c.rev if c is not None else 0,
                                         cells=sorted(x for x, s in proj.claimed.items() if s == seat)))
        for d in more:
            out.setdefault(d.seat, d)
        out.pop(self.idx, None)
        return list(out.values())

    def reland_plan(self, p, pl):
        """The plan's landing on the stack as it stands now, in the same column and
        orientation. Caller holds mu."""
        at = Active(p.pt, pl.orient, p.row, pl.col)
        if not self.can_place(at.cells()):
            return pl  # check_plan will call it stale
        at = at._replace(row=self.drop_row_locked(at))
        return replace(pl, drop_row=at.row, dest=at.cells())

    def dep_resolved(self, d):
        """Whether a wait is over: their claim gone, locked or for another landing, or
        this one settled. The same landing claimed again keeps the wait, or two pieces
        resting on each other's claims would re-plan each other forever. Caller holds
        mu."""
        c = self.claims.get(d.seat)
        if c is None:
            return True
        if c.rev != d.rev:
            if c.phase != PHASE_PLANNED or c.piece != d.piece:
                return True
            their = self.project_claim(self.to_grid_projected(), c)
            if their is None or sorted(their) != sorted(d.cells):
                return True
            d.rev = c.rev
        return bool(d.cells) and all(x in self.locked for x in d.cells)

    def pending_deps(self):
        """The waits that are not over. Caller holds mu."""
        return [d for d in self.deps if not self.dep_resolved(d)]

    def deps_pending(self):
        """Whether the piece still waits on an earlier claim. Caller holds mu."""
        return any(not self.dep_resolved(d) for d in self.deps)

    def dep_timeout(self):
        """How long to wait on the claims we depend on: twice the slowest's own
        estimate, within bounds. Caller holds mu."""
        slowest = max((2 * self.claims[d.seat].eta_ms / 1000 for d in self.pending_deps()), default=0)
        return self.cap_wait(min(max(slowest, DEP_WAIT_MIN), DEP_WAIT_TIMEOUT))

    def lock_delay_now(self):
        """The lock delay at this level: what a crewmate's piece needs to fall the
        whole board. Caller holds mu."""
        return min(LOCK_DELAY, max(self.h * self.gravity_now(), 4 * self.a.tn.move_delay))

    def cap_wait(self, d):
        """Bound a wait by the air the piece has left: asked every turn, it ends the
        wait with about half of it gone, while the piece can still walk elsewhere. A
        piece that stands on something is not bound. Caller holds mu."""
        if self.piece is None:
            return d
        _, fell, _ = self.fall_rows(self.piece, self.h)
        if fell == 0:
            return d
        return min(d, max(fell * self.gravity_now(), self.a.tn.move_delay))

    def fallen_at(self, p, at):
        """The piece p as gravity will have it at the instant `at`, as far as the stack
        lets it fall: where its walk starts. Caller holds mu."""
        if not self.next_gravity:
            return p
        rows = self.gravity_debt
        if at >= self.next_gravity:
            rows += 1 + int((at - self.next_gravity) / self.gravity_now())
        return p._replace(row=min(p.row + rows, self.drop_row_locked(p)))

    def note_think_lag(self, lag):
        """Record what the last plan took beyond its think pause, smoothed; a pause cut
        short measures nothing. Caller holds mu."""
        if lag >= 0:
            lag = min(lag, THINK_LAG_MAX)
            self.think_lag = (3 * self.think_lag + lag) / 4 if self.think_lag else lag

    def await_deps(self, now):
        """Account a turn of waiting on the claims we depend on. Returns whether the
        wait has run out: the new plan then ignores them. Caller holds mu."""
        if self.dep_since is None:
            self.dep_since = now
            self.st.dep_waits += 1
        if now - self.dep_since <= self.dep_timeout():
            return False
        for d in self.pending_deps():
            self.ignored_claims[d.seat] = self.claims[d.seat].order()
        self.end_dep_wait(now)
        return True

    def think_pause(self):
        """A fresh piece's think pause: the difficulty's, but no longer than
        PAUSE_ROWS rows of gravity. It is jittered on a coordinated board, or agents
        planning in lockstep would see none of each other's claims."""
        d = min(self.a.tn.piece_delay, PAUSE_ROWS * self.gravity_now())
        if self.coord is None or self.a.rng is None:
            return d
        return d * (0.67 + self.a.rng.random() * 0.66)

    def end_dep_wait(self, now):
        if self.dep_since is not None:
            self.st.dep_wait_ms += int((now - self.dep_since) * 1000)
            self.dep_since = None

    def dep_columns(self):
        """The columns the landings we wait on fall through: ours must stay out of
        them, or the wait never ends. Caller holds mu."""
        return {c for d in self.pending_deps() for _, c in d.cells}

    def dep_aside(self, p):
        """Where the piece waits for the claims it depends on: out of their columns.
        Returns (spot, moved). Caller holds mu."""
        avoid = self.dep_columns()
        if not columns_meet(p, avoid):
            return p, False
        return self.step_aside(p, avoid)

    def step_aside(self, p, avoid):
        """The nearest reachable spot at the piece's orientation clear of the columns
        and of every imminent spawn box. Returns (spot, moved). Caller holds mu."""
        boxes = self.teammate_boxes()
        for d in range(1, self.w):
            for col in (p.col - d, p.col + d):
                res = find_path(self.can_place, self.others_act, p, col, p.orient, boxes)
                if (res.reached and res.end != p and not columns_meet(res.end, avoid)
                        and not any(b.imminent and b.covers(res.end.cells()) for b in boxes)):
                    return res.end, True
        return p, False

    def find_path(self, p, pl, boxes, keep=()):
        """The path from p to the plan's column and orientation on the live board.
        Caller holds mu."""
        return find_path(self.can_place, self.others_act, p, pl.col, pl.orient, boxes, keep)

    def forecast(self, now, exec_at):
        """The teammates' pieces expected to be in the air at exec_at, by when they
        leave. One claimed, hard-dropped, waiting on nobody and due by then is gone:
        the projection has its landing. The others are where they are, plus the rows
        gravity takes them down. Caller holds mu."""
        fall = int(max(exec_at - now, 0) / self.gravity_now())
        out = []
        for pi, op in sorted(self.others_piece.items()):
            leave = now + SILENT_LEAVE
            c = self.claims.get(pi)
            if c is not None and c.seat == pi:
                if c.phase == PHASE_PLANNED and c.type == op.pt and c.drop != DROP_SOFT and not c.wait_on:
                    leave = c.seen_at + c.eta_ms / 1000
                    if leave <= exec_at:
                        continue
                elif c.phase == PHASE_LOCKED or c.type != op.pt:
                    # It will plan, think and go as we do.
                    leave = now + self.a.tn.piece_delay + self.a.tn.move_delay + 0.05
            cells = list(op.cells())
            for d in range(1, fall + 1):
                down = op._replace(row=op.row + d).cells()
                if not self.can_place(down):
                    break
                cells.extend(down)
            out.append(ForecastPiece(seat=pi, cells=cells, leave_at=leave))
        return sorted(out, key=lambda fp: fp.leave_at)

    def route_costs(self, p, now, pause):
        """What the walk to every (orientation, column) costs the piece p, planned now
        and moved after the pause. What the piece cannot reach until a crewmate's has
        gone is priced by the flood without it, earliest to leave first, plus the
        wait. Caller holds mu."""
        exec_at = now + pause
        fc = self.forecast(now, exec_at)
        boxes = self.teammate_boxes()
        out = {}
        for gone in range(len(fc) + 1):
            others = {c: fp.seat for fp in fc[gone:] for c in fp.cells}
            wait = max(fc[gone - 1].leave_at - exec_at, 0.0) if gone else 0.0
            s = flood(self.can_place, p, boxes, others)
            for k, d in s.reach().items():
                out.setdefault(k, ROUTE_MOVE * d + DEP_PENALTY * wait)
            if not s.blockers:
                break  # the rest is the stack's doing
        return out

    def route_costs_now(self, p):
        """route_costs for a blocked piece: the board as it is now, every teammate's
        piece a wall. Caller holds mu."""
        s = flood(self.can_place, p, self.teammate_boxes(), self.others_act)
        return {k: ROUTE_MOVE * d for k, d in s.reach().items()}

    def keep_out(self):
        """The cells our piece must not STOP in: the drop shafts of the planned claims
        with the right of way over ours. Caller holds mu."""
        keep = set()
        if self.coord is None or self.my_claim is None:
            return keep
        gr = self.to_grid_projected()
        for c in self.ordered_claims():
            op = self.others_piece.get(c.seat)
            if c.phase != PHASE_PLANNED or c.order() >= self.my_prio or op is None or op.pt != c.type:
                continue
            their = self.project_claim(gr, c)
            if their is not None:
                gr.fill(their, GRID_CLAIMED)
                keep.update((r, col) for bottom, col in their for r in range(bottom))
        return keep

    def block_patience(self, seats, now):
        """How long our piece waits for the seats' pieces to get out of its way before
        it plans again. The right of way decides, so that never both of two pieces
        wait: longest when every claim in the way was made after ours, twice what an
        earlier claim says it still needs, and a fixed while for a piece nobody
        claimed. Caller holds mu."""
        pat, ours = DEP_WAIT_MIN, self.my_prio != 0
        for seat in seats:
            c, op = self.claims.get(seat), self.others_piece.get(seat)
            if c is None or c.phase != PHASE_PLANNED or op is None or op.pt != c.type:
                ours, pat = False, max(pat, BLOCK_PATIENCE_SILENT)
            else:
                ours = ours and c.order() >= self.my_prio
                pat = max(pat, 2 * (c.seen_at + c.eta_ms / 1000 - now))
        return self.cap_wait(DEP_WAIT_TIMEOUT if ours else min(pat, DEP_WAIT_TIMEOUT))

    def owners_under(self, a):
        """The seats whose falling pieces the piece a would come to rest on, sorted.
        Caller holds mu."""
        below = a._replace(row=self.drop_row_shared(a) + 1).cells()
        return sorted({self.others_act[c] for c in below if c in self.others_act})

    def stamp_tentative(self, gr, proj):
        """Put the teammates' tentative placements for their NEXT pieces on the
        projection's tent map, the later one at half weight: a nudge, never a wall.
        Caller holds mu."""
        scratch = gr.clone()
        for c in self.ordered_claims():
            for i, n in enumerate(c.next[:MAX_NEXT_CLAIMS], 1):
                if not 0 <= n.type <= 6 or not 0 <= n.rot <= 3 or n.piece <= c.piece:
                    break
                at = Active(n.type, n.rot, SPAWN_ROW, n.col)
                if not scratch.can_place(at.cells()):
                    break
                landing = at._replace(row=scratch.drop_row(*at)).cells()
                scratch.fill(landing, GRID_CLAIMED)
                for x in landing:
                    proj.tent[x] = max(proj.tent.get(x, 0.0), 1 / i)

    def well_wanted(self):
        """Whether this agent keeps a well on this board (--well): in auto, anywhere
        but under a rising floor, which leaves no room to bank rows."""
        if self.coord is None or self.w < 8:
            return False
        return self.a.well == "on" or (self.a.well == "auto" and not self.survival)

    def well_column(self):
        """The column the crew keeps open, which every seat derives from the board's
        width."""
        return self.w - 1

    def well_for(self, gr):
        """Whether a plan on gr keeps the well: we want one, every teammate has a
        claim up naming the same column, and nothing sits over it. Returns (column,
        on, whether the stack beside it stands high). Caller holds mu."""
        if not self.well_wanted():
            return 0, False, False
        w = self.well_column()
        claims = [self.claims.get(b.seat) for b in self.teammate_boxes()]
        if not claims or any(c is None or c.well != w for c in claims):
            return w, False, False
        return w, well_under(gr, w) == 0, well_high(gr, w)

    def teammate_boxes(self):
        """The spawn boxes of the other seats present on our playfield. Caller holds
        mu."""
        if self.seats_on_pf <= 1:
            return []
        present = self.present_slots(self.roster) or range(self.seats_on_pf)
        out = []
        for slot in sorted(set(present) - {self.my_slot()}):
            if 0 <= slot < self.seats_on_pf:
                seat = self.team * self.team_size() + slot if self.mode == MODE_TEAMS else slot
                c0, c = self.spawn_column_for(slot, present), self.claims.get(seat)
                imminent = seat not in self.others_piece or (c is not None and c.phase == PHASE_LOCKED)
                out.append(SpawnBox(seat=seat, c0=c0, c1=c0 + 3, imminent=imminent))
        return out
