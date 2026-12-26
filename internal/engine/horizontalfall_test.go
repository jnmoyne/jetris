package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// A one-row piece keeps an active cell through every fall (orderedCellKeys): without one its
// owner would see a lock-in.
func TestCoopHorizontalIFallsWithoutSpuriousLock(t *testing.T) {
	gameID := "hfall-game"
	// seed 5: an I first
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 2, Seed: 5})

	a := start(t, New(js, gameID, "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0))
	b := start(t, New(js, gameID, "p1", "", config.ModeCooperative, ModePlayer, 1, 0, 0))

	var spawnRow int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p := a.Playfield().ActivePieceForPlayer(0); p != nil {
			if p.Type != game.PieceI {
				t.Fatalf("expected first piece to be I (seed 5), got %d", p.Type)
			}
			spawnRow = p.Row
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	time.Sleep(1500 * time.Millisecond)

	if a.PieceIdx() != 0 || b.PieceIdx() != 0 {
		t.Fatalf("spurious lock-in: pieceIdx advanced with no input (p0=%d p1=%d)", a.PieceIdx(), b.PieceIdx())
	}
	p := a.Playfield().ActivePieceForPlayer(0)
	if p == nil {
		t.Fatal("I piece disappeared without input")
	}
	if p.Type != game.PieceI {
		t.Fatalf("I changed type to %d without input", p.Type)
	}
	if p.Row <= spawnRow {
		t.Fatalf("I did not fall under gravity (spawnRow=%d nowRow=%d)", spawnRow, p.Row)
	}
}
