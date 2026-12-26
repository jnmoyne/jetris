package nativeui

// Opt-in (needs a GPU): a survival game once its first raise has landed, and
// one that the raise has ended.

import (
	"image"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
)

func TestSurvivalSnapshots(t *testing.T) {
	dir := snapshotDir(t)
	js := gameServer(t)
	size := image.Pt(1280, 820)
	for _, c := range []struct {
		name  string
		full  bool // up to the top: the first raise ends the game
		until func(e *engine.Engine) bool
	}{
		{"survival_hud", false, func(e *engine.Engine) bool {
			return e.SurvivalRaises() >= 1 && e.Playfield().AdversarialRowCount() >= 1
		}},
		{"survival_gameover", true, func(e *engine.Engine) bool { _, over := e.GameOutcome(); return over }},
	} {
		gameID := "survival-shot-" + c.name
		publishGame(t, js, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 1, NextCount: 3, Hold: true, Seed: 7,
			Survival: config.SurvivalEasy, GarbageHoles: 1, StartedAt: time.Now().Add(-83 * time.Second)})
		if c.full {
			cell, _ := game.Cell{Occupied: true, PieceType: game.PieceL}.Marshal()
			if _, err := natspkg.PublishCellsAtomicallyNoCAS(t.Context(), js, []natspkg.CellUpdate{{Subject: config.CoopCellSubject(gameID, 0, 0), Payload: cell}}); err != nil {
				t.Fatal(err)
			}
		}
		w := snapshotWindow(t, size)
		e := engine.New(js, gameID, "alice", "", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
		startEngine(t, e)
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "alice", "alice")
		enterGame(a, e, seatAlice)
		go a.pumpEngine(t.Context(), e)
		waitFor(t, c.name, func() bool { return c.until(e) })
		time.Sleep(300 * time.Millisecond) // the pump folds the game over
		snapshotPNGSized(t, w, dir, c.name, size, func(gtx C) { a.layout(gtx) })
	}
}
