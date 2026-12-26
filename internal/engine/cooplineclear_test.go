package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

func lowestCellRow(p *game.Piece) int {
	low := -1
	for _, c := range p.Cells() {
		if c[0] > low {
			low = c[0]
		}
	}
	return low
}

// A clear shifts the other player's piece down with the stack: that player must keep it.
// Were its old cells vacated before the new ones arrive (orderedCellKeys), they would see a
// lock-in and spawn the next piece. Seed 5: a one-row I for both, so one clear is enough.
func TestCoopLineClearKeepsOtherPlayersPiece(t *testing.T) {
	gameID := "coop-lineclear-keep-game"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 2, Seed: 5})

	a := start(t, New(js, gameID, "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0))
	b := start(t, New(js, gameID, "p1", "", config.ModeCooperative, ModePlayer, 1, 0, 0))

	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().ActivePieceForPlayer(0) != nil &&
			b.Playfield().ActivePieceForPlayer(1) != nil
	}, "both first pieces to spawn")

	// b's I into the visible rows, well above the bottom.
	waitUntil(t, 3*time.Second, func() bool {
		p := b.Playfield().ActivePieceForPlayer(1)
		if p == nil {
			return false
		}
		if lowestCellRow(p) >= 9 {
			return true
		}
		b.MoveDown()
		return false
	}, "b's piece to descend into the visible area")

	idx0 := b.PieceIdx()

	pf := a.Playfield()
	width := pf.Width
	bottom := pf.Height - 1

	// a's I completes the bottom row.
	cells := make([]game.Cell, width)
	gap := map[int]bool{3: true, 4: true, 5: true, 6: true}
	for c := 0; c < width; c++ {
		if !gap[c] {
			cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
		}
	}
	publishCoopRowCells(t, js, gameID, bottom, cells)

	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, c := range a.Playfield().Rows[bottom].Cells {
			if c.Occupied {
				n++
			}
		}
		return n == width-len(gap)
	}, "pre-filled bottom row to apply")

	if a.Playfield().ActivePieceForPlayer(0) == nil {
		t.Fatal("player 0 has no active piece before hard drop")
	}

	a.HardDrop()

	waitUntil(t, 3*time.Second, func() bool {
		return a.Score() > 0 && len(game.CompletedRows(a.Playfield())) == 0
	}, "a's line clear to register")

	// Time for a wrong respawn to show.
	time.Sleep(300 * time.Millisecond)
	if got := b.PieceIdx(); got != idx0 {
		t.Fatalf("player 1 respawned on the other player's line clear: pieceIdx %d -> %d (want unchanged)", idx0, got)
	}
	if b.Playfield().ActivePieceForPlayer(1) == nil {
		t.Fatal("player 1's active piece was lost after the other player's line clear")
	}
}
