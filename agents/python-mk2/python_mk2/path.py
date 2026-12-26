"""The path a piece takes to its planned column and orientation.

Dijkstra's search over the moves the planner assumes (a shift, a row down, a
quarter turn in place), with the stack and the other players' falling pieces in
the way, the latter only in passing. The whole path goes out as one batch (guide
§4.3). When the goal is out of reach, the search says where to wait and for whom.
"""

import math
from dataclasses import dataclass
from typing import NamedTuple

from .pieces import SPAWN_ROW, piece_cells

MOVE_LEFT, MOVE_RIGHT, MOVE_DOWN, MOVE_CW = range(4)

# The extra cost of a move into a teammate's imminent spawn box: more than ducking
# under it.
PATH_BOX_COST = 6


class Active(NamedTuple):
    """A falling piece: its type, orientation and anchor."""

    pt: int
    orient: int
    row: int
    col: int

    def cells(self):
        return piece_cells(self.pt, self.orient, self.row, self.col)


@dataclass
class SpawnBox:
    """The columns a teammate's next piece appears in, and whether it is
    imminent: they have no piece, or their claim says it has locked."""

    seat: int = 0
    c0: int = 0
    c1: int = 0
    imminent: bool = False

    def covers(self, cells):
        return any(SPAWN_ROW <= r <= SPAWN_ROW + 1 and self.c0 <= c <= self.c1 for r, c in cells)


@dataclass
class PathResult:
    """Where the path ends (the goal, or a waiting spot), the moves that get
    there, how many of them are rows down, and the seats whose falling pieces
    stood in the way."""

    end: Active
    reached: bool
    moves: list
    downs: int
    blockers: list


# A binary heap ordered by cost alone, sifted exactly as golang-mk2's is, so that
# both agents pick the same path among equals.


def _push(h, x):
    h.append(x)
    j = len(h) - 1
    while j > 0:
        i = (j - 1) // 2
        if not h[j][0] < h[i][0]:
            break
        h[i], h[j] = h[j], h[i]
        j = i


def _pop(h):
    n = len(h) - 1
    h[0], h[n] = h[n], h[0]
    i = 0
    while True:
        j = 2 * i + 1
        if j >= n:
            break
        if j + 1 < n and h[j + 1][0] < h[j][0]:
            j += 1
        if not h[j][0] < h[i][0]:
            break
        h[i], h[j] = h[j], h[i]
        i = j
    return h.pop()


def rot_dist(frm, to):
    return (to - frm) & 3


class Search:
    """One flood from where a piece stands: the (row, col, orient) states reached,
    their costs and moves, and the seats whose falling pieces stopped it."""

    def __init__(self, pt, start):
        self.pt, self.start = pt, start
        self.dist = {start: 0}
        self.prev = {}
        self.via = {}
        self.closed = set()
        self.blockers = set()
        self.found = None

    def reach(self):
        """The cheapest cost of every (orientation, column) reached, at any row."""
        out = {}
        for st in self.closed:
            k, d = (st[2], st[1]), self.dist[st]
            out[k] = min(d, out.get(k, d))
        return out

    def result(self, end, reached):
        """The path to a state the flood reached."""
        moves = []
        st = end
        while st != self.start:
            moves.append(self.via[st])
            st = self.prev[st]
        moves.reverse()
        row, col, orient = end
        return PathResult(Active(self.pt, orient, row, col), reached, moves, moves.count(MOVE_DOWN),
                          sorted(self.blockers))


def flood(can_place, p, boxes, others, goal=None):
    """Search from p over every legal move. can_place says what the stack and the
    walls allow, and others is the cells other players' falling pieces hold, by
    seat (live or forecast). Stops at the first state meeting goal, if given."""
    pt = p.pt
    start = (p.row, p.col, p.orient)
    live = [b for b in boxes if b.imminent]
    s = Search(pt, start)
    dist, prev, via, closed = s.dist, s.prev, s.via, s.closed
    heap = [(0, start)]
    while heap:
        cost, st = _pop(heap)
        if st in closed or cost > dist[st]:
            continue
        closed.add(st)
        if goal is not None and goal(st):
            s.found = st
            break
        row, col, orient = st
        for m, nxt in ((MOVE_LEFT, (row, col - 1, orient)), (MOVE_RIGHT, (row, col + 1, orient)),
                       (MOVE_DOWN, (row + 1, col, orient)), (MOVE_CW, (row, col, (orient + 1) & 3))):
            cs = piece_cells(pt, nxt[2], nxt[0], nxt[1])
            if not can_place(cs):
                continue
            if not others.keys().isdisjoint(cs):
                s.blockers.update(others[c] for c in cs if c in others)
                continue
            ncost = cost + 1
            if live and any(b.covers(cs) for b in live):
                ncost += PATH_BOX_COST
            if dist.get(nxt, math.inf) <= ncost:
                continue
            dist[nxt] = ncost
            prev[nxt] = st
            via[nxt] = m
            _push(heap, (ncost, nxt))
    return s


def find_path(can_place, others, p, goal_col, goal_orient, boxes, keep=()):
    """Search from p to the plan's orientation and column, at whatever row: the
    plan is a straight drop from there. A waiting spot is chosen outside the cells
    of keep where possible."""
    s = flood(can_place, p, boxes, others, lambda st: st[1] == goal_col and st[2] == goal_orient)
    if s.found is not None:
        return s.result(s.found, True)
    return s.result(waiting_spot(s.closed, s.dist, goal_col, goal_orient, boxes, keep, p.pt), False)


def waiting_spot(closed, dist, goal_col, goal_orient, boxes, keep, pt):
    """Where to wait when the goal is out of reach: the reached state nearest the
    goal, preferably outside every imminent spawn box, then outside the cells of
    keep; ties go to the cheaper path."""
    def rank(s):
        cs = piece_cells(pt, s[2], s[0], s[1])
        return (any(b.imminent and b.covers(cs) for b in boxes), any(c in keep for c in cs),
                abs(s[1] - goal_col) + rot_dist(s[2], goal_orient), dist[s], s)

    return min(closed, key=rank)
