package nativeui

// Opt-in (needs a GPU): the control pad's placement and sizes on a live game,
// at a tablet's two viewports and the default desktop window.

import (
	"fmt"
	"image"
	"testing"

	"jetris/internal/config"
)

func TestPadSnapshots(t *testing.T) {
	dir := snapshotDir(t)
	cases := []struct {
		name  string
		size  image.Point
		touch bool
		noPad bool
	}{
		{"pad_touch_landscape", image.Pt(1180, 740), true, false}, // an 11" tablet, under the browser's toolbar
		{"pad_touch_portrait", image.Pt(820, 1100), true, false},
		{"pad_mouse_desktop", image.Pt(1280, 820), false, false},
		{"pad_off_desktop", image.Pt(1280, 820), false, true},
	}
	for i, c := range cases {
		w := snapshotWindow(t, c.size)
		a := newTestApp()
		a.touchUI = c.touch
		a.padShown = !c.noPad
		enterGame(a, liveEngine(t, fmt.Sprintf("pad-shots-%d", i), config.ModeCompetitive), seatAlice, seatBob)
		snapshotPNGSized(t, w, dir, c.name, c.size, func(gtx C) { a.layout(gtx) })
	}
}
