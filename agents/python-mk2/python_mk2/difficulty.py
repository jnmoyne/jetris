"""Per-difficulty tuning."""

from dataclasses import dataclass

# The game's deepest piece preview (jetris-gameplays.md).
MAX_NEXT_COUNT = 6


@dataclass(frozen=True)
class Tuning:
    """The per-difficulty knobs, delays in seconds: piece_delay is the think
    pause after a piece appears, move_delay paces the walks, and lookahead caps
    how many of the revealed preview pieces the planner uses."""

    piece_delay: float
    move_delay: float
    blunder_rate: float = 0.0
    blunder_depth: int = 0
    lookahead: int = 0


def difficulty_tuning(d):
    if d == "easy":
        return Tuning(1.5, 0.3, 0.30, 4, 0)
    if d == "medium":
        return Tuning(0.6, 0.15, 0.10, 2, 1)
    return Tuning(0.1, 0.03, 0.0, 0, MAX_NEXT_COUNT)  # hard


def valid_difficulty(s):
    d = s.lower()
    if d in ("easy", "medium", "hard"):
        return d
    raise ValueError(f'unknown difficulty "{s}" (want easy, medium or hard)')
