package game

import "slices"

// The Guideline's scoring and garbage tables (tetris.wiki/Scoring, "Recent
// guideline compatible games"; tetris.wiki/Garbage).

// Clear is what one lock did: the lines it cleared, possibly none, and all
// the Guideline values it by.
type Clear struct {
	Lines      int
	Spin       TSpin
	BackToBack bool // a difficult clear with no plain single, double or triple since the last one
	Combo      int  // consecutive line-clearing locks before this one
	Perfect    bool // no locked cell left on the board, garbage included
}

// Difficult reports whether the clear starts or extends a Back-to-Back chain:
// a quad, or any spin that cleared lines. Other clears break the chain; a
// lock that clears nothing leaves it alone.
func (c Clear) Difficult() bool {
	return c.Lines == 4 || (c.Spin != TSpinNone && c.Lines > 0)
}

// lines is the line count clamped to the tables' range.
func (c Clear) lines() int {
	return min(max(c.Lines, 0), 4)
}

// spin is the spin the tables know: a quad has none, and a Mini triple is a
// full one.
func (c Clear) spin() TSpin {
	switch {
	case c.Lines >= 4:
		return TSpinNone
	case c.Lines == 3 && c.Spin == TSpinMini:
		return TSpinFull
	}
	return c.Spin
}

func (c Clear) basePoints() int {
	n := c.lines()
	switch c.spin() {
	case TSpinFull, TSpin180:
		return [4]int{400, 800, 1200, 1600}[n]
	case TSpinMini:
		return [3]int{100, 200, 400}[n]
	}
	return [5]int{0, 100, 300, 500, 800}[n]
}

// perfectPoints is the bonus on top of the clear's own points.
func (c Clear) perfectPoints() int {
	n := c.lines()
	if !c.Perfect || n == 0 {
		return 0
	}
	if n == 4 && c.BackToBack {
		return 3200
	}
	return [5]int{0, 800, 1200, 1800, 2000}[n]
}

// Points is what the clear scores at level, the 1-based level before it.
// DropPoints come on top.
func (c Clear) Points(level int) int {
	pts := c.basePoints()
	if c.BackToBack && c.Difficult() {
		pts = pts * 3 / 2
	}
	if c.Lines > 0 && c.Combo > 0 {
		pts += 50 * c.Combo
	}
	return (pts + c.perfectPoints()) * max(level, 1)
}

// AttackRows is Clear.AttackRows for that many lines and nothing special.
func AttackRows(lines int, guideline bool) int {
	return Clear{Lines: lines}.AttackRows(guideline)
}

// AttackRows is how many garbage rows the clear sends: one per line, or by the
// Guideline's table.
func (c Clear) AttackRows(guideline bool) int {
	if c.Lines <= 0 {
		return 0
	}
	if !guideline {
		return c.Lines
	}
	n := c.lines()
	var rows, b2b int
	switch c.spin() {
	case TSpinFull, TSpin180:
		rows, b2b = [4]int{0, 2, 4, 6}[n], [4]int{0, 1, 2, 3}[n]
	case TSpinMini:
		rows, b2b = [3]int{0, 0, 1}[n], 1
	default:
		rows = [5]int{0, 0, 1, 2, 4}[n]
		if n == 4 {
			b2b = 2
		}
	}
	if c.BackToBack && c.Difficult() {
		rows += b2b
	}
	if c.Perfect {
		rows += 10
	}
	return rows
}

// Name is the clear's name, such as "MINI T-SPIN SINGLE", "QUAD" or, for a
// spin that cleared nothing, "T-SPIN"; "" when there is nothing to name.
func (c Clear) Name() string {
	n := c.lines()
	spin := c.spin().String()
	if n == 0 {
		return spin
	}
	name := [5]string{"", "SINGLE", "DOUBLE", "TRIPLE", "QUAD"}[n]
	if spin == "" {
		return name
	}
	return spin + " " + name
}

// DropPoints is one point per cell soft-dropped and two per cell
// hard-dropped, whatever the level.
func DropPoints(softCells, hardCells int) int {
	return max(softCells, 0) + 2*max(hardCells, 0)
}

// IsPerfectClear reports whether the rows hold no locked cell, a player's or
// garbage.
func IsPerfectClear(rows []Row) bool {
	for _, r := range rows {
		if slices.ContainsFunc(r.Cells, Cell.locked) {
			return false
		}
	}
	return true
}
