package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// The piece split (GameMeta.SplitPieces): every seat of a team draws from its own ration only.

// startSplitTeamsGame starts a 2v2 teams game with the split on or off: team A's two engines, and
// team B's slot 0.
func startSplitTeamsGame(t *testing.T, split bool) (a0, a1, b0 *Engine) {
	t.Helper()
	return startTeamsGame(t, split, config.BagSingle)
}

// startTeamsGame also takes the bag rule.
func startTeamsGame(t *testing.T, split bool, bag config.Bag) (a0, a1, b0 *Engine) {
	t.Helper()
	gameID := "split-pieces-test-game"
	js := newGame(t, gameID, config.GameMeta{
		Mode: config.ModeTeams, PlayerCount: 4, TeamSize: 2,
		NextCount: config.MaxNextCount, SplitPieces: split, Bag: bag, Seed: 42,
	})
	for i, e := range []struct {
		id            string
		idx, tm, slot int
	}{{"a0", 0, 0, 0}, {"a1", 1, 0, 1}, {"b0", 2, 1, 0}} {
		eng := start(t, New(js, gameID, e.id, "", config.ModeTeams, ModePlayer, e.idx, e.tm, e.slot))
		switch i {
		case 0:
			a0 = eng
		case 1:
			a1 = eng
		default:
			b0 = eng
		}
	}
	waitUntil(t, 5*time.Second, func() bool {
		return a0.Playfield().ActivePieceForPlayer(0) != nil &&
			a1.Playfield().ActivePieceForPlayer(1) != nil &&
			b0.Playfield().ActivePieceForPlayer(2) != nil
	}, "every seat's first piece to spawn")
	return a0, a1, b0
}

// The two rations are the seven types, and the other team's matching slot has the same hand.
func TestSplitPiecesDealsTheWholeBag(t *testing.T) {
	a0, a1, b0 := startSplitTeamsGame(t, true)

	for _, e := range []*Engine{a0, a1, b0} {
		if !e.SplitPieces() {
			t.Fatalf("%s: the game splits its pieces but the engine does not", e.PlayerID())
		}
		if len(ownSet(e)) == 0 {
			t.Fatalf("%s was dealt no pieces", e.PlayerID())
		}
	}
	seen := map[game.PieceType]bool{}
	for _, pt := range append(append([]game.PieceType{}, ownSet(a0)...), ownSet(a1)...) {
		seen[pt] = true
	}
	if len(seen) != 7 {
		t.Errorf("team A holds %d piece types between them (%v + %v), want all 7",
			len(seen), ownSet(a0), ownSet(a1))
	}
	if got, want := ownSet(b0), ownSet(a0); len(got) != len(want) {
		t.Fatalf("team B slot 0 holds %v, team A slot 0 holds %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("team B slot 0 holds %v, team A slot 0 holds %v", got, want)
			}
		}
	}
	if got := a0.PieceSetForSlot(1); len(got) != len(ownSet(a1)) {
		t.Errorf("slot 1's ration read from a0 = %v, want %v", got, ownSet(a1))
	}
	if got := a0.PieceSetForSlot(2); got != nil {
		t.Errorf("a slot past the team = %v, want nothing", got)
	}
}

func TestSplitPiecesSequenceStaysInRation(t *testing.T) {
	a0, a1, _ := startSplitTeamsGame(t, true)

	for idx, e := range map[int]*Engine{0: a0, 1: a1} {
		ration := ownSet(e)
		in := func(pt game.PieceType) bool {
			for _, r := range ration {
				if r == pt {
					return true
				}
			}
			return false
		}
		p := e.Playfield().ActivePieceForPlayer(idx)
		if p == nil {
			t.Fatalf("%s has no piece", e.PlayerID())
		}
		if !in(p.Type) {
			t.Errorf("%s spawned %v, not in its ration %v", e.PlayerID(), p.Type, ration)
		}
		next := e.NextPieces()
		if len(next) != config.MaxNextCount {
			t.Fatalf("%s previews %d pieces, want %d", e.PlayerID(), len(next), config.MaxNextCount)
		}
		for i, pt := range next {
			if !in(pt) {
				t.Errorf("%s previews %v at %d, not in its ration %v", e.PlayerID(), pt, i, ration)
			}
		}
	}
}

func TestNoSplitKeepsTheFullBag(t *testing.T) {
	a0, a1, b0 := startSplitTeamsGame(t, false)
	for _, e := range []*Engine{a0, a1, b0} {
		if e.SplitPieces() {
			t.Errorf("%s split its pieces in a game that does not", e.PlayerID())
		}
		if got := ownSet(e); got != nil {
			t.Errorf("%s holds a ration (%v) in a game that does not split", e.PlayerID(), got)
		}
	}
	if a := a0.NextPieces(); len(a) > 0 {
		for i, pt := range a {
			if b := a1.NextPieces(); pt != b[i] {
				t.Errorf("teammates preview different pieces at %d: %v vs %v", i, pt, b[i])
			}
		}
	}
}

// ownSet is e's own ration.
func ownSet(e *Engine) []game.PieceType { return e.PieceSetForSlot(e.seatSlot()) }
