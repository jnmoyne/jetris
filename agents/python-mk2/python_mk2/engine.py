"""The planner's board of settled cells.

A cell is 0 empty, 1 stack, 2 garbage, 3 another player's falling piece or 4 a
teammate's claimed landing. All but 0 are filled for every feature; a full row
clears when it holds some stack (1 or 4) and no falling piece.

Grid keeps a bit mask a row (bit c for column c). Geometry packs the same board
into whole-board integers, a row every w+1 bits (the spare bit always clear),
which is what the planner's search runs on.
"""

from .pieces import PIECES, piece_cells

GRID_CLAIMED = 4


class Grid:
    __slots__ = ("h", "w", "rows", "stack", "foreign", "claimed", "full")

    def __init__(self, h, w):
        self.h, self.w = h, w
        self.rows = [0] * h      # every filled cell
        self.stack = [0] * h     # kinds 1 and 4
        self.foreign = [0] * h   # kind 3
        self.claimed = [0] * h   # kind 4
        self.full = (1 << w) - 1

    def at(self, r, c):
        bit = 1 << c
        if not self.rows[r] & bit:
            return 0
        if self.claimed[r] & bit:
            return GRID_CLAIMED
        if self.stack[r] & bit:
            return 1
        if self.foreign[r] & bit:
            return 3
        return 2

    def set(self, r, c, v):
        bit = 1 << c
        nbit = ~bit
        self.stack[r] &= nbit
        self.foreign[r] &= nbit
        self.claimed[r] &= nbit
        if v == 0:
            self.rows[r] &= nbit
            return
        self.rows[r] |= bit
        if v == 1:
            self.stack[r] |= bit
        elif v == 3:
            self.foreign[r] |= bit
        elif v == GRID_CLAIMED:
            self.stack[r] |= bit
            self.claimed[r] |= bit

    def fill(self, cells, v):
        """Set the cells that are on the board."""
        for r, c in cells:
            if 0 <= r < self.h and 0 <= c < self.w:
                self.set(r, c, v)

    def filled(self, r, c):
        return self.rows[r] >> c & 1 == 1

    def clone(self):
        g = Grid.__new__(Grid)
        g.h, g.w, g.full = self.h, self.w, self.full
        g.rows, g.stack = self.rows[:], self.stack[:]
        g.foreign, g.claimed = self.foreign[:], self.claimed[:]
        return g

    def can_place(self, cells):
        h, w, rows = self.h, self.w, self.rows
        for r, c in cells:
            if r < 0 or r >= h or c < 0 or c >= w or rows[r] >> c & 1:
                return False
        return True

    def drop_row(self, pt, orient, row, col):
        """The lowest row the piece falls to from row, at the given orientation and
        column."""
        while self.can_place(piece_cells(pt, orient, row + 1, col)):
            row += 1
        return row

    def completed_rows(self):
        """The full rows that clear: some stack in them (a solid garbage row is
        permanent) and no foreign falling piece."""
        full = self.full
        return [r for r in range(self.h)
                if self.rows[r] == full and self.stack[r] and not self.foreign[r]]

    def clear_rows(self, rows):
        """A new grid with the given rows removed and the ones above shifted
        down."""
        removed = set(rows)
        keep = [r for r in range(self.h) if r not in removed]
        pad = [0] * (self.h - len(keep))
        out = Grid.__new__(Grid)
        out.h, out.w, out.full = self.h, self.w, self.full
        out.rows = pad + [self.rows[r] for r in keep]
        out.stack = pad + [self.stack[r] for r in keep]
        out.foreign = pad + [self.foreign[r] for r in keep]
        out.claimed = pad + [self.claimed[r] for r in keep]
        return out

    # Dellacherie's features.

    def row_transitions(self):
        """The changes between filled and empty along every row, the walls
        filled."""
        wall = 1 << self.w
        n = 0
        for m in self.rows:
            n += ((m << 1 | 1) ^ (m | wall)).bit_count()
        return n

    def col_transitions(self):
        """The changes between filled and empty down every column, the top empty
        and the floor filled."""
        rows = self.rows
        n = rows[0].bit_count()
        for r in range(1, self.h):
            n += (rows[r - 1] ^ rows[r]).bit_count()
        return n + (~rows[self.h - 1] & self.full).bit_count()

    def holes(self):
        """The empty cells with a filled cell somewhere above them."""
        n = covered = 0
        for m in self.rows:
            n += (covered & ~m).bit_count()
            covered |= m
        return n

    def holes_added(self, cells):
        """How many more holes the board has once the cells are filled."""
        g = self.clone()
        g.fill(cells, 1)
        return g.holes() - self.holes()

    def wells(self):
        """The cumulative well depth, 1+2+…+d for a well of depth d: every well
        cell (empty, walled on both sides) adds the empty cells from it down to
        the first filled one."""
        w, full = self.w, self.full
        last = 1 << (w - 1)
        run = [0] * w
        n = 0
        for r in range(self.h - 1, -1, -1):
            m = self.rows[r]
            well_cells = ~m & (m << 1 | 1) & (m >> 1 | last) & full
            for c in range(w):
                if m >> c & 1:
                    run[c] = 0
                    continue
                run[c] += 1
                if well_cells >> c & 1:
                    n += run[c]
        return n


class Geometry:
    """What the packed search needs of an h×w board, computed once: the masks,
    and every piece's shapes."""

    _cache = {}

    def __init__(self, h, w):
        self.h, self.w = h, w
        s = self.stride = w + 1
        self.full = (1 << w) - 1
        self.ones = sum(1 << (r * s) for r in range(h))          # column 0 of every row
        self.pads = self.ones << w                                # the spare bit of every row
        self.last = self.ones << (w - 1)                          # the last column of every row
        self.cells = self.full * self.ones                        # every cell of the board
        self.floor = self.full << (h * s)                         # the row below the board
        self.low = [(1 << (r * s)) - 1 for r in range(h + 2)]     # every row above r
        self.row_mask = [self.full << (r * s) for r in range(h)]
        self.col_mask = [self.ones << c for c in range(w)]
        self.smears = [s << i for i in range((h - 1).bit_length())]  # doubling shifts, h rows in all
        # shapes[pt][orient] = (mask at anchor (0,0), min col, max col,
        # max row offset, sum of row offsets, ((col off, top off, bottom off), …),
        # the four (row off, col off), the distinct row offsets ascending)
        self.shapes = []
        for pt in range(7):
            per = []
            for o in range(4):
                offs = PIECES[pt][o]
                mask = 0
                cols = {}
                for ro, co in offs:
                    mask |= 1 << (ro * s + co)
                    top, bottom = cols.get(co, (ro, ro))
                    cols[co] = (min(top, ro), max(bottom, ro))
                per.append((
                    mask,
                    -min(co for _, co in offs),
                    w - 1 - max(co for _, co in offs),
                    max(ro for ro, _ in offs),
                    sum(ro for ro, _ in offs),
                    tuple((co, tb[0], tb[1]) for co, tb in sorted(cols.items())),
                    offs,
                    tuple(sorted({ro for ro, _ in offs})),
                ))
            self.shapes.append(per)

    @classmethod
    def of(cls, h, w):
        g = cls._cache.get((h, w))
        if g is None:
            g = cls._cache[(h, w)] = cls(h, w)
        return g

    def pack(self, grid):
        """A Grid as (filled, stack, foreign) integers."""
        s = self.stride
        b = st = f = 0
        for r in range(self.h):
            sh = r * s
            b |= grid.rows[r] << sh
            st |= grid.stack[r] << sh
            f |= grid.foreign[r] << sh
        return b, st, f

    def clear(self, a, rows):
        """The packed board a with the given rows (ascending) removed and the ones
        above shifted down."""
        s, low = self.stride, self.low
        for r in rows:
            a = (a & ~low[r + 1]) | ((a & low[r]) << s)
        return a
