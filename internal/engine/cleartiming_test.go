package engine

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
)

// publishCoopRowCells writes the non-empty cells of a row of the crew's board.
func publishCoopRowCells(t *testing.T, js jetstream.JetStream, gameID string, row int, cells []game.Cell) {
	t.Helper()
	ctx := context.Background()
	for col, c := range cells {
		if c == (game.Cell{}) {
			continue
		}
		data, err := c.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, row, col), data); err != nil {
			t.Fatal(err)
		}
	}
}

// A line completed by a hard drop is cleared at that drop, not at the next lock: the
// landing cells must be delivered before the vacates (orderedCellKeys). Two seats: a crew
// of one locks on its local board.
func TestCoopHardDropClearsCompletingLineImmediately(t *testing.T) {
	e, js, gameID := setupEngineSeats(t, 2) // seed 42: a T first
	start(t, e)

	waitUntil(t, 3*time.Second, func() bool {
		return e.Playfield().ActivePieceForPlayer(0) != nil
	}, "first piece to spawn")

	pf := e.Playfield()
	width := pf.Width
	bottom := pf.Height - 1

	// The T's bottom cells land on columns 3-5.
	gap := map[int]bool{3: true, 4: true, 5: true}
	cells := make([]game.Cell, width)
	for c := 0; c < width; c++ {
		if !gap[c] {
			cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
		}
	}
	publishCoopRowCells(t, js, gameID, bottom, cells)

	waitUntil(t, 3*time.Second, func() bool {
		r := e.Playfield().Rows[bottom]
		filled := 0
		for _, c := range r.Cells {
			if c.Occupied {
				filled++
			}
		}
		return filled == width-len(gap)
	}, "pre-filled bottom row to apply")

	if e.Playfield().ActivePieceForPlayer(0) == nil {
		t.Fatal("no active piece before hard drop")
	}

	e.HardDrop()

	waitUntil(t, 2*time.Second, func() bool {
		return len(game.CompletedRows(e.Playfield())) == 0 && e.Score() > 0
	}, "completing line to clear at the hard drop")
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
