package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// Two players on one board: neither's piece may stay with more than four cells or with
// mixed types, as when a write from a stale snapshot covered the other's piece.
func TestCoopConcurrentPlayNoPieceCorruption(t *testing.T) {
	gameID := "coop-concurrency-game"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 2, Seed: 42})

	a := start(t, New(js, gameID, "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0))
	b := start(t, New(js, gameID, "p1", "", config.ModeCooperative, ModePlayer, 1, 0, 0))

	// Out of step, to race for the shared rows.
	stop := make(chan struct{})
	drive := func(e *Engine, left bool) {
		for {
			select {
			case <-stop:
				return
			default:
				if left {
					e.MoveLeft()
				} else {
					e.MoveRight()
				}
				e.MoveDown()
				time.Sleep(40 * time.Millisecond)
			}
		}
	}
	go drive(a, true)
	go drive(b, false)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				a.HardDrop()
				time.Sleep(210 * time.Millisecond)
				b.HardDrop()
				time.Sleep(210 * time.Millisecond)
			}
		}
	}()
	defer close(stop)

	// anomaly reports a player's active cells and whether their types are mixed.
	anomaly := func(pi int) (int, bool) {
		n := 0
		types := map[game.PieceType]int{}
		pf := a.Playfield()
		for r := range pf.Rows {
			for _, c := range pf.Rows[r].Cells {
				if c.Active && c.PlayerIdx == pi {
					n++
					types[c.PieceType]++
				}
			}
		}
		return n, len(types) > 1
	}

	deadline := time.Now().Add(9 * time.Second)
	for time.Now().Before(deadline) {
		for pi := 0; pi < 2; pi++ {
			n, mix := anomaly(pi)
			if n > 4 || mix {
				// A piece in mid-update settles; corruption stays.
				time.Sleep(300 * time.Millisecond)
				if n2, mix2 := anomaly(pi); n2 > 4 || mix2 {
					t.Fatalf("persistent corruption for player %d: activeCells=%d mixedTypes=%v", pi, n2, mix2)
				}
			}
		}
		if a.Mode() != ModePlayer && b.Mode() != ModePlayer {
			break // both topped out: enough contention
		}
		time.Sleep(20 * time.Millisecond)
	}
}
