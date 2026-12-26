"""One write a cell in a transform's batch, on a live server: a collapse or a raise
may move a piece INTO cells the same batch empties, and a cell written twice either
fails its own expectation or loses the piece's half."""

from conftest import needs_server
from server_helpers import ServerEnv

from python_mk2.consts import MODE_COOPERATIVE, MODE_TEAMS
from python_mk2.path import Active
from python_mk2.wire import CellUpd, WireCell, active_cell

pytestmark = needs_server


async def seed_board(g):
    """Write our view of the board to the stream, and take the cells' sequences from it.
    Caller holds g.mu."""
    cells = [CellUpd(at, wc) for at, wc in g.locked.items()]
    for pi, p in g.others_piece.items():
        wc = WireCell(t=p.pt, a=True, r=p.orient, ar=p.row, ac=p.col, pi=pi)
        cells += [CellUpd(c, wc) for c in p.cells()]
    if g.piece is not None:
        cells += [CellUpd(c, active_cell(g.piece, g.idx)) for c in g.piece.cells()]
    await g.publish_batch(cells, True)
    g.reindex_others()


def assert_piece_on_stream(snap, owner, p):
    """The stream holds the piece whole, as owner's."""
    for c in p.cells():
        wc = snap[c][1] if c in snap else None
        assert wc is not None and wc.a and wc.pi == owner and (wc.ar, wc.ac) == (p.row, p.col), \
            f"cell {c}: want seat {owner}'s piece at ({p.row},{p.col}), the stream has {wc}"


def stack_under_a_piece(g):
    """Four full rows and one short of a cell, and a teammate's O a row above: four rows
    down, it lands on cells the stack held."""
    h = g.h
    for r in range(h - 5, h):
        for c in range(g.w):
            g.locked[(r, c)] = WireCell(o=True, t=1)
    del g.locked[(h - 5, 0)]
    theirs = Active(1, 0, h - 8, 6)
    g.others_piece[1] = theirs
    return theirs


async def test_coop_clear_shifts_a_piece_onto_the_stack():
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_COOPERATIVE, 0, 2)
        async with g.mu:
            h = g.h
            theirs = stack_under_a_piece(g)
            await seed_board(g)
            rows = g.completed_rows_shared()
            assert len(rows) == 4, f"completed rows: {rows}, want the bottom four"
            assert await g.collapse_rows(rows) == 4
            snap = await g.fetch_board()
            shifted = Active(theirs.pt, theirs.orient, theirs.row + 4, theirs.col)
            assert_piece_on_stream(snap, 1, shifted)
            own = set(shifted.cells())
            for at, (_, wc) in snap.items():
                assert not wc.a or at in own, f"stray active cell {at}: {wc}"
                assert not wc.o or (at[0] == h - 1 and at[1] != 0), f"settled cell {at} left by the clear: {wc}"
            for c in range(1, g.w):
                assert snap[(h - 1, c)][1].o, f"cell {(h - 1, c)}: the row that stays is not there"


async def test_gated_clear_shifts_a_piece_onto_the_stack():
    """Behind the gate too (a team's board, a crew's whose floor rises)."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        async with g.mu:
            theirs = stack_under_a_piece(g)
            await seed_board(g)
            await g.clear_rows(g.completed_rows_shared(), 0)
            assert g.lines == 4
            snap = await g.fetch_board()
            shifted = Active(theirs.pt, theirs.orient, theirs.row + 4, theirs.col)
            assert_piece_on_stream(snap, 1, shifted)
            own = set(shifted.cells())
            for at, (_, wc) in snap.items():
                assert not wc.a or at in own, f"stray active cell {at}: {wc}"


async def test_garbage_lifts_a_piece_into_anothers_cells():
    """The lifts of a raise cascade: ours, resting on the floor, rises into the cells the
    teammate's piece right above it leaves."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        g.holes = 1
        async with g.mu:
            h = g.h
            ours = Active(1, 0, h - 2, 4)    # resting on the floor
            theirs = Active(1, 0, h - 4, 4)  # right above it
            g.piece = ours
            g.others_piece[1] = theirs
            await seed_board(g)
            g.garbage_owed = 1
        await g.apply_owed_garbage()
        async with g.mu:
            assert g.txn_applied == 1, "the raise did not commit"
            snap = await g.fetch_board()
            assert_piece_on_stream(snap, 0, Active(ours.pt, ours.orient, ours.row - 1, ours.col))
            assert_piece_on_stream(snap, 1, Active(theirs.pt, theirs.orient, theirs.row - 1, theirs.col))
            assert sum(1 for _, wc in snap.values() if wc.a) == 8, "want the two pieces' 8 active cells"


async def test_own_raise_that_lifts_our_piece_leaves_no_stray():
    """The cells our piece leaves when our own raise lifts it are no longer ours: the
    raise's echo is folded by nobody, and the next write would sweep them as strays,
    the stack that had risen into them included."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        g.holes = 1
        settled = WireCell(o=True, t=3, pi=1)
        async with g.mu:
            p = Active(2, 0, g.h - 8, 3)
            g.piece = p
            low = max(r for r, _ in p.cells())
            for c in range(1, g.w):  # the stack, right under the piece
                g.locked[(low + 1, c)] = settled
            await seed_board(g)
            g.garbage_owed = 1
        await g.apply_owed_garbage()
        async with g.mu:
            lifted = Active(p.pt, p.orient, p.row - 1, p.col)
            assert g.piece == lifted, f"our piece: {g.piece}, want it lifted to {lifted}"
            assert g.stray_own_cells() == [], "stray cells of ours after our own raise"
            # The next write of the piece sweeps what it takes for strays.
            assert await g.publish_piece_move(Active(lifted.pt, lifted.orient, lifted.row, lifted.col + 1))
            snap = await g.fetch_board()
            for c in range(1, g.w):
                wc = snap[(low, c)][1] if (low, c) in snap else None
                assert wc == settled, f"the risen stack at {(low, c)} on the stream: {wc}"
