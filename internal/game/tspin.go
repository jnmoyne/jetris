package game

// TSpin classifies how a piece spun into where it rests: a Mini or a full
// T-spin by the Guideline's 3-corner rule, or a 180 spin (DetectSpin). The
// value is on the wire (GameEvent.TSpin): append new kinds.
type TSpin int

const (
	TSpinNone TSpin = iota
	TSpinMini
	TSpinFull
	TSpin180
)

// String is the spin's name, "" for none.
func (s TSpin) String() string {
	switch s {
	case TSpinMini:
		return "MINI T-SPIN"
	case TSpinFull:
		return "T-SPIN"
	case TSpin180:
		return "180 SPIN"
	}
	return ""
}

// SpinState is how the falling piece reached where it rests.
type SpinState struct {
	Rotated bool // its last move was a rotation; any other move clears it
	Kick    int  // the turn's kick that placed it (RotateKick)
	Half    bool // the turn was a Turn180
}

// LastKick is the last entry of every quarter turn's kick table: it drops a T
// into a T-spin-triple slot, a full T-spin whatever its front corners.
const LastKick = 4

// DetectSpin judges how the piece resting at p spun in. After a quarter turn
// only a T can spin (DetectTSpin). After a half turn any piece that can shift
// neither left, right nor up is a 180 spin
// (harddrop.com/wiki/List_of_twists), and so is a T in a full T-spin.
func DetectSpin(p Piece, pf *Playfield, s SpinState) TSpin {
	if !s.Rotated {
		return TSpinNone
	}
	if !s.Half {
		return DetectTSpin(p, pf, s)
	}
	if immobile(p, pf) || DetectTSpin(p, pf, s) == TSpinFull {
		return TSpin180
	}
	return TSpinNone
}

// immobile ignores other players' falling pieces: they may move away.
func immobile(p Piece, pf *Playfield) bool {
	left, right, up := p, p, p
	left.Col--
	right.Col++
	up.Row--
	return !CanPlace(left, pf) && !CanPlace(right, pf) && !CanPlace(up, pf)
}

// DetectTSpin judges the T resting at p: a spin if its last move was a
// rotation and at least three corners of its 3×3 box are filled, by a locked
// cell, the floor or a wall. It is full when both corners on the side it
// points to are filled or a quarter turn used LastKick, else a Mini.
func DetectTSpin(p Piece, pf *Playfield, s SpinState) TSpin {
	if p.Type != PieceT || !s.Rotated {
		return TSpinNone
	}
	// Clockwise from the top left, so that orientation o points between
	// corners o and o+1.
	var corners [4]bool
	filled := 0
	for i, d := range [4][2]int{{0, 0}, {0, 2}, {2, 2}, {2, 0}} {
		r, c := p.Row+d[0], p.Col+d[1]
		if r < 0 || r >= pf.Height || c < 0 || c >= pf.Width || pf.Rows[r].Cells[c].locked() {
			corners[i] = true
			filled++
		}
	}
	if filled < 3 {
		return TSpinNone
	}
	o := p.Orientation % 4
	if corners[o] && corners[(o+1)%4] || !s.Half && s.Kick == LastKick {
		return TSpinFull
	}
	return TSpinMini
}
