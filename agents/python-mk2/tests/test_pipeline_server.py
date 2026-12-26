"""The batch pipeline, on a live server."""

import pytest
from conftest import needs_server
from server_helpers import ServerEnv, assert_converged

from python_mk2 import jsx
from python_mk2.consts import MODE_COOPERATIVE, PUB_OPTIMISTIC
from python_mk2.path import Active
from python_mk2.wire import CellUpd, active_cell

pytestmark = needs_server


@pytest.mark.parametrize("board", ["competitive", "shared"])
async def test_pipelined_moves(board):
    """Moves that never await their acks, on a board of our own (no expectations) and a
    shared one (predicted ones), settle on exactly the final position and the actual
    sequences."""
    async with ServerEnv() as env:
        g = await env.pipeline_test_game(PUB_OPTIMISTIC)
        if board == "shared":
            g.mode = MODE_COOPERATIVE
        async with g.mu:
            p = Active(2, 0, 2, g.spawn_c)
            await g.publish_batch([CellUpd(c, active_cell(p, g.idx)) for c in p.cells()], True)
            g.piece = p

            # Rotate, three shifts, two gravity rows.
            steps = [
                Active(p.pt, 1, p.row, p.col),
                Active(p.pt, 1, p.row, p.col + 1),
                Active(p.pt, 1, p.row, p.col + 2),
                Active(p.pt, 1, p.row, p.col + 3),
                Active(p.pt, 1, p.row + 1, p.col + 3),
                Active(p.pt, 1, p.row + 2, p.col + 3),
            ]
            for to in steps:
                assert await g.publish_piece_move(to), f"pipelined move to {to} reported failure"
            assert not await g.settle_pipeline(), "uncontended pipeline should settle without a repair"
            assert g.piece == steps[-1]
            assert g.inflight == 0 and not g.inflight_cells and not g.inflight_seq
            await assert_converged(g)


async def test_pipeline_repair():
    """A batch lost with more pipelined behind it: the settle brings the board back to
    one consistent piece, the stream's."""
    async with ServerEnv() as env:
        g = await env.pipeline_test_game(PUB_OPTIMISTIC)
        async with g.mu:
            p = Active(1, 0, 2, g.spawn_c)  # an O
            await g.publish_batch([CellUpd(c, active_cell(p, g.idx)) for c in p.cells()], True)
            g.piece = p

            # Rewrite the cell the first down-move goes to: its expectation (0) loses its CAS.
            sab = (p.row + 2, p.col)  # the O is on rows p.row and p.row+1
            await jsx.js_publish(env.nc, g.cell_subject(sab), b'{"o":true,"t":3}')

            # The first is lost, and the two behind it with it. A move that returns False has
            # seen the break and run the settle and repair itself.
            repaired = False
            for i in range(1, 4):
                if not await g.publish_piece_move(Active(p.pt, p.orient, p.row + i, p.col)):
                    repaired = True
                    break
            if await g.settle_pipeline():
                repaired = True
            assert repaired, "a lost pipelined batch must trigger a repair"
            assert not g.pipe_broken, "pipeline still marked broken after settle"
            assert g.piece is not None, "repair lost the piece entirely"
            assert g.st.cas_losses == 1, "the loss itself flashes, the poisoned tail does not"
            await assert_converged(g)
