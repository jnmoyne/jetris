package main

import (
	"context"
	"testing"
	"time"
)

// A landing cell rewritten behind our back costs the lock one CAS loss.
func TestLockRetriesAfterALostCAS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := p.at(g.dropRowShared(p))
	destCells := dest.cells()
	// A peer wrote, and emptied, a landing cell.
	publishCell(t, ctx, g, destCells[0], &wireCell{O: true, T: 1, Pi: 1})
	publishCell(t, ctx, g, destCells[0], nil)
	if !g.lockPiece(ctx, dest, 0) {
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

// A lock whose landing cell a crewmate's piece moved into is dropped, and both
// pieces stay as they were.
func TestLockDroppedUnderAPeersPiece(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := p.at(g.dropRowShared(p))
	destCells := dest.cells()
	theirs := active{4, 1, dest.row - 1, dest.col}
	publishCell(t, ctx, g, destCells[0], &wireCell{T: theirs.pt, A: true, R: theirs.orient, Ar: theirs.row, Ac: theirs.col, Pi: 1})
	if g.lockPiece(ctx, dest, 0) {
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
	for _, c := range p.cells() {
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

// A lock whose footing a clear took is dropped rather than settled in the air.
func TestLockDroppedWhenItsFootingWent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative)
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
		for _, c := range p.cells() {
			at := cell{r, c.c}
			if _, ok := g.locked[at]; ok {
				continue
			}
			g.seqs[at] = publishCell(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := p.at(g.dropRowShared(p))
	destCells := dest.cells()
	if !g.rests(destCells) || dest.row >= h-2 {
		t.Fatalf("the landing %+v does not stand on the stack", dest)
	}
	// A crewmate's clear takes the four rows, behind our back.
	for r := h - 4; r < h; r++ {
		for _, c := range p.cells() {
			publishCell(t, ctx, g, cell{r, c.c}, nil)
		}
	}
	if g.lockPiece(ctx, dest, 0) {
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

// The cell under the landing rides the lock with its content unchanged.
func TestLockKeepsItsFooting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	h := g.height()
	settled := wireCell{O: true, T: 3, Pi: 1}
	for _, c := range p.cells() {
		at := cell{h - 1, c.c}
		if _, ok := g.locked[at]; !ok {
			g.seqs[at] = publishCell(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := p.at(g.dropRowShared(p))
	destCells := dest.cells()
	at, wc, ok := g.footing(destCells)
	if !ok || wc != settled {
		t.Fatalf("footing: %v %+v %v", at, wc, ok)
	}
	if !g.lockPiece(ctx, dest, 0) {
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

// teammateLocksUnseen writes a teammate's O straight to the stream, settled on
// the stack whose top is row rest, its footing rewritten. Returns its cells.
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

// A collapse projected without a teammate's unseen lock is refused, as the lock
// rewrote its footing: it would leave the lock's piece in the air.
func TestTeamClearMeetsALockItDidNotSee(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams)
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

// A teammate's raise brings the stack into the landing. The footing's image
// rose into its place: the landing's own cells turn the lock away.
func TestLockDroppedWhenTheStackRoseIntoItsLanding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams)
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
		for _, c := range p.cells() {
			at := cell{r, c.c}
			if _, ok := g.locked[at]; !ok {
				g.seqs[at] = publishCell(t, ctx, g, at, &settled)
				g.locked[at] = settled
			}
		}
	}
	dest := p.at(g.dropRowShared(p))
	destCells := dest.cells()
	foot, _, ok := g.footing(destCells)
	if !ok {
		t.Fatal("the landing has no footing")
	}
	// The raise, behind our back; cells that do not change are not written.
	var risen []cell
	for _, c := range destCells {
		if c.r == foot.r-1 {
			risen = append(risen, c)
			publishCell(t, ctx, g, c, &settled)
		}
	}
	if g.lockPiece(ctx, dest, 0) {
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
	for _, c := range p.cells() {
		if m := snap[c]; !m.wc.A || m.wc.Pi != 0 {
			t.Errorf("our cell %v on the stream: %+v", c, m.wc)
		}
	}
}

// A crewmate's collapse moves our piece behind our back: a lock retried at the
// old landing would settle a copy of it.
func TestLockDroppedWhenATransformMovedThePiece(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeCooperative)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := p.at(g.dropRowShared(p))
	// Our piece two rows down, as a crewmate's batch writes it.
	moved := p.at(p.row + 2)
	to := moved.cells()
	toSet := cellSet(to)
	pl := wireCell{T: moved.pt, A: true, R: moved.orient, Ar: moved.row, Ac: moved.col}
	for _, c := range to {
		publishCell(t, ctx, g, c, &pl)
	}
	for _, c := range p.cells() {
		if !toSet[c] {
			publishCell(t, ctx, g, c, nil)
		}
	}
	if g.lockPiece(ctx, dest, 0) {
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

// gatedLockLanding spawns our piece on a team's board over one row of settled
// cells, and returns it and its landing.
func gatedLockLanding(t *testing.T, ctx context.Context, g *Game) (active, active) {
	t.Helper()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	h := g.height()
	settled := wireCell{O: true, T: 3, Pi: 1}
	for _, c := range p.cells() {
		at := cell{h - 1, c.c}
		if _, ok := g.locked[at]; !ok {
			g.seqs[at] = publishCell(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := p.at(g.dropRowShared(p))
	if _, _, ok := g.footing(dest.cells()); !ok {
		t.Fatal("the landing has no footing")
	}
	return p, dest
}

// A gated lock asserts that no transform committed since its landing was
// decided. Here the transform touches no cell at all: the register alone turns
// the lock away.
func TestLockAssertsNoTransformSinceItsLanding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams)
	g.mu.Lock()
	defer g.mu.Unlock()
	p, dest := gatedLockLanding(t, ctx, g)
	if _, err := g.a.js.Publish(ctx, g.txnSubject(), []byte(`{"applied":0,"op":"shrink","by":1}`)); err != nil {
		t.Fatal(err)
	}
	if g.lockPiece(ctx, dest, 0) {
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
	if !g.lockPiece(ctx, p.at(g.dropRowShared(p)), 0) {
		t.Fatal("the lock, decided again, was dropped")
	}
	assertConverged(t, ctx, g)
}

// No lock is decided while a teammate's transform is folded in part.
func TestLockWaitsForATransformToArriveWhole(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams)
	g.mu.Lock()
	defer g.mu.Unlock()
	p, dest := gatedLockLanding(t, ctx, g)
	g.noteTransformBatch(true, "a-batch", false) // the register: the batch is open
	if !g.transformInPart() || g.lockPiece(ctx, dest, 0) {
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
	if !g.lockPiece(ctx, dest, 0) {
		t.Fatal("the lock was dropped on a whole view")
	}
	assertConverged(t, ctx, g)
}

// A raise of OUR OWN can commit while the pipeline settles ahead of a lock,
// whose sequences are then the raise's: lockPiece must look at the board again.
func TestLockNotMadeIntoTheStackOurOwnRaiseBroughtUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedTestGame(t, ctx, modeTeams)
	g.holes = 1
	g.mu.Lock()
	if _, placed, topped := g.spawn(ctx); !placed || topped {
		g.mu.Unlock()
		t.Fatalf("spawn: placed %v topped %v", placed, topped)
	}
	p := *g.piece
	dest := p.at(g.dropRowShared(p)) // on the floor, as the board stands
	g.garbageOwed = 2
	g.mu.Unlock()

	g.applyOwedGarbage(ctx) // two rows come up, into the landing

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.txnApplied != 2 {
		t.Fatalf("rows applied: %d, want 2 (the raise did not commit)", g.txnApplied)
	}
	if g.lockPiece(ctx, dest, 0) {
		t.Fatal("locked into the rows our own raise brought up")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	snap := streamCells(t, ctx, g)
	for _, c := range dest.cells() {
		if m := snap[c]; m.wc.O && !m.wc.G {
			t.Errorf("the landing's cell %v on the stream: %+v, want the raise's row as it was", c, m.wc)
		}
	}
	for _, c := range p.cells() {
		if m := snap[c]; !m.wc.A || m.wc.Pi != 0 {
			t.Errorf("our cell %v on the stream: %+v", c, m.wc)
		}
	}
}
