package main

import "slices"

// grid is the planner's settled board, cheap enough to clone per candidate. 0 =
// empty, 1 = stack, 2 = garbage, 3 = another player's falling piece. All but 0
// are filled for every feature; completedRows says which rows clear.
type grid struct {
	h, w  int
	cells []int8 // row-major
}

func newGrid(h, w int) *grid { return &grid{h: h, w: w, cells: make([]int8, h*w)} }

func (g *grid) set(r, c int, v int8) { g.cells[r*g.w+c] = v }
func (g *grid) filled(r, c int) bool { return g.cells[r*g.w+c] != 0 }

func (g *grid) inside(c cell) bool { return c.r >= 0 && c.r < g.h && c.c >= 0 && c.c < g.w }

// stamp sets those of the cells that are on the board to v.
func (g *grid) stamp(cs [4]cell, v int8) {
	for _, c := range cs {
		if g.inside(c) {
			g.set(c.r, c.c, v)
		}
	}
}

// canPlace reports whether the four cells are in bounds and empty.
func (g *grid) canPlace(cs [4]cell) bool {
	for _, c := range cs {
		if !g.inside(c) || g.filled(c.r, c.c) {
			return false
		}
	}
	return true
}

// drop is the piece fallen as far as it goes.
func (g *grid) drop(p active) active {
	for g.canPlace(p.at(p.row + 1).cells()) {
		p.row++
	}
	return p
}

// completedRows is the full rows that can clear: at least one cell is the
// stack's (a solid garbage row is permanent) and none a falling piece's.
func (g *grid) completedRows() []int {
	var out []int
	for r := range g.h {
		row := g.cells[r*g.w : (r+1)*g.w]
		if slices.Contains(row, 1) && !slices.Contains(row, 0) && !slices.Contains(row, 3) {
			out = append(out, r)
		}
	}
	return out
}

func (g *grid) clearRows(rows []int) *grid {
	out := newGrid(g.h, g.w)
	dst := g.h - 1
	for r := g.h - 1; r >= 0; r-- {
		if slices.Contains(rows, r) {
			continue
		}
		copy(out.cells[dst*g.w:(dst+1)*g.w], g.cells[r*g.w:(r+1)*g.w])
		dst--
	}
	return out
}
