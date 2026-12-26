package nativeui

import (
	"image"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/pointer"

	"jetris/internal/config"
	"jetris/internal/engine"
)

// A player hammering the screen as fast as the frames come loses no tap or
// swipe.

// rapidGame is the game screen at thumb size, one frame laid out so the
// playfield can be found.
func rapidGame(t *testing.T, eng *engine.Engine) (*App, *input.Router, image.Rectangle, float32) {
	t.Helper()
	a := newTestApp()
	a.touchUI = true
	enterGame(a, eng, seatAlice, seatBob)
	r := new(input.Router)
	gameFrame(a, r)
	field, ok := semanticBounds(r, playfieldLabel)
	if !ok {
		t.Fatal("no playfield")
	}
	return a, r, field, float32(a.gest.cell)
}

// Every tap is a new finger, as iOS numbers them.
func TestRapidTouchTapsAllLand(t *testing.T) {
	a, r, field, cell := rapidGame(t, queuedEngine())
	cx, cy := float32(field.Min.X+field.Dx()/2)+cell, float32(field.Min.Y+field.Dy()/2)
	at := time.Duration(0)
	for i := range 40 {
		id := pointer.ID(100 + i)
		touch(r, pointer.Press, id, cx, cy, at)
		gameFrame(a, r)
		touch(r, pointer.Release, id, cx, cy, at+40*ms)
		gameFrame(a, r)
		at += 80 * ms
		if got := len(a.eng.BufferedMoves()); got != i+1 {
			t.Fatalf("after tap %d: %d moves buffered, want %d", i+1, got, i+1)
		}
	}
}

// A pad button takes the keyboard focus on every press and hands it back a
// frame later.
func TestRapidPadTapsAllLand(t *testing.T) {
	a, r, field, _ := rapidGame(t, queuedEngine())
	btn, ok := nearestButton(r, image.Pt(field.Min.X, field.Min.Y+field.Dy()/2))
	if !ok {
		t.Fatal("no button")
	}
	bx, by := float32(btn.Min.X+btn.Dx()/2), float32(btn.Min.Y+btn.Dy()/2)
	at := time.Duration(0)
	for i := range 40 {
		id := pointer.ID(100 + i)
		touch(r, pointer.Press, id, bx, by, at)
		gameFrame(a, r)
		touch(r, pointer.Release, id, bx, by, at+40*ms)
		gameFrame(a, r)
		at += 80 * ms
		if got := len(a.eng.BufferedMoves()); got != i+1 {
			t.Fatalf("after pad tap %d: %d moves buffered, want %d", i+1, got, i+1)
		}
	}
}

// Three-column swipes against a live engine: the recognizer queues at most
// gestureBufferCap moves ahead, so the queue must drain.
func TestRapidSwipesAllLand(t *testing.T) {
	js := gameServer(t)
	const gameID = "rapid-swipes"
	publishGame(t, js, gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, NextCount: 1, Seed: 7})
	eng := engine.New(js, gameID, "alice", "bob", config.ModeCompetitive, engine.ModePlayer, 0, 0, 0)
	startEngine(t, eng)
	leftmost := func() int {
		p := eng.Playfield().ActivePieceForPlayer(0)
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
	waitFor(t, "the first piece", func() bool { return leftmost() >= 0 })

	a, r, field, cell := rapidGame(t, eng)
	cx, cy := float32(field.Min.X+field.Dx()/2), float32(field.Min.Y+field.Dy()/2)
	at := time.Duration(0)
	col := leftmost()
	for i := range 12 {
		id := pointer.ID(100 + i)
		dir := float32(1)
		if i%2 == 1 {
			dir = -1
		}
		x0 := cx - dir*1.5*cell
		touch(r, pointer.Press, id, x0, cy, at)
		gameFrame(a, r)
		for k := 1; k <= 3; k++ {
			touch(r, pointer.Move, id, x0+dir*float32(k)*cell, cy, at+time.Duration(k)*16*ms)
			gameFrame(a, r)
		}
		touch(r, pointer.Release, id, x0+dir*3*cell, cy, at+70*ms)
		gameFrame(a, r)
		at += 100 * ms
		// Frames without events catch up as the engine drains.
		want := col + 3*int(dir)
		waitFor(t, "the swipe to land", func() bool {
			gameFrame(a, r)
			return len(eng.BufferedMoves()) == 0 && !a.gest.pending() && leftmost() == want
		})
		col = want
	}
}
