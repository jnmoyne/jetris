from python_mk2.difficulty import MAX_NEXT_COUNT, difficulty_tuning
from python_mk2.planner import revealed_pieces
from python_mk2.rng import BAG_SINGLE, piece_at_bag, piece_sets


def test_lookahead_never_exceeds_game_preview():
    # Fair visibility (jetris-agent-guide.md §1): the lookahead is the pieces the GAME
    # reveals, whatever the difficulty, a meta without next_count (0) included.
    seed, piece_idx = 42, 7
    for d in ("easy", "medium", "hard"):
        tn = difficulty_tuning(d)
        assert tn.lookahead <= MAX_NEXT_COUNT, d
        for next_count in range(MAX_NEXT_COUNT + 1):
            got = revealed_pieces(seed, [], BAG_SINGLE, piece_idx, next_count, tn.lookahead)
            assert len(got) == min(next_count, tn.lookahead), (d, next_count)
            # The seat's own sequence, in play order.
            assert got == [piece_at_bag(seed, [], BAG_SINGLE, piece_idx + 1 + i) for i in range(len(got))], (d, next_count)
    # No preview, no lookahead.
    assert revealed_pieces(seed, [], BAG_SINGLE, piece_idx, 0, MAX_NEXT_COUNT) == []
    # Nonsense from a foreign host.
    assert len(revealed_pieces(seed, [], BAG_SINGLE, piece_idx, 99, MAX_NEXT_COUNT)) == MAX_NEXT_COUNT
    assert revealed_pieces(seed, [], BAG_SINGLE, piece_idx, -1, MAX_NEXT_COUNT) == []


def test_split_pieces_preview():
    # A seat playing a RATION (split_pieces) is shown its own sequence's pieces, never a
    # teammate's.
    seed = 42
    for slot, ration in enumerate(piece_sets(seed, 3)):
        assert ration, f"slot {slot} was dealt nothing"
        got = revealed_pieces(seed, ration, BAG_SINGLE, 7, MAX_NEXT_COUNT, MAX_NEXT_COUNT)
        assert len(got) == MAX_NEXT_COUNT
        for i, pt in enumerate(got):
            assert pt in ration, (slot, i)
            assert pt == piece_at_bag(seed, ration, BAG_SINGLE, 7 + 1 + i), (slot, i)
