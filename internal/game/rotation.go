package game

// The kicks a turn tries, in order, keyed by {from, to} orientation. They are
// playfield deltas (dRow, dCol), row 0 at the top: the published (x, y) with
// +y up is stored as (-y, x). The tests re-derive every entry.

// SRS, for the quarter turns.
var kicksJLSTZ = map[[2]int][][2]int{
	{0, 1}: {{0, 0}, {0, -1}, {-1, -1}, {2, 0}, {2, -1}},
	{1, 0}: {{0, 0}, {0, 1}, {1, 1}, {-2, 0}, {-2, 1}},
	{1, 2}: {{0, 0}, {0, 1}, {1, 1}, {-2, 0}, {-2, 1}},
	{2, 1}: {{0, 0}, {0, -1}, {-1, -1}, {2, 0}, {2, -1}},
	{2, 3}: {{0, 0}, {0, 1}, {-1, 1}, {2, 0}, {2, 1}},
	{3, 2}: {{0, 0}, {0, -1}, {1, -1}, {-2, 0}, {-2, -1}},
	{3, 0}: {{0, 0}, {0, -1}, {1, -1}, {-2, 0}, {-2, -1}},
	{0, 3}: {{0, 0}, {0, 1}, {-1, 1}, {2, 0}, {2, 1}},
}

var kicksI = map[[2]int][][2]int{
	{0, 1}: {{0, 0}, {0, -2}, {0, 1}, {1, -2}, {-2, 1}},
	{1, 0}: {{0, 0}, {0, 2}, {0, -1}, {-1, 2}, {2, -1}},
	{1, 2}: {{0, 0}, {0, -1}, {0, 2}, {-2, -1}, {1, 2}},
	{2, 1}: {{0, 0}, {0, 1}, {0, -2}, {2, 1}, {-1, -2}},
	{2, 3}: {{0, 0}, {0, 2}, {0, -1}, {-1, 2}, {2, -1}},
	{3, 2}: {{0, 0}, {0, -2}, {0, 1}, {1, -2}, {-2, 1}},
	{3, 0}: {{0, 0}, {0, 1}, {0, -2}, {2, 1}, {-1, -2}},
	{0, 3}: {{0, 0}, {0, -1}, {0, 2}, {-2, -1}, {1, 2}},
}

// SRS-X, for the half turn (harddrop.com/wiki/List_of_twists, "180° Twists"):
// up to three cells away, even through a one-cell wall.
var kicks180JLSTZ = map[[2]int][][2]int{
	{0, 2}: {{0, 0}, {0, 1}, {0, 2}, {1, 1}, {1, 2}, {0, -1}, {0, -2}, {1, -1}, {1, -2}, {-1, 0}, {0, 3}, {0, -3}},
	{1, 3}: {{0, 0}, {1, 0}, {2, 0}, {1, -1}, {2, -1}, {-1, 0}, {-2, 0}, {-1, -1}, {-2, -1}, {0, 1}, {3, 0}, {-3, 0}},
	{2, 0}: {{0, 0}, {0, -1}, {0, -2}, {-1, -1}, {-1, -2}, {0, 1}, {0, 2}, {-1, 1}, {-1, 2}, {1, 0}, {0, -3}, {0, 3}},
	{3, 1}: {{0, 0}, {1, 0}, {2, 0}, {1, 1}, {2, 1}, {-1, 0}, {-2, 0}, {-1, 1}, {-2, 1}, {0, -1}, {3, 0}, {-3, 0}},
}

var kicks180I = map[[2]int][][2]int{
	{0, 2}: {{0, 0}, {0, -1}, {0, -2}, {0, 1}, {0, 2}, {1, 0}},
	{1, 3}: {{0, 0}, {1, 0}, {2, 0}, {-1, 0}, {-2, 0}, {0, -1}},
	{2, 0}: {{0, 0}, {0, 1}, {0, 2}, {0, -1}, {0, -2}, {-1, 0}},
	{3, 1}: {{0, 0}, {1, 0}, {2, 0}, {-1, 0}, {-2, 0}, {0, 1}},
}

// Turn is a rotation of the falling piece.
type Turn int

const (
	TurnCW Turn = iota
	TurnCCW
	Turn180
)

// to is the orientation the turn reaches from from.
func (t Turn) to(from int) int {
	switch t {
	case TurnCCW:
		return (from + 3) % 4
	case Turn180:
		return (from + 2) % 4
	}
	return (from + 1) % 4
}

// RotateKick turns the piece, trying the turn's kicks in order. It returns
// the first placement that fits and that kick's index (0 = in place), which
// is what tells a T-spin triple from a Mini (DetectTSpin); or p and false.
func RotateKick(p Piece, t Turn, pf *Playfield) (Piece, int, bool) {
	return rotateWith(p, t, func(q Piece) bool { return CanPlace(q, pf) })
}

// RotateCoop is RotateCoopKick without the kick.
func RotateCoop(p Piece, t Turn, pf *Playfield, ownPlayerIdx int) (Piece, bool) {
	q, _, ok := RotateCoopKick(p, t, pf, ownPlayerIdx)
	return q, ok
}

// RotateCoopKick is RotateKick for a shared board (CanPlaceCoop).
func RotateCoopKick(p Piece, t Turn, pf *Playfield, ownPlayerIdx int) (Piece, int, bool) {
	return rotateWith(p, t, func(q Piece) bool { return CanPlaceCoop(q, pf, ownPlayerIdx) })
}

func rotateWith(p Piece, t Turn, canPlace func(Piece) bool) (Piece, int, bool) {
	from := p.Orientation % 4
	to := t.to(from)

	var kicks map[[2]int][][2]int
	switch {
	case p.Type == PieceO: // never turns
	case p.Type == PieceI && t == Turn180:
		kicks = kicks180I
	case p.Type == PieceI:
		kicks = kicksI
	case t == Turn180:
		kicks = kicks180JLSTZ
	default:
		kicks = kicksJLSTZ
	}

	for i, kick := range kicks[[2]int{from, to}] {
		q := Piece{Type: p.Type, Orientation: to, Row: p.Row + kick[0], Col: p.Col + kick[1]}
		if canPlace(q) {
			return q, i, true
		}
	}
	return p, 0, false
}
