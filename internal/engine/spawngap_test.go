package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	"jetris/internal/testutil"
)

// On a far server (a 190 ms round trip) the next piece's keys are pressed before it is on the board:
// they must land on it, in order.

// slowCompetitiveEngine is a competitive engine behind the given one-way delay, in the UI's default
// mode: optimistic, one batch in flight.
func slowCompetitiveEngine(t *testing.T, gameID string, oneWay time.Duration) *Engine {
	e, _ := slowCompetitiveEngineJS(t, gameID, oneWay)
	return e
}

// slowCompetitiveEngineJS also returns the undelayed JetStream handle.
func slowCompetitiveEngineJS(t *testing.T, gameID string, oneWay time.Duration) (*Engine, jetstream.JetStream) {
	t.Helper()
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, Seed: 5})

	slowNC, err := nats.Connect(testutil.StartLagProxy(t, js.Conn().ConnectedUrl(), oneWay))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(slowNC.Close)
	slowJS, err := jetstream.New(slowNC)
	if err != nil {
		t.Fatal(err)
	}
	e := New(slowJS, gameID, "alice", "bob", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	e.SetPublishMode(PublishOptimistic)
	e.SetInflightLimit(1)
	start(t, e)
	waitUntil(t, 10*time.Second, func() bool { return e.HasActivePiece() }, "the first piece")
	return e, js
}

const (
	farOneWay = 95 * time.Millisecond // a 190 ms round trip
	gapPieces = 6                     // drops in a row: the loss is a race
)

func waitForPiece(t *testing.T, e *Engine, idx uint64) {
	t.Helper()
	waitUntil(t, 5*time.Second, func() bool { return e.PieceIdx() == idx && e.HasActivePiece() }, "the next piece")
}

func TestSpawnGapRotationLandsOnNextPiece(t *testing.T) {
	e := slowCompetitiveEngine(t, "spawn-gap-rotate", farOneWay)
	for i := uint64(0); i < gapPieces; i++ {
		e.HardDrop()
		time.Sleep(farOneWay / 2) // inside the drop's round trip
		e.RotateCW()
		waitForPiece(t, e, i+1)
		time.Sleep(3 * farOneWay) // time for the queued move to be applied
		p := e.Playfield().ActivePieceForPlayer(0)
		if p == nil {
			t.Fatalf("piece %d: no piece after the spawn", i+1)
		}
		if p.Type != game.PieceO && p.Orientation != 1 {
			t.Fatalf("piece %d: the rotation pressed in the lock-to-spawn gap was lost (orientation %d, want 1)", i+1, p.Orientation)
		}
	}
}

func TestSpawnGapHardDropLandsOnNextPiece(t *testing.T) {
	e := slowCompetitiveEngine(t, "spawn-gap-drop", farOneWay)
	for i := uint64(0); i < gapPieces; i++ {
		waitForPiece(t, e, 2*i)
		e.HardDrop()
		time.Sleep(farOneWay / 2)                   // inside the drop's round trip
		e.HardDrop()                                // the next piece's, a round trip early
		deadline := time.Now().Add(2 * time.Second) // gravity alone (1 s a row) cannot lock a piece in this time
		for time.Now().Before(deadline) && e.PieceIdx() < 2*i+2 {
			time.Sleep(10 * time.Millisecond)
		}
		if e.PieceIdx() < 2*i+2 {
			t.Fatalf("drop pair %d: the hard drop pressed in the lock-to-spawn gap was lost: piece index %d, want %d", i+1, e.PieceIdx(), 2*i+2)
		}
	}
}

// The UI frame blocks on e.mu: it must not be held across the spawn's publish.
func TestSpawnGapEngineLockHeldForARoundTrip(t *testing.T) {
	e := slowCompetitiveEngine(t, "spawn-gap-lock", farOneWay)
	e.HardDrop()
	var worst time.Duration
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		t0 := time.Now()
		e.HasActivePiece()
		if d := time.Since(t0); d > worst {
			worst = d
		}
		time.Sleep(time.Millisecond)
	}
	t.Logf("longest HasActivePiece call around the drop and the spawn: %v", worst)
	if worst > farOneWay {
		t.Fatalf("the engine lock was held for %v across the spawn's round trip: every UI frame in it stalls", worst)
	}
}

// A competitive board has no other writer: cells in flight go out with no expectation, or the
// opponent's writes in the same stream would make every guess wrong, and the drop would snap back.
func TestFarServerDropBehindStepsOnBusyStream(t *testing.T) {
	e, js := slowCompetitiveEngineJS(t, "far-busy-drop", farOneWay)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The opponent writes to its own board every 10 ms, on the undelayed link.
	go func() {
		cell, _ := game.Cell{Occupied: true, Active: true, PieceType: game.PieceL, PlayerIdx: 1}.Marshal()
		for i := 0; ctx.Err() == nil; i++ {
			_, _ = js.Publish(ctx, config.CompetitiveCellSubject("far-busy-drop", "bob", 10+i%5, i%10), cell)
			time.Sleep(10 * time.Millisecond)
		}
	}()

	var flashes atomic.Int32
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case u := <-e.Updates:
				if u.Kind == UpdateCASFlash {
					flashes.Add(1)
				}
			}
		}
	}()

	for i := uint64(0); i < gapPieces; i++ {
		waitForPiece(t, e, i)
		e.MoveLeft() // out at once
		e.MoveLeft() // queued behind it
		e.HardDrop() // the barrier: the queued left goes out behind the batch in flight
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && e.PieceIdx() < i+1 {
			time.Sleep(10 * time.Millisecond)
		}
		if e.PieceIdx() < i+1 {
			t.Fatalf("piece %d never dropped", i)
		}
	}
	if n := flashes.Load(); n != 0 {
		t.Fatalf("%d lost steps on the player's own board with nobody else writing it: the guessed expectations lost to the opponent's traffic", n)
	}
}
