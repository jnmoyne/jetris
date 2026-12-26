package main

import (
	"math/bits"
	"slices"
)

// grid is a settled board for planning only: 0 empty, 1 stack, 2 garbage, 3
// another player's falling piece, 4 gridClaimed.
type grid struct {
	h, w  int
	cells []int8   // row-major
	rows  []uint64 // per-row masks: bit c is set when column c is not empty
	full  uint64
}

// maxGridWidth is the widest board the row masks hold: a bit a column, and one
// more for the right wall (rowTransitions). A wider board is not played.
const maxGridWidth = 63

// gridClaimed is a teammate's claimed landing: stack for every feature, as it
// will be by the time our piece lands.
const gridClaimed int8 = 4

func newGrid(h, w int) *grid {
	return &grid{h: h, w: w, cells: make([]int8, h*w), rows: make([]uint64, h), full: 1<<uint(w) - 1}
}

func (g *grid) at(r, c int) int8 { return g.cells[r*g.w+c] }
func (g *grid) set(r, c int, v int8) {
	g.cells[r*g.w+c] = v
	if v != 0 {
		g.rows[r] |= 1 << uint(c)
	} else {
		g.rows[r] &^= 1 << uint(c)
	}
}
func (g *grid) filled(r, c int) bool { return g.rows[r]>>uint(c)&1 == 1 }

func (g *grid) clone() *grid {
	return &grid{h: g.h, w: g.w, cells: slices.Clone(g.cells), rows: slices.Clone(g.rows), full: g.full}
}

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
		if g.rows[r] == g.full && !slices.Contains(row, 3) && (slices.Contains(row, 1) || slices.Contains(row, gridClaimed)) {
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
		out.rows[dst] = g.rows[r]
		dst--
	}
	return out
}

// ---- Dellacherie's features ----

func (g *grid) rowTransitions() int {
	n := 0
	for _, m := range g.rows {
		a := m<<1 | 1                // shifted up a column, the left wall in bit 0
		b := m | 1<<uint(g.w)        // the right wall in bit w
		n += bits.OnesCount64(a ^ b) // a bit wherever two neighbours differ
	}
	return n
}

// colTransitions counts the space above the board as empty and the floor as
// filled.
func (g *grid) colTransitions() int {
	n := bits.OnesCount64(g.rows[0])
	for r := 1; r < g.h; r++ {
		n += bits.OnesCount64(g.rows[r-1] ^ g.rows[r])
	}
	return n + bits.OnesCount64(^g.rows[g.h-1]&g.full)
}

// holes counts the empty cells with a filled cell somewhere above them.
func (g *grid) holes() int {
	n := 0
	var covered uint64
	for _, m := range g.rows {
		n += bits.OnesCount64(covered &^ m)
		covered |= m
	}
	return n
}

// wells is Dellacherie's cumulative well depth, 1+2+…+d for a well of depth d:
// every cell walled on both sides adds the run of empty cells from it down.
func (g *grid) wells() int {
	n := 0
	var run [maxGridWidth]int
	for r := g.h - 1; r >= 0; r-- {
		m := g.rows[r]
		walls := (m<<1 | 1) & (m>>1 | 1<<uint(g.w-1)) // both neighbours filled, the walls counting
		wellCells := ^m & walls & g.full
		for c := 0; c < g.w; c++ {
			if m>>uint(c)&1 == 1 {
				run[c] = 0
				continue
			}
			run[c]++
			if wellCells>>uint(c)&1 == 1 {
				n += run[c]
			}
		}
	}
	return n
}
