package nativeui

// Opt-in (needs a GPU): the same board with and without its hidden rows, at the
// player's cell size and at a thumbnail's.

import (
	"image"
	"testing"
	"time"

	"gioui.org/layout"
	"gioui.org/op/paint"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
)

func TestHeadroomSnapshot(t *testing.T) {
	dir := snapshotDir(t)
	size := image.Pt(900, 720)
	w := snapshotWindow(t, size)
	snap := headroomBoard()
	now := time.Now()
	// The I's ghost, on the right-hand stack.
	fx := &boardFX{ghost: map[[2]int]game.PieceType{}, frame: colFocus}
	for c := 3; c < 7; c++ {
		fx.ghost[[2]int{snap.Height - 5, c}] = game.PieceI
	}
	snapshotPNGSized(t, w, dir, "headroom_smoked_glass", size, func(gtx C) {
		paint.Fill(gtx.Ops, colBg)
		layout.UniformInset(20).Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.End}.Layout(gtx,
				layout.Rigid(func(gtx C) D { return drawBoard(gtx, snap, 0, 26, true, fx, now, true) }),
				layout.Rigid(hSpacer(24)),
				layout.Rigid(func(gtx C) D { return drawBoard(gtx, snap, 0, 26, true, fx, now, false) }),
				layout.Rigid(hSpacer(24)),
				layout.Rigid(func(gtx C) D { return drawBoard(gtx, snap, -1, 10, false, nil, now, true) }),
				layout.Rigid(hSpacer(24)),
				layout.Rigid(func(gtx C) D { return drawBoard(gtx, snap, -1, 10, false, nil, now, false) }),
			)
		})
	})
}

// The whole game screen, for a game that shows the hidden rows.
func TestHeadroomScreenSnapshot(t *testing.T) {
	dir := snapshotDir(t)
	js := gameServer(t)
	const gameID = "headroom-screen-shot"
	publishGame(t, js, gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, NextCount: 3, Hold: true, ShowHeadroom: true, Seed: 7})
	e := engine.New(js, gameID, "alice", "bob", config.ModeCompetitive, engine.ModePlayer, 0, 0, 0)
	startEngine(t, e)
	a := newTestApp()
	enterGame(a, e, seatAlice, seatBob)
	size := image.Pt(1280, 820)
	w := snapshotWindow(t, size)
	time.Sleep(300 * time.Millisecond) // the first piece spawns
	snapshotPNGSized(t, w, dir, "headroom_screen", size, func(gtx C) { a.layout(gtx) })
}
