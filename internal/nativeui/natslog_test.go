package nativeui

import (
	"image"
	"testing"
	"time"

	"gioui.org/f32"
	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
)

// msgSectionFrame lays the NATS message section out through a real input router,
// for the divider's drag, and returns the strip's height.
func msgSectionFrame(a *App, r *input.Router, h int, queue ...pointer.Event) int {
	var ops op.Ops
	gtx := layout.Context{
		Ops:         &ops,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Source:      r.Source(),
		Constraints: layout.Constraints{Max: image.Pt(900, h)},
	}
	dims := a.natsMsgSection(gtx)
	r.Frame(&ops)
	for _, e := range queue {
		r.Queue(e)
	}
	return dims.Size.Y - gtx.Dp(unit.Dp(msgDividerH))
}

func TestMsgPanelDividerDrag(t *testing.T) {
	a := newTestApp()
	var r input.Router
	const winH = 600

	press := func(y float32) pointer.Event {
		return pointer.Event{
			Kind: pointer.Press, Source: pointer.Mouse,
			Buttons: pointer.ButtonPrimary, Position: f32.Pt(400, y),
		}
	}
	drag := func(y float32) pointer.Event {
		return pointer.Event{
			Kind: pointer.Move, Source: pointer.Mouse,
			Buttons: pointer.ButtonPrimary, Position: f32.Pt(400, y),
		}
	}
	release := func(y float32) pointer.Event {
		return pointer.Event{
			Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(400, y),
		}
	}

	// By default 20% of the window, at least msgPanelHeight.
	base := msgSectionFrame(a, &r, winH, press(6))
	if want := max(msgPanelHeight, winH*20/100); base != want {
		t.Fatalf("default strip height = %d, want %d", base, want)
	}

	// Grabbed at y=6 and pulled 100px up.
	msgSectionFrame(a, &r, winH, drag(-94))
	if got := msgSectionFrame(a, &r, winH); got != base+100 {
		t.Errorf("after dragging up 100px: strip height = %d, want %d", got, base+100)
	}

	msgSectionFrame(a, &r, winH, drag(2000), release(2000))
	if got := msgSectionFrame(a, &r, winH); got != msgPanelMinH {
		t.Errorf("after dragging down past the window: strip height = %d, want the %d floor", got, msgPanelMinH)
	}
}

// The rows of one atomic batch share an ordinal, and so a tint, that its
// neighbours do not have.
func TestMsgGroupOrdinals(t *testing.T) {
	a := newTestApp()
	a.msgShow = true
	rec := func(batchID string) {
		a.recordStreamMsg(time.Now(), "jetris.game.g1.playfield.cell.1.1", []byte(`{}`), batchID)
	}
	rec("batch-A")
	rec("batch-A")
	rec("") // a publish of its own between two cells of the batch
	rec("batch-A")
	rec("batch-B")

	if len(a.msgLog) != 5 {
		t.Fatalf("recorded %d messages, want 5", len(a.msgLog))
	}
	g := func(i int) int { return a.msgLog[i].group }
	if g(0) != g(1) || g(0) != g(3) {
		t.Errorf("batch-A rows have ordinals %d/%d/%d, want one shared ordinal", g(0), g(1), g(3))
	}
	if g(2) == g(0) {
		t.Errorf("the interleaved single publish shares batch-A's ordinal %d", g(2))
	}
	if a.msgLog[2].batched {
		t.Error("a single-message publish is marked as part of a transaction")
	}
	if g(4) == g(0) {
		t.Error("batch-B reuses batch-A's ordinal; neighbouring transactions would share a tint")
	}
	if c0, c4 := g(0)%len(msgGroupPalette), g(4)%len(msgGroupPalette); c0 == c4 {
		t.Errorf("batch-A and batch-B both tint with palette slot %d", c0)
	}

	if a.msgLog[0].batch != "batch-A" {
		t.Errorf("row 0 kept batch id %q, want %q", a.msgLog[0].batch, "batch-A")
	}
	if got := shortBatchID("8f3a2c91d4"); got != "8f3a2c" {
		t.Errorf("shortBatchID trimmed to %q, want %q", got, "8f3a2c")
	}
	if got := shortBatchID("ab"); len(got) != msgBatchIDLen {
		t.Errorf("shortBatchID(%q) = %q (%d chars), want the gutter padded to %d so columns stay aligned",
			"ab", got, len(got), msgBatchIDLen)
	}

	for i := 0; i < msgGroupCap*2; i++ {
		rec(string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	if len(a.msgGroupOf) > msgGroupCap {
		t.Errorf("batch ordinal map grew to %d entries, cap is %d", len(a.msgGroupOf), msgGroupCap)
	}
}

// A payload that is not JSON (a link note) keeps its multi-byte characters.
func TestJSONSpansKeepsTheText(t *testing.T) {
	for _, s := range []string{`{"id":"né","n":-1.5,"ok":true}`, "reconnected — after 3s", ""} {
		got := ""
		for _, span := range jsonSpans(s) {
			got += span.text
		}
		if got != s {
			t.Errorf("jsonSpans(%q) draws %q", s, got)
		}
	}
}
