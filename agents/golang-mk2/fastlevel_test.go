package main

import (
	"context"
	mrand "math/rand/v2"
	"testing"
	"time"
)

// wedgedT is a T standing in orientation 3 in a slot no other orientation fits.
func wedgedT(g *Game) active {
	p := active{2, 3, 10, 4}
	g.locked[cell{p.row + 1, p.col + 2}] = wireCell{O: true, T: 1}
	return p
}

// Counted from the spawn's orientation, a wedged piece has no placement.
func TestEnumerateFromTheOrientationThePieceStandsIn(t *testing.T) {
	g := newGame(&Agent{name: "me", stopCh: make(chan struct{})}, "g", 0)
	g.w, g.h = 10, 24
	p := wedgedT(g)
	gr := g.toGrid()
	if !gr.canPlace(p.cells()) {
		t.Fatal("the piece does not fit where the test stands it")
	}
	for o := 0; o < 3; o++ {
		if gr.canPlace(pieceCells(p.pt, o, p.row, p.col)) {
			t.Fatalf("orientation %d fits: the piece is not wedged", o)
		}
	}
	if got := enumerate(nil, gr, p.pt, 0, p.row, p.col); len(got) != 0 {
		t.Fatalf("from the spawn orientation: %d placement(s), want none (the test's premise)", len(got))
	}
	got := enumerate(nil, gr, p.pt, p.orient, p.row, p.col)
	if len(got) == 0 {
		t.Fatal("from the orientation the piece stands in: no placement at all")
	}
	here := false
	for _, pl := range got {
		if pl.orient != p.orient {
			t.Errorf("placement %+v: an orientation the piece cannot turn to", pl)
		}
		here = here || pl.col == p.col
	}
	if !here {
		t.Error("the column the piece stands in is not among its placements")
	}
}

// With nothing to choose from, plan reports a top-out, however low the stack.
func TestReplanOfAWedgedPieceIsNotATopOut(t *testing.T) {
	g := newGame(&Agent{name: "me", stopCh: make(chan struct{})}, "g", 0)
	g.w, g.h = 10, 24
	p := wedgedT(g)
	pl, _, ok := g.plan(context.Background(), p, 0)
	if !ok {
		t.Fatal("no placement for a piece standing on a nearly empty board: read as a top-out")
	}
	if pl.orient != p.orient {
		t.Errorf("planned orientation %d, want %d (the only one the piece can be in there)", pl.orient, p.orient)
	}
}

// At a level whose rows come faster than the agent's turns every turn owes a
// fall: the walk must follow it in the same turn, or it never happens.
func TestTheWalkFollowsGravityInTheSameTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative)
	g.a.tn = difficultyTuning("hard")
	g.totalLines = (maxLevel - 1) * linesPerLevel
	if step := g.gravityNow(); step >= g.a.tn.moveDelay {
		t.Fatalf("gravity %s a row is no faster than the %s move step: the test's premise", step, g.a.tn.moveDelay)
	}
	g.mu.Lock()
	spawnT, placed, topped := g.spawn(ctx)
	if !placed || topped {
		g.mu.Unlock()
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	// A wall on the floor and the plan beyond it: an easy walk at the spawn,
	// none along the floor.
	wall := p.col + 4
	for r := g.h - 4; r < g.h; r++ {
		at := cell{r, wall}
		wc := wireCell{O: true, T: 1}
		g.foldCell(at, wc, publishCell(t, ctx, g, at, &wc))
	}
	to := active{p.pt, p.orient, p.row, wall + 1}
	if !g.canPlace(to.cells()) {
		g.mu.Unlock()
		t.Fatalf("the plan's column %d is off the %d-column board", to.col, g.w)
	}
	to.row = g.dropRowShared(to)
	plan := placement{orient: to.orient, col: to.col, dropRow: to.row, dest: to.cells()}
	g.nextGravity = time.Now() // the first turn owes a row already
	g.mu.Unlock()

	g.execute(ctx, plan, spawnT)

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.replan != replanNone {
		t.Fatalf("the piece was not driven to its plan: re-plan %q asked, piece %+v", g.replan, g.piece)
	}
	if g.piece != nil || g.pieceIdx != 1 {
		t.Fatalf("after execute: piece %+v, index %d — not locked", g.piece, g.pieceIdx)
	}
	for _, c := range plan.dest {
		if !g.locked[c].O {
			t.Errorf("planned cell %v not settled", c)
		}
	}
	if g.st.standLocks != 0 {
		t.Errorf("%d lock(s) where the piece stood, away from its plan", g.st.standLocks)
	}
	assertConverged(t, ctx, g)
}

func atLevel(g *Game, level int) {
	g.mode = modeCooperative
	g.totalLines = (level - 1) * linesPerLevel
}

// The think pause is the difficulty's while the level leaves it that long.
func TestThinkPauseFollowsGravity(t *testing.T) {
	g := coordTestGame()
	g.a.tn = difficultyTuning("hard")
	atLevel(g, 5)
	if got := g.thinkPause(); got != g.a.tn.pieceDelay {
		t.Errorf("level 5: pause %v, want the difficulty's %v", got, g.a.tn.pieceDelay)
	}
	atLevel(g, maxLevel)
	want := pauseRows * gravityInterval(maxLevel)
	if got := g.thinkPause(); got != want || got >= g.a.tn.pieceDelay/2 {
		t.Errorf("level %d: pause %v, want %v (%d rows of gravity)", maxLevel, got, want, pauseRows)
	}
	g.a.rng = mrand.New(mrand.NewPCG(1, 2))
	for i := 0; i < 50; i++ {
		if got := g.thinkPause(); got < want*2/3 || got > want*4/3 {
			t.Fatalf("level %d, jittered: pause %v outside a third of %v", maxLevel, got, want)
		}
	}
}

// A column walled off from where gravity will have the piece by the time it
// moves is out of reach, however open the spawn row.
func TestThePlanIsPricedFromWhereThePieceWillBe(t *testing.T) {
	g := coordTestGame()
	g.a.tn = difficultyTuning("hard")
	atLevel(g, maxLevel)
	now := time.Now()
	p := active{1 /*O*/, 0, spawnRow, g.spawnC}
	wall := g.spawnC + 4
	lockColumn(g, wall, 8) // a wall from row 8 down, clear of the piece
	far := [2]int{0, wall + 1}

	if got := g.fallenAt(p, now); got != p {
		t.Errorf("no gravity clock yet: the piece at %+v, want it where it stands", got)
	}
	g.nextGravity = now
	step := g.gravityNow()
	from := g.fallenAt(p, now.Add(9*step+step/2))
	if from.row != p.row+10 || from.col != p.col || from.orient != p.orient {
		t.Fatalf("ten rows owed: the piece at %+v, want ten rows under %+v", from, p)
	}
	g.gravityDebt = 2
	if got := g.fallenAt(p, now.Add(-time.Second)); got.row != p.row+2 {
		t.Errorf("two rows of debt, no deadline passed: the piece at row %d, want %d", got.row, p.row+2)
	}
	g.gravityDebt = 0
	floor := g.fallenAt(p, now.Add(time.Minute))
	if g.canPlace(pieceCells(floor.pt, floor.orient, floor.row+1, floor.col)) || !g.canPlace(floor.cells()) {
		t.Errorf("a minute of gravity: the piece at row %d, not on the floor", floor.row)
	}

	if _, ok := g.routeCosts(p, now, 0)[far]; !ok {
		t.Fatal("from the spawn row the column beyond the wall is not reached: the test's premise")
	}
	costs := g.routeCosts(from, now, 0)
	if _, ok := costs[far]; ok {
		t.Error("from under the wall's top the column beyond it is priced as a walk")
	}
	if _, ok := costs[[2]int{0, g.spawnC - 2}]; !ok {
		t.Error("from under the wall's top a column on the piece's own side is not reached")
	}
	proj := &projection{route: costs, routeNow: from != p}
	if got := proj.penalty(placement{orient: far[0], col: far[1]}); got < routeBlocked {
		t.Errorf("the placement beyond the wall costs %.1f, want at least %.0f: it is out of reach", got, routeBlocked)
	}
}

// On a fast level a wait ends while the piece still has air to walk in.
func TestWaitsEndWhileThePieceHasAir(t *testing.T) {
	g := coordTestGame()
	g.a.tn = difficultyTuning("hard")
	now := time.Now()
	g.myPrio = 20
	p := active{1 /*O*/, 0, spawnRow, g.spawnC}
	g.piece = &p
	peerPiece(g, 1, active{0 /*I*/, 0, spawnRow, 7})
	g.claims[1] = claim{V: claimVersion, Seat: 1, Piece: 3, Type: 0, Rot: 0, Col: 9, Phase: phasePlanned, ETAms: 400, rev: 30}
	g.deps = []depWait{{seat: 1, piece: 3, rev: 30, cells: cellsOf(pieceCells(0, 0, 22, 9))}}

	atLevel(g, 5)
	if got := g.depTimeout(); got != 800*time.Millisecond {
		t.Errorf("level 5: dependency wait %v, want twice the 400 ms estimate", got)
	}
	if got := g.blockPatience([]int{1}, now); got != depWaitTimeout {
		t.Errorf("level 5, a later claim: patience %v, want %v", got, depWaitTimeout)
	}

	atLevel(g, 14)
	_, fell, _ := g.fallRows(p, g.height())
	air := time.Duration(fell) * g.gravityNow()
	if fell < 10 || air >= depWaitMin {
		t.Fatalf("level 14: %d rows of air, %v: not shorter than the shortest wait (the test's premise)", fell, air)
	}
	if got := g.depTimeout(); got != air {
		t.Errorf("level 14: dependency wait %v, want the %v of air", got, air)
	}
	if got := g.blockPatience([]int{1}, now); got != air {
		t.Errorf("level 14, a later claim: patience %v, want the %v of air", got, air)
	}
	delete(g.claims, 1)
	if got := g.blockPatience([]int{1}, now); got != air {
		t.Errorf("level 14, a silent piece: patience %v, want the %v of air", got, air)
	}

	// On the floor the piece is not sinking: the wait is the claim's.
	g.nextGravity = now
	rest := g.fallenAt(p, now.Add(time.Minute))
	g.piece = &rest
	if got := g.blockPatience([]int{1}, now); got != blockPatienceSilent {
		t.Errorf("level 14, at rest: patience %v, want %v", got, blockPatienceSilent)
	}
}

// The lock delay is half a second at most, less at a faster level.
func TestLockDelayFollowsGravity(t *testing.T) {
	g := coordTestGame()
	g.a.tn = difficultyTuning("hard")
	atLevel(g, 5)
	if got := g.lockDelayNow(); got != lockDelay {
		t.Errorf("level 5: lock delay %v, want %v", got, lockDelay)
	}
	atLevel(g, 13)
	d13 := g.lockDelayNow()
	atLevel(g, maxLevel)
	d15 := g.lockDelayNow()
	if want := time.Duration(g.height()) * gravityInterval(maxLevel); d15 != want {
		t.Errorf("level %d: lock delay %v, want the %v of a fall down the board", maxLevel, d15, want)
	}
	if !(4*g.a.tn.moveDelay <= d15 && d15 < d13 && d13 < lockDelay) {
		t.Errorf("lock delay %v at level 13, %v at level %d: want them falling from %v, never under four move steps", d13, d15, maxLevel, lockDelay)
	}
}

// A piece that soft-drops part of the way earns a point a row there and two a row
// for the rest, whether or not it still has to walk to its column.
func TestSoftThenHardDropPoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, walk := range []int{0, 2} {
		g := sharedTestGame(t, ctx, modeCooperative)
		g.mu.Lock()
		spawnT, placed, topped := g.spawn(ctx)
		if !placed || topped {
			g.mu.Unlock()
			t.Fatalf("spawn: placed %v topped %v", placed, topped)
		}
		const soft = 3
		for range soft {
			if !g.publishPieceMove(ctx, g.piece.at(g.piece.row+1)) {
				g.mu.Unlock()
				t.Fatal("the piece did not move down")
			}
			g.softDropped++
		}
		p := *g.piece
		to := active{p.pt, p.orient, p.row, p.col + walk}
		to.row = g.dropRowShared(to)
		g.nextGravity = time.Now().Add(time.Hour)
		g.mu.Unlock()

		g.execute(ctx, placement{orient: to.orient, col: to.col, dropRow: to.row, dest: to.cells()}, spawnT)

		g.mu.Lock()
		if want := soft + 2*(to.row-p.row); g.piece != nil || g.score != want {
			t.Errorf("%d column(s) away: piece %+v, %d points, want it locked for %d", walk, g.piece, g.score, want)
		}
		g.mu.Unlock()
	}
}
