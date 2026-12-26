package nativeui

import (
	"image"
	"image/color"
	"time"

	"gioui.org/f32"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"

	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/render"
)

// boardFX is the client-local decoration drawn over one board. Every field may
// be zero, and a nil *boardFX draws none.
type boardFX struct {
	flash map[[2]int]time.Time      // CAS-rejected cells: rainbow border
	rows  map[int]rowStrobe         // by absolute row index
	ghost map[[2]int]game.PieceType // hard-drop ghost, on empty squares only
	// intent is where the player is steering the piece: a white outline.
	intent map[[2]int]bool
	// acked is where the acks have the piece while it is drawn elsewhere: a
	// grey outline.
	acked map[[2]int]bool
	// want is where a rejected step wanted the piece: a blinking rainbow frame
	// for flashDur from each cell's epoch.
	want map[[2]int]time.Time
	// kick is the piece as drawn, recoiling from kickAt: it snaps back from
	// kickFrom (in cells; zero = it never left) and vibrates (casRecoilOffset).
	// The local player's own board only.
	kick     map[[2]int]bool
	kickAt   time.Time
	kickFrom [2]float64
	tint     color.NRGBA // washes the empty squares toward this color; zero = none
	frame    color.NRGBA // overrides the well frame's color; zero = colBorder
}

// How far an empty square's fill and grid line are lerped toward boardFX.tint.
const (
	boardTintFill = 0.10
	boardTintGrid = 0.26
)

// rowStrobe is a row blinking in a solid color: white for a line clear, the
// attacker's color for garbage that just landed.
type rowStrobe struct {
	start time.Time
	col   color.NRGBA
}

// A row strobe lasts rowStrobeDur, lit for the first half of every
// rowStrobeBlink.
const (
	rowStrobeDur   = 640 * time.Millisecond
	rowStrobeBlink = 160 * time.Millisecond
	rowStrobeAlpha = 0.7
)

func fillRect(ops *op.Ops, r image.Rectangle, c color.NRGBA) {
	defer clip.Rect(r).Push(ops).Pop()
	paint.Fill(ops, c)
}

// strokeRect paints a w-px border just inside r.
func strokeRect(ops *op.Ops, r image.Rectangle, w int, c color.NRGBA) {
	if w <= 0 || r.Dx() <= 2*w || r.Dy() <= 2*w {
		return
	}
	fillRect(ops, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+w), c)
	fillRect(ops, image.Rect(r.Min.X, r.Max.Y-w, r.Max.X, r.Max.Y), c)
	fillRect(ops, image.Rect(r.Min.X, r.Min.Y+w, r.Min.X+w, r.Max.Y-w), c)
	fillRect(ops, image.Rect(r.Max.X-w, r.Min.Y+w, r.Max.X, r.Max.Y-w), c)
}

// rainbow is the CAS-flash border color at a given progress through the flash.
func rainbow(elapsed time.Duration) color.NRGBA {
	stops := []color.NRGBA{
		{R: 0xff, G: 0x00, B: 0x00, A: 0xff},
		{R: 0xff, G: 0x7f, B: 0x00, A: 0xff},
		{R: 0xff, G: 0xff, B: 0x00, A: 0xff},
		{R: 0x00, G: 0xff, B: 0x00, A: 0xff},
		{R: 0x00, G: 0x00, B: 0xff, A: 0xff},
		{R: 0x4b, G: 0x00, B: 0x82, A: 0xff},
		{R: 0x94, G: 0x00, B: 0xd3, A: 0xff},
	}
	i := int(float64(elapsed) / float64(flashDur) * float64(len(stops)))
	return stops[min(max(i, 0), len(stops)-1)]
}

func clampF(v, lo, hi float64) float64 { return min(max(v, lo), hi) }

// easeOutBack eases t from 0 to 1, overshooting slightly near the end.
func easeOutBack(t float64) float64 {
	const c1 = 1.70158
	const c3 = c1 + 1
	u := t - 1
	return 1 + c3*u*u*u + c1*u*u
}

// withAlpha returns c with alpha a (0..1).
func withAlpha(c color.NRGBA, a float64) color.NRGBA {
	c.A = uint8(clampF(a, 0, 1) * 255)
	return c
}

func lighten(c color.NRGBA, t float64) color.NRGBA {
	return lerpColor(c, color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: c.A}, t)
}

func darken(c color.NRGBA, t float64) color.NRGBA {
	return lerpColor(c, color.NRGBA{A: c.A}, t)
}

// drawCell paints one square: the fill in a frame of the outline color. With
// panels the fill is split like the NATS "N" mark, into four tints of itself; a
// cell too small for that stays flat.
func drawCell(ops *op.Ops, x, y, size int, fill, outline color.NRGBA, outlineW int, panels bool) {
	fillRect(ops, image.Rect(x, y, x+size, y+size), outline)
	outlineW = max(outlineW, 0)
	inner := image.Rect(x+outlineW, y+outlineW, x+size-outlineW, y+size-outlineW)
	if inner.Dx() <= 0 || inner.Dy() <= 0 {
		return
	}
	fillRect(ops, inner, fill)
	if !panels || inner.Dx() < panelMinPx || inner.Dy() < panelMinPx {
		return
	}
	mx, my := (inner.Min.X+inner.Max.X)/2, (inner.Min.Y+inner.Max.Y)/2
	fillRect(ops, image.Rect(inner.Min.X, inner.Min.Y, mx, my), lighten(fill, panelTintTL))
	fillRect(ops, image.Rect(mx, inner.Min.Y, inner.Max.X, my), fill)
	fillRect(ops, image.Rect(inner.Min.X, my, mx, inner.Max.Y), darken(fill, panelShadeBL))
	fillRect(ops, image.Rect(mx, my, inner.Max.X, inner.Max.Y), lighten(fill, panelTintBR))
}

// The panels' lean toward white (TL, BR) and black (BL), and the inner size
// under which a cell stays flat.
const (
	panelTintTL  = 0.28
	panelShadeBL = 0.35
	panelTintBR  = 0.12
	panelMinPx   = 4
)

// tinted washes an empty square's look toward tint (zero = none).
func tinted(ap render.CellAppearance, tint color.NRGBA) render.CellAppearance {
	if tint.A != 0 {
		ap.Fill = lerpColor(ap.Fill, tint, boardTintFill)
		ap.Outline = lerpColor(ap.Outline, tint, boardTintGrid)
	}
	return ap
}

// recoilCell is a square of a vibrating piece, painted after the others.
type recoilCell struct {
	at image.Point
	ap render.CellAppearance
}

// boardRows is how many rows drawBoard paints: all of them when the headroom is
// shown, else the visible region.
func boardRows(snap engine.BoardSnapshot, headroom bool) int {
	if headroom {
		return snap.Height
	}
	return snap.Height - snap.VisibleStart
}

// The smoked glass over the headroom rows, as alphas: the tint, the diagonal
// sheen, and the lit lower edge.
const (
	smokeAlpha     = 0.66
	smokeSheen     = 0.10
	smokeEdgeAlpha = 0.28
)

var colSmoke = color.NRGBA{R: 0x0a, G: 0x09, B: 0x12, A: 0xff}

// smokedGlass lays the pane over band.
func smokedGlass(ops *op.Ops, band image.Rectangle, cellPx int) {
	if band.Empty() {
		return
	}
	white := color.NRGBA{R: 0xff, G: 0xff, B: 0xff}
	fillRect(ops, band, withAlpha(colSmoke, smokeAlpha))
	sheen := clip.Rect(band).Push(ops)
	paint.LinearGradientOp{
		Stop1:  f32.Pt(float32(band.Min.X), float32(band.Min.Y)),
		Stop2:  f32.Pt(float32(band.Min.X)+float32(band.Dx())*0.45, float32(band.Max.Y)),
		Color1: withAlpha(white, smokeSheen),
		Color2: white,
	}.Add(ops)
	paint.PaintOp{}.Add(ops)
	sheen.Pop()
	edge := max(1, cellPx/16)
	fillRect(ops, image.Rect(band.Min.X, band.Max.Y-edge, band.Max.X, band.Max.Y), withAlpha(white, smokeEdgeAlpha))
}

// drawBoard renders snap with its well frame at the current origin. localIdx is
// the viewer's player index (-1 for spectators). headroom also draws the hidden
// rows, behind smoked glass.
func drawBoard(gtx C, snap engine.BoardSnapshot, localIdx, cellPx int, showOutline bool, fx *boardFX, now time.Time, headroom bool) D {
	if fx == nil {
		fx = &boardFX{}
	}
	fw := max(cellPx/8, 2) // the well frame's width
	top := snap.VisibleStart
	if headroom {
		top = 0
	}
	w := snap.Width*cellPx + 2*fw
	h := max(boardRows(snap, headroom)*cellPx, 0) + 2*fw
	frame := colBorder
	if fx.frame.A != 0 {
		frame = fx.frame
	}
	fillRect(gtx.Ops, image.Rect(0, 0, w, fw), frame)
	fillRect(gtx.Ops, image.Rect(0, h-fw, w, h), frame)
	fillRect(gtx.Ops, image.Rect(0, 0, fw, h), frame)
	fillRect(gtx.Ops, image.Rect(w-fw, 0, w, h), frame)
	// While the CAS recoil runs, the piece's squares are held back from the
	// loop and painted last at the frame's offset, over empty squares.
	var kick image.Point
	var recoil []recoilCell
	if len(fx.kick) > 0 {
		kick = casRecoilOffset(cellPx, fx.kickFrom, now.Sub(fx.kickAt))
	}
	for r := top; r < snap.Height && r < len(snap.Rows); r++ {
		row := snap.Rows[r]
		y := fw + (r-top)*cellPx
		for c := 0; c < snap.Width && c < len(row.Cells); c++ {
			cell, rc := row.Cells[c], [2]int{r, c}
			ap := render.CellStyle(cell, localIdx, showOutline)
			if !cell.Occupied && !cell.Active {
				if pt, ok := fx.ghost[rc]; ok {
					ap = render.GhostStyle(pt)
				} else if !cell.Adversarial {
					ap = tinted(ap, fx.tint)
				}
			}
			// Where two outlines meet the later one wins.
			if fx.acked[rc] {
				ap.Outline, ap.OutlineW = colAckedOutline, 2
			}
			if fx.intent[rc] {
				ap.Outline, ap.OutlineW = colIntent, 2
			}
			if start, ok := fx.flash[rc]; ok && now.Sub(start) < flashDur {
				ap.Outline, ap.OutlineW = rainbow(now.Sub(start)), 2
			}
			x := fw + c*cellPx
			if kick != (image.Point{}) && fx.kick[rc] {
				recoil = append(recoil, recoilCell{image.Pt(x, y).Add(kick), ap})
				ap = tinted(render.CellStyle(game.Cell{}, localIdx, showOutline), fx.tint)
			}
			drawCell(gtx.Ops, x, y, cellPx, ap.Fill, ap.Outline, ap.OutlineW, ap.Panels)
		}
	}
	if len(recoil) > 0 {
		// Clipped, so a piece juddering against a wall does not cover the
		// frame.
		st := clip.Rect(image.Rect(fw, fw, w-fw, h-fw)).Push(gtx.Ops)
		for _, rc := range recoil {
			drawCell(gtx.Ops, rc.at.X, rc.at.Y, cellPx, rc.ap.Fill, rc.ap.Outline, rc.ap.OutlineW, rc.ap.Panels)
		}
		st.Pop()
	}
	// After the recoil and outside it: this marks a place the piece never
	// reached, not the piece.
	for rc, start := range fx.want {
		r, c := rc[0], rc[1]
		if r < top || r >= snap.Height || c < 0 || c >= snap.Width {
			continue
		}
		el := now.Sub(start)
		if el < 0 || el >= flashDur || el%casWantBlink >= casWantBlink/2 {
			continue
		}
		x, y := fw+c*cellPx, fw+(r-top)*cellPx
		strokeRect(gtx.Ops, image.Rect(x, y, x+cellPx, y+cellPx), max(2, cellPx/10), rainbow(el))
	}
	for r, rs := range fx.rows {
		if r < top || r >= snap.Height {
			continue
		}
		el := now.Sub(rs.start)
		if el < 0 || el >= rowStrobeDur || el%rowStrobeBlink >= rowStrobeBlink/2 {
			continue
		}
		y := fw + (r-top)*cellPx
		fillRect(gtx.Ops, image.Rect(fw, y, w-fw, y+cellPx), withAlpha(rs.col, rowStrobeAlpha))
	}
	// Over everything else up there, effects included.
	if snap.VisibleStart > top {
		smokedGlass(gtx.Ops, image.Rect(fw, fw, w-fw, fw+(snap.VisibleStart-top)*cellPx), cellPx)
	}
	return D{Size: image.Pt(w, h)}
}

// scanlines draws the CRT overlay: a thin dark line every few pixels.
func scanlines(gtx C) {
	w, h := gtx.Constraints.Max.X, gtx.Constraints.Max.Y
	step := max(gtx.Dp(3), 3)
	th := step / 3
	col := color.NRGBA{A: 0x12}
	for y := 0; y < h; y += step {
		fillRect(gtx.Ops, image.Rect(0, y, w, y+th), col)
	}
}

// hardShadow lays w over a solid offset copy of its bounds. The shadow bleeds a
// few pixels past the reported size.
func hardShadow(gtx C, w layout.Widget) D {
	macro := op.Record(gtx.Ops)
	dims := w(gtx)
	call := macro.Stop()
	off := gtx.Dp(3)
	fillRect(gtx.Ops, image.Rectangle{Max: dims.Size}.Add(image.Pt(off, off)), colShadow)
	call.Add(gtx.Ops)
	return dims
}

// boardCellMaxDp caps a full-size board's cell. No real desktop reaches it: it
// only guards against degenerate constraints.
const boardCellMaxDp = unit.Dp(128)

// fitCellPx is the cell size (px) at which `boards` side-by-side framed
// playfields of cols×rows cells fill the constraints, less reservedX/reservedY,
// clamped to [minDp, maxDp].
func fitCellPx(gtx C, cols, rows, boards, reservedX, reservedY int, minDp, maxDp unit.Dp) int {
	lo, hi := gtx.Dp(minDp), gtx.Dp(maxDp)
	if cols <= 0 || rows <= 0 || boards <= 0 {
		return lo
	}
	availX := gtx.Constraints.Max.X - reservedX
	availY := gtx.Constraints.Max.Y - reservedY
	// A frame is 2*(cell/8) per board, so width = cell*(8*cols+2)/8.
	cw := availX * 8 / (boards * (8*cols + 2))
	ch := availY * 8 / (8*rows + 2)
	return min(max(min(cw, ch), lo), hi)
}

func (a *App) boardWidget(snap engine.BoardSnapshot, localIdx, cellPx int, showOutline bool, fx *boardFX, now time.Time, headroom bool) layout.Widget {
	return func(gtx C) D {
		return drawBoard(gtx, snap, localIdx, cellPx, showOutline, fx, now, headroom)
	}
}
