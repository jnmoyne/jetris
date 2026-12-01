package main

import (
	"context"
	"testing"
	"time"
)

// A shared-board lock whose landing cell was rewritten behind our back loses
// its CAS once, refetches, and lands on the retry — converged.
func TestLockRetriesAfterALostCAS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	destCells := pieceCells(dest.pt, dest.orient, dest.row, dest.col)
	// A peer wrote — and emptied — a landing cell: its sequence moved, our
	// expectation for it is stale.
	publishCell(t, ctx, g, destCells[0], &wireCell{O: true, T: 1, Pi: 1})
	publishCell(t, ctx, g, destCells[0], nil)
	if !g.lockPiece(ctx, dest) {
		t.Fatal("the lock was dropped")
	}
	if g.st.casLosses.Load() != 1 || g.st.lockRetries != 1 || g.st.locksDropped != 0 {
		t.Errorf("losses %d retries %d dropped %d, want 1/1/0", g.st.casLosses.Load(), g.st.lockRetries, g.st.locksDropped)
	}
	if g.piece != nil || g.pieceIdx != 1 {
		t.Errorf("after the lock: piece %+v, index %d", g.piece, g.pieceIdx)
	}
	for _, c := range destCells {
		if !g.locked[c].O {
			t.Errorf("landing cell %v not settled locally", c)
		}
	}
	assertConverged(t, ctx, g)
}

// A lock whose landing cell a crewmate's piece moved into is dropped: our
// piece stands where it was, active, and theirs is untouched.
func TestLockDroppedUnderAPeersPiece(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	destCells := pieceCells(dest.pt, dest.orient, dest.row, dest.col)
	theirs := active{4, 1, dest.row - 1, dest.col}
	publishCell(t, ctx, g, destCells[0], &wireCell{T: theirs.pt, A: true, R: theirs.orient, Ar: theirs.row, Ac: theirs.col, Pi: 1})
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked over a crewmate's piece")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	if g.st.locksDropped != 1 {
		t.Errorf("locks dropped %d, want 1", g.st.locksDropped)
	}
	if pi, ok := g.othersAct[destCells[0]]; !ok || pi != 1 {
		t.Errorf("the peer's cell is not in our view: %v / %v", ok, pi)
	}
	snap := streamCells(t, ctx, g)
	for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
		if m := snap[c]; !m.wc.A || m.wc.Pi != 0 {
			t.Errorf("our cell %v on the stream: %+v", c, m.wc)
		}
	}
	for at, m := range snap {
		if m.wc.O {
			t.Errorf("a settled cell at %v: %+v", at, m.wc)
		}
	}
}

// A lock whose footing a crewmate's clear took is dropped: the cells it
// writes are as empty as they were, and the piece would settle in the air.
// It stays active, for a landing on the board as it is now.
func TestLockDroppedWhenItsFootingWent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	// A stack four rows high under the piece's columns, as we saw it.
	h := g.height()
	settled := wireCell{O: true, T: 1, Pi: 1}
	for r := h - 4; r < h; r++ {
		for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
			at := cell{r, c.c}
			if _, ok := g.locked[at]; ok {
				continue
			}
			g.seqs[at] = publishCell(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	destCells := pieceCells(dest.pt, dest.orient, dest.row, dest.col)
	if !g.rests(destCells) || dest.row >= h-2 {
		t.Fatalf("the landing %+v does not stand on the stack", dest)
	}
	// A crewmate's clear takes the four rows, behind our back: the cells
	// under the landing are emptied on the stream, the landing's own cells
	// untouched.
	for r := h - 4; r < h; r++ {
		for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
			publishCell(t, ctx, g, cell{r, c.c}, nil)
		}
	}
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked in the air over rows a clear had taken")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	if g.st.locksDropped != 1 {
		t.Errorf("locks dropped %d, want 1", g.st.locksDropped)
	}
	for at, m := range streamCells(t, ctx, g) {
		if m.wc.O {
			t.Errorf("a settled cell at %v: %+v", at, m.wc)
		}
	}
}

// The footing rides the lock as it is: the cell under the landing keeps its
// content, and the board converges.
func TestLockKeepsItsFooting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	h := g.height()
	settled := wireCell{O: true, T: 3, Pi: 1}
	for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
		at := cell{h - 1, c.c}
		if _, ok := g.locked[at]; !ok {
			g.seqs[at] = publishCell(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	destCells := pieceCells(dest.pt, dest.orient, dest.row, dest.col)
	at, wc, ok := g.footing(destCells)
	if !ok || wc != settled {
		t.Fatalf("footing: %v %+v %v", at, wc, ok)
	}
	if !g.lockPiece(ctx, dest) {
		t.Fatal("the lock was dropped")
	}
	if g.st.lockRetries != 0 {
		t.Errorf("lock retries %d, want 0", g.st.lockRetries)
	}
	if g.locked[at] != settled {
		t.Errorf("the footing changed: %+v", g.locked[at])
	}
	assertConverged(t, ctx, g)
}

// teammateLocksUnseen writes a teammate's O straight to the stream, settled
// on the stack whose top is row rest — its landing's four cells, and the
// footing under it written again as it is, as a lock writes them — and
// folds nothing: a piece that spawned and locked since our view of the
// board. Returns the landing's cells.
func teammateLocksUnseen(t *testing.T, ctx context.Context, g *Game, rest, col int) [4]cell {
	t.Helper()
	theirs := wireCell{O: true, T: 4, Pi: 1}
	dest := [4]cell{{rest - 2, col}, {rest - 2, col + 1}, {rest - 1, col}, {rest - 1, col + 1}}
	for _, at := range dest {
		publishCell(t, ctx, g, at, &theirs)
	}
	foot := g.locked[cell{rest, col}]
	publishCell(t, ctx, g, cell{rest, col}, &foot)
	return dest
}

// A team board's collapse projected off a view a teammate's lock is not in
// — the piece spawned and locked since, on the row being cleared — is not
// committed behind that lock: the gate says nothing of it (a lock is no
// transform) and no piece of our view guards it, but the collapse's write of
// the lock's footing carries the sequence we hold, meets the one the lock
// gave it, and the collapse is made again with the piece in it. Without the
// expectation the row went from under the piece and left it in the air.
func TestTeamClearMeetsALockItDidNotSee(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.height()
	settled := wireCell{O: true, T: 1}
	for c := 0; c < g.w; c++ {
		at := cell{h - 1, c}
		g.seqs[at] = publishCell(t, ctx, g, at, &settled)
		g.locked[at] = settled
	}
	dest := teammateLocksUnseen(t, ctx, g, h-1, 1)

	g.clearRows(ctx, []int{h - 1}, 0)

	if g.lines != 1 {
		t.Fatalf("lines %d, want the row cleared", g.lines)
	}
	snap := streamCells(t, ctx, g)
	for _, at := range dest {
		down := cell{at.r + 1, at.c}
		if m := snap[down]; !m.wc.O || m.wc.Pi != 1 {
			t.Errorf("the teammate's cell %v did not come down to %v with the stack: %+v", at, down, m.wc)
		}
	}
	for at, m := range snap {
		if m.wc.O && at.r < h-2 {
			t.Errorf("a settled cell at %v, over the floor's two rows: the piece hangs in the air", at)
		}
	}
	assertConverged(t, ctx, g)
}

// A lock whose landing the stack rose into is dropped: a teammate's raise
// brought it up between the decision and the publish. The cells under the
// landing are alike, so the footing reads exactly as it did — the cell that
// rose into its place is its image, and a raise writes only what changes —
// and it is the landing's own cells that turn the lock away, and the look
// at the refetched board that keeps the retry from writing through them.
func TestLockDroppedWhenTheStackRoseIntoItsLanding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	h := g.height()
	// Two rows of like cells under the piece's columns, as we saw them.
	settled := wireCell{O: true, T: 3, Pi: 1}
	for r := h - 2; r < h; r++ {
		for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
			at := cell{r, c.c}
			if _, ok := g.locked[at]; !ok {
				g.seqs[at] = publishCell(t, ctx, g, at, &settled)
				g.locked[at] = settled
			}
		}
	}
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	destCells := pieceCells(dest.pt, dest.orient, dest.row, dest.col)
	foot, _, ok := g.footing(destCells)
	if !ok {
		t.Fatal("the landing has no footing")
	}
	// The raise, behind our back: the stack comes up a row into the landing.
	// The footing's cell and the ones under it are alike and are not written.
	var risen []cell
	for _, c := range destCells {
		if c.r == foot.r-1 {
			risen = append(risen, c)
			publishCell(t, ctx, g, c, &settled)
		}
	}
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked through the stack that rose into the landing")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	if g.st.locksDropped != 1 {
		t.Errorf("locks dropped %d, want 1", g.st.locksDropped)
	}
	snap := streamCells(t, ctx, g)
	for _, c := range risen {
		if m := snap[c]; m.wc != settled {
			t.Errorf("the risen cell %v on the stream: %+v", c, m.wc)
		}
	}
	for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
		if m := snap[c]; !m.wc.A || m.wc.Pi != 0 {
			t.Errorf("our cell %v on the stream: %+v", c, m.wc)
		}
	}
}

// A lock whose piece a transform moved is dropped: a crewmate's collapse
// carried the piece down with the stack between the decision and the
// publish. Whatever the footing reads — a collapse can bring its image down
// into its place — the piece is not where the lock was decided, and a lock
// made again there would settle a copy of it beside the piece itself.
func TestLockDroppedWhenATransformMovedThePiece(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	// The collapse, behind our back: our piece two rows down, as a crewmate's
	// batch writes it — its cells where it goes, then the ones it leaves.
	moved := active{p.pt, p.orient, p.row + 2, p.col}
	to := pieceCells(moved.pt, moved.orient, moved.row, moved.col)
	toSet := cellSet(to)
	pl := wireCell{T: moved.pt, A: true, R: moved.orient, Ar: moved.row, Ac: moved.col}
	for _, c := range to {
		publishCell(t, ctx, g, c, &pl)
	}
	for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
		if !toSet[c] {
			publishCell(t, ctx, g, c, nil)
		}
	}
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked where the piece no longer is")
	}
	if g.piece == nil || *g.piece != moved {
		t.Errorf("our piece: %+v, want it where the collapse left it, %+v", g.piece, moved)
	}
	if g.st.locksDropped != 1 {
		t.Errorf("locks dropped %d, want 1", g.st.locksDropped)
	}
	for at, m := range streamCells(t, ctx, g) {
		if m.wc.O {
			t.Errorf("a settled cell at %v: %+v", at, m.wc)
		}
	}
}

// gatedLockLanding spawns our piece on a team's board over one row of
// settled cells — a landing with a footing, behind the gate — and returns
// the piece and its landing.
func gatedLockLanding(t *testing.T, ctx context.Context, g *Game) (active, active) {
	t.Helper()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	h := g.height()
	settled := wireCell{O: true, T: 3, Pi: 1}
	for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
		at := cell{h - 1, c.c}
		if _, ok := g.locked[at]; !ok {
			g.seqs[at] = publishCell(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	if _, _, ok := g.footing(pieceCells(dest.pt, dest.orient, dest.row, dest.col)); !ok {
		t.Fatal("the landing has no footing")
	}
	return p, dest
}

// A lock behind the gate asserts that no transform committed since its
// landing was decided: the txn register, at the sequence we hold. Not every
// transform moves a cell the lock names — a raise that brings holes up into
// the landing, and into the footing's place a cell that is its image,
// changes none of them — and the lock committed where it was decided, past
// what had risen into the piece's way down. Here a transform commits behind
// our back and touches no cell at all: the register alone turns the lock
// away, and with nothing in the way the same lock lands.
func TestLockAssertsNoTransformSinceItsLanding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	p, dest := gatedLockLanding(t, ctx, g)
	if _, err := g.a.js.Publish(ctx, g.txnSubject(), []byte(`{"applied":0,"op":"shrink","by":1}`)); err != nil {
		t.Fatal(err)
	}
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked behind a transform the landing was not decided on")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for at, m := range snap {
		if m.wc.O && m.wc.Pi == 0 {
			t.Errorf("a settled cell of ours at %v: %+v", at, m.wc)
		}
	}
	// The register is ours again: the lock, decided now, lands.
	if !g.lockPiece(ctx, active{p.pt, p.orient, g.dropRowShared(p), p.col}) {
		t.Fatal("the lock, decided again, was dropped")
	}
	assertConverged(t, ctx, g)
}

// No lock is decided on a view that holds a teammate's transform in part:
// its txn register folded, its last message not yet.
func TestLockWaitsForATransformToArriveWhole(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams, 0, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	p, dest := gatedLockLanding(t, ctx, g)
	g.noteTransformBatch(true, "a-batch", false) // the register: the batch is open
	if !g.transformInPart() || g.lockPiece(ctx, dest) {
		t.Fatal("locked on a view that held a transform in part")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	g.noteTransformBatch(false, "another", true) // another batch's end closes nothing
	g.noteTransformBatch(false, "a-batch", false)
	if !g.transformInPart() {
		t.Fatal("the transform closed before its last message")
	}
	g.noteTransformBatch(false, "a-batch", true) // its last message: whole
	if g.transformInPart() {
		t.Fatal("the transform is still open after its last message")
	}
	g.noteTransformBatch(true, "alone", true) // a register alone in its batch opens nothing
	if g.transformInPart() {
		t.Fatal("a register alone in its batch left a transform open")
	}
	if !g.lockPiece(ctx, dest) {
		t.Fatal("the lock was dropped on a whole view")
	}
	assertConverged(t, ctx, g)
}

// A landing is locked on the board our view holds when the lock is made, not
// the one it was worked out on. Between the two the turn can let go of the
// board — the pipeline settling ahead of the lock — and a transform of OUR
// OWN commits meanwhile: a raise we applied ourselves. Nothing on the wire
// turns the lock away then — every sequence it asserts is one the raise
// itself gave us, the txn register's too — and it settled the piece inside
// the rows that had just come up (a 2v2 at mixed round trips: a Z written
// over four cells of garbage two rows under the surface).
func TestLockNotMadeIntoTheStackOurOwnRaiseBroughtUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams, 0, 2)
	g.holes = 1
	g.mu.Lock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		g.mu.Unlock()
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col} // on the floor, as the board stands
	g.garbageOwed = 2
	g.mu.Unlock()

	g.applyOwedGarbage(ctx) // two rows come up, into the landing

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.txnApplied != 2 {
		t.Fatalf("rows applied: %d, want 2 (the raise did not commit)", g.txnApplied)
	}
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked into the rows our own raise brought up")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	snap := streamCells(t, ctx, g)
	for _, c := range pieceCells(dest.pt, dest.orient, dest.row, dest.col) {
		if m := snap[c]; m.wc.O && !m.wc.G {
			t.Errorf("the landing's cell %v on the stream: %+v, want the raise's row as it was", c, m.wc)
		}
	}
	for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
		if m := snap[c]; !m.wc.A || m.wc.Pi != 0 {
			t.Errorf("our cell %v on the stream: %+v", c, m.wc)
		}
	}
}
