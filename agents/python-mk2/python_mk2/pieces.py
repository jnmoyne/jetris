"""Tetromino geometry (jetris-gameplays.md §2), the same in every engine.

PIECES[type][orientation] is the piece's four (row, col) offsets from its
anchor; orientation 0 is the spawn shape. Types: I O T S Z J L = 0..6.
"""

PIECES = (
    (  # I
        ((1, 0), (1, 1), (1, 2), (1, 3)), ((0, 2), (1, 2), (2, 2), (3, 2)),
        ((2, 0), (2, 1), (2, 2), (2, 3)), ((0, 1), (1, 1), (2, 1), (3, 1)),
    ),
    (  # O
        ((0, 0), (0, 1), (1, 0), (1, 1)), ((0, 0), (0, 1), (1, 0), (1, 1)),
        ((0, 0), (0, 1), (1, 0), (1, 1)), ((0, 0), (0, 1), (1, 0), (1, 1)),
    ),
    (  # T
        ((0, 1), (1, 0), (1, 1), (1, 2)), ((0, 1), (1, 1), (1, 2), (2, 1)),
        ((1, 0), (1, 1), (1, 2), (2, 1)), ((0, 1), (1, 0), (1, 1), (2, 1)),
    ),
    (  # S
        ((0, 1), (0, 2), (1, 0), (1, 1)), ((0, 1), (1, 1), (1, 2), (2, 2)),
        ((1, 1), (1, 2), (2, 0), (2, 1)), ((0, 0), (1, 0), (1, 1), (2, 1)),
    ),
    (  # Z
        ((0, 0), (0, 1), (1, 1), (1, 2)), ((0, 2), (1, 1), (1, 2), (2, 1)),
        ((1, 0), (1, 1), (2, 1), (2, 2)), ((0, 1), (1, 0), (1, 1), (2, 0)),
    ),
    (  # J
        ((0, 0), (1, 0), (1, 1), (1, 2)), ((0, 1), (0, 2), (1, 1), (2, 1)),
        ((1, 0), (1, 1), (1, 2), (2, 2)), ((0, 1), (1, 1), (2, 0), (2, 1)),
    ),
    (  # L
        ((0, 2), (1, 0), (1, 1), (1, 2)), ((0, 1), (1, 1), (2, 1), (2, 2)),
        ((1, 0), (1, 1), (1, 2), (2, 0)), ((0, 0), (0, 1), (1, 1), (2, 1)),
    ),
)

# The standard board's columns.
WIDTH = 10

# A new piece's anchor: two rows into the headroom, centered.
SPAWN_ROW = 2
SPAWN_COL = (WIDTH - 4) // 2

PIECE_NAMES = "IOTSZJL"


def piece_cells(pt, orient, row, col):
    """The four (row, col) cells of piece pt in an orientation, anchored at
    (row, col)."""
    o = PIECES[pt][orient & 3]
    return (
        (row + o[0][0], col + o[0][1]),
        (row + o[1][0], col + o[1][1]),
        (row + o[2][0], col + o[2][1]),
        (row + o[3][0], col + o[3][1]),
    )
