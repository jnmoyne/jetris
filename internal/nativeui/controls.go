package nativeui

// On-screen arcade controls (the D-pad and face buttons) and the buffered-moves
// ("MOVE BUFFER") strip for the game screen. Everything here is drawn in the 8-bit chrome: blocky
// bitmap glyphs built from fillRect squares, the pixel face for labels, chunky
// borders and hard shadows — no smooth icon fonts, keeping the 80's low-res
// look at any window size.

import (
	"fmt"
	"image"
	"math"
	"strconv"
	"time"

	"gioui.org/f32"
	"gioui.org/io/semantic"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/engine"
)

// The D-pad arms' semantic labels (what the tests find the buttons by, the
// way the playfield is found by playfieldLabel).
const (
	padLeftLabel   = "pad left"
	padRightLabel  = "pad right"
	padDownLabel   = "pad down"
	padRotateLabel = "pad rotate"
)

// Blocky glyph bitmaps ('X' = filled square) for the control pad and the
// move-buffer chips, scaled square-by-square so they stay crisp and low-res.
var (
	glyphLeft = []string{
		"...X....",
		"..XX....",
		".XXXXXXX",
		"XXXXXXXX",
		"XXXXXXXX",
		".XXXXXXX",
		"..XX....",
		"...X....",
	}
	glyphRight = []string{
		"....X...",
		"....XX..",
		"XXXXXXX.",
		"XXXXXXXX",
		"XXXXXXXX",
		"XXXXXXX.",
		"....XX..",
		"....X...",
	}
	glyphDown = []string{
		"..XXXX..",
		"..XXXX..",
		"..XXXX..",
		"..XXXX..",
		"XXXXXXXX",
		".XXXXXX.",
		"..XXXX..",
		"...XX...",
	}
	// glyphDrop is the hard-drop icon: a down arrow slamming onto a floor bar.
	glyphDrop = []string{
		"..XXXX..",
		"..XXXX..",
		"XXXXXXXX",
		".XXXXXX.",
		"..XXXX..",
		"...XX...",
		"........",
		"XXXXXXXX",
	}
	// glyphCW is the clockwise-rotate icon: a blocky ring open on the right,
	// its top arc ending in a down-pointing arrowhead (curling over the top
	// and diving down the right side = clockwise). glyphCCW is its mirror.
	glyphCW = []string{
		"..XXXXX..",
		".XXXXXXX.",
		"XXX.XXXXX",
		"XX...XXX.",
		"XX....X..",
		"XX.......",
		"XXX...XXX",
		".XXXXXXX.",
		"..XXXXX..",
	}
	glyphCCW = mirrored(glyphCW)
	// glyph180 is the half-turn icon: two curved arrows chasing each other
	// round a ring — the top one running right and diving at its end, the
	// bottom one the same through the middle — so the bitmap is itself
	// turned half way round, which is what the button does.
	glyph180 = []string{
		"..XXXX...",
		".X..XXXXX",
		"X....XXX.",
		"X.....X..",
		".........",
		"..X.....X",
		".XXX....X",
		"XXXXX..X.",
		"...XXXX..",
	}
	// glyphHold is the hold icon: two arrows trading places (⇄) — the swap
	// symbol the phone versions of the game put on their hold button — as a
	// blocky 9-row bitmap so it scales like the 8-row arrows.
	glyphHold = []string{
		".....XX.",
		"XXXXXXXX",
		"XXXXXXXX",
		".....XX.",
		"........",
		".XX.....",
		"XXXXXXXX",
		"XXXXXXXX",
		".XX.....",
	}
	// The game bar's switch icons (gamescreen.go), in the same blocky
	// language: the three-bar menu that shows the menu column, a speech
	// bubble for the chat strip, the D-pad cross for the on-screen pad. None
	// of them closes a window — every one is a switch that shows what it
	// hides, so there is no ✕ among them.
	glyphMenu = []string{
		"XXXXXXXX",
		"XXXXXXXX",
		"........",
		"XXXXXXXX",
		"XXXXXXXX",
		"........",
		"XXXXXXXX",
		"XXXXXXXX",
	}
	glyphChat = []string{
		".XXXXXX.",
		"XXXXXXXX",
		"XX....XX",
		"XXXXXXXX",
		"XX....XX",
		"XXXXXXXX",
		".XXXXXX.",
		"..XX....",
	}
	glyphPad = []string{
		"..XXXX..",
		"..XXXX..",
		"XXXXXXXX",
		"XXXXXXXX",
		"XXXXXXXX",
		"XXXXXXXX",
		"..XXXX..",
		"..XXXX..",
	}
	// glyphTrophy marks a winner (winnerMark, lobby.go). Drawn rather than
	// typed: a text trophy needs a font that has U+1F3C6, and since Gio
	// v0.10 none within reach does — it shapes to .notdef and comes out a
	// tofu box — while a bitmap is the same on every platform and in the
	// same language as the rest of this app's icons. Nine rows like the
	// rotate arrows: the rim, a bowl with a handle either side, the stem,
	// and the base.
	glyphTrophy = []string{
		"XXXXXXXXX",
		"XXXXXXXXX",
		"X.XXXXX.X",
		"X.XXXXX.X",
		"..XXXXX..",
		"...XXX...",
		"....X....",
		"..XXXXX..",
		".XXXXXXX.",
	}
	// glyphPlayers switches the lobby's players column on and off (lobby.go):
	// two figures side by side, which is what the column beside the games
	// actually lists — everyone else in here.
	glyphPlayers = []string{
		"XXX.XXX",
		"XXX.XXX",
		".X...X.",
		".......",
		"XXX.XXX",
		"XXX.XXX",
		"XXX.XXX",
		"XXX.XXX",
	}
	// glyphBoards switches the opponents' playfields on and off (gamescreen.go):
	// two wells side by side, the second one part-filled, which is what the
	// strip it opens actually shows.
	glyphBoards = []string{
		"XXX.XXX.",
		"X.X.X.X.",
		"X.X.X.X.",
		"X.X.X.X.",
		"X.X.XXX.",
		"X.X.XXX.",
		"XXX.XXX.",
		"........",
	}
	// glyphSpeaker marks who is heard (voice.go): beside a name in the
	// legend, on an opponent's board label, in the strip over the board when
	// the menu is away. The bar's mic button is NOT a bitmap: micIcon.
	glyphSpeaker = []string{
		"...X....",
		"..XX..X.",
		"XXXX.X.X",
		"XXXX.X.X",
		"XXXX.X.X",
		"XXXX.X.X",
		"..XX..X.",
		"...X....",
	}
)

// mirrored flips a glyph bitmap horizontally (derives the CCW rotate arrow
// from the CW one).
func mirrored(bm []string) []string {
	out := make([]string, len(bm))
	for i, row := range bm {
		b := []byte(row)
		for l, r := 0, len(b)-1; l < r; l, r = l+1, r-1 {
			b[l], b[r] = b[r], b[l]
		}
		out[i] = string(b)
	}
	return out
}

// flipped mirrors a glyph bitmap vertically (derives the fold-down arrow from
// the fold-up one).
func flipped(bm []string) []string {
	out := make([]string, len(bm))
	for i := range bm {
		out[i] = bm[len(bm)-1-i]
	}
	return out
}

// pixelGlyph draws bitmap bm as filled squares scaled so the glyph is px tall,
// at the current transform origin. Returns the drawn size.
func pixelGlyph(gtx C, bm []string, px int, col colorN) D {
	rows := len(bm)
	if rows == 0 {
		return D{}
	}
	cols := len(bm[0])
	u := px / rows
	if u < 1 {
		u = 1
	}
	for r, row := range bm {
		for c := 0; c < len(row); c++ {
			if row[c] == 'X' {
				fillRect(gtx.Ops, image.Rect(c*u, r*u, (c+1)*u, (r+1)*u), col)
			}
		}
	}
	return D{Size: image.Pt(cols*u, rows*u)}
}

// glyphWidget wraps pixelGlyph as a layout.Widget at a dp-specified height.
func glyphWidget(bm []string, size unit.Dp, col colorN) layout.Widget {
	return func(gtx C) D { return pixelGlyph(gtx, bm, gtx.Dp(size), col) }
}

// colTransparent is no colour at all: micIcon's "no slash".
var colTransparent = colorN{}

// micIcon is the bar's mic button's microphone (voice.go), drawn as paths
// rather than as one of the bitmaps above: the one icon in the bar that
// strangers have to read at a glance — it says "voice" and, with the slash
// through it, "muted, tap to talk" — so it is the microphone every call
// app draws, the capsule on its cradle, smooth at any size. size is its
// height; col its colour; slash the diagonal's, colTransparent for none.
// The geometry is the common 24-unit icon grid, scaled to size.
func micIcon(gtx C, size unit.Dp, col, slash colorN) D {
	h := float32(gtx.Dp(size))
	u := h / 24
	pt := func(x, y float32) f32.Point { return f32.Pt(x*u, y*u) }
	px := func(v float32) int { return int(math.Round(float64(v * u))) }
	rect := func(x0, y0, x1, y1 float32) image.Rectangle { return image.Rect(px(x0), px(y0), px(x1), px(y1)) }
	// The capsule: a rounded rectangle, three units wide either side of the
	// axis, from the top down to the cradle's middle.
	r := px(2.5)
	rr := clip.RRect{Rect: rect(9.5, 1.5, 14.5, 12.5), SE: r, SW: r, NE: r, NW: r}
	paint.FillShape(gtx.Ops, col, rr.Op(gtx.Ops))
	// The cradle: a half circle under the capsule, stroked, its ends up at
	// the capsule's waist, with clear ground between the two.
	var p clip.Path
	p.Begin(gtx.Ops)
	p.MoveTo(pt(5.5, 10.5))
	p.ArcTo(pt(12, 10.5), pt(12, 10.5), -math.Pi) // the half through the bottom (a positive angle turns through the top)
	paint.FillShape(gtx.Ops, col, clip.Stroke{Path: p.End(), Width: 1.7 * u}.Op())
	// The stem and the base.
	paint.FillShape(gtx.Ops, col, clip.Rect(rect(11.1, 17.5, 12.9, 20.5)).Op())
	paint.FillShape(gtx.Ops, col, clip.Rect(rect(7.5, 20.5, 16.5, 22.3)).Op())
	if slash.A != 0 {
		// The slash: corner to corner over the microphone, in its own colour.
		var d clip.Path
		d.Begin(gtx.Ops)
		d.MoveTo(pt(3.5, 3.5))
		d.LineTo(pt(20.5, 20.5))
		paint.FillShape(gtx.Ops, slash, clip.Stroke{Path: d.End(), Width: 2.2 * u}.Op())
	}
	return D{Size: image.Pt(int(h), int(h))}
}

// moveGlyph is the chip/pad symbol for one move: blocky bitmap arrows for the
// shifts and the hard drop, blocky circular arrows for the rotations — one
// glyph language shared by the buffer chips and the control pad.
func (a *App) moveGlyph(m engine.MoveType, size unit.Dp, col colorN) layout.Widget {
	switch m {
	case engine.MoveLeft:
		return glyphWidget(glyphLeft, size, col)
	case engine.MoveRight:
		return glyphWidget(glyphRight, size, col)
	case engine.MoveDown:
		return glyphWidget(glyphDown, size, col)
	case engine.MoveGravity:
		// A row of gravity queued among the player's moves: the soft
		// drop's arrow, faded — the engine's step, not a press.
		return glyphWidget(glyphDown, size, withAlpha(col, 0.45))
	case engine.MoveHardDrop:
		return glyphWidget(glyphDrop, size, col)
	case engine.RotateCW:
		return glyphWidget(glyphCW, size, col)
	case engine.RotateCCW:
		return glyphWidget(glyphCCW, size, col)
	case engine.Rotate180:
		return glyphWidget(glyph180, size, col)
	case engine.MoveHold:
		return glyphWidget(glyphHold, size, col)
	}
	return a.pixel(unit.Sp(11), "?", col).Layout
}

// bufferedSlots is how many chip slots the move-buffer strip always shows;
// moves beyond it collapse into a "+N" overflow marker. bufPopDur is the
// pop-in animation length of a freshly queued chip.
const (
	bufferedSlots = 8
	bufPopDur     = 200 * time.Millisecond
	// capCountGap is the gap in dp between the strip's centered MOVE BUFFER
	// label and the count that hangs off its right.
	capCountGap = 8
)

// stripChip is the move-buffer strip's chip side and inter-chip gap in px.
// The compact screen (formfactor.go) uses a smaller chip: the full-size row
// is 392 dp wide — wider than a phone — and the board is centered on the
// strip, so an oversized row would both spill off the screen and pull the
// playfield off it.
func (a *App) stripChip(gtx C) (chip, gap int) {
	if a.form.compact {
		return gtx.Dp(30), gtx.Dp(5)
	}
	return gtx.Dp(42), gtx.Dp(7)
}

// stripWidth is the move-buffer strip's width in px: its row of chip slots
// (the label over them is narrower). fitBoardAndPad plans around it, as the
// strip is wider than the playfield at most cell sizes.
func (a *App) stripWidth(gtx C) int {
	chip, gap := a.stripChip(gtx)
	return bufferedSlots * (chip + gap)
}

// stripReservedY is the vertical room the move-buffer strip and its inset
// take under the playfield, which fitBoardAndPad keeps for it.
func (a *App) stripReservedY(gtx C) int {
	if a.form.compact {
		return gtx.Dp(66)
	}
	return gtx.Dp(90)
}

// bufferedMovesStrip is the player's move-buffer readout under the board: a
// row of chunky slots that fill with arrow glyphs as inputs queue behind the
// in-flight batch publish (very visible on a high-RTT server) and drain as
// each buffered move's own publish starts. The moves that will go out
// together as one atomic batch (Engine.BufferedBatches) are shown the way
// the NATS messages panel shows a transaction's rows: a wash of the batch's
// color behind them, spanning the group, and a bracket in that color along
// the bottom, closed by a stub at either end — successive batches taking
// successive colors of msgGroupPalette, numbered from the batches the
// engine has taken so far (firstOrdinal) so a batch keeps its color as the
// queue drains. The dim empty slots are always there while playing, so a
// filling buffer is impossible to miss, and the strip is always exactly as
// wide as the slot row — the board is centered on it, and a caption or an
// overflow count that changed its width would shift the playfield with
// every queued move; past the slots the last one counts the rest — and a
// freshly queued glyph pops in with an overshoot. Over the slots sits the
// one caption the strip ever shows: MOVE BUFFER and the number queued.
func (a *App) bufferedMovesStrip(gtx C, batches [][]engine.MoveType, firstOrdinal int) D {
	chip, gap := a.stripChip(gtx)
	now := gtx.Now
	// The queue flat: each move with its batch's color and whether it opens
	// or closes its batch.
	type slot struct {
		m           engine.MoveType
		col         colorN
		first, last bool
	}
	var slots []slot
	for i, b := range batches {
		c := msgGroupPalette[(firstOrdinal+i)%len(msgGroupPalette)]
		for j, m := range b {
			slots = append(slots, slot{m: m, col: c, first: j == 0, last: j == len(b)-1})
		}
	}
	n := len(slots)
	if n != a.bufN {
		if n > a.bufN {
			a.bufGrewAt = now // a new glyph landed: run its pop-in
		}
		a.bufN = n
	}
	popping := now.Sub(a.bufGrewAt) < bufPopDur
	if popping {
		animate(gtx) // keep the pop-in animating
	}

	// The caption says the same thing whatever the queue is doing — the label,
	// then how many moves are buffered, "0" when none. The LABEL is what is
	// centered on the slot row, and the count hangs off its right, outside
	// that centering: the words never move, and a queue going from 9 to 10
	// merely reaches a glyph further right. (Centering the line as a whole
	// would shift the words half a glyph on every tenth move, and wording
	// that came and went — "EMPTY" against "3 QUEUED", an IN FLIGHT count
	// behind them — used to slide them about on every key press.) The count
	// is never empty either: an empty pixel run takes the fallback face's
	// line height (11 px against the 9 px of real text, on another baseline),
	// which used to make the row — and the centered board over it — jump by
	// two pixels.
	capSp := unit.Sp(9)
	if a.form.compact {
		capSp = unit.Sp(8)
	}
	countCol := colMuted
	if n > 0 {
		countCol = colGold
	}
	head, count := bufferedCaption(n)
	// The strip is always exactly the slot row wide, its content centered in
	// that width: the board over it is centered on the strip, and a caption
	// or a count that widened the strip would shift the whole playfield
	// with every move the player queues.
	width := a.stripWidth(gtx)
	macro := op.Record(gtx.Ops)
	dims := layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			// The caption row claims the whole strip width, and the label is
			// laid in at the offset that centers IT on the row — so the count
			// after it grows to the right without ever moving the words.
			gtx.Constraints.Max.X = max(gtx.Constraints.Max.X, width)
			gtx.Constraints.Min.X = width
			lead := max(0, (width-a.pixelWidth(gtx, capSp, head))/2)
			return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					return layout.Inset{Left: gtx.Metric.PxToDp(lead)}.Layout(gtx, a.pixel(capSp, head, colMuted).Layout)
				}),
				layout.Rigid(func(gtx C) D {
					return layout.Inset{Left: unit.Dp(capCountGap)}.Layout(gtx, a.pixel(capSp, count, countCol).Layout)
				}),
			)
		}),
		layout.Rigid(spacer(6)),
		layout.Rigid(func(gtx C) D {
			var kids []layout.FlexChild
			for i := 0; i < bufferedSlots; i++ {
				i := i
				kids = append(kids, layout.Rigid(func(gtx C) D {
					return layout.Inset{Right: gtx.Metric.PxToDp(gap)}.Layout(gtx, func(gtx C) D {
						if i >= n {
							return emptySlot(gtx, chip)
						}
						s := slots[i]
						scale := 1.0
						if popping && i == n-1 {
							t := clampF(float64(now.Sub(a.bufGrewAt))/float64(bufPopDur), 0, 1)
							scale = 0.4 + 0.6*easeOutBack(t)
						}
						// The batch under the glyph, the panel's way: its wash
						// and its bottom bracket span the gap to the next slot
						// while the batch continues there, and a stub closes
						// the bracket at the batch's first and last glyph.
						w := chip
						if !s.last && i+1 < bufferedSlots {
							w += gap
						}
						bar, stub, th := gtx.Dp(3), gtx.Dp(9), max(gtx.Dp(2), 2)
						fillRect(gtx.Ops, image.Rect(0, 0, w, chip), withAlpha(s.col, 0.10))
						fillRect(gtx.Ops, image.Rect(0, chip-bar, w, chip), withAlpha(s.col, 0.85))
						if s.first {
							fillRect(gtx.Ops, image.Rect(0, chip-stub, th, chip), withAlpha(s.col, 0.85))
						}
						if s.last {
							fillRect(gtx.Ops, image.Rect(chip-th, chip-stub, chip, chip), withAlpha(s.col, 0.85))
						}
						gtx.Constraints = layout.Exact(image.Pt(chip, chip))
						// The glyph keeps its share of the chip whatever size
						// the chip is (the compact strip's is smaller).
						glyph := float32(gtx.Metric.PxToDp(chip * 4 / 7))
						if i == bufferedSlots-1 && n > bufferedSlots {
							// The queue runs past the strip: the last slot
							// counts the rest instead of showing its move.
							layout.Center.Layout(gtx, a.pixel(gtx.Metric.PxToSp(chip*11/42), fmt.Sprintf("+%d", n-bufferedSlots+1), colFg).Layout)
						} else {
							layout.Center.Layout(gtx, a.moveGlyph(s.m, unit.Dp(glyph*float32(clampF(scale, 0, 1.15))), colFg))
						}
						return D{Size: image.Pt(chip, chip)}
					})
				}))
			}
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx, kids...)
		}),
	)
	call := macro.Stop()
	defer op.Offset(image.Pt((width-dims.Size.X)/2, 0)).Push(gtx.Ops).Pop()
	call.Add(gtx.Ops)
	return D{Size: image.Pt(width, dims.Size.Y)}
}

// bufferedCaption is everything the strip's caption ever says for a queue of
// n moves: the fixed label, then the count — "0" when nothing is queued. It
// takes no other state on purpose. Wording that varied with the queue moved
// the line about under a board that has to sit still. The label is centered
// on the slot row and the count sits capCountGap to its right, so only the
// count's own width ever changes.
func bufferedCaption(n int) (head, count string) {
	return "MOVE BUFFER", strconv.Itoa(n)
}

// emptySlot draws a dim outlined square — a vacant position in the buffer strip.
func emptySlot(gtx C, sz int) D {
	b := gtx.Dp(2)
	fillRect(gtx.Ops, image.Rect(0, 0, sz, sz), colBorder)
	fillRect(gtx.Ops, image.Rect(b, b, sz-b, sz-b), colBg)
	return D{Size: image.Pt(sz, sz)}
}

// The control pad — the whole keyboard scheme as chunky arcade buttons, so
// the game is fully playable without a keyboard, and by tapping on a touch
// screen. It is laid out like a handheld's controls: on the left the D-PAD,
// a blocky cross whose four arms are the arrow keys (▲ rotates clockwise
// like ↑, ◀ ▶ shift, ▼ soft-drops); on the right the FACE BUTTONS — the two
// rotations ↺ ↻ (Z and X) over the wide accent-filled DROP bar (Space), the
// one button that commits a piece, and, only in games with the hold rule,
// the HOLD bar (C; the ⇄ swap icon of the phone versions' hold button). It
// renders dimmed until the game is running; handlePadClicks does the actual
// gating of clicks. Where the pad goes — beside the playfield or under it —
// and how big it is are decided per frame by fitBoardAndPad.

// padMetrics are the pad's natural sizes in dp. There is one set for a
// pointer and one for a touch screen (App.touchUI): a tap lands where the
// finger falls, not where a cursor points, so a touch button is a whole thumb
// wide — 72 dp, well past the 44 dp tap-target floor and bigger than a
// move-buffer chip — and the cluster gap keeps the two thumbs apart.
type padMetrics struct {
	btn        int     // side of the D-pad arms and the rotation buttons (squares)
	gap        int     // gap between the face buttons' rows and columns
	clusterGap int     // gap between the D-pad and the face buttons, pad in one row
	glyph      int     // glyph height in the squares
	barGlyph   int     // glyph height in the bars
	label      float32 // the bars' pixel-face label size (sp)
}

var (
	padMouse = padMetrics{btn: 48, gap: 8, clusterGap: 20, glyph: 18, barGlyph: 16, label: 9}
	padTouch = padMetrics{btn: 72, gap: 10, clusterGap: 28, glyph: 28, barGlyph: 24, label: 11}
)

// padMinScale is how far the pad may shrink to fit a narrow column — as a
// phone's controls shrink with the screen, never a clipped edge.
// padMinScaleY is the lower floor for a pad under the playfield in a column
// too short for both: the minimum window's competitive column, mouse play,
// where the pad gives the minimum-cell playfield its rows first (small
// buttons still click; a playfield under the chat panel does not play).
// padSideScale is the scale pads flanking the playfield keep while the board's
// cell gives way to them, before they shrink further (fitBoardAndPad);
// padTapScale is the next step down, a touch arm still past the 44 dp
// tap-target floor.
// wellGap (dp) is the gap between a side well and the playfield, wellPadGap
// (dp) the gap between a well and the pad outside it, and padSideGap (dp) the
// gap between a pad and the playfield when no well stands between them.
const (
	padMinScale  = 0.55
	padMinScaleY = 0.4
	padSideScale = 0.75
	padTapScale  = 0.62
	padSideGap   = 24
	wellPadGap   = 12
	wellGap      = 12
)

// padSizer is the pad's metrics under the frame's scale factor: 1 at the
// natural sizes, less when the column cannot fit them.
type padSizer struct {
	m     padMetrics
	scale float32
}

func (p padSizer) dp(v int) unit.Dp    { return unit.Dp(float32(v) * p.scale) }
func (p padSizer) px(gtx C, v int) int { return gtx.Dp(p.dp(v)) }

// dpadSize is the D-pad's side in px: three arms' worth, the hub in the
// middle.
func (p padSizer) dpadSize(gtx C) int { return 3 * p.px(gtx, p.m.btn) }

// faceSize is the face cluster's size in px: the three rotation squares over
// the DROP bar and, with the hold rule, the HOLD bar; the bars span the row.
func (p padSizer) faceSize(gtx C, hold bool) image.Point {
	btn, gap := p.px(gtx, p.m.btn), p.px(gtx, p.m.gap)
	rows := 2
	if hold {
		rows = 3
	}
	return image.Pt(3*btn+2*gap, rows*btn+(rows-1)*gap)
}

// padSize is the whole pad's footprint in px laid out in one row — D-pad,
// cluster gap, face buttons — the hard shadow excluded, as for every
// hardShadow widget.
func (p padSizer) padSize(gtx C, hold bool) image.Point {
	d := p.dpadSize(gtx)
	f := p.faceSize(gtx, hold)
	return image.Pt(d+p.px(gtx, p.m.clusterGap)+f.X, max(d, f.Y))
}

// padPlan is one frame's fit of the control pad and the playfield to the
// board column: the pad's metrics and scale, whether it flanks the playfield
// or sits under it, and the board cell size that leaves it its room.
type padPlan struct {
	padSizer
	beside bool // the pad's clusters flank the playfield (D-pad left, face buttons right) rather than sit under it
	cell   int  // board cell size (px)
	width  int  // the pad's row per the plan's model, px: flanked, the whole row with the strip; under, the pad
}

// The HOLD box and the NEXT well normally draw at exactly the board's cell,
// so a preview reads like the pieces on the board. On a NARROW screen they
// cannot: a pair of full-size wells is 168 dp of a phone's 382 dp column,
// which drops the playfield from 280 dp wide to 170. So under
// narrowWellW they take narrowWellPct of the board's cell instead and keep
// their place beside the playfield, which is what they are for.
//
// The test is the screen's width, not whether it is the compact screen: what
// makes the wells unaffordable is width being the scarce dimension. A phone
// held LANDSCAPE is compact too, but its board is bound by height and there
// is width to spare — full-size wells cost it nothing — and the same goes
// for a tablet held portrait. narrowWellMinCell keeps a tile legible where
// the fraction lands small.
const (
	narrowWellW       = 600
	narrowWellPct     = 55
	narrowWellMinCell = 7
)

// narrowWells reports whether the wells shrink to fit this screen's width.
func (a *App) narrowWells() bool { return a.form.w > 0 && a.form.w < narrowWellW }

// wellCell is the cell size the HOLD box and the NEXT well draw at, given
// the board's (see narrowWellPct).
func (a *App) wellCell(boardCell int) int {
	if a.narrowWells() {
		return max(narrowWellMinCell, boardCell*narrowWellPct/100)
	}
	return boardCell
}

// wellWidth is a side well's full width in px at a given BOARD cell — the
// preview tile plus the frame and the padding around it, exactly as
// nextWell and holdWellBox lay themselves out. fitBoardAndPad plans the
// columns beside the playfield with it.
func (a *App) wellWidth(boardCell int) int {
	c := a.wellCell(boardCell)
	return previewCols*c + 2*(max(c/8, 2)+max(c/3, 6))
}

// sideWells is what flanks a player's playfield, for fitBoardAndPad's plan:
// whether the HOLD box (off the playfield's left) and the NEXT well (off its
// right) show.
type sideWells struct {
	hold, next bool
}

func (w sideWells) count() int {
	n := 0
	if w.hold {
		n++
	}
	if w.next {
		n++
	}
	return n
}

// flankGeom is the flanked layout's geometry, one row from left to right: the
// D-pad, the HOLD box, the playfield, the NEXT well, the face buttons, with
// the strip under the playfield. The wells stand next to the playfield and
// the pads outside them, each centered on the playfield's height (midTop,
// padTop). Its parts come from fitBoardAndPad's plan; game.go's flanked
// layout realizes the same model from the widgets' measured sizes.
type flankGeom struct {
	dpadW, dpadH, faceW, faceH int // the pads
	holdW, nextW               int // the wells (zero when not shown)
	boardW, boardH, stripW     int
	gaps                       flankGaps
}

// flankGaps are the flanked layout's gaps in px: between a pad and the well
// inside it, between a well and the playfield, and between a pad and the
// playfield where no well stands between them.
type flankGaps struct{ padWell, well, pad int }

func newFlankGaps(gtx C) flankGaps {
	return flankGaps{padWell: gtx.Dp(wellPadGap), well: gtx.Dp(wellGap), pad: gtx.Dp(padSideGap)}
}

// side is the width of the playfield's one side, up to the playfield: the
// pad, the well, and the gaps after them (either may be zero, not shown).
func (f flankGaps) side(padW, wellW int) int {
	switch {
	case padW > 0 && wellW > 0:
		return padW + f.padWell + wellW + f.well
	case wellW > 0:
		return wellW + f.well
	case padW > 0:
		return padW + f.pad
	}
	return 0
}

// evenSides widens the narrower of the playfield's two sides to the other's
// width, as far as a row of maxW px has the room: with its sides even the
// playfield is the middle of its row, whatever stands beside it, so showing or
// hiding the pad — the D-pad narrower than the face buttons — does not move it.
func evenSides(left, right, boardW, maxW int) (int, int) {
	room := max(0, maxW-left-boardW-right)
	if left < right {
		return left + min(right-left, room), right
	}
	return left, right + min(left-right, room)
}

func (g flankGeom) leftW() int  { return g.gaps.side(g.dpadW, g.holdW) }
func (g flankGeom) rightW() int { return g.gaps.side(g.faceW, g.nextW) }
func (g flankGeom) stripX() int { return g.leftW() + g.boardW/2 - g.stripW/2 }
func (g flankGeom) rowW() int   { return g.leftW() + g.boardW + g.rightW() }

// width is the whole layout's, the strip's spill past the row on either
// side included.
func (g flankGeom) width() int { return max(g.rowW(), g.stripX()+g.stripW) - min(0, g.stripX()) }

// midTop is the top of a part of height h beside the playfield, centered on the
// playfield's height — the side wells always, whatever else is on screen —
// and never over its top edge.
func midTop(boardH, h int) int { return max(0, (boardH-h)/2) }

// padTop is a flanking pad's top: centered on the playfield — or hard against
// its bottom edge where the screen is held in two hands and the thumbs are at
// the foot of it, which is the compact screen in portrait (padsAtBottom).
func padTop(boardH, padH int, bottom bool) int {
	if bottom {
		return max(0, boardH-padH)
	}
	return midTop(boardH, padH)
}

// padsAtBottom reports whether flanking pads hug the playfield's bottom edge
// rather than its middle: a phone or a tablet held upright in two hands.
func (a *App) padsAtBottom() bool { return a.form.compact && a.form.portrait }

// height is the row's — the playfield's, or a pad's past it.
func (g flankGeom) height() int { return max(g.boardH, g.dpadH, g.faceH) }

// besideScale is the largest pad scale, floored, at which the layout (its
// pads at their natural size in g) fits: the row within availX and each pad
// within the playfield's height.
func (g flankGeom) besideScale(availX int, floor float32) float32 {
	padW := g.dpadW + g.faceW
	s := min(float32(availX-(g.rowW()-padW))/float32(padW),
		float32(g.boardH)/float32(max(g.dpadH, g.faceH)))
	return min(1, max(floor, s))
}

// fitBoardAndPad picks the board cell size and the pad's placement for a
// board column of the current constraints: the playfield of cols×rows
// visible cells, the side wells beside it, under it the move-buffer strip
// (player), and while the game is playable (pad) the control pad. The pad
// goes wherever the playfield ends up bigger: beside it, its whole height
// left to the board — the D-pad outside the HOLD box off the playfield's
// left, the face buttons outside the NEXT well off its right, the way a
// handheld keeps its controls off the screen's sides, and the only fit for
// a wide, short column — or under it in a tall, narrow (portrait) column.
// Either way it scales down, floored, rather than clip. Beside the board the
// pads and the playfield share the width the wells leave: the board's cell
// gives way until the pads fit at padSideScale, or, where that does not fit or
// makes the playfield smaller than with the pad under it, at padTapScale and
// then padMinScale; the pads then grow into whatever is left over. A column
// too narrow for even that keeps the pad under the board, where it shrinks to
// the column's width and to whatever height is left over a minimum-cell
// playfield.
func (a *App) fitBoardAndPad(gtx C, cols, rows int, wells sideWells, player, pad, hold bool) padPlan {
	m := padMouse
	if a.touchUI {
		m = padTouch
	}
	plan := padPlan{padSizer: padSizer{m: m, scale: 1}}
	reservedY := 0
	if player {
		reservedY = a.stripReservedY(gtx) // the move-buffer strip and its inset
	}
	// The wells beside the playfield, at its cell size: previewCols board
	// columns each, plus a slice for the frame and the gap after it.
	// The wells beside the playfield cost it columns of its own: previewCols
	// each at the well's cell, which the compact screen shrinks
	// (compactWellPct), plus a slice for each frame and the gap after it.
	wellCols := wells.count() * previewCols
	if a.narrowWells() {
		wellCols = wellCols * narrowWellPct / 100
	}
	wellsX := wells.count() * gtx.Dp(18)
	// The cell may go smaller on the compact screen: a phone held landscape
	// has barely 300 dp of height for a 20-row well, and a board that fits
	// whole — small, but with its move buffer and its controls on screen —
	// beats one held at the desktop floor and clipped off the bottom.
	floor := unit.Dp(14)
	if a.form.compact {
		floor = 10
	}
	fit := func(cols, rx, ry int) int {
		return fitCellPx(gtx, cols, rows, 1, gtx.Dp(24)+rx, ry, floor, boardCellMaxDp)
	}
	if !pad {
		plan.cell = fit(cols+wellCols, wellsX, reservedY)
		return plan
	}
	natural := padSizer{m: m, scale: 1}
	scaleFloored := func(room, size int, floor float32) float32 {
		return min(1, max(floor, float32(room)/float32(size)))
	}
	shadow := gtx.Dp(3)
	availX, availY := gtx.Constraints.Max.X-gtx.Dp(24), gtx.Constraints.Max.Y-reservedY
	// Under the playfield: the pad scales to the column's width and to the
	// height left over a minimum-cell board, and takes its height (plus the
	// inset over it) from the board's.
	naturalSz := natural.padSize(gtx, hold)
	roomY := availY - gtx.Dp(14)*(8*rows+2)/8 - shadow - gtx.Dp(10)
	under := padSizer{m: m, scale: min(scaleFloored(availX-shadow, naturalSz.X, padMinScale), scaleFloored(roomY, naturalSz.Y, padMinScaleY))}
	underSz := under.padSize(gtx, hold)
	cellUnder := fit(cols+wellCols, wellsX, reservedY+underSz.Y+shadow+gtx.Dp(10))
	// Beside it: the largest cell the column's height allows at which the row
	// — the wells drawn at that cell — fits the column's width with the pads
	// at the scale floor, the pads then growing into the width left.
	gaps, stripW := newFlankGaps(gtx), a.stripWidth(gtx)
	geom := func(cell int, p padSizer) flankGeom {
		fw := max(cell/8, 2)
		dpad, face := p.dpadSize(gtx), p.faceSize(gtx, hold)
		g := flankGeom{dpadW: dpad, dpadH: dpad, faceW: face.X, faceH: face.Y,
			boardW: cols*cell + 2*fw, boardH: rows*cell + 2*fw, stripW: stripW, gaps: gaps}
		if wells.hold {
			g.holdW = a.wellWidth(cell)
		}
		if wells.next {
			g.nextW = a.wellWidth(cell)
		}
		return g
	}
	tallest, minCell := fit(cols+wellCols, wellsX, reservedY), gtx.Dp(floor)
	for _, scaleFloor := range []float32{padSideScale, padTapScale, padMinScale} {
		beside := padSizer{m: m, scale: scaleFloor}
		cell := tallest
		for cell > minCell && geom(cell, beside).width()+shadow > availX {
			cell--
		}
		beside.scale = geom(cell, natural).besideScale(availX-shadow, scaleFloor)
		g := geom(cell, beside)
		for beside.scale > scaleFloor && (g.width()+shadow > availX || g.height() > g.boardH) {
			// The buttons' px rounding ran the row past the room the scale
			// was picked for.
			beside.scale = max(scaleFloor, beside.scale-0.01)
			g = geom(cell, beside)
		}
		// The row within the column's width, the pads within the playfield's
		// height (a playfield at its cell floor may run past the column on
		// its own; that is no reason to move the pad).
		if cell >= cellUnder && g.width()+shadow <= availX && g.height() <= max(availY, g.boardH) {
			plan.padSizer, plan.beside, plan.cell, plan.width = beside, true, cell, g.width()+shadow
			return plan
		}
	}
	plan.padSizer, plan.cell, plan.width = under, cellUnder, underSz.X+shadow
	return plan
}

// controlPad lays out the pad in one row — the D-pad, the cluster gap, the
// face buttons — for a column that holds it under the playfield.
func (a *App) controlPad(gtx C, p padSizer, enabled, hold bool) D {
	gap := p.px(gtx, p.m.clusterGap)
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D { return a.dpad(gtx, p, enabled) }),
		layout.Rigid(func(gtx C) D { return D{Size: image.Pt(gap, 0)} }),
		layout.Rigid(func(gtx C) D { return a.faceButtons(gtx, p, enabled, hold) }),
	)
}

// dpad draws the D-pad: one cross-shaped plate in the pad's chrome — hard
// shadow, chunky border, solid fill, the hub's pivot dimple in the middle —
// with an arrow glyph on each arm. Each arm is its own click target (the
// whole arm, hub edge to tip); the hub is none. The top arm carries the
// clockwise-rotate glyph: it is the ↑ key.
func (a *App) dpad(gtx C, p padSizer, enabled bool) D {
	return a.tutMark(gtx, tutGamePad, func(gtx C) D { return a.dpadPlate(gtx, p, enabled) })
}

// dpadPlate is the D-pad itself (dpad, less the tour's mark).
func (a *App) dpadPlate(gtx C, p padSizer, enabled bool) D {
	cell := p.px(gtx, p.m.btn)
	size := 3 * cell
	border, glyphCol := colAccent, colAccent
	if !enabled {
		border, glyphCol = colBorder, colMuted
	}
	// cross paints the plate's cross — the vertical bar, then the horizontal
	// one — inset from the arms' outline and offset by (dx, dy).
	cross := func(inset, dx, dy int, col colorN) {
		fillRect(gtx.Ops, image.Rect(cell+inset+dx, inset+dy, 2*cell-inset+dx, size-inset+dy), col)
		fillRect(gtx.Ops, image.Rect(inset+dx, cell+inset+dy, size-inset+dx, 2*cell-inset+dy), col)
	}
	off, bw := gtx.Dp(3), gtx.Dp(2)
	cross(0, off, off, colShadow)
	cross(0, 0, 0, border)
	cross(bw, 0, 0, colPanel)
	pivot := max(cell/6, 2)
	c := size/2 - pivot/2
	fillRect(gtx.Ops, image.Rect(c, c, c+pivot, c+pivot), colBorder)
	arm := func(btn *widget.Clickable, col, row int, bm []string, label string) {
		defer op.Offset(image.Pt(col*cell, row*cell)).Push(gtx.Ops).Pop()
		gtx := gtx
		gtx.Constraints = layout.Exact(image.Pt(cell, cell))
		material.Clickable(gtx, btn, func(gtx C) D {
			semantic.LabelOp(label).Add(gtx.Ops) // what the tests find the arm by
			return layout.Center.Layout(gtx, glyphWidget(bm, p.dp(p.m.glyph), glyphCol))
		})
	}
	arm(&a.padUp, 1, 0, glyphCW, padRotateLabel)
	arm(&a.padLeft, 0, 1, glyphLeft, padLeftLabel)
	arm(&a.padRight, 2, 1, glyphRight, padRightLabel)
	arm(&a.padDown, 1, 2, glyphDown, padDownLabel)
	return D{Size: image.Pt(size, size)}
}

// faceButtons draws the face cluster: ↺, the half turn and ↻ in a row, the
// DROP bar under them and, with the hold rule, the HOLD bar under that —
// the bars as wide as the row, each a labelled button with its glyph beside
// its pixel-face word.
func (a *App) faceButtons(gtx C, p padSizer, enabled, hold bool) D {
	btn, gap := p.px(gtx, p.m.btn), p.px(gtx, p.m.gap)
	barW := 3*btn + 2*gap
	glyphCol := colAccent
	if !enabled {
		glyphCol = colMuted
	}
	hgap := func(gtx C) D { return D{Size: image.Pt(gap, 0)} }
	vgap := func(gtx C) D { return D{Size: image.Pt(0, gap)} }
	sq := func(b *widget.Clickable, bm []string) layout.Widget {
		return func(gtx C) D {
			return a.padButton(gtx, b, enabled, image.Pt(btn, btn), colPanel, glyphWidget(bm, p.dp(p.m.glyph), glyphCol))
		}
	}
	bar := func(b *widget.Clickable, bg, fg colorN, bm []string, label string) layout.Widget {
		return func(gtx C) D {
			return a.padButton(gtx, b, enabled, image.Pt(barW, btn), bg, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(glyphWidget(bm, p.dp(p.m.barGlyph), fg)),
					layout.Rigid(hgap),
					layout.Rigid(a.pixel(unit.Sp(p.m.label*p.scale), label, fg).Layout),
				)
			})
		}
	}
	dropBg, dropFg := colAccent, colBg
	if !enabled {
		dropBg, dropFg = colPanel, colMuted
	}
	rows := []layout.FlexChild{
		layout.Rigid(func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(sq(&a.padCCW, glyphCCW)),
				layout.Rigid(hgap),
				layout.Rigid(sq(&a.pad180, glyph180)),
				layout.Rigid(hgap),
				layout.Rigid(sq(&a.padCW, glyphCW)),
			)
		}),
		layout.Rigid(vgap),
		layout.Rigid(bar(&a.padDrop, dropBg, dropFg, glyphDrop, "DROP")),
	}
	if hold {
		rows = append(rows,
			layout.Rigid(vgap),
			layout.Rigid(bar(&a.padHold, colPanel, glyphCol, glyphHold, "HOLD")),
		)
	}
	// The other half of the pad to the tour (tutGamePadFace, beside the
	// D-pad's tutGamePad).
	return a.tutMark(gtx, tutGamePadFace, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// padButton renders one arcade pad button: hard shadow, chunky border, solid
// fill, centered glyph. The border mutes while disabled.
func (a *App) padButton(gtx C, btn *widget.Clickable, enabled bool, sz image.Point, bg colorN, content layout.Widget) D {
	border := colAccent
	if !enabled {
		border = colBorder
	}
	// The button is its size whatever the room around it (the Clickable
	// clamps its content to the constraints it is given).
	gtx.Constraints = layout.Exact(sz)
	return hardShadow(gtx, func(gtx C) D {
		return widget.Border{Color: border, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
			return material.Clickable(gtx, btn, func(gtx C) D {
				return background(gtx, bg, func(gtx C) D {
					return layout.Center.Layout(gtx, content)
				})
			})
		})
	})
}

// handlePadClicks drains the on-screen pad's clicks — and the HOLD box's,
// which holds when tapped like the phone versions' hold box — and dispatches
// them to the engine while the game is actually being played. Draining is
// unconditional so clicks made while the pad is disabled (pre-start, game
// over) die here instead of firing as moves once the game starts.
//
// The ← → ↓ arms are not here: they move on the PRESS, not the click's
// release — held, they auto-repeat with the keyboard's DAS/ARR tuning — and
// handlePadShift drains their clicks and feeds their edges.
func (a *App) handlePadClicks(gtx C, eng *engine.Engine, active bool) {
	pads := [...]struct {
		btn  *widget.Clickable
		move func(*engine.Engine)
	}{
		{&a.padUp, (*engine.Engine).RotateCW},
		{&a.padCCW, (*engine.Engine).RotateCCW},
		{&a.pad180, (*engine.Engine).Rotate180},
		{&a.padCW, (*engine.Engine).RotateCW},
		// The drop arm goes through the guard like the space bar and the
		// flick do (dropguard.go), and never straight to the engine.
		{&a.padDrop, func(eng *engine.Engine) { a.hardDrop(gtx, eng) }},
		{&a.padHold, (*engine.Engine).Hold},
		{&a.holdBoxBtn, (*engine.Engine).Hold},
	}
	for i := range pads {
		for pads[i].btn.Clicked(gtx) {
			if active && eng != nil {
				pads[i].move(eng)
			}
		}
	}
}
