package nativeui

import (
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"

	"jetris/internal/engine"
)

const guardWindow = defaultDropGuardMs * time.Millisecond

// A piece locking on its own refuses the hard drop through the gap and for the
// knob's window after the next piece is up.
func TestDropGuardSelfLock(t *testing.T) {
	var g dropGuard
	t0 := time.Unix(1000, 0)

	g.observe(7, true, t0, guardWindow)
	if g.blocked(t0, guardWindow) {
		t.Fatal("a piece on the board: the drop must not be refused")
	}

	// Its lock-in is still on its way back.
	g.observe(7, false, t0.Add(10*ms), guardWindow)
	if !g.blocked(t0.Add(10*ms), guardWindow) {
		t.Fatal("the lock-to-spawn gap: the drop must be refused")
	}
	g.observe(7, false, t0.Add(500*ms), guardWindow)
	if !g.blocked(t0.Add(500*ms), guardWindow) {
		t.Fatal("a long gap: the drop must still be refused")
	}

	// The window starts here, not at the lock.
	spawn := t0.Add(500 * ms)
	g.observe(8, true, spawn, guardWindow)
	if !g.blocked(spawn.Add(guardWindow-time.Millisecond), guardWindow) {
		t.Fatal("inside the window: the drop must be refused")
	}
	if g.blocked(spawn.Add(guardWindow), guardWindow) {
		t.Fatal("past the window: the drop must be the player's again")
	}
}

// The lock and the spawn can land inside one frame: the index moving on is
// enough.
func TestDropGuardLockAndSpawnInOneFrame(t *testing.T) {
	var g dropGuard
	t0 := time.Unix(2000, 0)
	g.observe(3, true, t0, guardWindow)

	frame := t0.Add(16 * ms)
	g.observe(4, true, frame, guardWindow) // the gap never seen
	if !g.blocked(frame, guardWindow) {
		t.Fatal("a lock and a spawn inside one frame: the drop must be refused")
	}
	if g.blocked(frame.Add(guardWindow), guardWindow) {
		t.Fatal("past the window: the drop must be the player's again")
	}
}

// The player's own drop guards nothing.
func TestDropGuardOwnDropIsNotGuarded(t *testing.T) {
	var g dropGuard
	t0 := time.Unix(3000, 0)
	g.observe(1, true, t0, guardWindow)

	g.spend() // the player's own hard drop
	g.observe(1, false, t0.Add(5*ms), guardWindow)
	if g.blocked(t0.Add(5*ms), guardWindow) {
		t.Fatal("the gap after the player's own drop: the drop must not be refused")
	}
	g.observe(2, true, t0.Add(40*ms), guardWindow)
	if g.blocked(t0.Add(40*ms), guardWindow) {
		t.Fatal("the piece after the player's own drop: the drop must not be refused")
	}

	// The next lock is not theirs.
	g.observe(3, true, t0.Add(900*ms), guardWindow)
	if !g.blocked(t0.Add(900*ms), guardWindow) {
		t.Fatal("the lock after that one: the drop must be refused")
	}
}

func TestDropGuardOff(t *testing.T) {
	var g dropGuard
	t0 := time.Unix(4000, 0)
	g.observe(1, true, t0, 0)
	g.observe(1, false, t0.Add(10*ms), 0)
	if g.blocked(t0.Add(10*ms), 0) {
		t.Fatal("guard off: the gap must not refuse a drop")
	}
	g.observe(2, true, t0.Add(20*ms), 0)
	if g.blocked(t0.Add(20*ms), 0) {
		t.Fatal("guard off: a lock must not refuse a drop")
	}
}

// The first board seen arms nothing.
func TestDropGuardFirstPieceIsFree(t *testing.T) {
	var g dropGuard
	t0 := time.Unix(5000, 0)
	g.observe(11, true, t0, guardWindow) // joined mid-game: any index at all
	if g.blocked(t0, guardWindow) {
		t.Fatal("the first frame: the drop must not be refused")
	}
}

// The space bar through a real router: refused inside the window, a hard drop
// again past it.
func TestDropGuardRefusesTheSpaceBar(t *testing.T) {
	a := pieceApp()
	var r input.Router
	base := time.Unix(6000, 0)

	gameFrameAt(a, &r, base) // the board takes the keys
	buffered := func() int { return len(a.eng.BufferedMoves()) }

	// As a lock the player did not make leaves it, with the next piece already
	// up.
	a.dropGuard.armed = true
	gameFrameAt(a, &r, base.Add(100*ms))

	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(110*ms))
	if buffered() != 0 {
		t.Fatalf("inside the guard: %d moves buffered, want none", buffered())
	}

	// A fresh press: the refused one was spent.
	r.Queue(key.Event{Name: key.NameSpace, State: key.Release})
	gameFrameAt(a, &r, base.Add(150*ms))
	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(160*ms))
	if buffered() != 1 {
		t.Fatalf("past the guard: %d moves buffered, want 1", buffered())
	}
	if m := a.eng.BufferedMoves()[0]; m != engine.MoveHardDrop {
		t.Fatalf("space buffered %v, want a hard drop", m)
	}
}

// A refused press is spent: a space still held when the window ends does not
// fire.
func TestDropGuardHeldSpaceIsSpent(t *testing.T) {
	a := pieceApp()
	var r input.Router
	base := time.Unix(7000, 0)

	gameFrameAt(a, &r, base)
	a.dropGuard.armed = true
	gameFrameAt(a, &r, base.Add(10*ms))

	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(20*ms))
	// The OS repeat, and frames well past the window.
	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(200*ms))
	gameFrameAt(a, &r, base.Add(400*ms))
	if n := len(a.eng.BufferedMoves()); n != 0 {
		t.Fatalf("a held space refused by the guard: %d moves buffered, want none", n)
	}
}

// On a far server the frames see the whole gap behind the player's own drop,
// and none of it is guarded.
func TestDropGuardOwnDropSpawnLagsTheIndex(t *testing.T) {
	var g dropGuard
	t0 := time.Unix(8000, 0)
	g.observe(1, true, t0, guardWindow)

	g.spend()                                      // the player's own hard drop
	g.observe(1, true, t0.Add(16*ms), guardWindow) // its commit is still out
	g.observe(1, false, t0.Add(200*ms), guardWindow)
	if g.blocked(t0.Add(200*ms), guardWindow) {
		t.Fatal("the gap after the player's own drop: the drop must not be refused")
	}
	g.observe(2, false, t0.Add(216*ms), guardWindow) // the lock-in came back, the spawn is out
	if g.blocked(t0.Add(216*ms), guardWindow) {
		t.Fatal("the index moved on behind the player's own drop: the drop must not be refused")
	}
	g.observe(2, false, t0.Add(300*ms), guardWindow)
	if g.blocked(t0.Add(300*ms), guardWindow) {
		t.Fatal("still the player's own gap: the drop must not be refused")
	}
	g.observe(2, true, t0.Add(400*ms), guardWindow)
	if g.blocked(t0.Add(400*ms), guardWindow) {
		t.Fatal("the piece after the player's own drop: the drop must not be refused")
	}

	// A lock they did not make, seen the same way.
	g.observe(2, false, t0.Add(900*ms), guardWindow)
	if !g.blocked(t0.Add(900*ms), guardWindow) {
		t.Fatal("a lock the player did not make: the gap must refuse the drop")
	}
	g.observe(3, false, t0.Add(916*ms), guardWindow)
	g.observe(3, true, t0.Add(1100*ms), guardWindow)
	if !g.blocked(t0.Add(1100*ms), guardWindow) {
		t.Fatal("inside the window after it: the drop must be refused")
	}
	if g.blocked(t0.Add(1100*ms).Add(guardWindow), guardWindow) {
		t.Fatal("past the window: the drop must be the player's again")
	}
}

// A drop pressed in the gap behind the player's own is the next piece's, and
// its lock is theirs too.
func TestDropGuardDropPressedInOwnGap(t *testing.T) {
	var g dropGuard
	t0 := time.Unix(9000, 0)
	g.observe(1, true, t0, guardWindow)

	g.spend()
	g.observe(1, false, t0.Add(200*ms), guardWindow)
	g.spend() // the next piece's
	g.observe(2, false, t0.Add(216*ms), guardWindow)
	g.observe(2, true, t0.Add(400*ms), guardWindow) // the held drop takes it at once
	g.observe(2, false, t0.Add(600*ms), guardWindow)
	if g.blocked(t0.Add(600*ms), guardWindow) {
		t.Fatal("the gap behind the second drop: the drop must not be refused")
	}
	g.observe(3, false, t0.Add(616*ms), guardWindow)
	g.observe(3, true, t0.Add(800*ms), guardWindow)
	if g.blocked(t0.Add(800*ms), guardWindow) {
		t.Fatal("the piece after two drops of the player's own: the drop must not be refused")
	}
}
