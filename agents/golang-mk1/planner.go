package main

import (
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
)

// The planner: Dellacherie's six features with the "El-Tetris" weights, taken
// on the board AFTER the simulated lock and clear (landing height and eroded
// cells are the move's), plus a beam lookahead over the revealed preview.
const (
	weightLandingHeight  = -4.500158825
	weightErodedCells    = 3.4181268
	weightRowTransitions = -3.2178882
	weightColTransitions = -9.348695
	weightHoles          = -7.899265
	weightWells          = -3.3855972
)

// Where every peer spawns a new piece: two rows into the headroom, centered.
const (
	spawnRow = 2
	spawnCol = (width - 4) / 2
)

// placement is one candidate resting position and its score.
type placement struct {
	orient, col, dropRow int
	dest                 [4]cell
	lines                int
	score                float64
}

// planPlacements ranks, best first, every placement a spawned piece reaches at
// (sRow, sCol). The upcoming pieces spawn at spawnC.
func planPlacements(g *grid, pt, sRow, sCol, spawnC int, upcoming []int) []placement {
	return planPlacementsFrom(g, pt, 0, sRow, sCol, spawnC, upcoming)
}

// planPlacementsFrom is planPlacements for a piece standing in orientation
// sOrient: one planned again where it stands has turned since its spawn.
func planPlacementsFrom(g *grid, pt, sOrient, sRow, sCol, spawnC int, upcoming []int) []placement {
	out := enumerate(nil, g, pt, sOrient, sRow, sCol)
	// The lookaheads are independent searches: side by side, a plan at the full
	// preview fits the think pause.
	var wg sync.WaitGroup
	for i := range out {
		wg.Go(func() {
			p := &out[i]
			after, lines, eroded := simulateLock(g, p.dest)
			p.lines = lines
			p.score = evaluateBoard(after, p.dest, lines, eroded) + lookahead(after, spawnC, upcoming)
		})
	}
	wg.Wait()
	sort.SliceStable(out, func(i, j int) bool { return out[i].score > out[j].score })
	return out
}

// enumerate appends to out each resting position reachable from (sRow, sCol):
// turned in place, then slid left and right as far as it fits, then dropped.
func enumerate(out []placement, g *grid, pt, sOrient, sRow, sCol int) []placement {
	for i := range 4 {
		o := (sOrient + i) & 3
		land := func(col int) bool {
			from := active{pt, o, sRow, col}
			if !g.canPlace(from.cells()) {
				return false
			}
			p := g.drop(from)
			out = append(out, placement{orient: o, col: col, dropRow: p.row, dest: p.cells()})
			return true
		}
		if !land(sCol) {
			if i == 0 {
				continue // it may still turn out of a start that does not fit
			}
			break
		}
		for col := sCol - 1; land(col); col-- {
		}
		for col := sCol + 1; land(col); col++ {
		}
	}
	return out
}

// simulateLock stamps dest onto a copy of g and clears its full rows. Returns
// the board, the lines, and the eroded-cells feature (lines × the piece's cells
// in the cleared rows).
func simulateLock(g *grid, dest [4]cell) (*grid, int, int) {
	return simulateOn(newGrid(g.h, g.w), g, dest)
}

// simulateOn is simulateLock on scratch, a grid of g's size good until its next
// use, so that the search allocates no board for a placement it only scores.
func simulateOn(scratch, g *grid, dest [4]cell) (*grid, int, int) {
	copy(scratch.cells, g.cells)
	scratch.stamp(dest, 1)
	rows := scratch.completedRows()
	if len(rows) == 0 {
		return scratch, 0, 0
	}
	pieceInCleared := 0
	for _, c := range dest {
		if slices.Contains(rows, c.r) {
			pieceInCleared++
		}
	}
	return scratch.clearRows(rows), len(rows), pieceInCleared * len(rows)
}

// evaluateBoard scores one placement by its board after the lock.
func evaluateBoard(g *grid, dest [4]cell, lines, eroded int) float64 {
	return weightLandingHeight*landingHeight(g, dest) +
		weightErodedCells*float64(eroded) +
		weightRowTransitions*float64(rowTransitions(g)) +
		weightColTransitions*float64(colTransitions(g)) +
		weightHoles*float64(holes(g)) +
		weightWells*float64(wells(g))
}

func landingHeight(g *grid, dest [4]cell) float64 {
	sum := 0.0
	for _, c := range dest {
		sum += float64(g.h - 1 - c.r)
	}
	return sum / float64(len(dest))
}

func rowTransitions(g *grid) int {
	n := 0
	for r := 0; r < g.h; r++ {
		prev := true // left wall
		for c := 0; c < g.w; c++ {
			cur := g.filled(r, c)
			if cur != prev {
				n++
			}
			prev = cur
		}
		if !prev { // right wall
			n++
		}
	}
	return n
}

func colTransitions(g *grid) int {
	n := 0
	for c := 0; c < g.w; c++ {
		prev := false // above the board
		for r := 0; r < g.h; r++ {
			cur := g.filled(r, c)
			if cur != prev {
				n++
			}
			prev = cur
		}
		if !prev { // floor
			n++
		}
	}
	return n
}

func holes(g *grid) int {
	n := 0
	for c := 0; c < g.w; c++ {
		covered := false
		for r := 0; r < g.h; r++ {
			if g.filled(r, c) {
				covered = true
			} else if covered {
				n++
			}
		}
	}
	return n
}

// wells is Dellacherie's cumulative well depth: 1+2+…+d for a well of depth d.
func wells(g *grid) int {
	n := 0
	for c := 0; c < g.w; c++ {
		for r := 0; r < g.h; r++ {
			if g.filled(r, c) {
				continue
			}
			leftFilled := c == 0 || g.filled(r, c-1)
			rightFilled := c == g.w-1 || g.filled(r, c+1)
			if !leftFilled || !rightFilled {
				continue
			}
			for r2 := r; r2 < g.h && !g.filled(r2, c); r2++ {
				n++
			}
		}
	}
	return n
}

const (
	lookaheadBeam          = 3
	lookaheadTopOutPenalty = -1e4
)

func lookahead(g *grid, spawnC int, upcoming []int) float64 {
	s := lookaheadSearch{scratch: newGrid(g.h, g.w), spawnC: spawnC}
	return s.from(g, upcoming)
}

// lookaheadSearch is one lookahead's scratch board and buffers, reused for
// every board it expands: only the lookaheadBeam placements a level goes on
// from get a board of their own.
type lookaheadSearch struct {
	scratch *grid
	cands   []placement
	spawnC  int
}

func (s *lookaheadSearch) from(g *grid, upcoming []int) float64 {
	if len(upcoming) == 0 {
		return 0
	}
	pt := upcoming[0]
	if !g.canPlace(pieceCells(pt, 0, spawnRow, s.spawnC)) {
		return lookaheadTopOutPenalty
	}
	s.cands = enumerate(s.cands[:0], g, pt, 0, spawnRow, s.spawnC)
	xs := s.cands
	for i := range xs {
		after, lines, eroded := simulateOn(s.scratch, g, xs[i].dest)
		xs[i].score = evaluateBoard(after, xs[i].dest, lines, eroded)
	}
	// Not a stable sort: which of two equal scores makes the beam is part of
	// the agent's play.
	sort.Slice(xs, func(i, j int) bool { return xs[i].score > xs[j].score })
	if len(upcoming) == 1 {
		return xs[0].score
	}
	// The levels below reuse the buffer.
	var beam [lookaheadBeam]placement
	n := copy(beam[:], xs)
	best := 0.0
	for i, p := range beam[:n] {
		board, _, _ := simulateLock(g, p.dest)
		if t := p.score + s.from(board, upcoming[1:]); i == 0 || t > best {
			best = t
		}
	}
	return best
}

// choose applies the blunder model: with probability blunderRate it picks
// uniformly among the blunderDepth placements after the best.
func choose(ranked []placement, tn tuning, rnd *rand.Rand) (placement, bool) {
	if len(ranked) == 0 {
		return placement{}, false
	}
	if rnd != nil && tn.blunderRate > 0 && len(ranked) > 1 && rnd.Float64() < tn.blunderRate {
		if depth := min(tn.blunderDepth, len(ranked)-1); depth > 0 {
			return ranked[1+rnd.IntN(depth)], true
		}
	}
	return ranked[0], true
}

// revealedPieces is the planner's entire lookahead: the pieces a human sees in
// the NEXT well. Fair visibility (jetris-agent-guide.md §1): nothing on the
// agent's side may reach past the game's nextCount.
func revealedPieces(seed uint64, ration []int, bag string, pieceIdx, nextCount, lookahead int) []int {
	var upcoming []int
	for i := 1; i <= min(nextCount, lookahead); i++ {
		upcoming = append(upcoming, pieceAtBag(seed, ration, bag, pieceIdx+i))
	}
	return upcoming
}
