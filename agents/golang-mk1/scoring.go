package main

// The Guideline scoring and garbage tables (tetris.wiki/Scoring and /Garbage),
// as internal/game/scoring.go has them.

// tspin is how a T came to rest. This agent never makes a T-spin (its last move
// is never a rotation), but its peers' events carry them.
type tspin int

const (
	spinNone tspin = iota
	spinMini
	spinFull
)

// clearInfo is one lock's line clear, or the lack of one.
type clearInfo struct {
	lines      int
	spin       tspin
	backToBack bool // a difficult clear right after another
	combo      int  // consecutive line-clearing locks before this one
	perfect    bool // no settled cell left on the board, garbage included
}

// difficult is what starts and extends a Back-to-Back chain. A plain single,
// double or triple breaks it; a lock that clears nothing leaves it alone.
func (c clearInfo) difficult() bool {
	return c.lines == 4 || (c.spin != spinNone && c.lines > 0)
}

func (c clearInfo) n() int { return min(max(c.lines, 0), 4) }

// spinKind is the T-spin the tables know: a three-line Mini is a full triple,
// and a peer's malformed spin quad a plain quad.
func (c clearInfo) spinKind() tspin {
	if c.spin != spinNone && c.lines >= 4 {
		return spinNone
	}
	if c.spin == spinMini && c.lines >= 3 {
		return spinFull
	}
	return c.spin
}

// points is the clear's score at level, the 1-based level BEFORE the clear.
// Drop points are apart (dropPoints).
func (c clearInfo) points(level int) int {
	level = max(level, 1)
	n := c.n()
	var pts int
	switch c.spinKind() {
	case spinFull:
		pts = [4]int{400, 800, 1200, 1600}[n]
	case spinMini:
		pts = [3]int{100, 200, 400}[n]
	default:
		pts = [5]int{0, 100, 300, 500, 800}[n]
	}
	if c.backToBack && c.difficult() {
		pts = pts * 3 / 2
	}
	if n > 0 && c.combo > 0 {
		pts += 50 * c.combo
	}
	if c.perfect && n > 0 {
		if n == 4 && c.backToBack {
			pts += 3200
		} else {
			pts += [5]int{0, 800, 1200, 1800, 2000}[n]
		}
	}
	return pts * level
}

// attackRows is the garbage the clear owes the opponents: one row per line, or
// the Guideline table.
func (c clearInfo) attackRows(guideline bool) int {
	if c.lines <= 0 {
		return 0
	}
	if !guideline {
		return c.lines
	}
	n := c.n()
	var rows, b2b int
	switch c.spinKind() {
	case spinFull:
		rows, b2b = [4]int{0, 2, 4, 6}[n], [4]int{0, 1, 2, 3}[n]
	case spinMini:
		rows, b2b = [3]int{0, 0, 1}[n], 1
	default:
		rows = [5]int{0, 0, 1, 2, 4}[n]
		if n == 4 {
			b2b = 2
		}
	}
	if c.backToBack && c.difficult() {
		rows += b2b
	}
	if c.perfect {
		rows += 10
	}
	return rows
}

// dropPoints is one point per cell soft-dropped and two per cell hard-dropped,
// never multiplied by the level. A fall by gravity earns nothing.
func dropPoints(softCells, hardCells int) int {
	return max(softCells, 0) + 2*max(hardCells, 0)
}

// playerStats is a seat's tally over the game: the archive record's `stats`
// (the GUI's config.PlayerStats, the same JSON).
type playerStats struct {
	Singles       int   `json:"singles,omitempty"`
	Doubles       int   `json:"doubles,omitempty"`
	Triples       int   `json:"triples,omitempty"`
	Quads         int   `json:"quads,omitempty"`
	TSpins        int   `json:"t_spins,omitempty"` // full T-spins and 180 spins
	MiniTSpins    int   `json:"mini_t_spins,omitempty"`
	BackToBacks   int   `json:"back_to_backs,omitempty"`
	MaxCombo      int   `json:"max_combo,omitempty"`
	PerfectClears int   `json:"perfect_clears,omitempty"`
	Attack        int   `json:"attack,omitempty"`    // garbage rows sent
	PlayedMs      int64 `json:"played_ms,omitempty"` // from the start to the seat's game_over, or to the finish
}

// tally counts one lock. spin is the event's t_spin, not the tables' reading of
// it: a three-line Mini scores as a full T-spin but counts as a Mini.
func (st *playerStats) tally(c clearInfo, spin int, attacks, guideline bool) {
	switch {
	case c.lines >= 4:
		st.Quads++
	case c.lines == 3:
		st.Triples++
	case c.lines == 2:
		st.Doubles++
	case c.lines == 1:
		st.Singles++
	}
	switch spin {
	case 1:
		st.MiniTSpins++
	case 2, 3:
		st.TSpins++
	}
	if c.backToBack && c.difficult() {
		st.BackToBacks++
	}
	if c.lines > 0 {
		st.MaxCombo = max(st.MaxCombo, c.combo)
		if c.perfect {
			st.PerfectClears++
		}
		if attacks {
			st.Attack += c.attackRows(guideline)
		}
	}
}
