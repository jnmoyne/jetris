package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// vacateCoopRows empties the given rows of the crew's board on the stream,
// a cell at a time: what a crewmate's clear of them leaves, as far as the
// cells under a landing go.
func vacateCoopRows(t *testing.T, e *Engine, gameID string, rows []int, width int) {
	t.Helper()
	empty, _ := game.Cell{}.Marshal()
	for _, r := range rows {
		for c := 0; c < width; c++ {
			if _, err := e.js.Publish(context.Background(), config.CoopCellSubject(gameID, r, c), empty); err != nil {
				t.Error(err)
			}
		}
	}
}

// stackUnder fills the columns lo..hi of the board's four bottom rows and
// waits for the engine's replica to hold them.
func stackUnder(t *testing.T, e *Engine, gameID string, lo, hi int) []int {
	t.Helper()
	pf := e.Playfield()
	rows := []int{pf.Height - 4, pf.Height - 3, pf.Height - 2, pf.Height - 1}
	cells := make([]game.Cell, pf.Width)
	for c := lo; c <= hi; c++ {
		cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}
	}
	for _, r := range rows {
		publishCoopRowCells(t, e.js, gameID, r, cells)
	}
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, r := range rows {
			for _, c := range e.Playfield().Rows[r].Cells {
				if c.Occupied {
					n++
				}
			}
		}
		return n == 4*(hi-lo+1)
	}, "the stack to apply")
	return rows
}

// settledRows is the rows the board holds settled cells in.
func settledRows(pf *game.Playfield) map[int]int {
	out := map[int]int{}
	for r, row := range pf.Rows {
		for _, c := range row.Cells {
			if c.Occupied && !c.Active {
				out[r]++
			}
		}
	}
	return out
}

// TestHardDropFollowsAClearUnderIt: a hard drop whose landing was decided on
// a stack a crewmate's clear then took — between the decision and the
// publish — does not settle the piece in the air over where the stack was.
// The cells the lock writes are as empty after the clear as before it, so
// nothing about them turns the lock away: its footing does (the settled
// cell under the landing, asserted with the batch), and the drop is made
// again on the board as it is — the piece goes on down to the floor.
func TestHardDropFollowsAClearUnderIt(t *testing.T) {
	const gameID = "crew-lock-footing"
	_, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	pf := a.Playfield()
	bottom := pf.Height - 1
	waitUntil(t, 5*time.Second, func() bool { return a.Playfield().ActivePieceForPlayer(0) != nil }, "a's piece")
	rows := stackUnder(t, a, gameID, 0, pf.Width/2)
	idx0 := a.PieceIdx()

	var once sync.Once
	a.testHookBeforeLockPublish = func() {
		once.Do(func() { vacateCoopRows(t, a, gameID, rows, pf.Width) })
	}
	a.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return a.PieceIdx() > idx0 }, "a's piece to lock")
	waitUntil(t, 3*time.Second, func() bool {
		got := settledRows(a.Playfield())
		n := 0
		for _, k := range got {
			n += k
		}
		return n == 4
	}, "the board to hold the piece alone")
	for r := range settledRows(a.Playfield()) {
		if r < bottom-1 {
			t.Errorf("a settled cell in row %d: the piece locked in the air (the floor is row %d)", r, bottom)
		}
	}
}

// TestLockDelayFollowsAClearUnderIt: the same for the lock the lock delay
// makes where the piece rests — the rows it rests on taken between the
// decision and the publish: nothing is written, the piece is still the
// player's, and gravity takes it down to the floor.
func TestLockDelayFollowsAClearUnderIt(t *testing.T) {
	const gameID = "crew-lock-footing-delay"
	_, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	pf := a.Playfield()
	bottom := pf.Height - 1
	waitUntil(t, 5*time.Second, func() bool { return a.Playfield().ActivePieceForPlayer(0) != nil }, "a's piece")
	rows := stackUnder(t, a, gameID, 0, pf.Width/2)
	idx0 := a.PieceIdx()

	var once sync.Once
	fired := make(chan struct{})
	a.testHookBeforeLockPublish = func() {
		once.Do(func() {
			vacateCoopRows(t, a, gameID, rows, pf.Width)
			close(fired)
		})
	}
	// Down onto the stack, a row at a time: the lock delay arms there.
	waitUntil(t, 10*time.Second, func() bool {
		select {
		case <-fired:
			return true
		default:
		}
		a.MoveDown()
		return false
	}, "the lock delay's lock on the stack")
	waitUntil(t, 20*time.Second, func() bool { return a.PieceIdx() > idx0 }, "a's piece to lock")
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, k := range settledRows(a.Playfield()) {
			n += k
		}
		return n == 4
	}, "the board to hold the piece alone")
	for r := range settledRows(a.Playfield()) {
		if r < bottom-1 {
			t.Errorf("a settled cell in row %d: the piece locked in the air (the floor is row %d)", r, bottom)
		}
	}
}
