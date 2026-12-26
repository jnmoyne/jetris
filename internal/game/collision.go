package game

// CanPlace reports whether every cell of p is on the board and free of locked
// cells. Falling pieces are not in the way.
func CanPlace(p Piece, pf *Playfield) bool {
	for _, cell := range p.Cells() {
		r, c := cell[0], cell[1]
		if r < 0 || r >= pf.Height || c < 0 || c >= pf.Width || pf.Rows[r].Cells[c].locked() {
			return false
		}
	}
	return true
}

// CanPlaceCoop is CanPlace for a shared board: the other players' falling
// pieces are in the way too.
func CanPlaceCoop(p Piece, pf *Playfield, ownPlayerIdx int) bool {
	for _, cell := range p.Cells() {
		r, c := cell[0], cell[1]
		if r < 0 || r >= pf.Height || c < 0 || c >= pf.Width {
			return false
		}
		cc := pf.Rows[r].Cells[c]
		if cc.locked() || cc.Active && cc.PlayerIdx != ownPlayerIdx {
			return false
		}
	}
	return true
}

// HardDropDestination is where p comes to rest falling straight down.
func HardDropDestination(p Piece, pf *Playfield) Piece {
	for {
		next := p
		next.Row++
		if !CanPlace(next, pf) {
			return p
		}
		p = next
	}
}

// HardDropDestinationCoop is HardDropDestination by CanPlaceCoop.
func HardDropDestinationCoop(p Piece, pf *Playfield, ownPlayerIdx int) Piece {
	for {
		next := p
		next.Row++
		if !CanPlaceCoop(next, pf, ownPlayerIdx) {
			return p
		}
		p = next
	}
}
