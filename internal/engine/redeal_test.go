package engine

import (
	"slices"
	"testing"

	"jetris/internal/config"
	"jetris/internal/game"
	"jetris/internal/rng"
)

// startSplitCoopGame starts a three-seat cooperative game with the pieces split.
func startSplitCoopGame(t *testing.T) []*Engine {
	t.Helper()
	gameID := "split-coop-test-game"
	js := newGame(t, gameID, config.GameMeta{
		Mode: config.ModeCooperative, PlayerCount: 3, NextCount: config.MaxNextCount,
		SplitPieces: true, ExtraColumns: 4, Seed: 42,
	})
	var engines []*Engine
	for i := 0; i < 3; i++ {
		e := start(t, New(js, gameID, "p"+string(rune('0'+i)), "", config.ModeCooperative, ModePlayer, i, 0, 0))
		engines = append(engines, e)
	}
	return engines
}

// Every seat has a ration of its own, the same one every other seat computes for it, and together
// they are the seven types.
func TestCoopSplitPiecesDealsTheWholeBag(t *testing.T) {
	engines := startSplitCoopGame(t)
	want := rng.PieceSets(42, 3)
	seen := map[game.PieceType]bool{}
	for i, e := range engines {
		if !e.SplitPieces() {
			t.Fatalf("seat %d: the game splits its pieces but the engine does not", i)
		}
		if got := ownSet(e); !slices.Equal(got, want[i]) {
			t.Errorf("seat %d holds %v, want %v", i, got, want[i])
		}
		for _, pt := range ownSet(e) {
			seen[pt] = true
		}
		for _, pt := range e.NextPieces() {
			if !slices.Contains(ownSet(e), pt) {
				t.Errorf("seat %d previews %v, outside its ration %v", i, pt, ownSet(e))
			}
		}
		if got := e.PieceSetForSlot(2); !slices.Equal(got, want[2]) {
			t.Errorf("seat %d reads seat 2's ration as %v, want %v", i, got, want[2])
		}
	}
	if len(seen) != 7 {
		t.Errorf("the crew holds %d piece types between them, want all 7", len(seen))
	}
}

// With seat 1 gone the two others hold the two-way deal by rank, at the same piece index; the
// full roster restores the first deal.
func TestRedealAmongPresentSeats(t *testing.T) {
	engines := startSplitCoopGame(t)
	e := engines[2]
	full := rng.PieceSets(42, 3)
	two := rng.PieceSets(42, 2)

	e.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}, {PlayerID: "p2", Seat: 2}})
	if got := ownSet(e); !slices.Equal(got, two[1]) {
		t.Fatalf("after the re-deal seat 2 holds %v, want the second of the two-way deal %v", got, two[1])
	}
	if got := e.PieceSetForSlot(0); !slices.Equal(got, two[0]) {
		t.Errorf("seat 0's ration = %v, want %v", got, two[0])
	}
	if got := e.PieceSetForSlot(1); got != nil {
		t.Errorf("the absent seat 1 holds %v, want nothing", got)
	}
	for _, pt := range e.NextPieces() {
		if !slices.Contains(two[1], pt) {
			t.Errorf("seat 2 previews %v, outside its new ration %v", pt, two[1])
		}
	}
	before := e.seqNow()
	e.SetRoster([]Seat{{PlayerID: "p2", Seat: 2}, {PlayerID: "p0", Seat: 0}})
	if e.seqNow() != before {
		t.Error("the same roster, in another order, re-dealt the sequence")
	}
	e.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}, {PlayerID: "p1", Seat: 1}, {PlayerID: "p2", Seat: 2}})
	if got := ownSet(e); !slices.Equal(got, full[2]) {
		t.Errorf("the full roster back: seat 2 holds %v, want the creation deal's %v", got, full[2])
	}
	// A game that does not split ignores the roster.
	plain := New(nil, "g", "me", "", config.ModeCooperative, ModePlayer, 0, 0, 0)
	plain.SetRoster([]Seat{{PlayerID: "me", Seat: 0}})
	if plain.SplitPieces() || ownSet(plain) != nil {
		t.Error("a game without the split dealt rations")
	}
}
