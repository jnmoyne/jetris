"""The shared board's CAS lock, on a live server."""

from conftest import needs_server
from server_helpers import ServerEnv, assert_converged, publish_cell

from python_mk2 import jsx
from python_mk2.consts import MODE_COOPERATIVE, MODE_TEAMS
from python_mk2.path import Active
from python_mk2.wire import WireCell

pytestmark = needs_server


async def test_lock_retries_after_a_lost_cas():
    """A landing cell rewritten behind our back costs one CAS loss and a refetch."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_COOPERATIVE, 0, 2)
        async with g.mu:
            _, placed, topped = await g.spawn()
            assert placed and not topped
            p = g.piece
            dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)
            dest_cells = dest.cells()
            # A peer wrote, and emptied, a landing cell: our expectation for it is stale.
            await publish_cell(g, dest_cells[0], WireCell(o=True, t=1, pi=1))
            await publish_cell(g, dest_cells[0], None)
            assert await g.lock_piece(dest), "the lock was dropped"
            assert (g.st.cas_losses, g.st.lock_retries, g.st.locks_dropped) == (1, 1, 0)
            assert g.piece is None and g.piece_idx == 1
            for c in dest_cells:
                assert c in g.locked and g.locked[c].o, f"landing cell {c} not settled locally"
            await assert_converged(g)


async def test_lock_dropped_under_a_peers_piece():
    """With a crewmate's piece in its landing the lock is dropped: ours stays active,
    theirs untouched."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_COOPERATIVE, 0, 2)
        async with g.mu:
            _, placed, topped = await g.spawn()
            assert placed and not topped
            p = g.piece
            dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)
            dest_cells = dest.cells()
            theirs = Active(4, 1, dest.row - 1, dest.col)
            await publish_cell(g, dest_cells[0],
                               WireCell(t=theirs.pt, a=True, r=theirs.orient, ar=theirs.row, ac=theirs.col, pi=1))
            assert not await g.lock_piece(dest), "locked over a crewmate's piece"
            assert g.piece == p, "our piece should stand where it was"
            assert g.st.locks_dropped == 1
            assert g.others_act.get(dest_cells[0]) == 1, "the peer's cell is not in our view"
            snap = await g.fetch_board()
            for c in p.cells():
                wc = snap[c][1]
                assert wc.a and wc.pi == 0, f"our cell {c} on the stream: {wc}"
            for at, (_, wc) in snap.items():
                assert not wc.o, f"a settled cell at {at}: {wc}"


async def test_lock_dropped_when_its_footing_went():
    """A crewmate's clear took the cells the landing stood on: its own cells are as
    empty as they were, and the piece would settle in the air."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_COOPERATIVE, 0, 2)
        async with g.mu:
            _, placed, topped = await g.spawn()
            assert placed and not topped
            p = g.piece
            # A stack four rows high under the piece's columns.
            h = g.h
            settled = WireCell(o=True, t=1, pi=1)
            cols = sorted({c for _, c in p.cells()})
            for r in range(h - 4, h):
                for c in cols:
                    g.seqs[(r, c)] = await publish_cell(g, (r, c), settled)
                    g.locked[(r, c)] = settled
            dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)
            dest_cells = dest.cells()
            assert g.rests(dest_cells) and dest.row < h - 2, f"the landing {dest} does not stand on the stack"
            # Behind our back a crewmate's clear takes the four rows.
            for r in range(h - 4, h):
                for c in cols:
                    await publish_cell(g, (r, c), None)
            assert not await g.lock_piece(dest), "locked in the air over rows a clear had taken"
            assert g.piece == p, "our piece should stand where it was"
            assert g.st.locks_dropped == 1
            for at, (_, wc) in (await g.fetch_board()).items():
                assert not wc.o, f"a settled cell at {at}: {wc}"


async def test_lock_keeps_its_footing():
    """The footing is written again as it is."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_COOPERATIVE, 0, 2)
        async with g.mu:
            _, placed, topped = await g.spawn()
            assert placed and not topped
            p = g.piece
            h = g.h
            settled = WireCell(o=True, t=3, pi=1)
            for c in sorted({c for _, c in p.cells()}):
                g.seqs[(h - 1, c)] = await publish_cell(g, (h - 1, c), settled)
                g.locked[(h - 1, c)] = settled
            dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)
            foot = g.footing(dest.cells())
            assert foot is not None and g.locked[foot] == settled
            assert await g.lock_piece(dest), "the lock was dropped"
            assert g.st.lock_retries == 0
            assert g.locked[foot] == settled
            await assert_converged(g)


async def test_team_clear_meets_a_lock_it_did_not_see():
    """A team's collapse made without a teammate's fresh lock on the row it clears must
    not commit: the gate knows nothing of a lock, but the footing the lock rewrote has
    moved the sequence the collapse asserts. Made again with the piece in it, it does
    not leave the piece in the air."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        async with g.mu:
            h = g.h
            settled = WireCell(o=True, t=1)
            for c in range(g.w):
                g.seqs[(h - 1, c)] = await publish_cell(g, (h - 1, c), settled)
                g.locked[(h - 1, c)] = settled
            # The teammate's O, locked on the row behind our back: its cells, and its footing
            # written again.
            theirs = WireCell(o=True, t=4, pi=1)
            dest = [(h - 3, 1), (h - 3, 2), (h - 2, 1), (h - 2, 2)]
            for at in dest:
                await publish_cell(g, at, theirs)
            await publish_cell(g, (h - 1, 1), settled)

            await g.clear_rows([h - 1], 0)

            assert g.lines == 1, "the row was not cleared"
            snap = await g.fetch_board()
            for r, c in dest:
                wc = snap[(r + 1, c)][1]
                assert wc.o and wc.pi == 1, f"the teammate's cell {(r, c)} did not come down with the stack: {wc}"
            for at, (_, wc) in snap.items():
                assert not (wc.o and at[0] < h - 2), f"a settled cell at {at}: the piece hangs in the air"
            await assert_converged(g)


async def test_lock_dropped_when_the_stack_rose_into_its_landing():
    """A teammate's raise brought the stack up into the landing. The footing reads as it
    did (its image rose into its place, and a raise writes only what changes): the
    landing's own cells turn the lock away, and the look at the refetched board keeps
    the retry from writing through them."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        async with g.mu:
            _, placed, topped = await g.spawn()
            assert placed and not topped
            p = g.piece
            h = g.h
            # Two rows of like cells under the piece's columns.
            settled = WireCell(o=True, t=3, pi=1)
            for r in (h - 2, h - 1):
                for c in sorted({c for _, c in p.cells()}):
                    g.seqs[(r, c)] = await publish_cell(g, (r, c), settled)
                    g.locked[(r, c)] = settled
            dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)
            foot = g.footing(dest.cells())
            assert foot is not None, "the landing has no footing"
            # Behind our back the stack comes up a row; the like cells are not written.
            risen = [c for c in dest.cells() if c[0] == foot[0] - 1]
            for c in risen:
                await publish_cell(g, c, settled)
            assert not await g.lock_piece(dest), "locked through the stack that rose into the landing"
            assert g.piece == p, "our piece should stand where it was"
            assert g.st.locks_dropped == 1
            snap = await g.fetch_board()
            for c in risen:
                assert snap[c][1] == settled, f"the risen cell {c} on the stream: {snap[c][1]}"
            for c in p.cells():
                wc = snap[c][1]
                assert wc.a and wc.pi == 0, f"our cell {c} on the stream: {wc}"


async def test_lock_dropped_when_a_transform_moved_the_piece():
    """A crewmate's collapse carried our piece down with the stack: a lock made again
    where it was decided would settle a copy of the piece beside it."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_COOPERATIVE, 0, 2)
        async with g.mu:
            _, placed, topped = await g.spawn()
            assert placed and not topped
            p = g.piece
            dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)
            # The collapse, behind our back: our piece two rows down.
            moved = Active(p.pt, p.orient, p.row + 2, p.col)
            pl = WireCell(t=moved.pt, a=True, r=moved.orient, ar=moved.row, ac=moved.col)
            for c in moved.cells():
                await publish_cell(g, c, pl)
            for c in p.cells():
                if c not in moved.cells():
                    await publish_cell(g, c, None)
            assert not await g.lock_piece(dest), "locked where the piece no longer is"
            assert g.piece == moved, "our piece should be where the collapse left it"
            assert g.st.locks_dropped == 1
            for at, (_, wc) in (await g.fetch_board()).items():
                assert not wc.o, f"a settled cell at {at}: {wc}"


async def gated_lock_landing(g):
    """Spawn our piece on a team's board over one settled row; returns the piece and its
    landing."""
    _, placed, topped = await g.spawn()
    assert placed and not topped
    p = g.piece
    h = g.h
    settled = WireCell(o=True, t=3, pi=1)
    for c in sorted({c for _, c in p.cells()}):
        g.seqs[(h - 1, c)] = await publish_cell(g, (h - 1, c), settled)
        g.locked[(h - 1, c)] = settled
    dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)
    assert g.footing(dest.cells()) is not None, "the landing has no footing"
    return p, dest


async def test_lock_asserts_no_transform_since_its_landing():
    """The lock asserts the txn register at the sequence we hold: a transform may change
    none of the cells the lock names, and yet put something in the piece's way down.
    Here one commits behind our back and touches no cell at all."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        async with g.mu:
            p, dest = await gated_lock_landing(g)
            await jsx.js_publish(g.a.nc, g.txn_subject(), b'{"applied":0,"op":"shrink","by":1}')
            assert not await g.lock_piece(dest), "locked behind a transform the landing was not decided on"
            assert g.piece == p, "our piece should stand where it was"
            assert g.st.locks_dropped == 1
            for at, (_, wc) in (await g.fetch_board()).items():
                assert not (wc.o and wc.pi == 0), f"a settled cell of ours at {at}: {wc}"
            # The register is ours again: the same lock lands.
            assert await g.lock_piece(Active(p.pt, p.orient, g.drop_row_shared(p), p.col)), "the lock, decided again, was dropped"
            await assert_converged(g)


async def test_lock_waits_for_a_transform_to_arrive_whole():
    """No lock is decided on a view that holds a teammate's transform in part."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        async with g.mu:
            p, dest = await gated_lock_landing(g)
            g.note_transform_batch(True, "a-batch", False)  # the register: the batch is open
            assert g.transform_in_part()
            assert not await g.lock_piece(dest), "locked on a view that held a transform in part"
            assert g.piece == p, "our piece should stand where it was"
            g.note_transform_batch(False, "another", True)  # another batch's end
            g.note_transform_batch(False, "a-batch", False)
            assert g.transform_in_part(), "the transform closed before its last message"
            g.note_transform_batch(False, "a-batch", True)  # its last message
            assert not g.transform_in_part(), "the transform is still open after its last message"
            g.note_transform_batch(True, "alone", True)  # a register alone in its batch
            assert not g.transform_in_part()
            assert await g.lock_piece(dest), "the lock was dropped on a whole view"
            await assert_converged(g)


async def test_lock_not_made_into_the_stack_our_own_raise_brought_up():
    """The turn can let go of the board between the landing and its lock, and a raise WE
    apply meanwhile gives us every sequence the lock asserts: only the look at our own
    view keeps the piece out of the rows that came up."""
    async with ServerEnv() as env:
        g = await env.shared_test_game(MODE_TEAMS, 0, 2)
        g.holes = 1
        async with g.mu:
            _, placed, topped = await g.spawn()
            assert placed and not topped
            p = g.piece
            dest = Active(p.pt, p.orient, g.drop_row_shared(p), p.col)  # on the floor
            g.garbage_owed = 2
        await g.apply_owed_garbage()  # two rows come up, into the landing
        async with g.mu:
            assert g.txn_applied == 2, "the raise did not commit"
            assert not await g.lock_piece(dest), "locked into the rows our own raise brought up"
            assert g.piece == p, f"our piece: {g.piece}, want it standing at {p}"
            snap = await g.fetch_board()
            for c in dest.cells():
                wc = snap[c][1] if c in snap else None
                assert wc is None or not wc.o or wc.g, f"the landing's cell {c} on the stream: {wc}"
            for c in p.cells():
                wc = snap[c][1] if c in snap else None
                assert wc is not None and wc.a and wc.pi == 0, f"our cell {c} on the stream: {wc}"
