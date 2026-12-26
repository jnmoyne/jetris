package nativeui

import (
	"image"
	"strconv"
	"testing"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"jetris/internal/engine"
	"jetris/internal/game"
)

// testCtx is a frame context of the given size whose input is disabled.
func testCtx(w, h int) C {
	var ops op.Ops
	return layout.Context{
		Ops:         &ops,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(image.Pt(w, h)),
	}
}

// Every bitmap is rectangular and drawn with '.' and 'X' only.
func TestGlyphBitmaps(t *testing.T) {
	for name, bm := range map[string][]string{
		"left": glyphLeft, "right": glyphRight, "down": glyphDown, "drop": glyphDrop,
		"cw": glyphCW, "ccw": glyphCCW, "half": glyph180, "hold": glyphHold,
		"menu": glyphMenu, "chat": glyphChat, "pad": glyphPad,
		"boards": glyphBoards, "trophy": glyphTrophy, "players": glyphPlayers,
		"speaker": glyphSpeaker, "sad": glyphSad, "happy": glyphHappy,
	} {
		if len(bm) == 0 {
			t.Fatalf("%s: empty bitmap", name)
		}
		w := len(bm[0])
		for r, row := range bm {
			if len(row) != w {
				t.Fatalf("%s row %d: width %d, want %d", name, r, len(row), w)
			}
			for c, ch := range row {
				if ch != '.' && ch != 'X' {
					t.Fatalf("%s row %d col %d: bad rune %q", name, r, c, ch)
				}
			}
		}
	}
}

// The cell grows with the window, is clamped at both ends, and shares the width
// between boards.
func TestFitCellPx(t *testing.T) {
	const cols, rows = 10, 16
	small := fitCellPx(testCtx(400, 300), cols, rows, 1, 0, 0, 8, 56)
	big := fitCellPx(testCtx(2400, 1600), cols, rows, 1, 0, 0, 8, 56)
	if small >= big {
		t.Fatalf("cell should grow with the window: small=%d big=%d", small, big)
	}
	if got := fitCellPx(testCtx(50, 40), cols, rows, 1, 0, 0, 8, 56); got != 8 {
		t.Fatalf("tiny window should clamp to the 8dp minimum, got %d", got)
	}
	if got := fitCellPx(testCtx(9000, 9000), cols, rows, 1, 0, 0, 8, 56); got != 56 {
		t.Fatalf("huge window should clamp to the 56dp maximum, got %d", got)
	}
	one := fitCellPx(testCtx(1200, 4000), cols, rows, 1, 0, 0, 1, 1000)
	four := fitCellPx(testCtx(1200, 4000), cols, rows, 4, 0, 0, 1, 1000)
	if four >= one {
		t.Fatalf("four boards must share the width: one=%d four=%d", one, four)
	}
	// Degenerate inputs do not divide by zero.
	if got := fitCellPx(testCtx(1200, 800), 0, 0, 0, 0, 0, 8, 56); got != 8 {
		t.Fatalf("degenerate dims should return the minimum, got %d", got)
	}
}

// The strip never narrows, or changes height, as the queue fills.
func TestBufferedMovesStrip(t *testing.T) {
	a := newTestApp()
	empty := a.bufferedMovesStrip(testCtx(1200, 820), nil, 0)
	if empty.Size.X == 0 || empty.Size.Y == 0 {
		t.Fatal("empty strip rendered zero-size; the slot row must always be visible")
	}
	few := a.bufferedMovesStrip(testCtx(1200, 820), [][]engine.MoveType{
		{engine.MoveLeft}, {engine.RotateCW}, {engine.MoveHardDrop},
	}, 0)
	over := make([][]engine.MoveType, 20)
	for i := range over {
		over[i] = []engine.MoveType{engine.MoveDown}
	}
	full := a.bufferedMovesStrip(testCtx(1200, 820), over, 0)
	if full.Size.X < few.Size.X {
		t.Fatalf("overflowing strip (%d px) narrower than part-filled (%d px)", full.Size.X, few.Size.X)
	}
	if empty.Size.Y != few.Size.Y {
		t.Fatalf("strip height changed when moves queued: empty=%d filled=%d", empty.Size.Y, few.Size.Y)
	}
}

func TestMoveGlyphAllMoves(t *testing.T) {
	a := newTestApp()
	for _, m := range []engine.MoveType{
		engine.MoveLeft, engine.MoveRight, engine.MoveDown,
		engine.RotateCW, engine.RotateCCW, engine.Rotate180, engine.MoveHardDrop, engine.MoveHold,
		engine.MoveType(99),
	} {
		if d := a.moveGlyph(m, 24, colFg)(looseCtx(64, 64)); d.Size.X == 0 || d.Size.Y == 0 {
			t.Fatalf("move %v rendered a zero-size glyph", m)
		}
	}
}

// looseCtx is testCtx with no minimum, so a widget's size is its own.
func looseCtx(w, h int) C {
	gtx := testCtx(w, h)
	gtx.Constraints.Min = image.Point{}
	return gtx
}

// The pad's geometry at both metrics: a square D-pad, touch arms past the 44 dp
// tap floor, and a HOLD bar that makes it taller, never wider.
func TestControlPad(t *testing.T) {
	a := newTestApp()
	for _, m := range []padMetrics{padMouse, padTouch} {
		p := padSizer{m: m, scale: 1}
		for _, enabled := range []bool{true, false} {
			gtx := looseCtx(1200, 820)
			if d := a.dpad(gtx, p, enabled); d.Size.X != d.Size.Y || d.Size.X != 3*gtx.Dp(unit.Dp(m.btn)) {
				t.Fatalf("D-pad (%+v, enabled=%v) = %v, want a %d square", m, enabled, d.Size, 3*m.btn)
			}
			plain := a.controlPad(looseCtx(1200, 820), p, enabled, false)
			hold := a.controlPad(looseCtx(1200, 820), p, enabled, true)
			if plain.Size.X == 0 || plain.Size.Y == 0 {
				t.Fatalf("pad (%+v, enabled=%v) rendered zero-size", m, enabled)
			}
			if hold.Size.X != plain.Size.X || hold.Size.Y <= plain.Size.Y {
				t.Fatalf("pad with HOLD (%+v, enabled=%v) = %v, want taller than %v at the same width", m, enabled, hold.Size, plain.Size)
			}
			if got, want := plain.Size, p.padSize(looseCtx(1200, 820), false); got != want {
				t.Fatalf("pad (%+v) = %v, padSize says %v", m, got, want)
			}
		}
	}
	if padTouch.btn < 44 || padTouch.btn <= 42 {
		t.Fatalf("touch arm = %d dp, want past the 44 dp tap floor and the 42 dp buffer chip", padTouch.btn)
	}
	if padTouch.btn <= padMouse.btn {
		t.Fatalf("touch arm = %d dp, mouse arm = %d dp: touch should be the bigger", padTouch.btn, padMouse.btn)
	}
}

// The pad stands beside the playfield in a wide column and under it in a narrow
// one, shrunk to a floor rather than clipped.
func TestFitBoardAndPad(t *testing.T) {
	const cols, rows = 10, 20
	a := newTestApp()
	wells := sideWells{hold: true, next: true}
	landscape := a.fitBoardAndPad(looseCtx(1000, 560), cols, rows, wells, true, true, true)
	if !landscape.beside {
		t.Fatalf("landscape column: pad under the board, want beside it (%+v)", landscape)
	}
	if landscape.scale != 1 {
		t.Fatalf("landscape column: pad scaled to %v, want its natural size", landscape.scale)
	}
	noPad := a.fitBoardAndPad(looseCtx(1000, 560), cols, rows, wells, true, false, true)
	if noPad.cell < landscape.cell || noPad.beside {
		t.Fatalf("no pad: cell %d beside=%v, want at least the flanked cell %d and no placement", noPad.cell, noPad.beside, landscape.cell)
	}
	portrait := a.fitBoardAndPad(looseCtx(560, 1000), cols, rows, wells, true, true, true)
	if portrait.beside {
		t.Fatalf("portrait column: pad beside the board, want under it (%+v)", portrait)
	}
	if portrait.scale != 1 {
		t.Fatalf("portrait column: pad scaled to %v, want its natural size", portrait.scale)
	}
	// Narrower than the pad's natural row (a playfield at its cell floor is
	// fitCellPx's business).
	for _, sz := range []image.Point{{X: 200, Y: 900}, {X: 240, Y: 900}} {
		gtx := looseCtx(sz.X, sz.Y)
		plan := a.fitBoardAndPad(gtx, cols, rows, wells, true, true, true)
		if plan.scale >= 1 || plan.scale < padMinScale {
			t.Fatalf("%v column: pad scale %v, want shrunk within [%v, 1)", sz, plan.scale, padMinScale)
		}
		if plan.width > sz.X {
			t.Fatalf("%v column: %+v is %d px wide", sz, plan, plan.width)
		}
	}
	// The minimum window's competitive column.
	minGtx := looseCtx(387, 506)
	minPlan := a.fitBoardAndPad(minGtx, cols, rows, wells, true, true, true)
	if minPlan.width > 387 {
		t.Fatalf("minimum window: %+v is %d px wide", minPlan, minPlan.width)
	}
	if h := minPlan.cell*(8*rows+2)/8 + minGtx.Dp(90) + minPlan.padSize(minGtx, true).Y + minGtx.Dp(13); !minPlan.beside && h > 506+minGtx.Dp(24) {
		t.Fatalf("minimum window: the board and the pad under it stand %d px tall in a 506 px column", h)
	}
	if minPlan.scale < padMinScaleY {
		t.Fatalf("minimum window: pad scale %v, under its floor %v", minPlan.scale, padMinScaleY)
	}
	// The board's column in the default, a 2560×1440 and a 4K window: the cell
	// keeps growing, and only the default window shrinks the pad beside it.
	last := 0
	for i, sz := range []image.Point{{X: 782, Y: 668}, {X: 1892, Y: 1288}, {X: 3172, Y: 2008}} {
		gtx := looseCtx(sz.X, sz.Y)
		plan := a.fitBoardAndPad(gtx, cols, rows, wells, true, true, true)
		if plan.cell <= last {
			t.Fatalf("%v column: cell %d px, want more than the %d px of the smaller column", sz, plan.cell, last)
		}
		minScale := float32(1)
		if i == 0 {
			minScale = padSideScale
		}
		if !plan.beside || plan.scale < minScale {
			t.Fatalf("%v column: %+v, want the pad beside the board at %v of its natural size or more", sz, plan, minScale)
		}
		if plan.width > sz.X {
			t.Fatalf("%v column: %+v is %d px wide", sz, plan, plan.width)
		}
		last = plan.cell
	}
	if last <= 56 {
		t.Fatalf("a 4K window's column: cell %d px, want past the 56 dp cap the default window's playfield used to stop at", last)
	}
	// An iPad's board columns, landscape (11" and 10.2") and portrait: the arms
	// stay past the 44 dp tap floor.
	a.touchUI = true
	for _, c := range []struct {
		sz   image.Point
		rows int
	}{{image.Pt(759, 516), rows}, {image.Pt(702, 460), rows}, {image.Pt(447, 906), rows}} {
		gtx := looseCtx(c.sz.X, c.sz.Y)
		plan := a.fitBoardAndPad(gtx, cols, c.rows, wells, true, true, true)
		if plan.m != padTouch || plan.px(gtx, plan.m.btn) < gtx.Dp(44) {
			t.Fatalf("touch pad in a %v column: %+v, want the touch metrics, their arms 44 dp or more", c.sz, plan)
		}
		if plan.width > c.sz.X {
			t.Fatalf("touch pad in a %v column: %+v is %d px wide", c.sz, plan, plan.width)
		}
	}
}

// The wells stand next to the playfield and the pads outside them, all centered
// on its height.
func TestFlankGeom(t *testing.T) {
	gaps := flankGaps{padWell: 12, well: 10, pad: 24}
	for _, c := range []struct{ padW, wellW, want int }{
		{144, 100, 266}, {0, 100, 110}, {144, 0, 168}, {0, 0, 0},
	} {
		if got := gaps.side(c.padW, c.wellW); got != c.want {
			t.Errorf("side(pad %d, well %d) = %d, want %d", c.padW, c.wellW, got, c.want)
		}
	}
	for _, c := range []struct{ left, right, maxW, wantL, wantR int }{
		{266, 282, 900, 282, 282}, // the narrower side grows to the other's
		{282, 266, 900, 282, 282},
		{266, 282, 756, 274, 282}, // as far as there is room
		{266, 282, 700, 266, 282}, // and not at all without any
	} {
		if l, r := evenSides(c.left, c.right, 200, c.maxW); l != c.wantL || r != c.wantR {
			t.Errorf("evenSides(%d, %d) in %d px = %d, %d, want %d, %d", c.left, c.right, c.maxW, l, r, c.wantL, c.wantR)
		}
	}
	for _, c := range []struct {
		boardH, h int
		bottom    bool
		want      int
	}{{600, 100, false, 250}, {600, 100, true, 500}, {300, 400, false, 0}, {300, 400, true, 0}} {
		if got := padTop(c.boardH, c.h, c.bottom); got != c.want {
			t.Errorf("padTop(%d, %d, %v) = %d, want %d", c.boardH, c.h, c.bottom, got, c.want)
		}
	}
}

// The box is the same size in every state, so it never moves off the
// playfield's middle.
func TestHoldWell(t *testing.T) {
	a := newTestApp()
	empty := a.holdWell(looseCtx(400, 400), game.PieceI, false, false, 24)
	if empty.Size.X == 0 || empty.Size.Y == 0 {
		t.Fatal("empty HOLD box rendered zero-size")
	}
	for _, pt := range []game.PieceType{game.PieceI, game.PieceO, game.PieceT} {
		for _, used := range []bool{false, true} {
			if d := a.holdWell(looseCtx(400, 400), pt, true, used, 24); d.Size != empty.Size {
				t.Fatalf("HOLD box holding %v (used=%v) = %v, want the empty box's %v", pt, used, d.Size, empty.Size)
			}
		}
	}
	// As wide as the NEXT well across the playfield.
	next := a.nextWell(looseCtx(400, 400), []game.PieceType{game.PieceT}, 24)
	if next.Size.X != empty.Size.X {
		t.Fatalf("HOLD box width %d, want the NEXT well's %d", empty.Size.X, next.Size.X)
	}
}

// The whole game screen lays out at any window size, at the display's own
// metric.
func TestGameScreenReactive(t *testing.T) {
	for _, sz := range []image.Point{{X: 640, Y: 480}, {X: 1200, Y: 820}, {X: 2560, Y: 1440}} {
		a := newTestApp()
		enterGame(a, queuedEngine(), seatAlice, seatBob)
		gtx := testCtx(sz.X, sz.Y)
		if d := a.layout(gtx); d.Size.X == 0 || d.Size.Y == 0 {
			t.Fatalf("game screen at %v rendered zero-size", sz)
		}
		if a.form.w != sz.X || a.form.h != sz.Y {
			t.Fatalf("game screen at %v laid out as %d×%d dp — the frame's metric was stretched", sz, a.form.w, a.form.h)
		}
	}
}

// The board is centered over the strip, so a change of its height would move
// the playfield on every key press. (An empty pixel label is taller than a real
// one.)
func TestBufferedMovesStripCaptionKeepsHeight(t *testing.T) {
	a := newTestApp()
	for _, scale := range []float32{1, 2} {
		ctx := func() C {
			gtx := looseCtx(1200, 820)
			gtx.Metric = unit.Metric{PxPerDp: scale, PxPerSp: scale}
			return gtx
		}
		few := [][]engine.MoveType{{engine.MoveLeft}, {engine.MoveDown}}
		grouped := [][]engine.MoveType{{engine.MoveLeft, engine.MoveDown, engine.RotateCW}, {engine.MoveHardDrop}, {engine.MoveDown, engine.MoveDown}}
		many := make([][]engine.MoveType, 12)
		for i := range many {
			many[i] = []engine.MoveType{engine.MoveDown}
		}
		idle := a.bufferedMovesStrip(ctx(), nil, 0).Size.Y
		for _, c := range []struct {
			name  string
			moves [][]engine.MoveType
		}{{"one batch", few[:1]}, {"queued", few}, {"grouped", grouped}, {"two digits queued", many}} {
			if h := a.bufferedMovesStrip(ctx(), c.moves, 3).Size.Y; h != idle {
				t.Fatalf("at %vx, %s: strip height %d px, idle %d px — the board over it would jump", scale, c.name, h, idle)
			}
		}
	}
}

// Only the count changes with the queue, and a three-digit one still fits
// inside the compact screen's strip.
func TestBufferedCaption(t *testing.T) {
	head, empty := bufferedCaption(0)
	if empty != "0" {
		t.Fatalf("empty buffer's count is %q, want %q", empty, "0")
	}
	for _, n := range []int{1, 3, 8, 12, 137} {
		h, c := bufferedCaption(n)
		if h != head {
			t.Fatalf("caption label changed at %d queued: %q, want %q", n, h, head)
		}
		if c != strconv.Itoa(n) {
			t.Fatalf("count at %d queued is %q, want %q", n, c, strconv.Itoa(n))
		}
	}
	a := newTestApp()
	a.form.compact = true
	gtx := testCtx(390, 780)
	strip := a.stripWidth(gtx)
	headW := a.pixelWidth(gtx, unit.Sp(8), head)
	lead := (strip - headW) / 2
	if lead < 0 {
		t.Fatalf("compact label %d px wide, past the %d px strip it sits on", headW, strip)
	}
	if end := lead + headW + gtx.Dp(capCountGap) + a.pixelWidth(gtx, unit.Sp(8), "137"); end > strip {
		t.Fatalf("compact caption ends at %d px with a three-digit count, past the %d px strip", end, strip)
	}
}

// The strip is as wide as its slot row whatever it shows: the board is centered
// on it.
func TestBufferedMovesStripWidthIsConstant(t *testing.T) {
	a := newTestApp()
	many := make([][]engine.MoveType, 12)
	for i := range many {
		many[i] = []engine.MoveType{engine.MoveDown}
	}
	grouped := [][]engine.MoveType{{engine.MoveDown, engine.MoveDown, engine.MoveDown}, {engine.MoveLeft, engine.MoveLeft}, {engine.MoveDown}}
	want := a.stripWidth(looseCtx(1200, 820))
	for _, c := range []struct {
		name    string
		batches [][]engine.MoveType
	}{{"empty", nil}, {"few", grouped[:1]}, {"grouped", grouped}, {"overflowing", many}} {
		if w := a.bufferedMovesStrip(looseCtx(1200, 820), c.batches, 3).Size.X; w != want {
			t.Fatalf("%s: strip width %d px, want the slot row's %d — the board over it would shift", c.name, w, want)
		}
	}
}
