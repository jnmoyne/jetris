package main

import (
	"context"
	"slices"
	"testing"
	"time"
)

// seedBoard writes the replica's board to the stream and takes the cells'
// sequences from the write.
func seedBoard(t *testing.T, ctx context.Context, g *Game) {
	t.Helper()
	var cells []cellUpd
	for at, wc := range g.locked {
		cc := wc
		cells = append(cells, cellUpd{at: at, c: &cc})
	}
	for pi, p := range g.othersPiece {
		for _, c := range p.cells() {
			cells = append(cells, cellUpd{at: c, c: pieceCell(p, pi)})
		}
	}
	if g.piece != nil {
		for _, c := range g.piece.cells() {
			cells = append(cells, cellUpd{at: c, c: pieceCell(*g.piece, g.idx)})
		}
	}
	if err := g.publishBatch(ctx, cells, true); err != nil {
		t.Fatal(err)
	}
	g.reindexOthers()
}

// assertPieceOnStream checks that the stream holds p whole, as owner's.
func assertPieceOnStream(t *testing.T, snap map[cell]boardMsg, owner int, p active) {
	t.Helper()
	for _, c := range p.cells() {
		wc := snap[c].wc
		if !wc.A || wc.Pi != owner || wc.Ar != p.row || wc.Ac != p.col {
			t.Errorf("cell %v: want seat %d's piece at (%d,%d), the stream has %+v", c, owner, p.row, p.col, wc)
		}
	}
}

// A piece just over the stack shifts INTO cells it held: written twice in one
// batch, such a cell fails its expectation every time.
func TestCoopClearShiftsAPieceOntoTheStack(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.mode = modeCooperative
	g.mu.Lock()
	defer g.mu.Unlock()

	h := g.height()
	for r := h - 5; r < h; r++ { // five full rows…
		for c := 0; c < g.w; c++ {
			g.locked[cell{r, c}] = wireCell{O: true, T: 1}
		}
	}
	delete(g.locked, cell{h - 5, 0})       // …the top one short of a cell: four clear, one stays
	theirs := active{1 /*O*/, 0, h - 8, 6} // an O a row above the stack
	g.othersPiece[1] = theirs
	seedBoard(t, ctx, g)

	rows := g.completedRows()
	if len(rows) != 4 {
		t.Fatalf("completed rows: %v, want the bottom four", rows)
	}
	if n := g.collapse(ctx, rows); n != 4 {
		t.Fatalf("cleared %d row(s), want 4", n)
	}
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shifted := theirs.at(theirs.row + 4)
	assertPieceOnStream(t, snap, 1, shifted)
	own := cellSet(shifted.cells())
	for at, m := range snap {
		switch {
		case m.wc.A && !own[at]:
			t.Errorf("stray active cell %v: %+v", at, m.wc)
		case m.wc.O && (at.r != h-1 || at.c == 0):
			t.Errorf("settled cell %v left by the clear: %+v", at, m.wc)
		}
	}
	for c := 1; c < g.w; c++ {
		if !snap[cell{h - 1, c}].wc.O {
			t.Errorf("cell %v: the row that stays is not there", cell{h - 1, c})
		}
	}
}

// The same behind the board's gate.
func TestGatedClearShiftsAPieceOntoTheStack(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.mode, g.teamScores, g.teamLines = modeTeams, make([]int, 2), make([]int, 2)
	g.mu.Lock()
	defer g.mu.Unlock()

	h := g.height()
	for r := h - 5; r < h; r++ {
		for c := 0; c < g.w; c++ {
			g.locked[cell{r, c}] = wireCell{O: true, T: 1}
		}
	}
	delete(g.locked, cell{h - 5, 0})
	theirs := active{1 /*O*/, 0, h - 8, 6}
	g.othersPiece[1] = theirs
	seedBoard(t, ctx, g)

	g.clearRows(ctx, g.completedRows(), 0)
	if g.lines != 4 {
		t.Fatalf("cleared %d row(s), want 4", g.lines)
	}
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shifted := theirs.at(theirs.row + 4)
	assertPieceOnStream(t, snap, 1, shifted)
	own := cellSet(shifted.cells())
	for at, m := range snap {
		if m.wc.A && !own[at] {
			t.Errorf("stray active cell %v: %+v", at, m.wc)
		}
	}
}

// A raise's lifts cascade: ours rises into the cells the teammate's piece right
// above it leaves. One write a cell leaves both whole.
func TestGarbageLiftsAPieceIntoAnothersCells(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.mode, g.holes = modeTeams, 1
	g.mu.Lock()
	h := g.height()
	ours := active{1 /*O*/, 0, h - 2, 4}   // resting on the floor
	theirs := active{1 /*O*/, 0, h - 4, 4} // right above it
	g.piece = &ours
	g.othersPiece[1] = theirs
	seedBoard(t, ctx, g)
	g.garbageOwed = 1
	g.mu.Unlock()

	g.applyOwedGarbage(ctx)

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.txnApplied != 1 {
		t.Fatalf("rows applied: %d, want 1 (the raise did not commit)", g.txnApplied)
	}
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertPieceOnStream(t, snap, 0, ours.at(ours.row-1))
	assertPieceOnStream(t, snap, 1, theirs.at(theirs.row-1))
	active := 0
	for _, m := range snap {
		if m.wc.A {
			active++
		}
	}
	if active != 8 {
		t.Errorf("%d active cell(s) on the stream, want the two pieces' 8", active)
	}
}

// One update a cell; a write beats a vacate whichever came first.
func TestMergeCellsOneWriteACell(t *testing.T) {
	piece, stack := wireCell{T: 2, A: true, Pi: 1}, wireCell{O: true, T: 1}
	out := mergeCells([]cellUpd{
		{at: cell{3, 3}},            // emptied by the settled cells' diff…
		{at: cell{5, 5}, c: &stack}, // (a cell written once is left alone)
		{at: cell{3, 3}, c: &piece}, // …and taken by the shifted piece
		{at: cell{4, 4}, c: &piece}, // taken by one piece…
		{at: cell{4, 4}},            // …and vacated by the one that left it
	})
	want := []cellUpd{{at: cell{3, 3}, c: &piece}, {at: cell{5, 5}, c: &stack}, {at: cell{4, 4}, c: &piece}}
	if !slices.Equal(out, want) {
		t.Fatalf("merged: %+v, want %+v", out, want)
	}
}

// The cells our own raise lifted our piece from must leave ownAct with the
// write: as strays, the next write of the piece would vacate the stack risen
// into them.
func TestOwnRaiseThatLiftsOurPieceLeavesNoStray(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams)
	g.holes = 1
	g.mu.Lock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		g.mu.Unlock()
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	// A few rows down, so that the raise has room to lift it.
	if !g.publishPieceMove(ctx, g.piece.at(g.piece.row+3)) {
		g.mu.Unlock()
		t.Fatal("the piece did not move")
	}
	p := *g.piece
	low := 0
	for _, c := range p.cells() {
		low = max(low, c.r)
	}
	// The stack, right under the piece.
	settled := wireCell{O: true, T: 3, Pi: 1}
	for c := 1; c < g.w; c++ {
		at := cell{low + 1, c}
		g.seqs[at] = publishCell(t, ctx, g, at, &settled)
		g.locked[at] = settled
	}
	g.garbageOwed = 1
	g.mu.Unlock()

	g.applyOwedGarbage(ctx)

	g.mu.Lock()
	defer g.mu.Unlock()
	lifted := p.at(p.row - 1)
	if g.piece == nil || *g.piece != lifted {
		t.Fatalf("our piece: %+v, want it lifted to %+v", g.piece, lifted)
	}
	if s := g.strayOwnCells(); len(s) != 0 {
		t.Errorf("stray cell(s) of ours after our own raise: %v", s)
	}
	// The next write of the piece sweeps its strays.
	if !g.publishPieceMove(ctx, active{lifted.pt, lifted.orient, lifted.row, lifted.col + 1}) {
		t.Fatal("the piece did not move")
	}
	snap := streamCells(t, ctx, g)
	for c := 1; c < g.w; c++ {
		if m := snap[cell{low, c}]; m.wc != settled {
			t.Errorf("the risen stack at %v on the stream: %+v", cell{low, c}, m.wc)
		}
	}
}
