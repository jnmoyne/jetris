package nativeui

// Opt-in (needs a GPU): a shift on a live engine loses its CAS to a competing
// write, and the recoil's frames are rendered through the real pump and layout.

import (
	"context"
	"fmt"
	"image"
	"slices"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
)

func TestCASRecoilLive(t *testing.T) {
	dir := snapshotDir(t)
	js := gameServer(t)
	const gameID = "cas-recoil-live"
	publishGame(t, js, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 2, NextCount: 3, Seed: 7})
	size := image.Pt(1200, 820)
	w := snapshotWindow(t, size)

	a := newTestApp()
	e := engine.New(js, gameID, "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	startEngine(t, e)
	enterGame(a, e, seatAlice, seatBob)
	a.labEnum.Value = labAsync
	ctx, cancel := context.WithCancel(t.Context())
	pumped := make(chan struct{})
	go func() { a.pumpEngine(ctx, e); close(pumped) }()
	defer func() { cancel(); <-pumped }()
	waitUntil(t, 5*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(0) != nil }, "first piece to spawn")

	router := new(input.Router)
	frame := func(at time.Time) {
		var ops op.Ops
		gtx := layout.Context{Ops: &ops, Now: at, Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(size), Source: router.Source()}
		a.layout(gtx)
	}
	frame(time.Now()) // applies the switch's modes to the engine
	settled := func() bool {
		return !e.PipelineBroken() && e.InflightSteps() == 0 && len(e.BufferedMoves()) == 0
	}
	kickAt := func() time.Time {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.casKickAt
	}
	empty, _ := game.Cell{}.Marshal()
	var kick time.Time
	for attempt := 0; attempt < 30 && kick.IsZero(); attempt++ {
		waitUntil(t, 5*time.Second, settled, "the pipeline to settle")
		p := *e.Playfield().ActivePieceForPlayer(0)
		next, move := p, e.MoveLeft
		next.Col--
		if p.Col <= 1 {
			next.Col, move = p.Col+1, e.MoveRight
		}
		// The shift must go out before the competing write's echo reaches the
		// engine, so this may take a few tries.
		for _, rc := range next.Cells() {
			if slices.Contains(p.Cells(), rc) {
				continue
			}
			if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, rc[0], rc[1]), empty); err != nil {
				t.Fatal(err)
			}
		}
		move()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if kick = kickAt(); !kick.IsZero() {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if kick.IsZero() {
		t.Fatal("never provoked a CAS loss")
	}
	t.Logf("CAS loss provoked, kick at %v", kick)

	offsets := []time.Duration{5, 40, 80, 120, 160, 240, 600, 1150}
	for i, off := range offsets {
		at := kick.Add(off * time.Millisecond)
		snapshotPNGSized(t, w, dir, fmt.Sprintf("cas_recoil_live_%d_%03dms", i, off), size, func(gtx C) {
			gtx.Now = at
			a.layout(gtx)
		})
		if kickAt() != kick {
			t.Fatalf("frame %v: the kick moved to %v", off, kickAt())
		}
	}
	a.mu.Lock()
	from := a.casKickFrom
	a.mu.Unlock()
	if from[1] != 0 || (from[0] != 1 && from[0] != -1) {
		t.Fatalf("snap-back from %v, want the lost shift's column", from)
	}
	t.Logf("recoil snap-back from %v (cells)", from)
}
