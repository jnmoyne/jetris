"""The Modern scoring and garbage tables (https://tetris.wiki/Scoring,
https://tetris.wiki/Garbage)."""

from dataclasses import dataclass

# This agent never makes a T-spin (a rotation is never its last move), but folds
# the ones its peers' line_clear events report.
SPIN_NONE, SPIN_MINI, SPIN_FULL = 0, 1, 2


@dataclass
class ClearInfo:
    """One lock's line clear and everything it is valued by."""

    lines: int = 0
    spin: int = SPIN_NONE
    back_to_back: bool = False  # right after another difficult clear
    combo: int = 0              # consecutive clearing locks before this one
    perfect: bool = False       # no settled cell left, garbage included

    def difficult(self):
        """Whether the clear starts or extends a Back-to-Back chain. A plain
        single, double or triple breaks it; clearing nothing leaves it alone."""
        return self.lines == 4 or (self.spin != SPIN_NONE and self.lines > 0)

    def n(self):
        return min(max(self.lines, 0), 4)

    def spin_kind(self):
        """The T-spin as the tables know it: three lines are always a full
        triple, and four lines (from a malformed peer) no T-spin at all."""
        if self.spin != SPIN_NONE and self.lines >= 4:
            return SPIN_NONE
        if self.spin == SPIN_MINI and self.lines >= 3:
            return SPIN_FULL
        return self.spin

    def points(self, level):
        """The clear's score at the 1-based level it was made at, drop points
        not included."""
        level = max(level, 1)
        n = self.n()
        kind = self.spin_kind()
        if kind == SPIN_FULL:
            pts = (400, 800, 1200, 1600)[n]
        elif kind == SPIN_MINI:
            pts = (100, 200, 400)[n]
        else:
            pts = (0, 100, 300, 500, 800)[n]
        if self.back_to_back and self.difficult():
            pts = pts * 3 // 2
        if n > 0 and self.combo > 0:
            pts += 50 * self.combo
        if self.perfect and n > 0:
            if n == 4 and self.back_to_back:
                pts += 3200
            else:
                pts += (0, 800, 1200, 1800, 2000)[n]
        return pts * level

    def attack_rows(self, guideline):
        """The garbage rows the clear sends: one per line, or by the Modern
        table in a guideline_garbage game."""
        if self.lines <= 0:
            return 0
        if not guideline:
            return self.lines
        n = self.n()
        kind = self.spin_kind()
        b2b = 0
        if kind == SPIN_FULL:
            rows, b2b = (0, 2, 4, 6)[n], (0, 1, 2, 3)[n]
        elif kind == SPIN_MINI:
            rows, b2b = (0, 0, 1)[n], 1
        else:
            rows = (0, 0, 1, 2, 4)[n]
            if n == 4:
                b2b = 2
        if self.back_to_back and self.difficult():
            rows += b2b
        if self.perfect:
            rows += 10
        return rows

    def name(self):
        n = self.n()
        name = ("nothing", "single", "double", "triple", "quad")[n]
        kind = self.spin_kind()
        if kind == SPIN_FULL:
            name = "t-spin " + name
        elif kind == SPIN_MINI:
            name = "mini t-spin " + name
        if self.back_to_back:
            name += ", back-to-back"
        if self.combo > 0:
            name += f", combo {self.combo}"
        if self.perfect:
            name += ", perfect clear"
        return name


def drop_points(soft_cells, hard_cells):
    """One point per cell soft-dropped, two per cell hard-dropped, whatever the
    level."""
    return max(soft_cells, 0) + 2 * max(hard_cells, 0)


@dataclass
class PlayerStats:
    """A seat's tally of its locks over the game (the archive record's
    per-player `stats`)."""

    singles: int = 0
    doubles: int = 0
    triples: int = 0
    quads: int = 0
    t_spins: int = 0    # full T-spins and 180 spins
    mini_t_spins: int = 0
    back_to_backs: int = 0
    max_combo: int = 0
    perfect_clears: int = 0
    attack: int = 0     # garbage rows sent
    played_ms: int = 0  # from the start to the seat's game_over, or the finish

    def tally(self, c, spin, attacks, guideline):
        """Count one lock. spin is the event's t_spin, not the tables' reading of
        it: a Mini that cleared three lines scores as a full T-spin but counts as
        a Mini. attacks: whether the game's clears send garbage."""
        if c.lines >= 4:
            self.quads += 1
        elif c.lines == 3:
            self.triples += 1
        elif c.lines == 2:
            self.doubles += 1
        elif c.lines == 1:
            self.singles += 1
        if spin == 1:
            self.mini_t_spins += 1
        elif spin in (2, 3):
            self.t_spins += 1
        if c.back_to_back and c.difficult():
            self.back_to_backs += 1
        if c.lines > 0:
            self.max_combo = max(self.max_combo, c.combo)
            if c.perfect:
                self.perfect_clears += 1
            if attacks:
                self.attack += c.attack_rows(guideline)

    def to_json(self):
        return {k: v for k, v in vars(self).items() if v}
