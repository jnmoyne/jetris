package main

import (
	"cmp"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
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

// placement is one candidate resting position and its score. waitOn is the
// seats whose claimed landings hold it up: it must not lock before they have.
type placement struct {
	orient, col, dropRow int
	dest                 [4]cell
	lines                int
	score                float64
	waitOn               []int
	// pv is the lookahead's best line after this placement, one placement per
	// upcoming piece; nil outside the beam.
	pv []placement
}

// projection is what a coordinated board adds to the planner's grid
// (buildProjection), for the costs a placement carries beyond its evaluation.
type projection struct {
	claimed   map[cell]int // a claimed landing's cell → its seat
	soft      map[cell]int // a silent teammate's straight drop → its seat
	depETA    map[int]int  // seat → ms until their claim lands
	pieces    map[int]int  // seat → the piece index they claim for
	ownSpawnC int
	boxes     []spawnBox
	// route is the walk's cost to each (orientation, column), waits included
	// (routeCosts); nil: the flat costs. routeNow: what is missing from it
	// cannot be reached at all.
	route    map[[2]int]float64
	routeNow bool
	// tent is the teammates' tentative landings with their weights, intent the
	// (orientation, column) we announced for this piece, well the column the
	// crew keeps open while wellOn.
	tent     map[cell]float64
	intent   *[2]int
	well     int
	wellOn   bool
	wellHigh bool
}

func (proj *projection) wellSpec() wellSpec {
	if !proj.wellOn {
		return noWell
	}
	return wellSpec{col: proj.well, high: proj.wellHigh}
}

// penalty is what a placement costs beyond its evaluation: the claims it waits
// on, the cells in the way of teammates' expected landings, and the walk.
func (proj *projection) penalty(cand placement) float64 {
	p := 0.0
	for _, seat := range cand.waitOn {
		p += depPenalty * float64(proj.depETA[seat]) / 1000
	}
	for _, d := range cand.dest {
		if _, ok := proj.soft[d]; ok {
			p += softPenalty
		} else if _, ok := proj.soft[cell{d.r + 1, d.c}]; ok {
			p += softPenalty
		}
	}
	for _, d := range cand.dest {
		p += tentPenalty * proj.tent[d]
	}
	if proj.intent != nil && *proj.intent == [2]int{cand.orient, cand.col} {
		p -= intentBonus
	}
	if proj.route != nil {
		// out of reach until somebody's piece leaves
		if c, ok := proj.route[[2]int{cand.orient, cand.col}]; ok {
			return p + c
		}
		if proj.routeNow {
			return p + routeBlocked
		}
		return p + depPenalty*silentLeave.Seconds()
	}
	p += travelCost * math.Abs(float64(cand.col-proj.ownSpawnC))
	lo, hi := min(cand.col, proj.ownSpawnC), max(cand.col, proj.ownSpawnC)+3
	for _, b := range proj.boxes {
		if b.imminent && b.c0 <= hi && b.c1 >= lo {
			p += crossCost
		}
	}
	return p
}

// supportSeats is the seats, sorted, whose claimed landings a placement rests
// on or completes a row with.
func supportSeats(g *grid, proj *projection, cand placement) []int {
	seats := map[int]bool{}
	add := func(c cell) {
		if seat, ok := proj.claimed[c]; ok {
			seats[seat] = true
		}
	}
	dest := cellSet(cand.dest)
	for _, d := range cand.dest {
		add(cell{d.r + 1, d.c})
		full := true
		for c := range g.w {
			full = full && (dest[cell{d.r, c}] || g.filled(d.r, c))
		}
		for c := 0; full && c < g.w; c++ {
			add(cell{d.r, c})
		}
	}
	return slices.Sorted(maps.Keys(seats))
}

// planPlacements ranks, best first, every placement a spawned piece reaches at
// (sRow, sCol). The upcoming pieces spawn at spawnC. proj is nil on an
// uncoordinated board.
func planPlacements(g *grid, pt, sRow, sCol, spawnC int, upcoming []int, proj *projection) []placement {
	return planPlacementsFrom(g, pt, 0, sRow, sCol, spawnC, upcoming, proj)
}

// planPlacementsFrom is planPlacements for a piece already turned to sOrient,
// which decides the orientations it can rotate to where it stands.
func planPlacementsFrom(g *grid, pt, sOrient, sRow, sCol, spawnC int, upcoming []int, proj *projection) []placement {
	out := enumerate(nil, g, pt, sOrient, sRow, sCol)
	afters := make([]*grid, len(out))
	order := make([]int, len(out))
	well := noWell
	if proj != nil {
		well = proj.wellSpec().on(g)
	}
	// Every placement by its one-ply evaluation first…
	for i := range out {
		p := &out[i]
		after, lines, eroded := simulateLock(g, p.dest)
		p.lines, p.score = lines, evaluateWell(after, p.dest, lines, eroded, well)
		if proj != nil {
			p.waitOn = supportSeats(g, proj, *p)
		}
		afters[i], order[i] = after, i
	}
	slices.SortStableFunc(order, func(a, b int) int { return bestFirst(out[a], out[b]) })
	// …then the lookahead for the planBeam best alone: the rest keep their
	// one-ply order, below all of the beam.
	if len(upcoming) > 0 {
		// Independent searches, run side by side to fit a think pause.
		beam := order[:min(planBeam, len(order))]
		las := make([]float64, len(beam))
		var wg sync.WaitGroup
		for k, i := range beam {
			wg.Go(func() { las[k], out[i].pv = lookahead(afters[i], spawnC, upcoming, well) })
		}
		wg.Wait()
		floor := math.Inf(1)
		for k, i := range beam {
			out[i].score += las[k]
			floor = min(floor, las[k])
		}
		for _, i := range order[len(beam):] {
			out[i].score += floor - 1
		}
	}
	if proj != nil {
		for i := range out {
			out[i].score -= proj.penalty(out[i])
		}
	}
	slices.SortStableFunc(out, bestFirst)
	return out
}

func bestFirst(a, b placement) int { return cmp.Compare(b.score, a.score) }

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

// simulateLock stamps dest onto a copy of g and clears full rows. Returns the
// board, the lines the placement clears (ownRows) and the eroded-cells feature.
func simulateLock(g *grid, dest [4]cell) (*grid, int, int) {
	return simulateOn(newGrid(g.h, g.w), g, dest)
}

func ownRows(rows []int, dest [4]cell) (own, cells int) {
	for _, r := range rows {
		n := 0
		for _, c := range dest {
			if c.r == r {
				n++
			}
		}
		if n > 0 {
			own++
		}
		cells += n
	}
	return own, cells
}

// simulateOn is simulateLock on scratch, a grid of g's size good until its next
// use, so that the search allocates no board for a placement it only scores.
func simulateOn(scratch, g *grid, dest [4]cell) (*grid, int, int) {
	copy(scratch.cells, g.cells)
	copy(scratch.rows, g.rows)
	scratch.stamp(dest, 1)
	rows := scratch.completedRows()
	if len(rows) == 0 {
		return scratch, 0, 0
	}
	own, pieceInCleared := ownRows(rows, dest)
	return scratch.clearRows(rows), own, pieceInCleared * own
}

func evaluateBoard(g *grid, dest [4]cell, lines, eroded int) float64 {
	return weightLandingHeight*landingHeight(g, dest) +
		weightErodedCells*float64(eroded) +
		weightRowTransitions*float64(g.rowTransitions()) +
		weightColTransitions*float64(g.colTransitions()) +
		weightHoles*float64(g.holes()) +
		weightWells*float64(g.wells())
}

// wellSpec is the well a plan keeps: its column (-1: none), whether the stack
// beside it stands high, and how many of its cells were buried before the
// placement.
type wellSpec struct {
	col    int
	high   bool
	buried int
}

// on is the spec for a placement made on board g.
func (ws wellSpec) on(g *grid) wellSpec {
	if ws.col >= 0 && ws.col < g.w {
		ws.buried = wellUnder(g, ws.col)
	}
	return ws
}

// wellUnder is how many empty cells of the column have something over them, but
// for the holes of garbage rows, which were raised under the well.
func wellUnder(g *grid, col int) int {
	under, covered := 0, false
	for r := 0; r < g.h; r++ {
		if g.filled(r, col) {
			covered = true
		} else if covered && !garbageRow(g, r) {
			under++
		}
	}
	return under
}

// garbageRow reports whether the row holds garbage and nothing else but holes.
func garbageRow(g *grid, r int) bool {
	row := g.cells[r*g.w : (r+1)*g.w]
	return slices.Contains(row, 2) && !slices.ContainsFunc(row, func(v int8) bool { return v != 0 && v != 2 })
}

var noWell = wellSpec{col: -1}

const (
	// wellSpoil is the cost of a cell put in the well without clearing four
	// rows: more than a hole.
	wellSpoil = 10.0
	// wellCover is the cost of every empty cell of the well left UNDER such a
	// placement.
	wellCover = 25.0
	// wellBuried is the flat cost of burying any of the well. A price by the
	// cell is not enough: the lookahead no longer sees the buried cells and
	// outbids it.
	wellBuried = 1e3
)

// evaluateWell is evaluateBoard for a crew keeping the well ws, its column
// counted as filled. Cells in the well that do not clear four rows pay
// wellSpoil each, unless the stack is high and they sit on the well's floor,
// plus the costs of burying it.
func evaluateWell(g *grid, dest [4]cell, lines, eroded int, ws wellSpec) float64 {
	well := ws.col
	if well < 0 || well >= g.w {
		return evaluateBoard(g, dest, lines, eroded)
	}
	var buf [64]uint64
	saved := append(buf[:0], g.rows...)
	bit := uint64(1) << uint(well)
	for r := range g.rows {
		g.rows[r] |= bit
	}
	score := evaluateBoard(g, dest, lines, eroded)
	// A row full but for the well has no transitions, where the empty row its
	// clear leaves has two: uncorrected, the evaluator hoards rows.
	banked := 0
	for _, m := range g.rows {
		if m == g.full {
			banked++
		}
	}
	score += weightRowTransitions * float64(2*banked)
	copy(g.rows, saved)
	in := 0
	for _, c := range dest {
		if c.c == well {
			in++
		}
	}
	// Four lines of the placement's own: an I down the well and nothing else.
	if in == 0 || lines >= 4 {
		return score
	}
	// Buried by this piece: laid across the top, or hung in from the side.
	under := max(wellUnder(g, well)-ws.buried, 0)
	if !(ws.high && under == 0) {
		score -= wellSpoil * float64(in)
	}
	if under > 0 {
		score -= wellBuried + wellCover*float64(under)
	}
	return score
}

func landingHeight(g *grid, dest [4]cell) float64 {
	sum := 0.0
	for _, c := range dest {
		sum += float64(g.h - 1 - c.r)
	}
	return sum / float64(len(dest))
}

const (
	// planBeam is how many of the piece's own placements get the lookahead.
	planBeam               = 6
	lookaheadBeam          = 3
	lookaheadTopOutPenalty = -1e4
)

// lookahead returns the best evaluation total of playing upcoming in order on
// g, going on from the lookaheadBeam best placements at each level, and the
// placements that make it. A piece that cannot spawn ends the line with a
// penalty.
func lookahead(g *grid, spawnC int, upcoming []int, ws wellSpec) (float64, []placement) {
	s := lookaheadSearch{scratch: newGrid(g.h, g.w), spawnC: spawnC, ws: ws}
	return s.from(g, upcoming)
}

// lookaheadSearch is one lookahead's buffers, reused for every board it
// expands: allocating them per board was most of a plan's time.
type lookaheadSearch struct {
	scratch *grid
	cands   []placement
	spawnC  int
	ws      wellSpec
}

func (s *lookaheadSearch) from(g *grid, upcoming []int) (float64, []placement) {
	if len(upcoming) == 0 {
		return 0, nil
	}
	pt := upcoming[0]
	if !g.canPlace(pieceCells(pt, 0, spawnRow, s.spawnC)) {
		return lookaheadTopOutPenalty, nil
	}
	s.cands = enumerate(s.cands[:0], g, pt, 0, spawnRow, s.spawnC)
	ws := s.ws.on(g)
	for i := range s.cands {
		p := &s.cands[i]
		after, lines, eroded := simulateOn(s.scratch, g, p.dest)
		p.lines, p.score = lines, evaluateWell(after, p.dest, lines, eroded, ws)
	}
	slices.SortStableFunc(s.cands, bestFirst)
	if len(upcoming) == 1 {
		return s.cands[0].score, []placement{s.cands[0]}
	}
	// The levels below reuse the buffers.
	var beam [lookaheadBeam]placement
	n := copy(beam[:], s.cands)
	best, bestLine := 0.0, []placement(nil)
	for i, p := range beam[:n] {
		board, _, _ := simulateLock(g, p.dest)
		rest, line := s.from(board, upcoming[1:])
		if t := p.score + rest; i == 0 || t > best {
			best, bestLine = t, append([]placement{p}, line...)
		}
	}
	return best, bestLine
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
