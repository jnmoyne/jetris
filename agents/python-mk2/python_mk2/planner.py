"""The brain: Pierre Dellacherie's one-ply heuristic with the "El-Tetris"
weights, extended by a beam lookahead over the pieces the game reveals.
"""

from dataclasses import dataclass, field
from operator import itemgetter

from .engine import Geometry
from .pieces import SPAWN_ROW, piece_cells
from .rng import piece_at_bag

WEIGHT_LANDING_HEIGHT = -4.500158825
WEIGHT_ERODED_CELLS = 3.4181268
WEIGHT_ROW_TRANSITIONS = -3.2178882
WEIGHT_COL_TRANSITIONS = -9.348695
WEIGHT_HOLES = -7.899265
WEIGHT_WELLS = -3.3855972

# How many of the piece's placements, the best by their one-ply score, get the
# lookahead.
PLAN_BEAM = 6
LOOKAHEAD_BEAM = 3
LOOKAHEAD_TOP_OUT_PENALTY = -1e4

# What a coordinated board adds to a placement's score (Projection.penalty), in
# Dellacherie's units (a hole is 7.9).
DEP_PENALTY = 2.0    # per second we would wait on an earlier claim
SOFT_PENALTY = 1.5   # per cell in, or right on top of, a silent teammate's straight drop
TENT_PENALTY = 1.0   # per cell in a teammate's tentative NEXT landing, times its weight
INTENT_BONUS = 1.0   # for the placement we announced for this piece
TRAVEL_COST = 0.15   # per column from our spawn point (without a route only)
CROSS_COST = 4.0     # per imminent teammate spawn box crossed (without a route only)

# Per move of the walk: only a tie-break. The walk is one batch however long it is.
ROUTE_MOVE = 0.02
# A placement no walk reaches, for a blocked piece's re-plan.
ROUTE_BLOCKED = 1e3
# How many seconds a teammate's piece is expected to stay in the air when no claim
# says.
SILENT_LEAVE = 1.0

# Per cell put in the crew's well without clearing four rows.
WELL_SPOIL = 10.0
# Per empty cell of the well left under such a placement.
WELL_COVER = 25.0
# For burying any of the well: below every placement that leaves it open, above a
# top-out. The price per cell alone is outbid by the lookahead, which no longer
# sees the cells a piece hangs into the well.
WELL_BURIED = 1e3

# (column, the stack beside it stands high) of a plan that keeps no well.
NO_WELL = (-1, False)


@dataclass
class Placement:
    """One candidate resting position and its score. wait_on: the seats whose
    claimed landings hold it up, and which must lock first."""

    orient: int = 0
    col: int = 0
    drop_row: int = 0
    dest: tuple = ()
    lines: int = 0
    score: float = 0.0
    wait_on: list = field(default_factory=list)
    # The lookahead's best line from here, ((orient, col), …), one per upcoming
    # piece; None for a placement the lookahead did not search.
    pv: tuple = field(default=None, compare=False)


@dataclass
class Projection:
    """What a coordinated board adds to the planner's grid
    (coord.build_projection)."""

    claimed: dict = field(default_factory=dict)   # a claimed landing's cell → its seat
    soft: dict = field(default_factory=dict)      # a silent teammate's straight drop → its seat
    dep_eta: dict = field(default_factory=dict)   # seat → ms until their claim should land
    pieces: dict = field(default_factory=dict)    # seat → the piece index their claim is for
    own_spawn_c: int = 0
    boxes: list = field(default_factory=list)
    # (orientation, column) → what the walk there costs, waits included
    # (coord.route_costs). route_now: what is not in it cannot be reached.
    route: dict = None
    route_now: bool = False
    # A teammate's tentative NEXT landing's cell → its weight; the (orientation,
    # column) we announced for this piece; the crew's well (coord.well_for).
    tent: dict = field(default_factory=dict)
    intent: tuple = None
    well: int = 0
    well_on: bool = False
    well_high: bool = False

    def well_spec(self):
        return (self.well, self.well_high) if self.well_on else NO_WELL

    def penalty(self, cand):
        """What a placement costs beyond its evaluation: waiting on claims, soft
        and tentative landings, and the walk there."""
        p = 0.0
        for seat in cand.wait_on:
            p += DEP_PENALTY * float(self.dep_eta.get(seat, 0)) / 1000
        for r, c in cand.dest:
            if (r, c) in self.soft or (r + 1, c) in self.soft:
                p += SOFT_PENALTY
            p += TENT_PENALTY * self.tent.get((r, c), 0.0)
        if self.intent == (cand.orient, cand.col):
            p -= INTENT_BONUS
        if self.route is not None:
            unreached = ROUTE_BLOCKED if self.route_now else DEP_PENALTY * SILENT_LEAVE
            return p + self.route.get((cand.orient, cand.col), unreached)
        p += TRAVEL_COST * abs(float(cand.col - self.own_spawn_c))
        lo, hi = min(cand.col, self.own_spawn_c), max(cand.col, self.own_spawn_c) + 3
        for b in self.boxes:
            if b.imminent and b.c0 <= hi and b.c1 >= lo:
                p += CROSS_COST
        return p


def support_seats(g, proj, cand):
    """The seats whose claimed landings a placement rests on or completes a row
    with, sorted: the claims that must land first."""
    claimed, dest = proj.claimed, set(cand.dest)
    if not claimed:
        return []
    seats = {claimed.get((r + 1, c)) for r, c in dest}
    for r in {r for r, _ in dest}:
        if all((r, c) in dest or g.filled(r, c) for c in range(g.w)):
            seats.update(claimed.get((r, c)) for c in range(g.w))
    return sorted(seats - {None})


def enumerate_placements(g, pt, s_row, s_col, s_orient=0):
    """Every resting position reached by turning in place from s_orient, sliding
    sideways and dropping. (The reference form of _expand: the tests pin the two
    to each other.)"""
    orients = []
    seen = set()
    i = 0
    while True:
        o = (s_orient + i) & 3
        if o not in seen and g.can_place(piece_cells(pt, o, s_row, s_col)):
            seen.add(o)
            orients.append(o)
        if i >= 3 or not g.can_place(piece_cells(pt, (o + 1) & 3, s_row, s_col)):
            break
        i += 1
    out = []

    def record(o, col):
        dr = g.drop_row(pt, o, s_row, col)
        out.append(Placement(orient=o, col=col, drop_row=dr, dest=piece_cells(pt, o, dr, col)))

    for o in orients:
        record(o, s_col)
        col = s_col - 1
        while g.can_place(piece_cells(pt, o, s_row, col)):
            record(o, col)
            col -= 1
        col = s_col + 1
        while g.can_place(piece_cells(pt, o, s_row, col)):
            record(o, col)
            col += 1
    return out


def simulate_lock(g, dest):
    """The board once dest is locked and cleared, the lines the placement clears,
    and the eroded-cells feature (those lines × its cells in them). Rows a
    teammate's claimed landing had completed are cleared but not counted."""
    sim = g.clone()
    sim.fill(dest, 1)
    rows = sim.completed_rows()
    if not rows:
        return sim, 0, 0
    cleared = [r for r, _ in dest if r in rows]
    lines = len(set(cleared))
    return sim.clear_rows(rows), lines, len(cleared) * lines


def landing_height(g, dest):
    return sum(g.h - 1 - r for r, _ in dest) / len(dest)


def evaluate_board(g, dest, lines, eroded):
    return (WEIGHT_LANDING_HEIGHT * landing_height(g, dest) +
            WEIGHT_ERODED_CELLS * eroded +
            WEIGHT_ROW_TRANSITIONS * g.row_transitions() +
            WEIGHT_COL_TRANSITIONS * g.col_transitions() +
            WEIGHT_HOLES * g.holes() +
            WEIGHT_WELLS * g.wells())


def well_under(g, col):
    """The empty cells of the column with something over them, but for the holes of
    garbage rows, which were raised under the well, not buried in it."""
    under, covered = 0, False
    for r in range(g.h):
        if g.filled(r, col):
            covered = True
        elif covered and not garbage_row(g, r):
            under += 1
    return under


def garbage_row(g, r):
    """Whether every filled cell of the row is garbage."""
    return g.rows[r] != 0 and not (g.stack[r] | g.foreign[r])


def well_on(g, ws):
    """The well spec for a placement made on board g, with the cells g already has
    buried in the well: those are not the placement's doing."""
    well, high = ws
    return (well, high, well_under(g, well) if 0 <= well < g.w else 0)


def _well_under(geo, a, live, well):
    """well_under on a packed board: a is every filled cell, live those that are not
    garbage."""
    s, row = geo.stride, geo.full
    under, covered = 0, False
    for r in range(geo.h):
        sh = r * s
        if a >> (sh + well) & 1:
            covered = True
        elif covered and ((live >> sh) & row or not (a >> sh) & row):
            under += 1
    return under


def evaluate_well(g, dest, lines, eroded, ws):
    """evaluate_board for a crew that keeps the well ws open: the board is scored
    with the well's column filled, and a placement in the well that does not clear
    four rows pays for it. (The reference form of _expand's scoring.)"""
    well, high = ws[0], ws[1]
    buried = ws[2] if len(ws) > 2 else 0
    if well < 0 or well >= g.w:
        return evaluate_board(g, dest, lines, eroded)
    saved = g.rows
    bit = 1 << well
    g.rows = [m | bit for m in saved]
    score = evaluate_board(g, dest, lines, eroded)
    # A row banked beside the well counts as the empty row a clear will make of
    # it, which has two transitions; scored with none, rows would be hoarded.
    banked = sum(1 for m in g.rows if m == g.full)
    score += WEIGHT_ROW_TRANSITIONS * (2 * banked)
    g.rows = saved
    if lines >= 4:
        return score
    inside = sum(1 for _, c in dest if c == well)
    if inside == 0:
        return score
    # What was not buried before this piece, it buried.
    under = max(well_under(g, well) - buried, 0)
    if not (high and under == 0):
        score -= WELL_SPOIL * inside
    if under > 0:
        score -= WELL_BURIED + WELL_COVER * under
    return score


# The packed search.
def _can_spawn(geo, b, pt, col):
    mask, cmin, cmax = geo.shapes[pt][0][:3]
    return cmin <= col <= cmax and not b & (mask << (SPAWN_ROW * geo.stride + col))


def _expand(geo, b, st, fo, pt, s_row, s_col, well=-1, high=False, s_orient=0):
    """Every placement of the piece on the packed board (b, st, fo), in
    enumerate_placements' order, locked, cleared and scored as evaluate_well does
    (well -1: none): (score, orient, col, drop row, lines, board after, piece mask,
    cleared rows)."""
    h, w, s = geo.h, geo.w, geo.stride
    if well < 0 or well >= w:
        well = -1
    well_mask = geo.col_mask[well] if well >= 0 else 0
    buried = _well_under(geo, b, st | fo, well) if well >= 0 else 0
    shapes = geo.shapes[pt]
    # The board with three filled rows on top: the anchor of a piece that a raise lifted
    # to the top row can be above and left of the board.
    walls = b << 3 * s | geo.low[3]
    base = (s_row + 3) * s

    def placeable(o):
        mask, cmin, cmax, max_ro = shapes[o][:4]
        return cmin <= s_col <= cmax and s_row + max_ro < h and not walls & (mask << (base + s_col))

    orients = []
    i = 0
    while True:
        o = (s_orient + i) & 3
        if o not in orients and placeable(o):
            orients.append(o)
        if i >= 3 or not placeable((o + 1) & 3):
            break
        i += 1
    if not orients:
        return []

    # The first filled row at or below the start row, per column.
    first = [h] * w
    under = b & ~geo.low[max(s_row, 0)]
    for c in range(w):
        x = under & geo.col_mask[c]
        if x:
            first[c] = ((x & -x).bit_length() - 1) // s

    ones, pads, floor, cells_mask, last, smears, row_mask = (
        geo.ones, geo.pads, geo.floor, geo.cells, geo.last, geo.smears, geo.row_mask)
    lh_base = 4 * (h - 1)
    # Rows full before the piece lands: those that can clear (a teammate's claimed
    # landing filled them) do so with any lock.
    full_before = (b + ones) & pads
    pre = []
    if full_before:
        pre = [r for r in range(h)
               if full_before >> (r * s + w) & 1 and st & row_mask[r] and not fo & row_mask[r]]
    out = []
    for o in orients:
        mask, cmin, cmax, max_ro, sum_ro, cols, offs, row_offs = shapes[o]
        order = [s_col]
        col = s_col - 1
        while col >= cmin and not walls & (mask << (base + col)):
            order.append(col)
            col -= 1
        col = s_col + 1
        while col <= cmax and not walls & (mask << (base + col)):
            order.append(col)
            col += 1
        for col in order:
            # The drop: the shortest fall of the piece's columns is the piece's.
            k = h
            for co, top, bottom in cols:
                f = first[col + co]
                if f < s_row + top:
                    k = -1  # a filled cell beside the piece, above its cell in this column: walk it down
                    break
                d = f - (s_row + bottom) - 1
                if d < k:
                    k = d
            if k < 0:
                k = 0
                while s_row + k + 1 + max_ro < h and not walls & (mask << (base + (k + 1) * s + col)):
                    k += 1
            dr = s_row + k
            sh = dr * s + col
            p = mask << sh if sh >= 0 else mask >> -sh
            a = b | p
            lines = eroded = 0
            rows = ()
            new_full = ((a + ones) & pads) ^ full_before
            if new_full or pre:
                rows = list(pre)
                if new_full:
                    for ro in row_offs:
                        r = dr + ro
                        if new_full >> (r * s + w) & 1 and not fo & row_mask[r]:
                            rows.append(r)
                    rows.sort()
                if rows:
                    # A row complete before it (pre) is not the placement's own.
                    lines = len(rows) - len(pre)
                    in_cleared = 0
                    for ro, _ in offs:
                        if dr + ro in rows:
                            in_cleared += 1
                    eroded = in_cleared * lines
                    a = geo.clear(a, rows)
            # Grid's features, inlined in the search's innermost loop, the well's
            # column counted as filled.
            am = a | well_mask
            left = (am << 1) | ones
            rt = (left ^ (am | pads)).bit_count()
            ct = ((am << s) ^ (am | floor)).bit_count()
            empty = cells_mask ^ am
            cov = am
            for sm in smears:
                cov |= cov << sm
            holes = ((cov << s) & empty).bit_count()
            cur = left & ((am >> 1) | last) & empty
            wells = cur.bit_count()
            below = empty
            while cur:
                below >>= s
                cur &= below
                wells += cur.bit_count()
            score = (WEIGHT_LANDING_HEIGHT * ((lh_base - 4 * dr - sum_ro) / 4.0) +
                     WEIGHT_ERODED_CELLS * float(eroded) +
                     WEIGHT_ROW_TRANSITIONS * float(rt) +
                     WEIGHT_COL_TRANSITIONS * float(ct) +
                     WEIGHT_HOLES * float(holes) +
                     WEIGHT_WELLS * float(wells))
            if well >= 0:
                banked = ((am + ones) & pads).bit_count()
                score += WEIGHT_ROW_TRANSITIONS * float(2 * banked)
                if lines < 4:
                    inside = 0
                    for _, co in offs:
                        if col + co == well:
                            inside += 1
                    if inside:
                        live = st | fo | p
                        if rows:
                            live = geo.clear(live, rows)
                        under = max(_well_under(geo, a, live, well) - buried, 0)
                        if not (high and under == 0):
                            score -= WELL_SPOIL * float(inside)
                        if under > 0:
                            score -= WELL_BURIED + WELL_COVER * float(under)
            out.append((score, o, col, dr, lines, a, p, rows))
    return out


def _after(geo, st, fo, cand):
    """The stack and foreign masks of the board a candidate leaves."""
    _, _, _, _, _, _, piece, rows = cand
    return geo.clear(st | piece, rows), geo.clear(fo, rows)


def _lookahead(geo, b, st, fo, spawn_c, upcoming, i, well, high):
    """The best total score of playing upcoming[i:] on the packed board, expanding
    the LOOKAHEAD_BEAM best placements of each ply, and the line that makes it as
    [(orient, col), …], cut short where a piece cannot spawn."""
    if i == len(upcoming):
        return 0.0, []
    pt = upcoming[i]
    if not _can_spawn(geo, b, pt, spawn_c):
        return LOOKAHEAD_TOP_OUT_PENALTY, []
    cands = _expand(geo, b, st, fo, pt, SPAWN_ROW, spawn_c, well, high)
    if i == len(upcoming) - 1:
        c = max(cands, key=_score)  # the first of the best, as the stable sort below would have it
        return c[0], [(c[1], c[2])]
    cands.sort(key=_score, reverse=True)
    best, best_line = float("-inf"), []
    for cand in cands[:LOOKAHEAD_BEAM]:
        nst, nfo = _after(geo, st, fo, cand)
        rest, line = _lookahead(geo, cand[5], nst, nfo, spawn_c, upcoming, i + 1, well, high)
        if cand[0] + rest > best:
            best, best_line = cand[0] + rest, [(cand[1], cand[2]), *line]
    return best, best_line


_score = itemgetter(0)


def lookahead(g, spawn_c, upcoming, ws=NO_WELL):
    """_lookahead on a Grid."""
    geo = Geometry.of(g.h, g.w)
    return _lookahead(geo, *geo.pack(g), spawn_c, upcoming, 0, *ws)


def plan_roots(g, pt, s_row, s_col, spawn_c, upcoming, proj=None, s_orient=0):
    """The first half of a plan: every placement reachable from where the piece
    stands with its one-ply score, their indices best first, and a lookahead_job's
    arguments for each of the PLAN_BEAM best (none without a preview)."""
    geo = Geometry.of(g.h, g.w)
    b, st, fo = geo.pack(g)
    well, high = proj.well_spec() if proj is not None else NO_WELL
    cands = _expand(geo, b, st, fo, pt, s_row, s_col, well, high, s_orient)
    out = []
    for score, o, col, dr, lines, _, _, _ in cands:
        pl = Placement(orient=o, col=col, drop_row=dr, dest=piece_cells(pt, o, dr, col), lines=lines, score=score)
        if proj is not None:
            pl.wait_on = support_seats(g, proj, pl)
        out.append(pl)
    if not upcoming:
        return out, [], []
    upcoming = tuple(upcoming)
    order = sorted(range(len(out)), key=lambda i: -out[i].score)
    jobs = []
    for i in order[:PLAN_BEAM]:
        nst, nfo = _after(geo, st, fo, cands[i])
        jobs.append((g.h, g.w, cands[i][5], nst, nfo, spawn_c, upcoming, well, high))
    return out, order, jobs


def lookahead_job(h, w, b, st, fo, spawn_c, upcoming, well, high):
    """The lookahead's total and line from a packed board. Plain integers in and
    out, so that it can run in another process."""
    return _lookahead(Geometry.of(h, w), b, st, fo, spawn_c, upcoming, 0, well, high)


def plan_finish(out, order, answers, proj=None):
    """The second half of a plan: the jobs' answers added to the beam's placements,
    the penalties taken off, best first. A placement outside the beam has no
    lookahead in its score: it ranks below all of those that do."""
    if answers:
        for i, (total, line) in zip(order, answers, strict=False):  # order goes on past the beam
            out[i].score += total
            out[i].pv = tuple(line)
        floor = min(total for total, _ in answers)
        for i in order[len(answers):]:
            out[i].score += floor - 1
    if proj is not None:
        for pl in out:
            pl.score -= proj.penalty(pl)
    out.sort(key=lambda pl: -pl.score)
    return out


def plan_placements(g, pt, s_row, s_col, spawn_c, upcoming, proj=None, s_orient=0):
    """A whole plan in this thread, best placement first."""
    out, order, jobs = plan_roots(g, pt, s_row, s_col, spawn_c, upcoming, proj, s_orient)
    return plan_finish(out, order, [lookahead_job(*job) for job in jobs], proj)


def choose(ranked, tn, rnd):
    """The best placement or, at tn.blunder_rate, one of the blunder_depth next
    best. None for an empty list."""
    if not ranked:
        return None
    if rnd is not None and tn.blunder_rate > 0 and len(ranked) > 1 and rnd.random() < tn.blunder_rate:
        return ranked[1 + rnd.randrange(min(tn.blunder_depth, len(ranked) - 1))]
    return ranked[0]


def revealed_pieces(seed, ration, bag, piece_idx, next_count, lookahead_n):
    """The planner's whole lookahead: the pieces the GAME reveals (its meta's
    next_count), trimmed to the difficulty's. Nothing on the agent's side may reach
    past them (fair visibility, jetris-agent-guide.md §1)."""
    return [piece_at_bag(seed, ration, bag, piece_idx + i)
            for i in range(1, min(next_count, lookahead_n) + 1)]
