package nativeui

// Opt-in (needs a GPU): strips of a rejected write's recoil and blinking
// outline, and the board at rest.

import (
	"image"
	"testing"
	"time"

	"gioui.org/layout"

	"jetris/internal/game"
)

func TestCASRecoilSnapshots(t *testing.T) {
	dir := snapshotDir(t)
	size := image.Pt(1360, 900)
	w := snapshotWindow(t, size)

	// A T that tried to move left and lost: it vibrates where it stands, and
	// the outline blinks a column to the left.
	snap := sampleBoard()
	base := time.Now()
	want := map[[2]int]time.Time{}
	for _, rc := range (game.Piece{Type: game.PieceT, Row: 3, Col: 2}).Cells() {
		want[rc] = base
	}
	fx := func(from [2]float64) *boardFX {
		return &boardFX{kick: activePieceCells(snap, 0), kickAt: base, kickFrom: from, want: want, frame: colFocus}
	}
	const cell = 24
	strip := func(gtx C, from [2]float64, offsets []time.Duration) D {
		children := make([]layout.FlexChild, 0, len(offsets))
		for _, off := range offsets {
			at := base.Add(off)
			children = append(children, layout.Rigid(func(gtx C) D {
				return layout.UniformInset(6).Layout(gtx, func(gtx C) D {
					return drawBoard(gtx, snap, 0, cell, true, fx(from), at, false)
				})
			}))
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx, children...)
	}

	// No snap-back: the first turns of the buzz, a frame or so apart, over it
	// dying down.
	early := []time.Duration{0, 20, 40, 60, 80}
	late := []time.Duration{300, 500, 700, 900, 1100}
	ms := func(in []time.Duration) []time.Duration {
		out := make([]time.Duration, len(in))
		for i, v := range in {
			out[i] = v * time.Millisecond
		}
		return out
	}
	snapshotPNGSized(t, w, dir, "cas_recoil_strip", size, func(gtx C) {
		fillRect(gtx.Ops, image.Rect(0, 0, size.X, size.Y), colBg)
		layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return strip(gtx, [2]float64{}, ms(early)) }),
			layout.Rigid(func(gtx C) D { return strip(gtx, [2]float64{}, ms(late)) }),
		)
	})

	// The optimistic display, which had already drawn the piece on the outline:
	// the snap-back, over the buzz it stops into.
	snapshotPNGSized(t, w, dir, "cas_recoil_snapback", size, func(gtx C) {
		fillRect(gtx.Ops, image.Rect(0, 0, size.X, size.Y), colBg)
		from := [2]float64{-1, 0}
		layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return strip(gtx, from, ms([]time.Duration{0, 40, 80, 120, 160})) }),
			layout.Rigid(func(gtx C) D { return strip(gtx, from, ms([]time.Duration{180, 200, 220, 240, 800})) }),
		)
	})

	// The whole game screen mid-recoil, from the state the pump sets.
	t.Run("screen", func(t *testing.T) {
		size := image.Pt(1200, 820)
		w := snapshotWindow(t, size)
		a := pieceApp()
		at := base.Add(20 * time.Millisecond)
		a.casKickAt = base
		a.casWant = map[[2]int]time.Time{}
		for _, rc := range (game.Piece{Type: game.PieceT, Row: 8, Col: 3}).Cells() {
			a.casWant[rc] = base
		}
		snapshotPNGSized(t, w, dir, "cas_recoil_screen", size, func(gtx C) {
			gtx.Now = at
			a.layout(gtx)
		})
	})

	snapshotPNGSized(t, w, dir, "cas_recoil_rest", size, func(gtx C) {
		fillRect(gtx.Ops, image.Rect(0, 0, size.X, size.Y), colBg)
		layout.UniformInset(6).Layout(gtx, func(gtx C) D {
			return drawBoard(gtx, snap, 0, cell, true, &boardFX{frame: colFocus}, base, false)
		})
	})
}
