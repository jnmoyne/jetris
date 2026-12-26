package nativeui

// A rejected write: the piece snaps back and vibrates, and the outline blinks
// where the lost step was headed. With no target (a lost spawn, lock or gravity
// step) the piece's cells keep the plain rainbow border.

import (
	"context"
	"image"
	"maps"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
)

// pumpOne folds one update into the App; the RTT update queued behind it is the
// receipt.
func pumpOne(t *testing.T, a *App, e *engine.Engine, u engine.EngineUpdate) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.pumpEngine(ctx, e); close(done) }()
	defer func() { cancel(); <-done }()
	e.Updates <- u
	e.Updates <- engine.EngineUpdate{Kind: engine.UpdateRTT, RTT: time.Millisecond}
	waitFor(t, "pumpEngine to process the updates", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.rtt == time.Millisecond
	})
}

func TestCASRejectionKicksThePieceAndBlinksTheLostTarget(t *testing.T) {
	a := newTestApp()
	e := queuedEngine()
	pumpOne(t, a, e, engine.EngineUpdate{
		Kind:             engine.UpdateCASFlash,
		FlashCells:       [][2]int{{5, 4}, {5, 5}},
		FlashTargetCells: [][2]int{{5, 3}, {5, 4}},
	})

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.casKickAt.IsZero() {
		t.Fatal("a rejected write must kick the recoil")
	}
	for _, rc := range [][2]int{{5, 3}, {5, 4}} {
		if _, ok := a.casWant[rc]; !ok {
			t.Fatalf("casWant %v misses the target cell %v", a.casWant, rc)
		}
	}
	if len(a.casWant) != 2 {
		t.Fatalf("casWant = %v, want exactly the two target cells", a.casWant)
	}
	if len(a.flash) != 0 {
		t.Fatalf("flash = %v, want none: the piece vibrates instead of flashing", a.flash)
	}
	if a.casKickFrom != ([2]float64{-1, 0}) {
		t.Fatalf("casKickFrom = %v, want the lost step's column to the left", a.casKickFrom)
	}
}

func TestCASRejectionWithoutATargetKeepsTheRainbowOnThePiece(t *testing.T) {
	a := newTestApp()
	e := queuedEngine()
	pumpOne(t, a, e, engine.EngineUpdate{
		Kind:       engine.UpdateCASFlash,
		FlashCells: [][2]int{{5, 4}, {5, 5}},
	})

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.casKickAt.IsZero() {
		t.Fatal("a rejected write must kick the recoil, target or not")
	}
	if a.casKickFrom != ([2]float64{}) {
		t.Fatalf("casKickFrom = %v, want none: nothing was headed anywhere", a.casKickFrom)
	}
	if len(a.casWant) != 0 {
		t.Fatalf("casWant = %v, want none: there was no target to point at", a.casWant)
	}
	for _, rc := range [][2]int{{5, 4}, {5, 5}} {
		if _, ok := a.flash[rc]; !ok {
			t.Fatalf("flash %v misses the rejected cell %v", a.flash, rc)
		}
	}
}

func TestSpectatorFlashNeitherKicksNorBlinks(t *testing.T) {
	a := newTestApp()
	e := engine.New(nil, "g1", "watcher", "", config.ModeCompetitive, engine.ModeSpectator, 0, 0, 0)
	pumpOne(t, a, e, engine.EngineUpdate{
		Kind:             engine.UpdateCASFlash,
		FlashCells:       [][2]int{{5, 4}},
		FlashTargetCells: [][2]int{{5, 3}},
		FlashPlayerIdx:   2,
	})

	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.casKickAt.IsZero() || len(a.casWant) != 0 {
		t.Fatal("the recoil is the local player's own: a watched board never gets it")
	}
	if _, ok := a.specFlash[2][[2]int{5, 4}]; !ok {
		t.Fatalf("specFlash = %v, want player 2's rejected cell", a.specFlash)
	}
}

// The recoil moves inside its window only (an idle zero epoch is outside) and
// decays.
func TestCASKickOffset(t *testing.T) {
	const cell = 32
	if got := casVibration(cell, 1, 0.5, -time.Millisecond); got != (image.Point{}) {
		t.Fatalf("offset before the kick = %v, want none", got)
	}
	if got := casVibration(cell, 1, 0.5, casKickDur); got != (image.Point{}) {
		t.Fatalf("offset at the end of the kick = %v, want none", got)
	}
	if got := casVibration(cell, 1, 0.5, time.Since(time.Time{})); got != (image.Point{}) {
		t.Fatalf("offset at the idle zero epoch = %v, want none", got)
	}
	moved := false
	var early, late int
	for i := range 60 {
		since := time.Duration(i) * casKickDur / 60
		off := casVibration(cell, 1, 0.5, since)
		if off != (image.Point{}) {
			moved = true
		}
		if abs(off.X) > early && since < casKickDur/4 {
			early = abs(off.X)
		}
		if abs(off.X) > late && since > 3*casKickDur/4 {
			late = abs(off.X)
		}
	}
	if !moved {
		t.Fatal("the piece never moved during the kick")
	}
	if late >= early {
		t.Fatalf("the kick must decay: %d px late vs %d px early", late, early)
	}
}

func TestActivePieceCells(t *testing.T) {
	snap := sampleBoard()
	want := map[[2]int]bool{{3, 4}: true, {4, 3}: true, {4, 4}: true, {4, 5}: true}
	if got := activePieceCells(snap, 0); !maps.Equal(got, want) {
		t.Fatalf("active cells = %v, want %v", got, want)
	}
	if got := activePieceCells(snap, 1); got != nil {
		t.Fatalf("player 1 has no piece on this board, got %v", got)
	}
	if got := activePieceCells(engine.BoardSnapshot{Width: 10, Height: 20}, 0); got != nil {
		t.Fatalf("empty board: active cells = %v, want none", got)
	}
}

// The board reports the same size mid-vibration as at rest.
func TestRecoilIsPaintOnly(t *testing.T) {
	snap := sampleBoard()
	const cell = 24
	now := time.Now()
	draw := func(fx *boardFX, at time.Time) D {
		return drawBoard(testCtx(1200, 820), snap, 0, cell, true, fx, at, false)
	}
	rest := draw(&boardFX{}, now)
	fx := &boardFX{
		kick:   activePieceCells(snap, 0),
		kickAt: now,
		want:   map[[2]int]time.Time{{4, 2}: now, {5, 3}: now},
	}
	for i := range 24 {
		at := now.Add(time.Duration(i) * casKickDur / 12) // past both windows
		if got := draw(fx, at); got != rest {
			t.Fatalf("board size mid-recoil = %v, at rest %v", got, rest)
		}
	}
}

func TestGameScreenLaysOutDuringRecoil(t *testing.T) {
	for _, v := range []string{labSync, labAsync} {
		a := newTestApp()
		enterGame(a, queuedEngine(), seatAlice)
		a.eng.SeedActivePiece(game.Piece{Type: game.PieceL, Row: 2, Col: 3})
		a.labEnum.Value = v
		a.casKickAt = time.Now()
		a.casWant = map[[2]int]time.Time{{2, 2}: a.casKickAt}
		renderOnce(t, a)
	}
}

// The piece starts exactly at `from`, speeds up back home over casSnapDur, then
// buzzes along the same line until casRecoilDur. With nowhere to come from it
// is the plain buzz.
func TestCASRecoilOffset(t *testing.T) {
	const cell = 32
	from := [2]float64{-1, 0} // a column to the left
	if got := casRecoilOffset(cell, from, 0); got != image.Pt(-cell, 0) {
		t.Fatalf("snap-back starts at %v, want a whole cell to the left", got)
	}
	prev := -cell
	for i := 1; i <= 4; i++ {
		since := time.Duration(i) * casSnapDur / 4
		got := casRecoilOffset(cell, from, since-time.Nanosecond)
		if got.Y != 0 {
			t.Fatalf("a horizontal snap-back drifted vertically: %v at %v", got, since)
		}
		if got.X < prev {
			t.Fatalf("snap-back went backwards: %d px after %d px", got.X, prev)
		}
		if step := got.X - prev; i > 1 && step <= 0 {
			t.Fatalf("snap-back must keep moving: step %d px at %v", step, since)
		}
		prev = got.X
	}
	if got := casRecoilOffset(cell, from, casSnapDur); got.X < -cell/6-1 || got.X > cell/6+1 {
		t.Fatalf("at the end of the snap the piece must be home (buzz amplitude at most): %v", got)
	}
	buzzed := false
	for i := range 60 {
		since := casSnapDur + time.Duration(i)*casKickDur/60
		got := casRecoilOffset(cell, from, since)
		if got.Y != 0 {
			t.Fatalf("the buzz must run along the snap-back's line: %v at %v", got, since)
		}
		if got.X != 0 {
			buzzed = true
		}
	}
	if !buzzed {
		t.Fatal("the piece never buzzed after snapping back")
	}
	if got := casRecoilOffset(cell, from, casRecoilDur); got != (image.Point{}) {
		t.Fatalf("offset at the end of the recoil = %v, want none", got)
	}
	if got := casRecoilOffset(cell, from, -time.Millisecond); got != (image.Point{}) {
		t.Fatalf("offset before the kick = %v, want none", got)
	}
	// Nowhere to come from.
	for i := range 30 {
		since := time.Duration(i) * casKickDur / 30
		if got, want := casRecoilOffset(cell, [2]float64{}, since), casVibration(cell, 1, 0.5, since); got != want {
			t.Fatalf("with no snap-back the recoil = %v at %v, want the plain buzz %v", got, since, want)
		}
	}
}

// The recoil follows the piece wherever the board draws it, until its window
// has run.
func TestRecoilFollowsTheDrawnPieceToTheEnd(t *testing.T) {
	boardWith := func(p game.Piece) engine.BoardSnapshot {
		snap := engine.BoardSnapshot{Width: 10, Height: 16, Rows: make([]game.Row, 16)}
		for r := range snap.Rows {
			snap.Rows[r] = game.Row{Cells: make([]game.Cell, 10)}
		}
		for _, rc := range p.Cells() {
			snap.Rows[rc[0]].Cells[rc[1]] = game.Cell{Active: true, PieceType: p.Type, PlayerIdx: 0}
		}
		return snap
	}
	a := newTestApp()
	frame := func(at time.Time) C {
		gtx := testCtx(600, 800)
		gtx.Now = at
		return gtx
	}
	fallback := game.Piece{Type: game.PieceT, Row: 3, Col: 3} // where the rejection puts it
	moved := game.Piece{Type: game.PieceT, Row: 4, Col: 4}    // steered on, mid-buzz

	if cells := a.trackRecoil(frame(time.Now()), boardWith(fallback), 0, time.Time{}); cells != nil {
		t.Fatalf("no kick, yet the recoil is on: %v", cells)
	}
	kick := time.Now()
	if cells := a.trackRecoil(frame(kick.Add(5*time.Millisecond)), boardWith(fallback), 0, kick); !maps.Equal(cells, activePieceCells(boardWith(fallback), 0)) {
		t.Fatalf("recoil cells = %v, want the piece where the rejection put it", cells)
	}
	for _, off := range []time.Duration{casSnapDur, casRecoilDur / 2, casRecoilDur - time.Millisecond} {
		if cells := a.trackRecoil(frame(kick.Add(off)), boardWith(moved), 0, kick); !maps.Equal(cells, activePieceCells(boardWith(moved), 0)) {
			t.Fatalf("at %v the recoil must be on the piece where it is now, got %v", off, cells)
		}
	}
	if cells := a.trackRecoil(frame(kick.Add(casRecoilDur)), boardWith(moved), 0, kick); cells != nil {
		t.Fatalf("the recoil ran past its window: %v", cells)
	}
	if cells := a.trackRecoil(frame(kick.Add(casRecoilDur/2)), engine.BoardSnapshot{Width: 10, Height: 16}, 0, kick); cells != nil {
		t.Fatalf("no piece on the board, yet the recoil is on: %v", cells)
	}
}
