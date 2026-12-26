package nativeui

import (
	"fmt"
	"image"
	"math"
	"slices"
	"strings"
	"time"

	"gioui.org/f32"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"jetris/internal/config"
	"jetris/internal/game"
	"jetris/internal/render"
)

// The winner show: the end of a replay crowns the winning boards, and a live
// game's end does on a spectator's screen and a winner's own
// (spectator_reveal.go). A banner floats over the board under a trophy graded by
// the game's rank in its replay bucket (config.ReplayRank), the beaten boards
// read OUT. Every frame is a pure function of the time since the game was
// decided.

type trophyTier int

const (
	tierPlain     trophyTier = iota // bronze
	tierRare                        // top ten: silver
	tierEpic                        // top three: gold in a purple aura
	tierLegendary                   // the best: gold, prismatic, haloed
)

// trophyTierFor grades a game by its rank (1 = the best).
func trophyTierFor(rank int) trophyTier {
	switch {
	case rank <= 1:
		return tierLegendary
	case rank <= 3:
		return tierEpic
	case rank <= config.ReplayTopN:
		return tierRare
	}
	return tierPlain
}

type tierStyle struct {
	name    string // caption word ("" for the plain cup)
	metal   colorN
	shade   colorN // the cup's shaded side and base
	glint   colorN // its highlight strip
	aura    colorN // the board's pulsing frame (A = 0: none, and no shine sweep)
	caption colorN
	sparks  int  // how many of sparkTable
	glow    bool // behind the cup
	halo    bool // rings expanding out of it
	prism   bool // a rainbow shine sweep and highlight
}

func (t trophyTier) style() tierStyle {
	switch t {
	case tierLegendary:
		return tierStyle{name: "LEGENDARY",
			metal: colGold, shade: colorN{R: 0xb0, G: 0x7c, B: 0x00, A: 0xff}, glint: colorN{R: 0xff, G: 0xf4, B: 0xb0, A: 0xff},
			aura: colorN{R: 0xff, G: 0xe0, B: 0x70, A: 0xff}, caption: colGold,
			sparks: 14, glow: true, halo: true, prism: true}
	case tierEpic:
		purple := colorN{R: 0xc0, G: 0x60, B: 0xff, A: 0xff}
		return tierStyle{name: "EPIC",
			metal: colGold, shade: colorN{R: 0xb0, G: 0x7c, B: 0x00, A: 0xff}, glint: colorN{R: 0xff, G: 0xf4, B: 0xb0, A: 0xff},
			aura: purple, caption: purple, sparks: 8, glow: true}
	case tierRare:
		return tierStyle{name: "RARE",
			metal: colorN{R: 0xd4, G: 0xdc, B: 0xec, A: 0xff}, shade: colorN{R: 0x7c, G: 0x88, B: 0xa4, A: 0xff}, glint: colorN{R: 0xff, G: 0xff, B: 0xff, A: 0xff},
			aura: colAccent, caption: colAccent, sparks: 4}
	}
	return tierStyle{
		metal: colorN{R: 0xc4, G: 0x7a, B: 0x36, A: 0xff}, shade: colorN{R: 0x7e, G: 0x48, B: 0x1e, A: 0xff}, glint: colorN{R: 0xe8, G: 0xaa, B: 0x6a, A: 0xff},
		caption: colFg}
}

// trophyArt is the cup's pixels: X the metal, h the highlight, d the shade.
var trophyArt = []string{
	"..XXXXXXXX..",
	".XhXXXXXXdX.",
	"XXhXXXXXXdXX",
	"XXhXXXXXXdXX",
	".XhXXXXXXdX.",
	"..hXXXXXXd..",
	"...XXXXXX...",
	"....XXXX....",
	".....XX.....",
	".....XX.....",
	"....XXXX....",
	"...XXXXXX...",
	"..dddddddd..",
}

// sparkTable places the sparkles, in fractions of the cup's box, each twinkling
// on its own phase.
var sparkTable = []struct{ fx, fy, phase float64 }{
	{-0.30, 0.10, 0.00}, {1.25, 0.25, 0.37}, {0.15, -0.30, 0.61}, {0.95, -0.22, 0.13},
	{-0.22, 0.75, 0.82}, {1.18, 0.85, 0.29}, {0.50, -0.42, 0.48}, {0.35, 1.15, 0.71},
	{-0.42, 0.42, 0.20}, {1.38, 0.55, 0.92}, {0.75, 1.08, 0.05}, {0.05, 0.55, 0.57},
	{1.05, 0.05, 0.76}, {-0.10, 1.05, 0.34},
}

// winnerFX is the show over a finished game's winning board.
type winnerFX struct {
	doneAt   time.Time // when it started
	rank, of int
	tier     trophyTier
	piece    game.PieceType
	banner   string // WINNER, WINNERS, or GAME OVER (a cooperative board)
}

func newWinnerFX(doneAt time.Time, rank, of int, banner string) winnerFX {
	return winnerFX{doneAt: doneAt, rank: rank, of: of, tier: trophyTierFor(rank), piece: prizePiece(rank), banner: banner}
}

// prizePiece is the piece in the trophy: the better the game's rank, the more
// wanted the piece, from the I down to the Z.
func prizePiece(rank int) game.PieceType {
	switch {
	case rank <= 1:
		return game.PieceI
	case rank <= 2:
		return game.PieceT
	case rank <= 3:
		return game.PieceL
	case rank <= 6:
		return game.PieceJ
	case rank <= config.ReplayTopN:
		return game.PieceO
	case rank <= 2*config.ReplayTopN:
		return game.PieceS
	}
	return game.PieceZ
}

// crownWinners decorates a finished replay's boards: the winners' get the show,
// the others read OUT.
func (a *App) crownWinners(boards []labeledBoard, rv *replayView, doneAt, now time.Time) {
	won, banner := replayWinners(rv)
	if len(won) == 0 {
		return // a draw: nobody is out either
	}
	fx := newWinnerFX(doneAt, rv.rank, rv.of, banner)
	for i := range boards {
		if won[i] {
			boards[i].labelCol, boards[i].emph = colGold, true
			boards[i].wrap = a.crownBoard(fx, now)
		} else {
			boards[i].wrap = a.knockoutBoard
		}
	}
}

// replayWinners is which of rv.boards won, by index, and their banner. A
// cooperative board is always crowned: the run's rank is the prize.
func replayWinners(rv *replayView) (won map[int]bool, banner string) {
	won = map[int]bool{}
	switch rv.rec.Mode {
	case config.ModeTeams:
		if t := rv.rec.WinningTeam; t >= 0 && t < len(rv.boards) {
			won[t], banner = true, "WINNERS"
		}
	case config.ModeCooperative:
		if len(rv.boards) > 0 {
			won[0], banner = true, "GAME OVER"
		}
	default:
		for _, p := range rv.rec.Players {
			if i, ok := rv.byPlayer[p.PlayerID]; ok && p.Winner {
				won[i], banner = true, "WINNER"
			}
		}
	}
	return won, banner
}

// replayVerdict is the end of a complete replay's status line.
func replayVerdict(r config.ArchiveRecord) string {
	switch r.Mode {
	case config.ModeTeams:
		if r.WinningTeam >= 0 && r.WinningTeam < r.Teams() {
			return "TEAM " + r.TeamName(r.WinningTeam) + " WINS!"
		}
		return "DRAW"
	case config.ModeCooperative:
		return fmt.Sprintf("FINAL SCORE %d", r.TotalScore)
	}
	var winners []string
	for _, p := range r.Players {
		if p.Winner {
			winners = append(winners, p.PlayerID)
		}
	}
	return winnersVerdict(winners)
}

// winnersVerdict is ALICE WINS!, ALICE & BOB WIN!, or DRAW.
func winnersVerdict(names []string) string {
	up := make([]string, 0, len(names))
	for _, n := range names {
		up = append(up, strings.ToUpper(n))
	}
	slices.Sort(up)
	switch n := len(up); n {
	case 0:
		return "DRAW"
	case 1:
		return up[0] + " WINS!"
	default:
		return strings.Join(up[:n-1], ", ") + " & " + up[n-1] + " WIN!"
	}
}

// crownBoard wraps a winning board with the show.
func (a *App) crownBoard(fx winnerFX, now time.Time) func(layout.Widget, int) layout.Widget {
	return a.crown(fx, now, false)
}

// crownBoardOnTop has the show painted at the end of the frame, over what comes
// after the board too (the victory fireworks).
func (a *App) crownBoardOnTop(fx winnerFX, now time.Time) func(layout.Widget, int) layout.Widget {
	return a.crown(fx, now, true)
}

func (a *App) crown(fx winnerFX, now time.Time, onTop bool) func(layout.Widget, int) layout.Widget {
	return func(board layout.Widget, cellPx int) layout.Widget {
		return func(gtx C) D {
			return layout.Stack{}.Layout(gtx,
				layout.Stacked(board),
				layout.Expanded(func(gtx C) D {
					if !onTop {
						a.drawWinnerShow(gtx, fx, cellPx, now)
						return D{Size: gtx.Constraints.Min}
					}
					macro := op.Record(gtx.Ops)
					a.drawWinnerShow(gtx, fx, cellPx, now)
					op.Defer(gtx.Ops, macro.Stop())
					return D{Size: gtx.Constraints.Min}
				}),
			)
		}
	}
}

// knockoutBoard washes a beaten board out and stamps it OUT.
func (a *App) knockoutBoard(board layout.Widget, _ int) layout.Widget {
	washed := func(gtx C) D {
		return layout.Stack{}.Layout(gtx,
			layout.Stacked(board),
			layout.Expanded(func(gtx C) D {
				fillRect(gtx.Ops, image.Rectangle{Max: gtx.Constraints.Min}, withAlpha(colBg, 0.45))
				return D{Size: gtx.Constraints.Min}
			}),
		)
	}
	return a.boardOverlay(washed, "OUT", colErr)
}

// The show's timing: single moves, then the periods of what repeats.
const (
	showRise   = 900 * time.Millisecond // the banner's rise
	showFade   = 350 * time.Millisecond // and fade-in
	showBob    = 2400 * time.Millisecond
	showBreath = 1600 * time.Millisecond // the glow's and the frame's
	showSweep  = 2200 * time.Millisecond // the shine across the cup
	showTwinkl = 1300 * time.Millisecond
	showHalo   = 1800 * time.Millisecond
	showPrism  = 3 * time.Second // the hue cycle
)

// cyc is how far t is into its current period, 0..1.
func cyc(t, period time.Duration) float64 {
	return math.Mod(t.Seconds()/period.Seconds(), 1)
}

// drawWinnerShow paints a frame of the show over a board of the constraints'
// size: the pulsing frame, the banner risen out of the well, the rank under it
// and the trophy above.
func (a *App) drawWinnerShow(gtx C, fx winnerFX, cellPx int, now time.Time) {
	st := fx.tier.style()
	w, h := gtx.Constraints.Min.X, gtx.Constraints.Min.Y
	el := max(now.Sub(fx.doneAt), 0)
	pxPerSp := float64(gtx.Metric.PxPerSp)
	if pxPerSp <= 0 {
		pxPerSp = 1
	}
	spOf := func(px float64) unit.Sp { return unit.Sp(px / pxPerSp) }

	if st.aura.A != 0 {
		breath := 0.5 + 0.5*math.Sin(2*math.Pi*cyc(el, showBreath))
		for i := 1; i <= 3; i++ {
			g := i * max(cellPx/5, 2)
			alpha := (0.45 - 0.12*float64(i)) * (0.35 + 0.65*breath)
			drawRing(gtx.Ops, image.Rect(-g, -g, w+g, h+g), max(cellPx/5, 2), withAlpha(st.aura, alpha))
		}
	}

	rise := easeOutBack(clampF(float64(el)/float64(showRise), 0, 1))
	fade := clampF(float64(el)/float64(showFade), 0, 1)
	bob := math.Sin(2 * math.Pi * cyc(el, showBob))

	chip := func(in layout.Inset, label layout.Widget) layout.Widget {
		return func(gtx C) D {
			return background(gtx, withAlpha(colBg, 0.85*fade), func(gtx C) D { return in.Layout(gtx, label) })
		}
	}
	banner := chip(layout.Inset{Top: 4, Bottom: 4, Left: 8, Right: 8},
		a.pixel(spOf(clampF(float64(cellPx)*0.75, 7, 16)), fx.banner, withAlpha(colGo, fade)).Layout)
	bd := measure(gtx, banner)
	startY := float64(h + bd.Size.Y)
	restY := 0.45 * float64(h)
	cy := startY + (restY-startY)*rise + 5*bob
	bx, by := (w-bd.Size.X)/2, int(cy)-bd.Size.Y/2

	// The trophy first: the banner and caption go over its glow.
	px := max(cellPx/3, 3)
	tw, th := len(trophyArt[0])*px, len(trophyArt)*px
	ty := by - px*3 - th + int(3*math.Sin(2*math.Pi*cyc(el, showBob)+0.9))
	drawTrophy(gtx.Ops, image.Pt((w-tw)/2, ty), px, st, fx.piece, el, fade)

	drawAt(gtx, image.Pt(bx, by), banner)

	caption := fmt.Sprintf("#%d OF %d", fx.rank, fx.of)
	capCol := st.caption
	if st.name != "" {
		caption = fmt.Sprintf("#%d · %s", fx.rank, st.name)
	}
	if st.prism {
		capCol = lerpColor(colGold, hueColor(cyc(el, showPrism)), 0.5)
	}
	rank := chip(layout.UniformInset(4),
		a.pixel(spOf(clampF(float64(cellPx)*0.45, 6, 10)), caption, withAlpha(capCol, fade)).Layout)
	drawAt(gtx, image.Pt((w-measure(gtx, rank).Size.X)/2, by+bd.Size.Y+2), rank)
}

// drawTrophy paints the cup with its tier's effects and the prize piece in it.
func drawTrophy(ops *op.Ops, at image.Point, px int, st tierStyle, piece game.PieceType, el time.Duration, fade float64) {
	tw, th := len(trophyArt[0])*px, len(trophyArt)*px
	cx, cy := at.X+tw/2, at.Y+th/2
	if st.glow {
		// Nested translucent squares, to fade out from the cup.
		breath := 0.5 + 0.5*math.Sin(2*math.Pi*cyc(el, showBreath))
		for i := 5; i >= 1; i-- {
			half := int(float64(tw) * (0.5 + 0.14*float64(i)))
			fillRect(ops, image.Rect(cx-half, cy-half, cx+half, cy+half), withAlpha(st.aura, (0.05+0.04*breath)*fade))
		}
	}
	if st.halo {
		for k := 0; k < 2; k++ {
			ph := math.Mod(cyc(el, showHalo)+0.5*float64(k), 1)
			half := int(float64(tw) * (0.6 + 0.9*ph))
			drawRing(ops, image.Rect(cx-half, cy-half, cx+half, cy+half), max(px/2, 2), withAlpha(st.aura, 0.55*(1-ph)*fade))
		}
	}
	band := cyc(el, showSweep)*1.6 - 0.3 // where the shine is along the cup's diagonal
	diag := float64(len(trophyArt[0]) + len(trophyArt))
	for r, row := range trophyArt {
		for c, ch := range row {
			var col colorN
			switch ch {
			case 'X':
				col = st.metal
			case 'h':
				col = st.glint
			case 'd':
				col = st.shade
			default:
				continue
			}
			d := float64(c+r) / diag
			if st.prism && ch == 'h' {
				col = lerpColor(col, hueColor(cyc(el, showPrism)), 0.55)
			}
			if st.aura.A != 0 {
				width := 0.10
				if st.prism {
					width = 0.14
				}
				if dd := math.Abs(d - band); dd < width {
					k := 1 - dd/width
					if st.prism {
						col = lerpColor(col, hueColor((d-band+width)/(2*width)), 0.75*k)
					} else {
						col = lighten(col, 0.85*k)
					}
				}
			}
			fillRect(ops, image.Rect(at.X+c*px, at.Y+r*px, at.X+(c+1)*px, at.Y+(r+1)*px), withAlpha(col, fade))
		}
	}
	// The cup's rim is eight pixels wide: a four-cell preview box.
	drawPrizePiece(ops, at.X+2*px, at.Y+px, 2*px, piece, fade)
	for i, s := range sparkTable[:st.sparks] {
		tk := math.Sin(2 * math.Pi * (cyc(el, showTwinkl) + s.phase))
		if tk < 0.15 {
			continue
		}
		col := colorN{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
		if i%2 == 1 {
			col = st.aura
		}
		size := max(2, int(float64(px)*(0.45+0.75*tk)))
		x, y := at.X+int(s.fx*float64(tw)), at.Y+int(s.fy*float64(th))
		drawStar(ops, image.Pt(x, y), size, withAlpha(col, tk*fade))
	}
}

// drawPrizePiece paints a piece like locked cells of its type, centered in a
// previewCols-wide box at x0 and standing on y1.
func drawPrizePiece(ops *op.Ops, x0, y1, cell int, pt game.PieceType, fade float64) {
	cells := game.Piece{Type: pt}.Cells()
	maxR, minC, maxC := cells[0][0], cells[0][1], cells[0][1]
	for _, rc := range cells[1:] {
		maxR, minC, maxC = max(maxR, rc[0]), min(minC, rc[1]), max(maxC, rc[1])
	}
	shift := (previewCols-(maxC-minC+1))/2 - minC
	ap := render.CellStyle(game.Cell{Occupied: true, PieceType: pt}, -1, false)
	for _, rc := range cells {
		drawCell(ops, x0+(rc[1]+shift)*cell, y1+(rc[0]-maxR-1)*cell, cell, withAlpha(ap.Fill, fade), withAlpha(ap.Outline, fade), ap.OutlineW, ap.Panels)
	}
}

// drawStar paints a plus sign of five px squares.
func drawStar(ops *op.Ops, c image.Point, px int, col colorN) {
	half := px / 2
	fillRect(ops, image.Rect(c.X-half, c.Y-half, c.X-half+px, c.Y-half+px), col)
	fillRect(ops, image.Rect(c.X-half, c.Y-half-px, c.X-half+px, c.Y-half), col)
	fillRect(ops, image.Rect(c.X-half, c.Y-half+px, c.X-half+px, c.Y-half+2*px), col)
	fillRect(ops, image.Rect(c.X-half-px, c.Y-half, c.X-half, c.Y-half+px), col)
	fillRect(ops, image.Rect(c.X-half+px, c.Y-half, c.X-half+2*px, c.Y-half+px), col)
}

// drawRing paints r's outline, wpx thick, inside r.
func drawRing(ops *op.Ops, r image.Rectangle, wpx int, col colorN) {
	fillRect(ops, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+wpx), col)
	fillRect(ops, image.Rect(r.Min.X, r.Max.Y-wpx, r.Max.X, r.Max.Y), col)
	fillRect(ops, image.Rect(r.Min.X, r.Min.Y+wpx, r.Min.X+wpx, r.Max.Y-wpx), col)
	fillRect(ops, image.Rect(r.Max.X-wpx, r.Min.Y+wpx, r.Max.X, r.Max.Y-wpx), col)
}

// hueColor is the saturated color at t, 0..1 around the wheel.
func hueColor(t float64) colorN {
	h := math.Mod(t, 1) * 6
	x := 1 - math.Abs(math.Mod(h, 2)-1)
	var r, g, b float64
	switch int(h) {
	case 0:
		r, g = 1, x
	case 1:
		r, g = x, 1
	case 2:
		g, b = 1, x
	case 3:
		g, b = x, 1
	case 4:
		r, b = x, 1
	default:
		r, b = 1, x
	}
	return colorN{R: uint8(r * 255), G: uint8(g * 255), B: uint8(b * 255), A: 0xff}
}

// measure is w's size with no minimum imposed; what it draws is discarded.
func measure(gtx C, w layout.Widget) D {
	m := gtx
	m.Constraints.Min = image.Point{}
	rec := op.Record(gtx.Ops)
	d := w(m)
	rec.Stop()
	return d
}

// drawAt lays w out at a point, with no minimum imposed.
func drawAt(gtx C, at image.Point, w layout.Widget) D {
	defer op.Offset(at).Push(gtx.Ops).Pop()
	gtx.Constraints.Min = image.Point{}
	return w(gtx)
}

// pixelEmph is a pixel-face label in bold italic, which the face does not have:
// sheared, and struck twice a pixel apart.
func (a *App) pixelEmph(size unit.Sp, txt string, col colorN) layout.Widget {
	return func(gtx C) D {
		l := a.pixel(size, txt, col)
		macro := op.Record(gtx.Ops)
		dims := l.Layout(gtx)
		call := macro.Stop()
		lean := float32(dims.Size.Y) * 0.2
		// About the bottom edge, so that the top leans right.
		tr := op.Affine(f32.Affine2D{}.Shear(f32.Pt(0, float32(dims.Size.Y)), -0.2, 0)).Push(gtx.Ops)
		call.Add(gtx.Ops)
		off := op.Offset(image.Pt(1, 0)).Push(gtx.Ops)
		call.Add(gtx.Ops)
		off.Pop()
		tr.Pop()
		return D{Size: image.Pt(dims.Size.X+int(lean)+1, dims.Size.Y), Baseline: dims.Baseline}
	}
}

// span is a run of the replay's summary line; emph is bold italic.
type span struct {
	text string
	col  colorN
	emph bool
}

// replaySummary is the replay screen's summary line: when, which mode, and the
// players in their boards' colors. Only with reveal does it say who won and with
// what score.
func replaySummary(r config.ArchiveRecord, reveal bool) []span {
	mode := "competitive"
	switch r.Mode {
	case config.ModeTeams:
		mode = "teams"
	case config.ModeCooperative:
		mode = "co-op"
	}
	head := mode + " · "
	if when := archiveWhen(r); when != "" {
		head = when + " · " + head
	}
	out := []span{{text: head, col: colMuted}}
	sep := span{text: " · ", col: colMuted}
	players := slices.Clone(r.Players)
	slices.SortFunc(players, func(a, b config.PlayerResult) int { return strings.Compare(a.PlayerID, b.PlayerID) })
	switch r.Mode {
	case config.ModeTeams:
		for t := range r.Teams() {
			if t > 0 {
				out = append(out, sep)
			}
			col := render.PlayerColorRGBA(t)
			won := reveal && r.WinningTeam == t
			name := "TEAM " + r.TeamName(t)
			if won {
				name, col = winnerMark+name, colGold
			}
			if reveal && t < len(r.TeamScores) {
				name += fmt.Sprintf(" %d", r.TeamScores[t])
				if t < len(r.TeamLevels) {
					name += fmt.Sprintf(" (lvl %d)", r.TeamLevels[t])
				}
			}
			out = append(out, span{text: name, col: col, emph: won})
			var members []string
			for _, p := range players {
				if p.Team == t {
					members = append(members, agentName(p.PlayerID, p.Agent))
				}
			}
			if len(members) > 0 {
				out = append(out, span{text: " — ", col: colMuted}, span{text: strings.Join(members, ", "), col: col})
			}
		}
	case config.ModeCooperative:
		names := make([]string, 0, len(players))
		for _, p := range players {
			names = append(names, agentName(p.PlayerID, p.Agent))
		}
		out = append(out, span{text: strings.Join(names, ", "), col: colFg})
		if reveal {
			out = append(out, sep, span{text: fmt.Sprintf("total %d (lvl %d)", r.TotalScore, r.FinalLevel), col: colGold, emph: true})
		}
	default:
		for i, p := range players {
			if i > 0 {
				out = append(out, sep)
			}
			txt, col := agentName(p.PlayerID, p.Agent), render.PlayerColorRGBA(i)
			if reveal {
				txt += fmt.Sprintf(" %d (lvl %d)", p.Score, p.Level)
			}
			won := reveal && p.Winner
			if won {
				txt, col = winnerMark+txt, colGold
			}
			out = append(out, span{text: txt, col: col, emph: won})
		}
	}
	return out
}

func (a *App) spansLine(spans []span) layout.Widget {
	return func(gtx C) D {
		kids := make([]layout.FlexChild, 0, len(spans))
		for _, s := range spans {
			kids = append(kids, layout.Rigid(a.markedSpan(s.text, s.col, s.emph)))
		}
		return layout.Flex{Alignment: layout.Baseline}.Layout(gtx, kids...)
	}
}
