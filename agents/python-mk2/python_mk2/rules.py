"""Game-shape rules the lobby and the game share (gameplays §2): the clamps on a
meta's settings and what a missing field reads as."""

from .pieces import WIDTH

# A shared board is WIDTH columns for its first seat and the meta's
# extra_columns more for each one after it. The seats' spawn points are the same
# step apart.
MIN_EXTRA_COLUMNS = 4
MAX_EXTRA_COLUMNS = WIDTH


def extra_columns(v):
    """Clamp the meta's extra_columns. Absent (0) means a full WIDTH per seat."""
    if v <= 0:
        return MAX_EXTRA_COLUMNS
    return min(max(v, MIN_EXTRA_COLUMNS), MAX_EXTRA_COLUMNS)


# A shared board is the standard height for its first seat and the meta's
# extra_rows more, at the bottom, for each one after it.
MAX_EXTRA_ROWS = 10


def extra_rows(v):
    """Clamp the meta's extra_rows. Absent means none."""
    return min(max(v, 0), MAX_EXTRA_ROWS)


MIN_TEAM_COUNT = 2
MAX_TEAM_COUNT = 6


def normalize_team_count(n):
    """Clamp the meta's team_count. Absent means two."""
    return min(max(n, MIN_TEAM_COUNT), MAX_TEAM_COUNT)


def team_names(n):
    """The default names of n teams: the piece colours."""
    return ["Green", "Blue", "Amber", "Violet", "Teal", "Coral"][:n]


# Holes per garbage row (meta garbage_holes).
MAX_GARBAGE_HOLES = 4

# A row the floor raises must be clearable, or the board would only ever fill.
MIN_SURVIVAL_HOLES = 1

SURVIVAL_TIERS = ("too_easy", "super_easy", "very_easy", "easy", "normal", "hard")


def normalize_survival(s):
    """A meta's survival tier; anything unknown is no rising floor."""
    return s if s in SURVIVAL_TIERS else ""
