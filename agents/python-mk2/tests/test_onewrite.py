"""One write a cell: the fold of a transform's batch (wire.merge_cells)."""

from python_mk2.wire import CellUpd, WireCell, merge_cells


def test_merge_cells_one_write_a_cell():
    """In the order the cells first came; a write beats a vacate whichever came
    first."""
    piece, stack = WireCell(t=2, a=True, pi=1), WireCell(o=True, t=1)
    out = merge_cells([
        CellUpd((3, 3)),         # emptied by the settled cells' diff...
        CellUpd((5, 5), stack),
        CellUpd((3, 3), piece),  # ...and taken by the shifted piece
        CellUpd((4, 4), piece),  # taken by one piece...
        CellUpd((4, 4)),         # ...and vacated by the one that left it
    ])
    assert out == [CellUpd((3, 3), piece), CellUpd((5, 5), stack), CellUpd((4, 4), piece)]
