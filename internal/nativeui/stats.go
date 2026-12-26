package nativeui

import (
	"fmt"
	"image"
	"strconv"

	"gioui.org/layout"
	"gioui.org/unit"

	"jetris/internal/config"
	"jetris/internal/engine"
)

// A player's stats (config.PlayerStats) are listed in the game-over box, under
// the history's View board and at the end of a replay, all from
// playerStatLines.

type statLine struct{ label, value string }

// The value of a figure the record does not have.
const statUnknown = "—"

// playerStatLines lists a player's stats, top to bottom. score and level are
// optional: the game-over box has its own score line, and an old co-op record
// has no per-player score. A record with no tally (Stats) lists only the first
// figures.
func playerStatLines(p config.PlayerResult, mode config.GameMode, score, level bool) []statLine {
	var out []statLine
	add := func(label string, n int) { out = append(out, statLine{label, strconv.Itoa(n)}) }
	if score {
		add("SCORE", p.Score)
	}
	if level {
		add("LEVEL", p.Level)
	}
	add("LINES", p.Lines)
	pieces, played, pps := statUnknown, statUnknown, statUnknown
	if p.PieceCount > 0 {
		pieces = strconv.FormatUint(p.PieceCount, 10)
	}
	st := p.Stats
	if st != nil && st.PlayedMs > 0 {
		played = formatSurvived(st.Played())
		if p.PieceCount > 0 {
			pps = fmt.Sprintf("%.2f", float64(p.PieceCount)/st.Played().Seconds())
		}
	}
	out = append(out, statLine{"PIECES", pieces}, statLine{"TIME", played}, statLine{"PPS", pps})
	if st == nil {
		return out
	}
	add("SINGLES", st.Singles)
	add("DOUBLES", st.Doubles)
	add("TRIPLES", st.Triples)
	add("QUADS", st.Quads)
	add("T-SPINS", st.TSpins)
	add("MINI T-SPINS", st.MiniTSpins)
	add("BACK-TO-BACK", st.BackToBacks)
	add("MAX COMBO", st.MaxCombo)
	add("PERFECT CLEARS", st.PerfectClears)
	if mode != config.ModeCooperative {
		add("GARBAGE SENT", st.Attack)
	}
	return out
}

// ownResult is the local player's result, read live off their engine.
func ownResult(eng *engine.Engine) config.PlayerResult {
	st := eng.OwnStats()
	return config.PlayerResult{
		PlayerID:   eng.PlayerID(),
		Score:      eng.OwnScore(),
		Level:      eng.AchievedLevel(),
		Lines:      eng.OwnLines(),
		PieceCount: uint64(st.Pieces),
		Stats:      &st,
	}
}

// One column of stat rows: the longest label and a value.
const statColW = unit.Dp(180)

// statRows is a column of label/value rows, colW wide.
func (a *App) statRows(lines []statLine, colW unit.Dp) layout.Widget {
	return func(gtx C) D {
		w := min(gtx.Dp(colW), gtx.Constraints.Max.X)
		gtx.Constraints.Min.X, gtx.Constraints.Max.X = w, w
		kids := make([]layout.FlexChild, 0, len(lines))
		for _, l := range lines {
			kids = append(kids, layout.Rigid(func(gtx C) D {
				return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
						layout.Rigid(a.pixel(unit.Sp(8), l.label, colMuted).Layout),
						layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Max.X, 0)} }),
						layout.Rigid(a.pixel(unit.Sp(9), l.value, colFg).Layout),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
	}
}

// statGrid is two columns of stat rows, each colW wide, to keep the game-over
// box short.
func (a *App) statGrid(lines []statLine, colW unit.Dp) layout.Widget {
	half := (len(lines) + 1) / 2
	return func(gtx C) D {
		return layout.Flex{}.Layout(gtx,
			layout.Rigid(a.statRows(lines[:half], colW)),
			layout.Rigid(hSpacer(16)),
			layout.Rigid(a.statRows(lines[half:], colW)),
		)
	}
}
