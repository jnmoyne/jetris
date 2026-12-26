package main

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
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
	pl, ok := g.plan(p)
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
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.a.stopCh, g.a.streams = make(chan struct{}), map[string]jetstream.Stream{}
	g.a.tn = difficultyTuning("hard")
	g.h = standardHeight // as a started game has it (the helper leaves it unset)
	g.lines = (maxLevel - 1) * linesPerLevel
	if step := g.gravityNow(); step >= g.a.tn.moveDelay {
		t.Fatalf("gravity %s a row is no faster than the %s move step: the test's premise", step, g.a.tn.moveDelay)
	}
	g.mu.Lock()
	// An O at its spawn, and a plan four columns to its right.
	p := active{pt: 1, orient: 0, row: spawnRow, col: g.spawnC}
	var seed []cellUpd
	for _, c := range p.cells() {
		seed = append(seed, cellUpd{at: c, c: pieceCell(p, g.idx)})
	}
	if err := g.publishBatch(ctx, seed, true); err != nil {
		g.mu.Unlock()
		t.Fatal(err)
	}
	g.piece = &p
	to := active{p.pt, p.orient, p.row, p.col + 4}
	if !g.canPlace(to.cells()) {
		g.mu.Unlock()
		t.Fatalf("the plan's column %d is off the %d-column board", to.col, g.w)
	}
	to.row = g.dropRowShared(to)
	plan := placement{orient: to.orient, col: to.col, dropRow: to.row, dest: to.cells()}
	spawnT := time.Now()
	g.nextGravity = spawnT // the first turn owes a row already
	g.mu.Unlock()

	g.execute(ctx, plan, spawnT)

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.piece != nil || g.pieceIdx != 1 {
		t.Fatalf("after execute: piece %+v, index %d — not locked", g.piece, g.pieceIdx)
	}
	for _, c := range plan.dest {
		if !g.locked[c].O {
			t.Errorf("planned cell %v not settled: the piece locked at %v", c, lockedCells(g))
		}
	}
	assertConverged(t, ctx, g)
}

func lockedCells(g *Game) []cell {
	var out []cell
	for c, v := range g.locked {
		if v.O {
			out = append(out, c)
		}
	}
	return out
}
