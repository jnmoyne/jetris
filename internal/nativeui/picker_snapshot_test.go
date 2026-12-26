package nativeui

// Renders the login screen's connection page to PNGs for inspection. Skipped
// unless FW_SNAPSHOT_DIR is set (needs a GPU):
//
//	FW_SNAPSHOT_DIR=/tmp go test ./internal/nativeui/ -run TestPickerSnapshots

import (
	"image"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	"gioui.org/gpu/headless"
	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"jetris/internal/config"
	"jetris/internal/prefs"
)

func TestPickerSnapshots(t *testing.T) {
	dir := os.Getenv("FW_SNAPSHOT_DIR")
	if dir == "" {
		t.Skip("set FW_SNAPSHOT_DIR to render picker snapshots")
	}
	w, err := headless.NewWindow(1200, 820)
	if err != nil {
		t.Fatalf("headless window: %v", err)
	}
	defer w.Release()

	origDialable := dialable
	defer func() { dialable = origDialable }()
	a := NewWithPicker(config.Config{}, []string{"alpha", "beta", "demo", "prod-cluster"}, "beta",
		append(prefs.DefaultFavorites(), prefs.Favorite{Label: "home lab", URL: "nats://192.168.1.20:4222"}))
	a.th = newTestApp().th
	a.connRefreshed = true // no refresh on opening: the results below are the picture
	a.connCtxURLs["beta"] = "nats://beta.example.com:4222"
	a.connProbes[urlKey(prefs.JetrisUS.URL)] = probeResult{ok: true, msg: "✓ nats://demo.nats.io:4222 · Core NATS ping 38 ms · 3 players · 1 agent online", rtt: 38 * time.Millisecond, players: 3, agents: 1, lobby: true}
	a.connProbes[urlKey(prefs.DefaultFavorites()[0].URL)] = probeResult{ok: true, msg: "✓ · Core NATS ping 12 ms · 1 player online", rtt: 12 * time.Millisecond, players: 1, lobby: true}
	a.connProbes[urlKey("nats://192.168.1.20:4222")] = probeResult{msg: "✗ dial tcp 192.168.1.20:4222: connection refused"}
	// The round is over: the list is sorted by ping, the fastest selected.
	a.connRoundDone = true
	a.applyRefreshRound()

	for _, st := range []struct {
		name  string
		setup func()
	}{
		{"browser", func() { a.connSel = urlKey(prefs.JetrisUS.URL) }},
		{"browser_add", func() { a.connAddOpen = true; a.connSecClosed[secContexts] = true }},
		{"lan", func() { a.connAddOpen = false; a.connSecClosed[secContexts] = false; a.connTab = connTabLAN }},
		{"browser_update", func() {
			a.connTab = connTabBrowser
			a.NotifyUpdate("v0.6.0", "https://github.com/jnmoyne/jetris/releases/tag/v0.6.0")
		}},
		{"browser_reset", func() { a.connResetOpen = true }},
		{"browser_undialable", func() {
			// As in the browser build: nats:// rows greyed out.
			a.connResetOpen = false
			dialable = func(u string) bool { return strings.HasPrefix(u, "ws://") || strings.HasPrefix(u, "wss://") }
		}},
		{"browser_refreshing", func() {
			// A refresh round in progress.
			dialable = origDialable
			for _, f := range prefs.DefaultFavorites() {
				a.connRound[urlKey(f.URL)] = true
				a.connProbing[urlKey(f.URL)] = true
			}
		}},
		{"browser_outdated", func() {
			// A list from an earlier release: two Jetris servers by their old
			// IPs, one still answering. Both read OUTDATED under the failed
			// row, with the cleanup row below them.
			a.connRound = map[string]bool{}
			a.connProbing = map[string]bool{}
			a.connSecClosed[secContexts] = true
			oldEU := prefs.Favorite{Label: "Jetris EU central", URL: "ws://172.239.19.14:4223"}
			oldAP := prefs.Favorite{Label: "Jetris AP south", URL: "nats://172.104.188.44:4222"}
			a.favorites = append(a.favorites, oldEU, oldAP)
			a.connProbes[urlKey(oldEU.URL)] = probeResult{ok: true, msg: "✓ · Core NATS ping 9 ms · nobody online", rtt: 9 * time.Millisecond, lobby: true}
			a.connProbes[urlKey(oldAP.URL)] = probeResult{msg: "✗ dial tcp 172.104.188.44:4222: i/o timeout"}
			a.connPicked = false
			a.connRoundDone = true
			a.applyRefreshRound()
			a.connBrowserLst.ScrollTo(len(a.favorites) + 1) // the outdated rows and the cleanup row
		}},
	} {
		st.setup()
		var ops op.Ops
		gtx := layout.Context{
			Ops:         &ops,
			Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
			Constraints: layout.Exact(image.Pt(1200, 820)),
			// A live source: a disabled context greys every widget
			// (snapshotPNGSized).
			Source: new(input.Router).Source(),
		}
		a.layout(gtx)
		if err := w.Frame(&ops); err != nil {
			t.Fatalf("frame %s: %v", st.name, err)
		}
		img := image.NewRGBA(image.Rect(0, 0, 1200, 820))
		if err := w.Screenshot(img); err != nil {
			t.Fatalf("screenshot %s: %v", st.name, err)
		}
		f, err := os.Create(dir + "/picker_" + st.name + ".png")
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
}
