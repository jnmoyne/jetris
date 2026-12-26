package main

import (
	"slices"
	"testing"
)

// Fair visibility (jetris-agent-guide.md §1): no difficulty plans on more
// pieces than the game's next_count reveals.
func TestLookaheadNeverExceedsGamePreview(t *testing.T) {
	const seed, pieceIdx = uint64(42), 7
	for _, d := range []string{"easy", "medium", "hard"} {
		tn := difficultyTuning(d)
		if tn.lookahead > maxNextCount {
			t.Errorf("%s asks for a %d-piece lookahead; no game reveals more than %d", d, tn.lookahead, maxNextCount)
		}
		for nextCount := 0; nextCount <= maxNextCount; nextCount++ {
			got := revealedPieces(seed, nil, bagSingle, pieceIdx, nextCount, tn.lookahead)
			if want := min(nextCount, tn.lookahead); len(got) != want {
				t.Errorf("%s in a next_count %d game plans on %d upcoming pieces, want %d", d, nextCount, len(got), want)
			}
			// What it does see is the seat's own sequence, in play order.
			for i, pt := range got {
				if exp := pieceAtBag(seed, nil, bagSingle, pieceIdx+1+i); pt != exp {
					t.Errorf("%s next_count %d: upcoming[%d] = %d, want sequence piece %d (%d)", d, nextCount, i, pt, pieceIdx+1+i, exp)
				}
			}
		}
	}
	// No preview, or a meta without the field: no lookahead at ANY difficulty.
	if got := revealedPieces(seed, nil, bagSingle, pieceIdx, 0, maxNextCount); len(got) != 0 {
		t.Errorf("next_count 0 (or absent) with the deepest lookahead: planned on %d upcoming pieces, want none", len(got))
	}
	// A nonsense count reveals no more than the difficulty allows, a negative
	// one nothing.
	if got := revealedPieces(seed, nil, bagSingle, pieceIdx, 99, maxNextCount); len(got) != maxNextCount {
		t.Errorf("next_count 99: planned on %d upcoming pieces, want %d", len(got), maxNextCount)
	}
	if got := revealedPieces(seed, nil, bagSingle, pieceIdx, -1, maxNextCount); len(got) != 0 {
		t.Errorf("next_count -1: planned on %d upcoming pieces, want none", len(got))
	}
}

// A seat playing a ration (split_pieces) is shown only types it holds.
func TestSplitPiecesPreview(t *testing.T) {
	const seed = uint64(42)
	sets := pieceSets(seed, 3)
	for slot, ration := range sets {
		if len(ration) == 0 {
			t.Fatalf("slot %d was dealt nothing", slot)
		}
		got := revealedPieces(seed, ration, bagSingle, 7, maxNextCount, maxNextCount)
		if len(got) != maxNextCount {
			t.Fatalf("slot %d: %d upcoming pieces, want %d", slot, len(got), maxNextCount)
		}
		for i, pt := range got {
			if !slices.Contains(ration, pt) {
				t.Errorf("slot %d: upcoming[%d] = %d, not in its ration %v", slot, i, pt, ration)
			}
			if exp := pieceAtBag(seed, ration, bagSingle, 7+1+i); pt != exp {
				t.Errorf("slot %d: upcoming[%d] = %d, want %d", slot, i, pt, exp)
			}
		}
	}
}
