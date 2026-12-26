package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
)

// The queue keeps the order and has no depth limit.
func TestBufferedMovesQueueIsUnbounded(t *testing.T) {
	// Not started: nothing takes from the queue.
	e := New(nil, "g", "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0)

	e.MoveLeft()
	e.MoveLeft()
	e.RotateCW()
	e.HardDrop()

	want := []MoveType{MoveLeft, MoveLeft, RotateCW, MoveHardDrop}
	got := e.BufferedMoves()
	if len(got) != len(want) {
		t.Fatalf("BufferedMoves len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("BufferedMoves[%d] = %v, want %v", i, got[i], want[i])
		}
	}
	select {
	case <-e.moveReady:
	default:
		t.Fatal("dispatch did not wake runInput")
	}

	m, more := e.takeMoveGroup(false)
	if len(m) != 1 || m[0] != MoveLeft || !more {
		t.Fatalf("takeMoveGroup = %v, %v; want [MoveLeft], true", m, more)
	}
	if got := e.BufferedMoves(); len(got) != 3 || got[0] != MoveLeft || got[2] != MoveHardDrop {
		t.Fatalf("after take: BufferedMoves = %v, want [MoveLeft RotateCW MoveHardDrop]", got)
	}

	for i := 0; i < 40; i++ {
		e.MoveDown()
	}
	if got := e.BufferedMoves(); len(got) != 43 {
		t.Fatalf("after a burst: BufferedMoves len = %d, want 43 (a move was dropped)", len(got))
	}
	for i := 0; i < 43; i++ {
		if m, _ := e.takeMoveGroup(false); len(m) != 1 {
			t.Fatalf("take %d: queue ran dry early", i)
		}
	}
	if m, more := e.takeMoveGroup(false); len(m) != 0 || more {
		t.Fatalf("take from an empty queue = %v, %v; want none, false", m, more)
	}

	e.setMode(ModeSpectator)
	e.MoveLeft()
	if got := e.BufferedMoves(); len(got) != 0 {
		t.Fatalf("spectator dispatch was queued: %v", got)
	}
}

func TestBufferedMovesBurstAllProcessed(t *testing.T) {
	e, _, _ := setupEngine(t)
	start(t, e)
	waitUntil(t, 5*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(0) != nil }, "first piece to spawn")

	// Eleven left, the extra ones no-ops at the wall, then one right.
	for i := 0; i < 11; i++ {
		e.MoveLeft()
	}
	e.MoveRight()
	waitUntil(t, 5*time.Second, func() bool { return len(e.BufferedMoves()) == 0 }, "the burst to drain")
	leftmost := func() int {
		p := e.Playfield().ActivePieceForPlayer(0)
		if p == nil {
			return -1
		}
		col := -1
		for _, c := range p.Cells() {
			if col < 0 || c[1] < col {
				col = c[1]
			}
		}
		return col
	}
	waitUntil(t, 5*time.Second, func() bool { return leftmost() == 1 }, "the piece one column off the left wall")
}
