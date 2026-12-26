package nativeui

// Opt-in (needs a GPU): the overlay at several points of the show.

import (
	"image"
	"testing"
	"time"

	"gioui.org/op/paint"
)

func TestFireworksSnapshots(t *testing.T) {
	dir := snapshotDir(t)
	size := image.Pt(1200, 820)
	w := snapshotWindow(t, size)

	start := time.Unix(1_000_000, 0)
	fw := newFireworksShow(start)
	// One Synadia burst in the early frames, whatever the show rolled.
	fw.rockets[1].synadia = true
	t.Logf("show cycle: %v", fw.cycle)

	for _, dt := range []time.Duration{
		700 * time.Millisecond,
		1600 * time.Millisecond,
		2500 * time.Millisecond,
		4 * time.Second,
		6 * time.Second,
		fw.cycle + 2500*time.Millisecond, // in the second cycle
	} {
		snapshotPNGSized(t, w, dir, "fw_"+dt.String(), size, func(gtx C) {
			gtx.Now = start.Add(dt)
			paint.Fill(gtx.Ops, colBg)
			fireworksOverlay(gtx, fw)
		})
	}
}
