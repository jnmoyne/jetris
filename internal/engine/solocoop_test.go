package engine

import (
	"context"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// A crew of one's top-out finishes the game.
func TestSoloCoopTopOutFinishesGame(t *testing.T) {
	e, js, gameID := setupEngine(t) // a one-seat cooperative game
	ctx := context.Background()
	start(t, e)
	if got := e.Playfield().Width; got != config.StandardWidth {
		t.Fatalf("solo co-op board is %d columns, want %d", got, config.StandardWidth)
	}

	// Wall off the spawn rows, the first column open so they never complete, then hard-drop. Planted on
	// the local board, which the stream does not change.
	waitUntil(t, 5*time.Second, func() bool {
		p := e.Playfield().ActivePieceForPlayer(0)
		if p == nil {
			return false
		}
		if lowestCellRow(p) >= 8 {
			return true
		}
		e.MoveDown()
		return false
	}, "piece to descend below the spawn area")
	e.mu.Lock()
	for _, row := range []int{2, 3} {
		for c := 1; c < config.StandardWidth; c++ {
			e.playfield.Apply(row, c, game.Cell{Occupied: true, PieceType: game.PieceL}, 0)
		}
	}
	e.mu.Unlock()

	e.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return e.Mode() == ModeGameOver }, "the solo player to top out")
	waitUntil(t, 5*time.Second, func() bool {
		m, _, err := natspkg.FetchGameMeta(ctx, js, gameID)
		return err == nil && (m.Status == config.GameStatusFinished || m.Status == config.GameStatusArchived)
	}, "the game meta to move to finished")
	if e.Score() <= 0 {
		t.Fatalf("the solo run scored %d; the drops alone should have scored", e.Score())
	}
}
