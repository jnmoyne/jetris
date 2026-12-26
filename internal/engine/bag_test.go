package engine

import (
	"testing"

	"jetris/internal/config"
	"jetris/internal/rng"
)

// The bag rule (GameMeta.Bag): each engine must deal what rng deals for the same seed,
// set and kind.

func TestDoubleBagReachesEverySeat(t *testing.T) {
	a0, a1, b0 := startTeamsGame(t, true, config.BagDouble)
	for n, e := range []*Engine{a0, a1, b0} {
		if e.Bag() != config.BagDouble {
			t.Fatalf("engine %d: bag = %q, want the double bag", n, e.Bag())
		}
		if !e.SplitPieces() || len(ownSet(e)) == 0 {
			t.Fatalf("engine %d: no ration in a split game", n)
		}
		want := rng.NewBag(42, ownSet(e), config.BagDouble)
		idx := e.PieceIdx()
		next := e.NextPieces()
		if len(next) != config.MaxNextCount {
			t.Fatalf("engine %d: preview of %d, want %d", n, len(next), config.MaxNextCount)
		}
		for i, pt := range next {
			if w := want.Piece(idx + 1 + uint64(i)); pt != w {
				t.Errorf("engine %d: next[%d] = %v, want %v (the double bag of %v)", n, i, pt, w, ownSet(e))
			}
		}
	}
}

func TestNoBagReachesEverySeat(t *testing.T) {
	a0, a1, b0 := startTeamsGame(t, false, config.BagNone)
	want := rng.NewBag(42, nil, config.BagNone)
	for n, e := range []*Engine{a0, a1, b0} {
		if e.Bag() != config.BagNone {
			t.Fatalf("engine %d: bag = %q, want no bag", n, e.Bag())
		}
		if e.SplitPieces() {
			t.Fatalf("engine %d: split pieces in an unsplit game", n)
		}
		idx := e.PieceIdx()
		for i, pt := range e.NextPieces() {
			if w := want.Piece(idx + 1 + uint64(i)); pt != w {
				t.Errorf("engine %d: next[%d] = %v, want %v", n, i, pt, w)
			}
		}
	}
}

func TestOfflineBag(t *testing.T) {
	plain := Offline(OfflineGame{Mode: config.ModeCooperative, Seed: 42, Rules: config.GameRules{NextCount: config.MaxNextCount, Ghost: true}})
	if plain.Bag() != config.BagSingle {
		t.Fatalf("an unset bag reads as %q, want the 7-bag", plain.Bag())
	}
	double := Offline(OfflineGame{Mode: config.ModeCooperative, Seed: 42, Rules: config.GameRules{NextCount: config.MaxNextCount, Ghost: true, Bag: config.BagDouble}})
	if double.Bag() != config.BagDouble {
		t.Fatalf("bag = %q, want the double bag", double.Bag())
	}
	want := rng.NewBag(42, nil, config.BagDouble)
	for i, pt := range double.NextPieces() {
		if w := want.Piece(1 + uint64(i)); pt != w {
			t.Errorf("next[%d] = %v, want %v", i, pt, w)
		}
	}
}
