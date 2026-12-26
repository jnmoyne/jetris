"""The rising floor of a survival game (gameplays §2 "Survival", guide §4.4).

Garbage rows rise on a clock that quickens with the level, until the crew tops
out. How many rows a raise brings and where their holes go are functions of the
game's seed, so every engine agrees on them from the register's count of raises.
"""

import time

from . import aio, jsx
from .rng import PCG
from .rules import MAX_GARBAGE_HOLES, MIN_SURVIVAL_HOLES
from .wire import dumps, garbage_reg, log

# The rows that share one draw of hole columns: the well moves every four.
SURVIVAL_WELL_SPAN = 4

# The PCG streams of the draws, mixed into the game's seed.
SURVIVAL_ROWS_STREAM = 0x5375727620726F77
SURVIVAL_HOLE_STREAM = 0x53757276206F6C65

_NS = 1_000_000_000

# tier → (ns between raises at level 1, at level 15, min rows, max rows)
_PACES = {
    "too_easy": (20 * _NS, 8 * _NS, 1, 1),
    "super_easy": (10 * _NS, 4 * _NS, 1, 1),
    "very_easy": (5 * _NS, 2 * _NS, 1, 1),
    "easy": (5 * _NS // 2, _NS, 1, 1),
    "normal": (3 * _NS, 3 * _NS // 2, 1, 4),
    "hard": (5 * _NS, _NS, 4, 4),
}


def survival_interval_ns(tier, level):
    """The time between two raises, in whole nanoseconds: a straight line from
    the tier's start at level 1 to its end at level 15; 0 for no rising floor."""
    start, end, _, _ = _PACES.get(tier, (0, 0, 0, 0))
    return start - (start - end) * (min(max(level, 1), 15) - 1) // 14


def survival_interval(tier, level):
    return survival_interval_ns(tier, level) / _NS


def survival_raise_rows(tier, seed, raise_no):
    """How many rows the raise_no-th raise (1-based) brings: the tier's count, or
    a seeded draw."""
    _, _, lo, hi = _PACES.get(tier, (0, 0, 0, 0))
    return lo + PCG(seed ^ SURVIVAL_ROWS_STREAM, raise_no).uint64n(hi - lo + 1)


def survival_holes(width, holes, first_row, rows, random_holes, seed):
    """The hole columns of a raise's rows, top to bottom, None for no rows.
    first_row counts the rows applied before them, so rows line up into a well
    whichever raises they came in; with random_holes every row draws its own."""
    holes = min(max(holes, MIN_SURVIVAL_HOLES), MAX_GARBAGE_HOLES, width - 1)
    if rows <= 0:
        return None
    span = 1 if random_holes else SURVIVAL_WELL_SPAN
    return [sorted(PCG(seed ^ SURVIVAL_HOLE_STREAM, n // span).perm(width)[:holes])
            for n in range(first_row, first_row + rows)]


class SurvivalMixin:
    async def run_survival_clock(self):
        """Raise the floor on its clock, from the game's start to its end.

        A raise is one CAS write to the crew's garbage register, at its last-seen
        sequence. Every engine on the board keeps this clock, and the CAS lets one
        raise land per tick: a lost race is not retried, since the winner's echo
        (survival_kick) re-arms every clock. The rows are then applied like an
        attack's (apply_owed_garbage)."""
        tier = self.survival
        subject = self.own_garbage_subject()
        anchor = time.monotonic()
        async with self.mu:
            armed_seq = self.garbage_seq
        while True:
            async with self.mu:
                level, seq, owed, raises, dead = (self.level(), self.garbage_seq, self.garbage_owed,
                                                  self.survival_raises, self.dead)
            if dead or self.is_ended():
                return
            wait = anchor + survival_interval(tier, level) - time.monotonic()
            if wait > 0:
                which = await aio.wait_any([self.ended, self.a.stop_ev, self.survival_kick], min(wait, 0.25))
                if which in (0, 1):
                    return
                if which == 2:
                    self.survival_kick.clear()
                    anchor = time.monotonic()
                    async with self.mu:
                        armed_seq = self.garbage_seq
                continue
            if seq != armed_seq:
                # A raise landed, its kick still queued: re-arm from it.
                anchor, armed_seq = time.monotonic(), seq
                continue
            rows = survival_raise_rows(tier, self.meta_seed, raises + 1)
            payload = dumps(garbage_reg(owed + rows, self.idx, raises + 1))
            try:
                _, conflict = await jsx.cas_request(self.a.nc, subject, payload, {jsx.H_EXPECT_LAST: str(seq)})
                if not conflict:
                    log.info("survival: the floor rises %d row(s) (raise %d)", rows, raises + 1)
            except Exception as e:
                log.info("survival raise: %s", e)
            # Ours or a crewmate's, the raise's echo re-arms the clock; one lost to
            # the wire is tried again an interval on.
            anchor = time.monotonic()
