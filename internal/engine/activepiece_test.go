package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
)

func TestStartedAndHasActivePiece(t *testing.T) {
	idle := New(nil, "g", "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0)
	if idle.Started() || idle.HasActivePiece() {
		t.Fatalf("constructed engine: Started %v, HasActivePiece %v; want false, false", idle.Started(), idle.HasActivePiece())
	}

	e, _, _ := setupEngine(t)
	start(t, e)
	if !e.Started() {
		t.Fatal("Started() false after Start")
	}
	waitUntil(t, 5*time.Second, e.HasActivePiece, "the first piece to spawn")
	e.HardDrop()
	// The next spawn is a round trip after the lock: either state is fine meanwhile.
	waitUntil(t, 5*time.Second, func() bool { return !e.HasActivePiece() || len(e.BufferedMoves()) == 0 }, "the drop to be taken")
	waitUntil(t, 5*time.Second, e.HasActivePiece, "the next piece to spawn")
}
