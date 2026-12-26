package nativeui

// The on-screen control pad and the move-buffer strip under the board, both
// drawn in the 8-bit chrome.

import (
	"fmt"
	"image"
	"math"
	"slices"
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

// The D-pad arms' semantic labels, which the tests find them by.
const (
	padLeftLabel   = "pad left"
	padRightLabel  = "pad right"
	padDownLabel   = "pad down"
	padRotateLabel = "pad rotate"
)

// Glyph bitmaps ('X' = filled square), scaled square by square so they stay
// crisp.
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
	// A down arrow slamming onto a floor.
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
	// A ring whose top arc ends in an arrowhead diving down the right side.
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
	// Two curved arrows chasing each other round a ring.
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
	// Two arrows trading places.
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
	// The bars' switch icons.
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
	// glyphTrophy marks a winner (winnerMark). Drawn, since no font within
	// reach has U+1F3C6.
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
	// Two figures: the lobby's players column.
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
	// Two wells: the opponents' playfields.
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
	// Marks who is heard (voice.go).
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

// mirrored flips a bitmap left to right.
func mirrored(bm []string) []string {
	out := make([]string, len(bm))
	for i, row := range bm {
		b := []byte(row)
		slices.Reverse(b)
		out[i] = string(b)
	}
	return out
}

// pixelGlyph draws bm px tall, or one pixel per square if that is larger.
func pixelGlyph(gtx C, bm []string, px int, col colorN) D {
	u := max(px/len(bm), 1)
	for r, row := range bm {
		for c := range len(row) {
			if row[c] == 'X' {
				fillRect(gtx.Ops, image.Rect(c*u, r*u, (c+1)*u, (r+1)*u), col)
			}
		}
	}
	return D{Size: image.Pt(len(bm[0])*u, len(bm)*u)}
}

func glyphWidget(bm []string, size unit.Dp, col colorN) layout.Widget {
	return func(gtx C) D { return pixelGlyph(gtx, bm, gtx.Dp(size), col) }
}

// colTransparent is micIcon's "no slash".
var colTransparent = colorN{}

// micIcon is the mic button's microphone, size tall, drawn as smooth paths on a
// 24-unit grid. slash strikes it through, unless it is colTransparent.
func micIcon(gtx C, size unit.Dp, col, slash colorN) D {
	h := float32(gtx.Dp(size))
	u := h / 24
	pt := func(x, y float32) f32.Point { return f32.Pt(x*u, y*u) }
	px := func(v float32) int { return int(math.Round(float64(v * u))) }
	rect := func(x0, y0, x1, y1 float32) image.Rectangle { return image.Rect(px(x0), px(y0), px(x1), px(y1)) }
	// The capsule.
	r := px(2.5)
	rr := clip.RRect{Rect: rect(9.5, 1.5, 14.5, 12.5), SE: r, SW: r, NE: r, NW: r}
	paint.FillShape(gtx.Ops, col, rr.Op(gtx.Ops))
	// The cradle.
	var p clip.Path
	p.Begin(gtx.Ops)
	p.MoveTo(pt(5.5, 10.5))
	p.ArcTo(pt(12, 10.5), pt(12, 10.5), -math.Pi) // through the bottom: a positive angle turns through the top
	paint.FillShape(gtx.Ops, col, clip.Stroke{Path: p.End(), Width: 1.7 * u}.Op())
	paint.FillShape(gtx.Ops, col, clip.Rect(rect(11.1, 17.5, 12.9, 20.5)).Op())
	paint.FillShape(gtx.Ops, col, clip.Rect(rect(7.5, 20.5, 16.5, 22.3)).Op())
	if slash.A != 0 {
		var d clip.Path
		d.Begin(gtx.Ops)
		d.MoveTo(pt(3.5, 3.5))
		d.LineTo(pt(20.5, 20.5))
		paint.FillShape(gtx.Ops, slash, clip.Stroke{Path: d.End(), Width: 2.2 * u}.Op())
	}
	return D{Size: image.Pt(int(h), int(h))}
}

// moveGlyph is one move's symbol, for the buffer chips and the pad.
func (a *App) moveGlyph(m engine.MoveType, size unit.Dp, col colorN) layout.Widget {
	var bm []string
	switch m {
	case engine.MoveLeft:
		bm = glyphLeft
	case engine.MoveRight:
		bm = glyphRight
	case engine.MoveDown:
		bm = glyphDown
	case engine.MoveGravity:
		// The engine's step, not a press: the soft drop's arrow, faded.
		bm, col = glyphDown, withAlpha(col, 0.45)
	case engine.MoveHardDrop:
		bm = glyphDrop
	case engine.RotateCW:
		bm = glyphCW
	case engine.RotateCCW:
		bm = glyphCCW
	case engine.Rotate180:
		bm = glyph180
	case engine.MoveHold:
		bm = glyphHold
	default:
		return a.pixel(unit.Sp(11), "?", col).Layout
	}
	return glyphWidget(bm, size, col)
}

// bufferedSlots is how many slots the strip shows; the last one counts the
// moves beyond. bufPopDur is a new chip's pop-in.
const (
	bufferedSlots = 8
	bufPopDur     = 200 * time.Millisecond
	// The gap (dp) between the MOVE BUFFER label and the count.
	capCountGap = 8
)

// stripChip is the strip's chip side and gap in px. The full-size row is wider
// than a phone, hence the compact one.
func (a *App) stripChip(gtx C) (chip, gap int) {
	if a.form.compact {
		return gtx.Dp(30), gtx.Dp(5)
	}
	return gtx.Dp(42), gtx.Dp(7)
}

// stripWidth is the strip's width in px, wider than the playfield at most cell
// sizes.
func (a *App) stripWidth(gtx C) int {
	chip, gap := a.stripChip(gtx)
	return bufferedSlots * (chip + gap)
}

// stripReservedY is the height the strip and its inset take under the
// playfield.
func (a *App) stripReservedY(gtx C) int {
	if a.form.compact {
		return gtx.Dp(66)
	}
	return gtx.Dp(90)
}

// bufferedMovesStrip shows the moves queued behind the batch in flight, each
// batch-to-be over a wash and a bracket of its color. firstOrdinal numbers the
// first batch, so a batch keeps its color as the queue drains. The strip must
// stay exactly as wide as the slot row: the board is centered on it.
func (a *App) bufferedMovesStrip(gtx C, batches [][]engine.MoveType, firstOrdinal int) D {
	chip, gap := a.stripChip(gtx)
	now := gtx.Now
	// The queue flat: each move with its batch's color and place in it.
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
	if n > a.bufN {
		a.bufGrewAt = now
	}
	a.bufN = n
	popping := now.Sub(a.bufGrewAt) < bufPopDur
	if popping {
		animate(gtx)
	}

	// The label alone is centered on the row, with the count hanging off its
	// right, so the words never move. The count is never empty: an empty run
	// has another line height, and the board above would jump.
	capSp := unit.Sp(9)
	if a.form.compact {
		capSp = unit.Sp(8)
	}
	countCol := colMuted
	if n > 0 {
		countCol = colGold
	}
	head, count := bufferedCaption(n)
	width := a.stripWidth(gtx)
	macro := op.Record(gtx.Ops)
	dims := layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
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
			for i := range bufferedSlots {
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
						// The batch's wash and bottom bracket span the gap to
						// its next glyph; a stub closes the bracket at either
						// end.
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
						glyph := float32(gtx.Metric.PxToDp(chip * 4 / 7))
						if i == bufferedSlots-1 && n > bufferedSlots {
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

// bufferedCaption is the strip's label and count for n queued moves.
func bufferedCaption(n int) (head, count string) {
	return "MOVE BUFFER", strconv.Itoa(n)
}

func emptySlot(gtx C, sz int) D {
	b := gtx.Dp(2)
	fillRect(gtx.Ops, image.Rect(0, 0, sz, sz), colBorder)
	fillRect(gtx.Ops, image.Rect(b, b, sz-b, sz-b), colBg)
	return D{Size: image.Pt(sz, sz)}
}

// The control pad, laid out like a handheld's: the D-pad on the left (its top
// arm rotates clockwise, like ↑), the rotations over the DROP bar on the right,
// and the HOLD bar in games with that rule. fitBoardAndPad decides where it
// goes and how big it is.

// padMetrics are the pad's natural sizes in dp. A touch button is a whole thumb
// wide.
type padMetrics struct {
	btn        int     // side of the D-pad arms and the rotation buttons
	gap        int     // between the face buttons
	clusterGap int     // between the D-pad and the face buttons, in one row
	glyph      int     // glyph height in the squares
	barGlyph   int     // glyph height in the bars
	label      float32 // the bars' label size (sp)
}

var (
	padMouse = padMetrics{btn: 48, gap: 8, clusterGap: 20, glyph: 18, barGlyph: 16, label: 9}
	padTouch = padMetrics{btn: 72, gap: 10, clusterGap: 28, glyph: 28, barGlyph: 24, label: 11}
)

// The pad's scales. Flanking pads try padSideScale, then padTapScale (a touch
// arm still past the 44 dp tap target), then padMinScale, as the board's cell
// gives way to them. A pad under the playfield goes down to padMinScale for the
// width and padMinScaleY for the height.
// The gaps, in dp: pad to playfield with no well between, pad to well, well to
// playfield.
const (
	padMinScale  = 0.55
	padMinScaleY = 0.4
	padSideScale = 0.75
	padTapScale  = 0.62
	padSideGap   = 24
	wellPadGap   = 12
	wellGap      = 12
)

// padSizer is the pad's metrics under a scale factor.
type padSizer struct {
	m     padMetrics
	scale float32
}

func (p padSizer) dp(v int) unit.Dp    { return unit.Dp(float32(v) * p.scale) }
func (p padSizer) px(gtx C, v int) int { return gtx.Dp(p.dp(v)) }

// dpadSize is the D-pad's side in px.
func (p padSizer) dpadSize(gtx C) int { return 3 * p.px(gtx, p.m.btn) }

// faceSize is the face buttons' size in px: a row of three squares over one
// bar, or two with the hold rule.
func (p padSizer) faceSize(gtx C, hold bool) image.Point {
	btn, gap := p.px(gtx, p.m.btn), p.px(gtx, p.m.gap)
	rows := 2
	if hold {
		rows = 3
	}
	return image.Pt(3*btn+2*gap, rows*btn+(rows-1)*gap)
}

// padSize is the pad's size in px laid out in one row, shadow excluded.
func (p padSizer) padSize(gtx C, hold bool) image.Point {
	d := p.dpadSize(gtx)
	f := p.faceSize(gtx, hold)
	return image.Pt(d+p.px(gtx, p.m.clusterGap)+f.X, max(d, f.Y))
}

// padPlan is a frame's fit of the pad and the playfield to the board column.
type padPlan struct {
	padSizer
	beside bool // the pad flanks the playfield rather than sitting under it
	cell   int  // board cell size (px)
	width  int  // px: the whole row when flanking, else the pad
}

// The side wells draw at the board's cell except on a narrow screen, where two
// full-size wells would take a third of the width: there they draw at
// narrowWellPct of it. Width is the test, not the compact screen: a phone held
// landscape has width to spare.
const (
	narrowWellW       = 600
	narrowWellPct     = 55
	narrowWellMinCell = 7
)

func (a *App) narrowWells() bool { return a.form.w > 0 && a.form.w < narrowWellW }

// wellCell is the cell the side wells draw at beside a board of cell boardCell.
func (a *App) wellCell(boardCell int) int {
	if a.narrowWells() {
		return max(narrowWellMinCell, boardCell*narrowWellPct/100)
	}
	return boardCell
}

// wellWidth is a side well's width in px at a given BOARD cell. It must match
// sideWell's layout.
func (a *App) wellWidth(boardCell int) int {
	c := a.wellCell(boardCell)
	return previewCols*c + 2*(max(c/8, 2)+max(c/3, 6))
}

// sideWells is which wells flank the playfield.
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

// flankGeom models the flanked layout, for fitBoardAndPad: in one row the
// D-pad, the HOLD box, the playfield, the NEXT well and the face buttons, with
// the strip under the playfield. gameBoardArea lays out the same model.
type flankGeom struct {
	dpadW, dpadH, faceW, faceH int // the pads
	holdW, nextW               int // zero when not shown
	boardW, boardH, stripW     int
	gaps                       flankGaps
}

// flankGaps are the flanked layout's gaps in px.
type flankGaps struct{ padWell, well, pad int }

func newFlankGaps(gtx C) flankGaps {
	return flankGaps{padWell: gtx.Dp(wellPadGap), well: gtx.Dp(wellGap), pad: gtx.Dp(padSideGap)}
}

// side is the width of one side of the playfield, gaps included; a part not
// shown is zero.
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

// evenSides widens the narrower side to match the other, as far as a row of
// maxW px has room: the playfield is then centered whatever stands beside it.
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

// width includes the strip's spill past the row on either side.
func (g flankGeom) width() int { return max(g.rowW(), g.stripX()+g.stripW) - min(0, g.stripX()) }

// midTop is the top of a part of height h centered on the playfield's height,
// never above its top edge.
func midTop(boardH, h int) int { return max(0, (boardH-h)/2) }

// padTop is a flanking pad's top: centered on the playfield, or at its foot.
func padTop(boardH, padH int, bottom bool) int {
	if bottom {
		return max(0, boardH-padH)
	}
	return midTop(boardH, padH)
}

// padsAtBottom reports whether flanking pads hug the playfield's foot: a phone
// or tablet held upright, where the thumbs are.
func (a *App) padsAtBottom() bool { return a.form.compact && a.form.portrait }

func (g flankGeom) height() int { return max(g.boardH, g.dpadH, g.faceH) }

// besideScale is the largest pad scale, floored, at which the row fits availX
// and each pad the playfield's height. g holds the pads at their natural size.
func (g flankGeom) besideScale(availX int, floor float32) float32 {
	padW := g.dpadW + g.faceW
	s := min(float32(availX-(g.rowW()-padW))/float32(padW),
		float32(g.boardH)/float32(max(g.dpadH, g.faceH)))
	return min(1, max(floor, s))
}

// fitBoardAndPad picks the board's cell and the pad's place for a playfield of
// cols×rows cells, with its wells, the move-buffer strip under it (player) and
// the pad (pad). The pad goes where it leaves the bigger playfield: beside it,
// or under it in a tall, narrow column. Either way it shrinks, down to a floor,
// rather than clip.
func (a *App) fitBoardAndPad(gtx C, cols, rows int, wells sideWells, player, pad, hold bool) padPlan {
	m := padMouse
	if a.touchUI {
		m = padTouch
	}
	natural := padSizer{m: m, scale: 1}
	reservedY := 0
	if player {
		reservedY = a.stripReservedY(gtx)
	}
	// The wells cost the playfield previewCols columns each, at the well's
	// cell, plus their frames and gaps.
	wellCols := wells.count() * previewCols
	if a.narrowWells() {
		wellCols = wellCols * narrowWellPct / 100
	}
	wellsX := wells.count() * gtx.Dp(18)
	// A phone held landscape has barely 300 dp of height for 20 rows: a small
	// board that fits beats a clipped one.
	floor := unit.Dp(14)
	if a.form.compact {
		floor = 10
	}
	fit := func(reservedY int) int {
		return fitCellPx(gtx, cols+wellCols, rows, 1, gtx.Dp(24)+wellsX, reservedY, floor, boardCellMaxDp)
	}
	tallest := fit(reservedY)
	if !pad {
		return padPlan{padSizer: natural, cell: tallest}
	}
	scaleFloored := func(room, size int, floor float32) float32 {
		return min(1, max(floor, float32(room)/float32(size)))
	}
	shadow := gtx.Dp(3)
	availX, availY := gtx.Constraints.Max.X-gtx.Dp(24), gtx.Constraints.Max.Y-reservedY
	// Under: the pad scales to the width and to the height left over a
	// minimum-cell board, and takes its height from the board's.
	naturalSz := natural.padSize(gtx, hold)
	roomY := availY - gtx.Dp(14)*(8*rows+2)/8 - shadow - gtx.Dp(10)
	under := padSizer{m: m, scale: min(scaleFloored(availX-shadow, naturalSz.X, padMinScale), scaleFloored(roomY, naturalSz.Y, padMinScaleY))}
	underSz := under.padSize(gtx, hold)
	cellUnder := fit(reservedY + underSz.Y + shadow + gtx.Dp(10))
	// Beside: the largest cell at which the row fits with the pads at the scale
	// floor; the pads then grow into the width left.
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
	for _, scaleFloor := range []float32{padSideScale, padTapScale, padMinScale} {
		beside := padSizer{m: m, scale: scaleFloor}
		cell := tallest
		for cell > gtx.Dp(floor) && geom(cell, beside).width()+shadow > availX {
			cell--
		}
		beside.scale = geom(cell, natural).besideScale(availX-shadow, scaleFloor)
		g := geom(cell, beside)
		for beside.scale > scaleFloor && (g.width()+shadow > availX || g.height() > g.boardH) {
			// The buttons' px rounding overran the room.
			beside.scale = max(scaleFloor, beside.scale-0.01)
			g = geom(cell, beside)
		}
		// A playfield at its cell floor may overflow the column on its own: no
		// reason to move the pad.
		if cell >= cellUnder && g.width()+shadow <= availX && g.height() <= max(availY, g.boardH) {
			return padPlan{padSizer: beside, beside: true, cell: cell, width: g.width() + shadow}
		}
	}
	return padPlan{padSizer: under, cell: cellUnder, width: underSz.X + shadow}
}

// controlPad is the pad in one row, for under the playfield.
func (a *App) controlPad(gtx C, p padSizer, enabled, hold bool) D {
	gap := p.px(gtx, p.m.clusterGap)
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D { return a.dpad(gtx, p, enabled) }),
		layout.Rigid(func(gtx C) D { return D{Size: image.Pt(gap, 0)} }),
		layout.Rigid(func(gtx C) D { return a.faceButtons(gtx, p, enabled, hold) }),
	)
}

// dpad draws the D-pad: a cross-shaped plate, each arm its own click target.
func (a *App) dpad(gtx C, p padSizer, enabled bool) D {
	return a.tutMark(gtx, tutGamePad, func(gtx C) D { return a.dpadPlate(gtx, p, enabled) })
}

func (a *App) dpadPlate(gtx C, p padSizer, enabled bool) D {
	cell := p.px(gtx, p.m.btn)
	size := 3 * cell
	border, glyphCol := colAccent, colAccent
	if !enabled {
		border, glyphCol = colBorder, colMuted
	}
	// cross paints the plate's cross, inset and offset by (dx, dy).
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
			semantic.LabelOp(label).Add(gtx.Ops)
			return layout.Center.Layout(gtx, glyphWidget(bm, p.dp(p.m.glyph), glyphCol))
		})
	}
	arm(&a.padUp, 1, 0, glyphCW, padRotateLabel)
	arm(&a.padLeft, 0, 1, glyphLeft, padLeftLabel)
	arm(&a.padRight, 2, 1, glyphRight, padRightLabel)
	arm(&a.padDown, 1, 2, glyphDown, padDownLabel)
	return D{Size: image.Pt(size, size)}
}

// faceButtons draws the rotations in a row over the DROP bar and, with the hold
// rule, the HOLD bar.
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
	return a.tutMark(gtx, tutGamePadFace, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// padButton is one pad button, exactly sz whatever the room.
func (a *App) padButton(gtx C, btn *widget.Clickable, enabled bool, sz image.Point, bg colorN, content layout.Widget) D {
	border := colAccent
	if !enabled {
		border = colBorder
	}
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

// handlePadClicks dispatches the pad's clicks and the HOLD box's. It always
// drains them, so a click on a disabled pad does not fire once the game starts.
// The ← → ↓ arms act on the press instead (handlePadShift).
func (a *App) handlePadClicks(gtx C, eng *engine.Engine, active bool) {
	pads := [...]struct {
		btn  *widget.Clickable
		move func(*engine.Engine)
	}{
		{&a.padUp, (*engine.Engine).RotateCW},
		{&a.padCCW, (*engine.Engine).RotateCCW},
		{&a.pad180, (*engine.Engine).Rotate180},
		{&a.padCW, (*engine.Engine).RotateCW},
		// Through the drop guard, never straight to the engine.
		{&a.padDrop, func(eng *engine.Engine) { a.hardDrop(gtx, eng) }},
		{&a.padHold, (*engine.Engine).Hold},
		{&a.holdBoxBtn, (*engine.Engine).Hold},
	}
	for _, p := range pads {
		for p.btn.Clicked(gtx) {
			if active {
				p.move(eng)
			}
		}
	}
}
