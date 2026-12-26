package main

// Coordination on a shared board: planning on the teammates' claims
// (blackboard.go), yielding to the earlier ones, waiting for those the piece
// rests on.

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"time"
)

// replanReason is why the piece in play is planned again from where it stands.
type replanReason string

const (
	replanNone        replanReason = ""
	replanDropRow     replanReason = "droprow" // the plan's landing is no longer what the board gives
	replanDepTimeout  replanReason = "deptimeout"
	replanCollapse    replanReason = "collapse"    // a peer's clear collapsed rows around our piece
	replanStale       replanReason = "stale"       // no progress for three seconds
	replanUnreachable replanReason = "unreachable" // no path to the plan, and nowhere better to wait
	replanLockDropped replanReason = "lockdropped" // the CAS lock was dropped after its merge-retry
	replanBlocked     replanReason = "blocked"     // a crewmate's piece stood in the way past our patience
	replanHoles       replanReason = "holes"       // the landing covers more than the plan expected (spoils)
)

const (
	// The bounds on a wait for an earlier claim (depTimeout).
	depWaitMin     = 300 * time.Millisecond
	depWaitTimeout = 1500 * time.Millisecond
	// A re-plan's think pause: the piece already had the difficulty's.
	rethinkDelay = 0
	// lockDelay is the most grace a piece resting AWAY from its planned column
	// gets on a shared board, for a crewmate's piece across its path to fall
	// away.
	lockDelay = 500 * time.Millisecond
	// pauseRows is the most rows gravity may take a fresh piece down while its
	// player thinks (thinkPause).
	pauseRows = 3
)

// lockDelayNow is the time a crewmate's piece needs to fall the whole board,
// within lockDelay. Caller holds mu.
func (g *Game) lockDelayNow() time.Duration {
	return min(lockDelay, max(time.Duration(g.height())*g.gravityNow(), 4*g.a.tn.moveDelay))
}

// capWait bounds a wait of the piece in play: asked every turn, it ends the
// wait with about half the piece's air gone, before the stack walls most
// placements off. A piece at rest waits the full d. Caller holds mu.
func (g *Game) capWait(d time.Duration) time.Duration {
	if g.piece == nil {
		return d
	}
	_, fell, _ := g.fallRows(*g.piece, g.height())
	if fell == 0 {
		return d
	}
	return min(d, max(time.Duration(fell)*g.gravityNow(), g.a.tn.moveDelay))
}

// fallenAt is the piece as gravity will have it at that instant, the crewmates'
// pieces ignored: they move. Caller holds mu.
func (g *Game) fallenAt(p active, at time.Time) active {
	if g.nextGravity.IsZero() {
		return p
	}
	rows := g.gravityDebt
	if !at.Before(g.nextGravity) {
		rows += 1 + int(at.Sub(g.nextGravity)/g.gravityNow())
	}
	for ; rows > 0 && g.canPlace(p.at(p.row+1).cells()); rows-- {
		p.row++
	}
	return p
}

// thinkLagMax bounds noteThinkLag's estimate.
const thinkLagMax = 200 * time.Millisecond

// pauseLeft is what is left of a fresh piece's think pause once its plan is
// made. The search (begun at since) counts against it only where gravity caps
// the pause. Takes mu.
func (g *Game) pauseLeft(delay time.Duration, since time.Time) time.Duration {
	if pauseRows*g.gravityStep() >= g.a.tn.pieceDelay {
		return delay
	}
	return max(delay-time.Since(since), 0)
}

// gravityStep is gravityNow for a caller without mu.
func (g *Game) gravityStep() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gravityNow()
}

// turnStep is the pause between two turns: the difficulty's move step, but no
// longer than a row of gravity. Takes mu.
func (g *Game) turnStep() time.Duration {
	return min(g.a.tn.moveDelay, max(g.gravityStep(), minTurnStep))
}

const (
	minTurnStep = 5 * time.Millisecond
	// planRows is the rows of gravity a search may take (lookaheadWithin).
	planRows = 1
	// planGrowth is the assumed cost factor of one more piece of lookahead.
	planGrowth = 3
)

// lookaheadWithin is how many of the n upcoming pieces the search looks at:
// those that fit planRows rows of gravity. Caller holds mu.
func (g *Game) lookaheadWithin(n int) int {
	budget := planRows * g.gravityNow()
	for d := n; d > 0; d-- {
		if c, ok := g.planCostAt(d); !ok || c <= budget {
			return d
		}
	}
	return 0
}

// planCostAt is what a search d pieces deep should take: its own timing, else
// the nearest timed depth's scaled by planGrowth. False with nothing timed.
// Caller holds mu.
func (g *Game) planCostAt(d int) (time.Duration, bool) {
	for off := range g.planCost {
		for _, m := range [2]int{d + off, d - off} {
			if m >= 0 && m < len(g.planCost) && g.planCost[m] != 0 {
				return time.Duration(float64(g.planCost[m]) * math.Pow(planGrowth, float64(d-m))), true
			}
		}
	}
	return 0, false
}

// notePlanCost records what a search d pieces deep took. Caller holds mu.
func (g *Game) notePlanCost(d int, took time.Duration) { g.planCost[d] = smoothed(g.planCost[d], took) }

// smoothed is a running average, zero until the first sample.
func smoothed(avg, sample time.Duration) time.Duration {
	if avg == 0 {
		return sample
	}
	return (3*avg + sample) / 4
}

// noteThinkLag records what the last plan took beyond its pause, smoothed. A
// pause cut short gives a negative lag and measures nothing. Caller holds mu.
func (g *Game) noteThinkLag(lag time.Duration) {
	if lag >= 0 {
		g.thinkLag = smoothed(g.thinkLag, min(lag, thinkLagMax))
	}
}

// requestReplan asks playPieces to plan the piece again from where it stands.
// The first reason wins. Caller holds mu.
func (g *Game) requestReplan(r replanReason) {
	if g.replan == replanNone {
		g.replan = r
	}
	g.trace("re-plan requested: %s", r)
	g.st.replans[r]++
}

// planStale reports whether the plan's landing is taken, or held up by nothing,
// a claim we wait on included. Caller holds mu.
func (g *Game) planStale(pl placement) bool {
	return !g.canPlace(pl.dest) || !g.rests(pl.dest) && !g.depsPending()
}

// What a coordinated board adds to a placement's score (projection.penalty), in
// Dellacherie's units: a hole is 7.9.
const (
	depPenalty  = 2.0  // per second an earlier claim we would wait on is expected to take
	softPenalty = 1.5  // per cell in, or on top of, a silent teammate's straight drop
	tentPenalty = 1.0  // per cell in a teammate's tentative landing, times its weight
	intentBonus = 1.0  // for keeping the placement we announced while the piece was in our NEXT well
	travelCost  = 0.15 // per column from our spawn point, without a route
	crossCost   = 4.0  // per imminent teammate spawn box crossed, without a route
)

// depWait is one claim the piece in play must let land first (depResolved).
type depWait struct {
	seat, piece int
	rev         uint64
	cells       []cell
}

// orderedClaims is the seated teammates' claims in the right of way
// (claim.order). Caller holds mu.
func (g *Game) orderedClaims() []claim {
	var out []claim
	for seat, c := range g.claims {
		if seat != g.idx && c.Seat == seat && g.seatPresentLocked(seat) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b claim) int {
		return cmp.Or(cmp.Compare(a.order(), b.order()), cmp.Compare(a.rev, b.rev))
	})
	return out
}

// toGridProjected is the settled board with nobody's falling piece on it.
// Caller holds mu.
func (g *Game) toGridProjected() *grid {
	gr := newGrid(g.height(), g.w)
	for c, v := range g.locked {
		switch {
		case !gr.inside(c):
		case v.G:
			gr.set(c.r, c.c, 2)
		default:
			gr.set(c.r, c.c, 1)
		}
	}
	return gr
}

// projectClaim is where a planned claim's piece will settle on gr: dropped
// again, since the claim's own cells may be a collapse old.
func (g *Game) projectClaim(gr *grid, c claim) ([4]cell, bool) {
	p := active{c.Type, c.Rot, spawnRow, c.Col}
	if op, ok := g.othersPiece[c.Seat]; ok && op.pt == c.Type {
		p.row = op.row
	}
	if !gr.canPlace(p.cells()) {
		return [4]cell{}, false
	}
	return gr.drop(p).cells(), true
}

// passedOver reports whether a claim counts for nothing: an old one, for
// another piece than the one on the board, or one waited on past its time.
func (g *Game) passedOver(c claim) bool {
	op, holds := g.othersPiece[c.Seat]
	prio, ignored := g.ignoredClaims[c.Seat]
	return holds && op.pt != c.Type || ignored && prio == c.order()
}

// buildProjection is the board a coordinated piece is planned on: the settled
// cells, plus the landing of every teammate's planned claim, each dropped onto
// the board the earlier ones made. A piece without a claim goes on the soft map
// only, as its straight drop: a nudge, never a wall. Caller holds mu.
func (g *Game) buildProjection() (*grid, *projection) {
	gr := g.toGridProjected()
	proj := &projection{claimed: map[cell]int{}, soft: map[cell]int{}, depETA: map[int]int{}, pieces: map[int]int{},
		tent: map[cell]float64{}, ownSpawnC: g.spawnC, boxes: g.teammateBoxes()}
	claimed := map[int]bool{}
	for _, c := range g.orderedClaims() {
		switch c.Phase {
		case phaseLocked:
			// Its cells are on the board or about to be, possibly moved by a
			// collapse. But the seat is heard from, so it gets no soft drop.
			claimed[c.Seat] = true
		case phasePlanned:
			cs, ok := g.projectClaim(gr, c)
			if !ok || g.passedOver(c) {
				continue
			}
			gr.stamp(cs, gridClaimed)
			for _, x := range cs {
				proj.claimed[x] = c.Seat
			}
			proj.depETA[c.Seat] = c.ETAms
			proj.pieces[c.Seat] = c.Piece
			claimed[c.Seat] = true
		}
	}
	proj.well, proj.wellOn, proj.wellHigh = g.wellFor(gr)
	if g.myIntent != nil && g.myIntent.Piece == g.pieceIdx {
		proj.intent = &[2]int{g.myIntent.Rot, g.myIntent.Col}
	}
	g.stampTentative(gr, proj)
	// The planner starts from our piece's cells: a start it cannot place reads
	// as a top-out.
	if g.piece != nil {
		for _, c := range g.piece.cells() {
			if gr.inside(c) && gr.at(c.r, c.c) == gridClaimed {
				gr.set(c.r, c.c, 0)
				delete(proj.claimed, c)
			}
		}
	}
	for _, pi := range slices.Sorted(maps.Keys(g.othersPiece)) {
		op := g.othersPiece[pi]
		if claimed[pi] || !gr.canPlace(op.cells()) {
			continue
		}
		for _, x := range gr.drop(op).cells() {
			proj.soft[x] = pi
		}
	}
	return gr, proj
}

// conflictKind is classify's verdict on a placement against the earlier claims.
type conflictKind int

const (
	noConflict         conflictKind = iota
	conflictDependency              // keep it, but wait for them to land first
	conflictOverlap                 // an earlier claim's landing meets ours: yield
)

// classify checks our placement cand of the piece p against every planned claim
// made before ours, each dropped onto the board the earlier ones made. A
// landing that meets ours is an overlap: we yield, and taken is every earlier
// landing's cells. One that changes where ours lands, or whose landing ours
// would change, is a dependency. Caller holds mu.
func (g *Game) classify(p active, cand placement, myPrio uint64) (kind conflictKind, deps []depWait, taken map[cell]bool) {
	acc := g.toGridProjected()
	dest := cellSet(cand.dest)
	from := active{p.pt, cand.orient, p.row, cand.col}
	taken = map[cell]bool{}
	overlap := false
	for _, c := range g.orderedClaims() {
		if c.Phase == phaseLocked || c.order() >= myPrio {
			continue
		}
		their, ok := g.projectClaim(acc, c)
		if !ok || g.passedOver(c) {
			continue
		}
		for _, x := range their {
			taken[x] = true
			overlap = overlap || dest[x]
		}
		without := acc.clone()
		acc.stamp(their, gridClaimed)
		if overlap || !without.canPlace(from.cells()) {
			continue // after an overlap, only for the rest of taken
		}
		holdsUs := acc.canPlace(from.cells()) && acc.drop(from) != without.drop(from)
		without.stamp(cand.dest, 1)
		if theirsAfterUs, _ := g.projectClaim(without, c); holdsUs || theirsAfterUs != their {
			deps = append(deps, depWait{seat: c.Seat, piece: c.Piece, rev: c.rev, cells: their[:]})
			kind = conflictDependency
		}
	}
	if overlap {
		return conflictOverlap, nil, taken
	}
	return kind, deps, taken
}

// mergeDeps is the piece's waits, one per seat: the claims the placement rests
// on, then those classify ordered it after.
func (g *Game) mergeDeps(pl placement, proj *projection, more []depWait) []depWait {
	var out []depWait
	seen := map[int]bool{g.idx: true} // never on ourselves
	add := func(d depWait) {
		if !seen[d.seat] {
			seen[d.seat] = true
			out = append(out, d)
		}
	}
	for _, seat := range pl.waitOn {
		d := depWait{seat: seat, piece: proj.pieces[seat], rev: g.claims[seat].rev}
		for x, s := range proj.claimed {
			if s == seat {
				d.cells = append(d.cells, x)
			}
		}
		add(d)
	}
	for _, d := range more {
		add(d)
	}
	return out
}

// relandPlan derives the plan's landing again from where the piece stands.
// Caller holds mu.
func (g *Game) relandPlan(p active, pl placement) placement {
	to := active{p.pt, pl.orient, p.row, pl.col}
	if !g.canPlace(to.cells()) {
		return pl // the checks that follow will call it stale
	}
	for g.canPlace(to.at(to.row + 1).cells()) {
		to.row++
	}
	pl.dropRow, pl.dest = to.row, to.cells()
	return pl
}

// depResolved reports whether a wait is over. A newer claim for the SAME
// landing keeps it: otherwise two pieces resting on each other's claims re-plan
// each other forever. Caller holds mu.
func (g *Game) depResolved(d *depWait) bool {
	c, ok := g.claims[d.seat]
	if !ok {
		return true
	}
	if c.rev != d.rev {
		if c.Phase != phasePlanned || c.Piece != d.piece {
			return true
		}
		their, ok := g.projectClaim(g.toGridProjected(), c)
		if !ok || !sameCells(their[:], d.cells) {
			return true
		}
		d.rev = c.rev // the same landing, claimed again
	}
	for _, x := range d.cells {
		if _, ok := g.locked[x]; !ok {
			return false
		}
	}
	return len(d.cells) > 0
}

// sameCells compares two sets of distinct cells.
func sameCells(a, b []cell) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(c cell) bool { return !slices.Contains(b, c) })
}

// depsPending reports whether the piece in play still waits on a claim to land.
// Caller holds mu.
func (g *Game) depsPending() bool {
	for i := range g.deps {
		if !g.depResolved(&g.deps[i]) {
			return true
		}
	}
	return false
}

// pendingDeps is the waits that are not over. Caller holds mu.
func (g *Game) pendingDeps() []depWait {
	var out []depWait
	for i := range g.deps {
		if !g.depResolved(&g.deps[i]) {
			out = append(out, g.deps[i])
		}
	}
	return out
}

// depTimeout is how long the piece waits on the claims it depends on: twice
// what the slowest says it needs, within bounds. Caller holds mu.
func (g *Game) depTimeout() time.Duration {
	limit := depWaitMin
	for _, d := range g.pendingDeps() {
		limit = max(limit, 2*time.Duration(g.claims[d.seat].ETAms)*time.Millisecond)
	}
	return g.capWait(min(limit, depWaitTimeout))
}

// awaitDeps counts a turn of waiting on claims and reports whether the wait has
// run out: the re-plan that follows ignores those still pending. Caller holds
// mu.
func (g *Game) awaitDeps(now time.Time) (timedOut bool) {
	if g.depSince.IsZero() {
		g.depSince = now
		g.st.depWaits++
	}
	if now.Sub(g.depSince) > g.depTimeout() {
		if g.ignoredClaims == nil {
			g.ignoredClaims = map[int]uint64{}
		}
		for _, d := range g.pendingDeps() {
			g.ignoredClaims[d.seat] = g.claims[d.seat].order()
		}
		g.endDepWait(now)
		return true
	}
	return false
}

// thinkPause is a fresh piece's think pause: the difficulty's, but no longer
// than pauseRows rows of gravity. Jittered on a coordinated board: crewmates
// planning at the same instant see none of each other's claims and all take the
// same spot. Takes mu.
func (g *Game) thinkPause() time.Duration {
	d := min(g.a.tn.pieceDelay, pauseRows*g.gravityStep())
	if g.coord == nil || g.a.rng == nil || d <= 0 {
		return d
	}
	return time.Duration(float64(d) * (0.67 + g.a.rng.Float64()*0.66))
}

func (g *Game) endDepWait(now time.Time) {
	if !g.depSince.IsZero() {
		g.st.depWaitMs += now.Sub(g.depSince).Milliseconds()
		g.depSince = time.Time{}
	}
}

// depColumns is the columns the landings we wait on fall through. Ours must
// keep out of them, or the wait never ends. Caller holds mu.
func (g *Game) depColumns() map[int]bool {
	cols := map[int]bool{}
	for _, d := range g.pendingDeps() {
		for _, c := range d.cells {
			cols[c.c] = true
		}
	}
	return cols
}

// depAside is where the piece waits for the claims it depends on: the nearest
// spot clear of their columns. moved is false when it need not, or cannot,
// move. Caller holds mu.
func (g *Game) depAside(p active) (active, bool) {
	avoid := g.depColumns()
	if !columnsMeet(p, avoid) {
		return p, false
	}
	return g.stepAside(p, avoid)
}

func columnsMeet(p active, cols map[int]bool) bool {
	cs := p.cells()
	return slices.ContainsFunc(cs[:], func(c cell) bool { return cols[c.c] })
}

// stepAside is the nearest reachable spot at the piece's orientation, clear of
// the avoid columns and of imminent spawn boxes. Caller holds mu.
func (g *Game) stepAside(p active, avoid map[int]bool) (active, bool) {
	boxes := g.teammateBoxes()
	for d := 1; d < g.w; d++ {
		for _, col := range []int{p.col - d, p.col + d} {
			res := g.findPath(p, placement{orient: p.orient, col: col}, boxes, nil)
			if res.reached && !columnsMeet(res.end, avoid) && !boxed(boxes, res.end.cells()) {
				return res.end, true
			}
		}
	}
	return p, false
}

// ---- routes: where the teammates' pieces will be, and what a walk costs ----

const (
	// routeMove is what a move of the walk costs a placement: a tie-break, as a
	// walk is one batch however long.
	routeMove = 0.02
	// routeBlocked ranks a placement no walk reaches below every other.
	routeBlocked = 1e3
	// silentLeave is how long a piece is expected to stay in the air when its
	// claim does not say.
	silentLeave = time.Second
)

// forecastPiece is a teammate's falling piece when ours moves, and when it
// leaves its cells.
type forecastPiece struct {
	seat    int
	cells   []cell
	leaveAt time.Time
}

// forecast is the teammates' pieces expected in the air at execAt, earliest to
// leave first: where they are, plus the rows gravity takes them down meanwhile.
// One whose claim has it land by then is left out. Caller holds mu.
func (g *Game) forecast(now, execAt time.Time) []forecastPiece {
	fall := int(max(execAt.Sub(now), 0) / g.gravityNow())
	var out []forecastPiece
	for _, pi := range slices.Sorted(maps.Keys(g.othersPiece)) {
		op := g.othersPiece[pi]
		leave := now.Add(silentLeave)
		if c, ok := g.claims[pi]; ok && c.Seat == pi {
			switch {
			case c.Phase == phasePlanned && c.Type == op.pt && c.Drop != dropSoft && len(c.WaitOn) == 0:
				leave = c.seenAt.Add(time.Duration(c.ETAms) * time.Millisecond)
				if !leave.After(execAt) {
					continue
				}
			case c.Phase == phaseLocked || c.Type != op.pt:
				// It has not claimed this piece yet: it will think and go as we
				// do.
				leave = now.Add(g.a.tn.pieceDelay + g.a.tn.moveDelay + 50*time.Millisecond)
			}
		}
		fp := forecastPiece{seat: pi, leaveAt: leave}
		for d := 0; d <= fall; d++ {
			cs := op.at(op.row + d).cells()
			if d > 0 && !g.canPlace(cs) {
				break
			}
			fp.cells = append(fp.cells, cs[:]...)
		}
		out = append(out, fp)
	}
	slices.SortStableFunc(out, func(a, b forecastPiece) int { return a.leaveAt.Compare(b.leaveAt) })
	return out
}

// routeCosts is what the walk to every (orientation, column) costs the piece p,
// planned now and moved after the pause. One flood round the forecast pieces
// prices what it can reach, the next ones what it can once the first of them
// have left, plus depPenalty a second of waiting. Caller holds mu.
func (g *Game) routeCosts(p active, now time.Time, pause time.Duration) map[[2]int]float64 {
	execAt := now.Add(pause)
	fc := g.forecast(now, execAt)
	boxes := g.teammateBoxes()
	out := map[[2]int]float64{}
	for layer := 0; layer <= len(fc); layer++ {
		others := map[cell]int{}
		for _, fp := range fc[layer:] {
			for _, c := range fp.cells {
				others[c] = fp.seat
			}
		}
		wait := 0.0
		if layer > 0 {
			wait = max(fc[layer-1].leaveAt.Sub(execAt).Seconds(), 0)
		}
		s := g.flood(p, boxes, others, nil)
		for k, d := range s.reach() {
			if _, ok := out[k]; !ok {
				out[k] = routeMove*d + depPenalty*wait
			}
		}
		if len(s.blockers) == 0 {
			break // only the stack is in the way of the rest
		}
	}
	return out
}

// routeCostsNow is routeCosts with every teammate's piece a wall where it
// stands now. Caller holds mu.
func (g *Game) routeCostsNow(p active) map[[2]int]float64 {
	out := map[[2]int]float64{}
	for k, d := range g.flood(p, g.teammateBoxes(), g.othersAct, nil).reach() {
		out[k] = routeMove * d
	}
	return out
}

// keepOut is the cells our piece must not STOP in, though it may cross them:
// the drop shafts of every planned claim with the right of way over ours.
// Caller holds mu.
func (g *Game) keepOut() map[cell]bool {
	if g.myClaim == nil {
		return nil
	}
	keep := map[cell]bool{}
	gr := g.toGridProjected()
	for _, c := range g.orderedClaims() {
		if c.Phase != phasePlanned || c.order() >= g.myPrio {
			continue
		}
		if op, ok := g.othersPiece[c.Seat]; !ok || op.pt != c.Type {
			continue
		}
		their, ok := g.projectClaim(gr, c)
		if !ok {
			continue
		}
		gr.stamp(their, gridClaimed)
		for _, x := range their {
			for r := 0; r < x.r; r++ {
				keep[cell{r, x.c}] = true
			}
		}
	}
	return keep
}

// ---- blocked: who waits, who goes, and for how long ----

const (
	// blockPatienceSilent is how long a piece waits on one nobody has claimed.
	blockPatienceSilent = 600 * time.Millisecond
	// maxBlockedPlans bounds the re-plans a piece gets for being blocked.
	maxBlockedPlans = 4
)

// blockPatience is how long the piece in play waits for the seats' pieces to
// get out of its way. The later claim moves: against later ones only we hold
// our plan for depWaitTimeout; an earlier one gets twice what it says it needs,
// an unclaimed piece blockPatienceSilent. Caller holds mu.
func (g *Game) blockPatience(seats []int, now time.Time) time.Duration {
	pat := depWaitMin
	ours := g.myPrio != 0
	for _, seat := range seats {
		c, ok := g.claims[seat]
		op, holds := g.othersPiece[seat]
		if !ok || c.Phase != phasePlanned || !holds || op.pt != c.Type {
			ours = false
			pat = max(pat, blockPatienceSilent)
			continue
		}
		if c.order() < g.myPrio {
			ours = false
		}
		left := c.seenAt.Add(time.Duration(c.ETAms) * time.Millisecond).Sub(now)
		pat = max(pat, 2*left)
	}
	if ours && len(seats) > 0 {
		return g.capWait(depWaitTimeout)
	}
	return g.capWait(min(pat, depWaitTimeout))
}

// ownersUnder is the seats, sorted, whose falling pieces the piece a would come
// to rest on. Caller holds mu.
func (g *Game) ownersUnder(a active) []int {
	var out []int
	for _, c := range a.at(g.dropRowShared(a) + 1).cells() {
		if seat, ok := g.othersAct[c]; ok && !slices.Contains(out, seat) {
			out = append(out, seat)
		}
	}
	slices.Sort(out)
	return out
}

// ---- the pieces to come, and the well ----

// maxNextClaims is how many NEXT pieces a claim places: past the second it is a
// guess.
const maxNextClaims = 2

// stampTentative puts the teammates' tentative placements for their NEXT pieces
// on the tent map, weighted 1 for the first and half for the second, each
// dropped on the board the firm claims made. Caller holds mu.
func (g *Game) stampTentative(gr *grid, proj *projection) {
	scratch := gr.clone()
	for _, c := range g.orderedClaims() {
		for i, n := range c.Next[:min(len(c.Next), maxNextClaims)] {
			if n.Type < 0 || n.Type > 6 || n.Rot < 0 || n.Rot > 3 || n.Piece <= c.Piece {
				break
			}
			p := active{n.Type, n.Rot, spawnRow, n.Col}
			if !scratch.canPlace(p.cells()) {
				break
			}
			cs := scratch.drop(p).cells()
			for _, x := range cs {
				proj.tent[x] = max(proj.tent[x], 1/float64(i+1))
			}
			scratch.stamp(cs, gridClaimed)
		}
	}
}

// wellWanted reports whether this agent keeps a well. "auto" leaves out
// survival games: a rising floor gives no room to bank rows.
func (g *Game) wellWanted() bool {
	return g.coord != nil && g.w >= 8 && (g.a.well == "on" || g.a.well == "auto" && g.survival == "")
}

// wellColumn is the column the crew keeps open: the same for every seat, and
// named in its claims.
func (g *Game) wellColumn() int { return g.w - 1 }

// wellFor says whether a plan made on gr keeps the well: when this agent wants
// one, every teammate on the board has a claim naming the same column, and
// nothing covers it. Caller holds mu.
func (g *Game) wellFor(gr *grid) (col int, on, high bool) {
	if !g.wellWanted() {
		return 0, false, false
	}
	w := g.wellColumn()
	boxes := g.teammateBoxes()
	if len(boxes) == 0 {
		return w, false, false
	}
	for _, b := range boxes {
		c, ok := g.claims[b.seat]
		if !ok || c.Well == nil || *c.Well != w {
			return w, false, false
		}
	}
	return w, wellOpen(gr, w), wellHigh(gr, w)
}

// wellOpen reports whether nothing sits over an empty cell of the column.
func wellOpen(gr *grid, w int) bool {
	return wellUnder(gr, w) == 0
}

// wellHigh reports whether the stack beside the column stands higher than half
// the playing rows.
func wellHigh(gr *grid, w int) bool {
	bit := uint64(1) << uint(w)
	for r := 0; r < gr.h; r++ {
		if gr.rows[r]&^bit != 0 {
			return gr.h-r > (gr.h-headroom)/2
		}
	}
	return false
}

// wellReady is how many rows an I piece dropped down the well would clear.
func wellReady(gr *grid, well int) int {
	bit := uint64(1) << uint(well)
	floor := 0
	for floor < gr.h && gr.rows[floor]&bit == 0 {
		floor++
	}
	n := 0
	for r := floor - 1; r >= 0 && gr.rows[r]|bit == gr.full; r-- {
		n++
	}
	return n
}
