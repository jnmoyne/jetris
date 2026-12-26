package nativeui

import (
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/testutil"
)

// Keys pressed on a far server before the next piece is on the board must land
// on that piece, through the real frame loop.

// farGame is the game screen on a real engine over a 190 ms round trip.
func farGame(t *testing.T, gameID string) (*App, *input.Router, *engine.Engine) {
	t.Helper()
	url, _ := testutil.StartServer(t)
	publishGame(t, gameClient(t, url), gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, Seed: 5})
	slowJS := gameClient(t, testutil.StartLagProxy(t, url, 95*time.Millisecond))
	e := engine.New(slowJS, gameID, "alice", "bob", config.ModeCompetitive, engine.ModePlayer, 0, 0, 0)
	e.SetPublishMode(engine.PublishOptimistic)
	e.SetInflightLimit(1)
	startEngine(t, e)
	waitFor(t, "the first piece", e.HasActivePiece)

	a := newTestApp()
	enterGame(a, e, seatAlice, seatBob)
	r := new(input.Router)
	gameFrameAt(a, r, time.Now()) // the board takes the keys
	return a, r, e
}

// frames runs the frame loop at 60 Hz until cond holds or d is out, and reports
// which.
func frames(a *App, r *input.Router, d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		gameFrameAt(a, r, time.Now())
		if cond() {
			return true
		}
		time.Sleep(16 * time.Millisecond)
	}
	return cond()
}

func tap(a *App, r *input.Router, name key.Name) {
	r.Queue(key.Event{Name: name, State: key.Press})
	gameFrameAt(a, r, time.Now())
	r.Queue(key.Event{Name: name, State: key.Release})
	gameFrameAt(a, r, time.Now())
}

func TestFarServerRotationPressedBehindTheDropRotatesTheNextPiece(t *testing.T) {
	a, r, e := farGame(t, "far-rotate")
	// Seed 5 deals I, O, L: the O turns into itself, so it takes the L to show.
	tap(a, r, key.NameSpace)
	if !frames(a, r, 5*time.Second, func() bool { return e.PieceIdx() == 1 && e.HasActivePiece() }) {
		t.Fatal("no second piece")
	}
	tap(a, r, key.NameSpace)
	time.Sleep(40 * time.Millisecond) // inside the drop's round trip
	tap(a, r, key.NameUpArrow)
	if !frames(a, r, 5*time.Second, func() bool { return e.PieceIdx() == 2 && e.HasActivePiece() }) {
		t.Fatal("no third piece")
	}
	frames(a, r, 300*time.Millisecond, func() bool { return false }) // the rotation's own round trip
	p := e.Playfield().ActivePieceForPlayer(0)
	if p == nil {
		t.Fatal("no piece after the spawn")
	}
	if p.Orientation != 1 {
		t.Fatalf("the rotation pressed behind the drop was lost: next piece orientation %d, want 1", p.Orientation)
	}
}

func TestFarServerSpacePressedBehindTheDropDropsTheNextPiece(t *testing.T) {
	a, r, e := farGame(t, "far-drop")
	tap(a, r, key.NameSpace)
	time.Sleep(40 * time.Millisecond) // inside the drop's round trip
	tap(a, r, key.NameSpace)
	// Gravity alone cannot lock a piece in this time.
	if !frames(a, r, 3*time.Second, func() bool { return e.PieceIdx() >= 2 }) {
		t.Fatalf("the drop pressed behind the drop was lost: piece index %d, want 2", e.PieceIdx())
	}
}

// Pressed after the drop took the piece off the board, the next one on its way.
func TestFarServerSpacePressedInTheGapDropsTheNextPiece(t *testing.T) {
	a, r, e := farGame(t, "far-gap-drop")
	tap(a, r, key.NameSpace)
	if !frames(a, r, 2*time.Second, func() bool { return !e.HasActivePiece() }) {
		t.Fatal("the drop never took the piece off the board")
	}
	tap(a, r, key.NameSpace)
	if !frames(a, r, 3*time.Second, func() bool { return e.PieceIdx() >= 2 }) {
		t.Fatalf("the drop pressed in the gap was lost: piece index %d, want 2", e.PieceIdx())
	}
}
