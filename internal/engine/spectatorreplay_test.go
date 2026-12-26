package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// A spectator who joins mid-game replays the whole stream, overwritten cells included, and ends on
// the live board.
func TestSpectatorReplaysFullHistory(t *testing.T) {
	const gameID = "spectator-replay"
	player, js := setupCompetitiveEngine(t, gameID)
	ctx := context.Background()

	// The replay needs the full history: no per-subject cap.
	stream, err := js.Stream(ctx, config.GameStream(gameID))
	if err != nil {
		t.Fatal(err)
	}
	if got := stream.CachedInfo().Config.MaxMsgsPerSubject; got > 0 {
		t.Fatalf("game stream MaxMsgsPerSubject = %d, want unlimited", got)
	}

	// How the spectator discovers p1.
	if _, err := js.Publish(ctx, config.RosterSubject(gameID, "p1"), []byte(`{"player_id":"p1"}`)); err != nil {
		t.Fatal(err)
	}

	start(t, player)
	waitUntil(t, 3*time.Second, func() bool {
		return player.Playfield().ActivePieceForPlayer(0) != nil
	}, "first piece to spawn")

	// Cells written, then vacated: a snapshot would not have them.
	player.MoveDown()
	player.MoveDown()
	player.MoveLeft()
	player.HardDrop()

	// Locked cells never move, so the spectator must have them all.
	var locked map[game.CellPos]game.Cell
	waitUntil(t, 3*time.Second, func() bool {
		locked = lockedCells(player.Playfield())
		return len(locked) > 0
	}, "hard drop to lock")

	// A subject delivered more than once proves a replay: a snapshot has one message each.
	spec := New(js, gameID, "spec", "", config.ModeCompetitive, ModeSpectator, 0, 0, 0)
	var mu sync.Mutex
	perSubject := make(map[string]int)
	cellPrefix := "jetris.game." + gameID + ".player.p1.playfield.cell."
	spec.OnStreamMsg = func(_ time.Time, subject string, _ []byte, _ string) {
		if !strings.HasPrefix(subject, cellPrefix) {
			return
		}
		mu.Lock()
		perSubject[subject]++
		mu.Unlock()
	}
	start(t, spec)

	waitUntil(t, 5*time.Second, func() bool {
		mu.Lock()
		replayed := false
		for _, n := range perSubject {
			if n > 1 {
				replayed = true
				break
			}
		}
		mu.Unlock()
		if !replayed {
			return false
		}
		pf, ok := spec.OpponentSnapshots()["p1"]
		if !ok {
			return false
		}
		for pos, want := range locked {
			got := pf.Rows[pos.Row].Cells[pos.Col]
			if !got.Occupied || got.Active || got.PieceType != want.PieceType {
				return false
			}
		}
		return true
	}, "spectator to replay history and converge on the locked cells")
}

// lockedCells returns the board's settled cells.
func lockedCells(pf *game.Playfield) map[game.CellPos]game.Cell {
	out := make(map[game.CellPos]game.Cell)
	for r := range pf.Rows {
		for c, cell := range pf.Rows[r].Cells {
			if cell.Occupied && !cell.Active {
				out[game.CellPos{Row: r, Col: c}] = cell
			}
		}
	}
	return out
}
