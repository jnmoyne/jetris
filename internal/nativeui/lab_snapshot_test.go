package nativeui

// Opt-in (needs a GPU): the HUD's MOVE PUBLISHING switch on a live game, and
// the optimistic board with moves the engine never takes.

import (
	"image"
	"slices"
	"testing"
	"time"

	"gioui.org/layout"

	"jetris/internal/config"
	"jetris/internal/engine"
)

func TestLabSnapshots(t *testing.T) {
	dir := snapshotDir(t)
	size := image.Pt(1280, 820)
	w := snapshotWindow(t, size)

	e := liveEngine(t, "lab-shots", config.ModeCompetitive)
	a := newTestApp()
	enterGame(a, e, seatAlice, seatBob)
	a.labEnum.Value = labAsync
	e.MoveLeft()
	e.MoveLeft()
	e.MoveDown()
	time.Sleep(200 * time.Millisecond) // the burst lands
	snapshotPNGSized(t, w, dir, "lab_hud_async_ack", size, func(gtx C) { a.layout(gtx) })

	b := pieceApp()
	b.eng.MoveLeft()
	b.eng.MoveLeft()
	b.eng.MoveDown()
	b.eng.RotateCW()
	b.labEnum.Value = labAsync
	snapshotPNGSized(t, w, dir, "lab_piece_at_once", size, func(gtx C) { b.layout(gtx) })

	// With a hard drop queued: drawn as already dropped.
	b.eng.HardDrop()
	snapshotPNGSized(t, w, dir, "lab_pending_drop", size, func(gtx C) { b.layout(gtx) })
}

// The MOVE BUFFER strip: multi-move batches around a hard drop, then a queue
// past the slots.
func TestStripSnapshot(t *testing.T) {
	dir := snapshotDir(t)
	size := image.Pt(560, 120)
	w := snapshotWindow(t, size)
	a := newTestApp()
	batches := [][]engine.MoveType{
		{engine.MoveLeft, engine.MoveLeft, engine.RotateCW},
		{engine.MoveHardDrop},
		{engine.MoveDown, engine.MoveRight},
		{engine.MoveDown},
	}
	snapshotPNGSized(t, w, dir, "lab_strip_batches", size, func(gtx C) {
		fillRect(gtx.Ops, image.Rect(0, 0, size.X, size.Y), colBg)
		layout.Center.Layout(gtx, func(gtx C) D { return a.bufferedMovesStrip(gtx, batches, 2) })
	})
	many := slices.Repeat([][]engine.MoveType{{engine.MoveDown}}, 12)
	snapshotPNGSized(t, w, dir, "lab_strip_overflow", size, func(gtx C) {
		fillRect(gtx.Ops, image.Rect(0, 0, size.X, size.Y), colBg)
		layout.Center.Layout(gtx, func(gtx C) D { return a.bufferedMovesStrip(gtx, many, 0) })
	})
}
