package game

import (
	"cmp"
	"math/rand/v2"
	"slices"

	"jetris/internal/config"
)

// Playfield is one board.
type Playfield struct {
	Width   int
	Height  int // headroom included
	Rows    []Row
	LastSeq []uint64 // stream sequence of the last message applied to each cell, row-major
}

func (pf *Playfield) seqIdx(row, col int) int {
	return row*pf.Width + col
}

// CellLastSeq returns the stream sequence of the last message applied to the
// cell: what a write to it expects (its per-subject CAS).
func (pf *Playfield) CellLastSeq(row, col int) uint64 {
	return pf.LastSeq[pf.seqIdx(row, col)]
}

// NewPlayfield creates an empty board of the default height.
func NewPlayfield(width int) *Playfield {
	return NewPlayfieldWithHeight(width, config.TotalRows)
}

// NewPlayfieldWithHeight creates an empty board.
func NewPlayfieldWithHeight(width, height int) *Playfield {
	pf := &Playfield{
		Width:   width,
		Height:  height,
		Rows:    make([]Row, height),
		LastSeq: make([]uint64, width*height),
	}
	for i := range pf.Rows {
		pf.Rows[i] = NewRow(width)
	}
	return pf
}

// Clone returns a deep copy of the board.
func (pf *Playfield) Clone() *Playfield {
	return &Playfield{
		Width:   pf.Width,
		Height:  pf.Height,
		Rows:    CloneRows(pf.Rows),
		LastSeq: slices.Clone(pf.LastSeq),
	}
}

// Apply writes a cell message, unless the cell already holds that sequence or
// a later one: the engine applies its own writes as they commit, and their
// echo must then change nothing.
func (pf *Playfield) Apply(row, col int, cell Cell, seq uint64) {
	if row < 0 || row >= pf.Height || col < 0 || col >= pf.Width {
		return
	}
	idx := pf.seqIdx(row, col)
	if seq > 0 && seq <= pf.LastSeq[idx] {
		return
	}
	pf.Rows[row].Cells[col] = cell
	pf.LastSeq[idx] = seq
}

// ActivePieceForPlayer returns the player's falling piece, read off the
// anchor its cells carry, or nil. If a stale collapse stranded part of a copy
// on the board, the anchor with the most cells is the piece, ties to the
// top-most; the player's next write sweeps the strays.
func (pf *Playfield) ActivePieceForPlayer(playerIdx int) *Piece {
	type claim struct {
		piece Piece
		cells int
	}
	var claims []claim
	for _, row := range pf.Rows {
		for _, c := range row.Cells {
			if !c.Active || c.PlayerIdx != playerIdx {
				continue
			}
			p := Piece{Type: c.PieceType, Orientation: c.Orientation, Row: c.AnchorRow, Col: c.AnchorCol}
			i := slices.IndexFunc(claims, func(cl claim) bool { return cl.piece == p })
			if i < 0 {
				i = len(claims)
				claims = append(claims, claim{piece: p})
			}
			claims[i].cells++
		}
	}
	if len(claims) == 0 {
		return nil
	}
	best := slices.MaxFunc(claims, func(a, b claim) int { return cmp.Compare(a.cells, b.cells) })
	return &best.piece
}

// ActiveRowsForPlayer returns every row holding a falling cell of the
// player's, strays included, top to bottom.
func (pf *Playfield) ActiveRowsForPlayer(playerIdx int) []int {
	var out []int
	for r, row := range pf.Rows {
		if slices.ContainsFunc(row.Cells, func(c Cell) bool { return c.Active && c.PlayerIdx == playerIdx }) {
			out = append(out, r)
		}
	}
	return out
}

// SetActivePieceForPlayer replaces the player's falling piece with p.
func (pf *Playfield) SetActivePieceForPlayer(p Piece, playerIdx int) {
	pf.ClearActiveCellsForPlayer(playerIdx)
	for _, cell := range p.Cells() {
		r, c := cell[0], cell[1]
		if r >= 0 && r < pf.Height && c >= 0 && c < pf.Width {
			pf.Rows[r].Cells[c].setActive(p, playerIdx)
		}
	}
}

// ClearActiveCellsForPlayer empties the player's falling cells.
func (pf *Playfield) ClearActiveCellsForPlayer(playerIdx int) {
	for _, row := range pf.Rows {
		row.clearActive(playerIdx)
	}
}

func (r Row) clearActive(playerIdx int) {
	for i, c := range r.Cells {
		if c.Active && c.PlayerIdx == playerIdx {
			r.Cells[i] = Cell{}
		}
	}
}

// The projections below compute the rows a write should publish, leaving the
// board as it is: only Apply changes it. Rows off the board are ignored.

// ProjectMove returns the affected rows, by index, without the player's
// falling cells and with newPiece, if any, placed on them.
func (pf *Playfield) ProjectMove(affectedRows []int, newPiece *Piece, playerIdx int) map[int]Row {
	out := make(map[int]Row, len(affectedRows))
	for _, r := range affectedRows {
		if r >= 0 && r < pf.Height {
			out[r] = pf.Rows[r].Clone()
			out[r].clearActive(playerIdx)
		}
	}
	if newPiece != nil {
		for _, c := range newPiece.Cells() {
			if row, ok := out[c[0]]; ok && c[1] >= 0 && c[1] < pf.Width {
				row.Cells[c[1]].setActive(*newPiece, playerIdx)
			}
		}
	}
	return out
}

// ProjectLock returns the affected rows, by index, with the player's falling
// cells locked; they keep the player's index, and so the color.
func (pf *Playfield) ProjectLock(affectedRows []int, playerIdx int) map[int]Row {
	out := make(map[int]Row, len(affectedRows))
	for _, r := range affectedRows {
		if r < 0 || r >= pf.Height {
			continue
		}
		row := pf.Rows[r].Clone()
		for i := range row.Cells {
			c := &row.Cells[i]
			if c.Active && c.PlayerIdx == playerIdx {
				c.Active = false
				c.Occupied = true
				c.Orientation, c.AnchorRow, c.AnchorCol = 0, 0, 0
			}
		}
		out[r] = row
	}
	return out
}

// ProjectHardDrop returns the affected rows, by index, with the player's
// piece moved to dest: locked there if lockOnLand, else still falling.
func (pf *Playfield) ProjectHardDrop(affectedRows []int, dest Piece, playerIdx int, lockOnLand bool) map[int]Row {
	out := pf.ProjectMove(affectedRows, nil, playerIdx)
	for _, c := range dest.Cells() {
		row, ok := out[c[0]]
		if !ok || c[1] < 0 || c[1] >= pf.Width {
			continue
		}
		cell := Cell{Occupied: true, PieceType: dest.Type, PlayerIdx: playerIdx}
		if !lockOnLand {
			cell = Cell{}
			cell.setActive(dest, playerIdx)
		}
		row.Cells[c[1]] = cell
	}
	return out
}

// ProjectClearRows returns the whole board with the completed rows removed
// and the rows above them dropped.
//
// shiftAnchors moves each falling cell's anchor down with it, by the number
// of rows cleared BELOW it and no more, or its owner would move and vacate
// the wrong cells. A piece's cells all move alike: a full row holds no
// falling cell, and no piece has a vertical gap.
func (pf *Playfield) ProjectClearRows(completed []int, shiftAnchors bool) []Row {
	out := make([]Row, pf.Height)
	below := 0 // cleared rows below row i
	for i := pf.Height - 1; i >= 0; i-- {
		if slices.Contains(completed, i) {
			below++
			continue
		}
		row := pf.Rows[i].Clone()
		if shiftAnchors {
			for j := range row.Cells {
				if row.Cells[j].Active {
					row.Cells[j].AnchorRow += below
				}
			}
		}
		out[i+below] = row
	}
	for i := range below {
		out[i] = NewRow(pf.Width)
	}
	return out
}

// ProjectShrinkCascade returns the whole board after a garbage raise: the
// stack shifts up by rowsToAdd and as many garbage rows, tagged causerIdx,
// come in at the bottom. holes[k] lists the columns left empty in the k-th
// added row, top to bottom (see RaiseHoles); a row without any is solid.
//
// Falling pieces stay where they are on screen: one is lifted only when the
// risen stack, the garbage or another falling piece overlaps it, and only as
// far as it takes. Pieces are resolved bottom-most first, each an obstacle
// for those above, so lifts cascade.
//
// topped lists the players whose piece could only be lifted off the board; it
// is left out of the result. boardFull reports a LOCKED cell pushed off the
// top. The engine turns both into eliminations.
func (pf *Playfield) ProjectShrinkCascade(rowsToAdd, causerIdx int, holes [][]int) (rows []Row, topped []int, boardFull bool) {
	if rowsToAdd <= 0 {
		return CloneRows(pf.Rows), nil, false
	}
	boardFull = !IsPerfectClear(pf.Rows[:min(rowsToAdd, pf.Height)])

	type fallingPiece struct {
		playerIdx   int
		piece       Piece
		top, bottom int // rows
	}
	var pieces []fallingPiece
	seen := make(map[int]bool)
	for _, row := range pf.Rows {
		for _, c := range row.Cells {
			if c.Active && !seen[c.PlayerIdx] {
				seen[c.PlayerIdx] = true
				p := Piece{Type: c.PieceType, Orientation: c.Orientation, Row: c.AnchorRow, Col: c.AnchorCol}
				cells := p.Cells()
				pieces = append(pieces, fallingPiece{c.PlayerIdx, p, cells[0][0], cells[len(cells)-1][0]})
			}
		}
	}
	slices.SortFunc(pieces, func(a, b fallingPiece) int {
		return cmp.Or(cmp.Compare(b.bottom, a.bottom), cmp.Compare(a.playerIdx, b.playerIdx))
	})

	rows = make([]Row, pf.Height)
	for i := range rows {
		rows[i] = NewRow(pf.Width)
	}
	garbageStart := max(pf.Height-rowsToAdd, 0)
	for i := range garbageStart {
		for j, c := range pf.Rows[i+rowsToAdd].Cells {
			if !c.Active {
				rows[i].Cells[j] = c
			}
		}
	}
	for k, row := range rows[garbageStart:] {
		for j := range row.Cells {
			if k >= len(holes) || !slices.Contains(holes[k], j) {
				row.Cells[j] = Cell{Occupied: true, PieceType: PieceO, Adversarial: true, PlayerIdx: causerIdx}
			}
		}
	}

	risen := &Playfield{Width: pf.Width, Height: pf.Height, Rows: rows}
	for _, fp := range pieces {
		placed := false
		for lift := 0; lift <= fp.top && !placed; lift++ {
			p := fp.piece
			p.Row -= lift
			if CanPlaceCoop(p, risen, fp.playerIdx) {
				risen.SetActivePieceForPlayer(p, fp.playerIdx)
				placed = true
			}
		}
		if !placed {
			topped = append(topped, fp.playerIdx)
		}
	}
	return rows, topped, boardFull
}

// RaiseHoles draws the hole columns of the rows one garbage raise lands, for
// ProjectShrinkCascade: one draw shared by every row, so that they line up
// into a well, or with random a draw for each. Nil when the rows are solid.
func RaiseHoles(width, holes, rows int, random bool) [][]int {
	shared := RandomGarbageHoles(width, holes)
	if rows <= 0 || shared == nil {
		return nil
	}
	out := make([][]int, rows)
	for k := range out {
		out[k] = shared
		if random {
			out[k] = RandomGarbageHoles(width, holes)
		}
	}
	return out
}

// RandomGarbageHoles draws the hole columns of one garbage row, sorted: at
// most config.MaxGarbageHoles, and always leaving a garbage cell. Nil for a
// solid row (holes <= 0).
func RandomGarbageHoles(width, holes int) []int {
	holes = min(holes, config.MaxGarbageHoles, width-1)
	if holes <= 0 {
		return nil
	}
	cols := rand.Perm(width)[:holes]
	slices.Sort(cols)
	return cols
}

// AdversarialRowCount returns how many garbage rows sit at the bottom of the
// board. One garbage cell makes a garbage row: its holes may be filled and a
// falling piece may cover part of it, but it always keeps one.
func (pf *Playfield) AdversarialRowCount() int {
	for n := range pf.Height {
		if !slices.ContainsFunc(pf.Rows[pf.Height-1-n].Cells, func(c Cell) bool { return c.Adversarial }) {
			return n
		}
	}
	return pf.Height
}
