package main

import (
	"context"
	"testing"
	"time"
)

// sharedLockTestGame is pipelineTestGame's game on the crew's board of two
// seats: the board a lock's footing is for.
func sharedLockTestGame(t *testing.T, ctx context.Context) *Game {
	t.Helper()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.mode, g.playerCount, g.seatsOnPF, g.extra = modeCooperative, 2, 2, minExtraColumns
	g.w, g.h = sharedWidth(2, minExtraColumns), sharedHeight(2, 0)
	g.spawnC = g.spawnColumn(nil)
	return g
}

// peerWrite writes one cell straight to the stream — a crewmate's write, as
// far as the game under test is concerned — and folds nothing.
func peerWrite(t *testing.T, ctx context.Context, g *Game, at cell, wc *wireCell) uint64 {
	t.Helper()
	seq, _, err := g.a.casRequest(ctx, g.cellSubject(at), payloadBytes(wc), nil)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

// A lock whose footing a crewmate's clear took is dropped: the cells it
// writes are as empty as they were, and the piece would settle in the air.
// It stays active, for a landing on the board as it is now.
func TestLockDroppedWhenItsFootingWent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedLockTestGame(t, ctx)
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
			g.seqs[at] = peerWrite(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	if dest.row >= h-2 {
		t.Fatalf("the landing %+v does not stand on the stack", dest)
	}
	// A crewmate's clear takes the four rows, behind our back: the cells
	// under the landing are emptied on the stream, the landing's own cells
	// untouched.
	for r := h - 4; r < h; r++ {
		for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
			peerWrite(t, ctx, g, cell{r, c.c}, nil)
		}
	}
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked in the air over rows a clear had taken")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for at, m := range snap {
		if m.wc.O {
			t.Errorf("a settled cell at %v: %+v", at, m.wc)
		}
	}
	// On the board as it is now, the piece lands on the floor.
	dest = active{p.pt, p.orient, g.dropRowShared(p), p.col}
	if !g.lockPiece(ctx, dest) {
		t.Fatal("the lock on the board as it is was dropped")
	}
	assertConverged(t, ctx, g)
}

// The footing rides the lock as it is: the cell under the landing keeps its
// content, and the board converges.
func TestLockKeepsItsFooting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedLockTestGame(t, ctx)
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
			g.seqs[at] = peerWrite(t, ctx, g, at, &settled)
			g.locked[at] = settled
		}
	}
	dest := active{p.pt, p.orient, g.dropRowShared(p), p.col}
	at, wc, ok := g.footing(pieceCells(dest.pt, dest.orient, dest.row, dest.col))
	if !ok || wc != settled {
		t.Fatalf("footing: %v %+v %v", at, wc, ok)
	}
	if !g.lockPiece(ctx, dest) {
		t.Fatal("the lock was dropped")
	}
	if g.locked[at] != settled {
		t.Errorf("the footing changed: %+v", g.locked[at])
	}
	assertConverged(t, ctx, g)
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
	g := sharedLockTestGame(t, ctx)
	g.mode, g.playerCount, g.teamCount, g.team, g.teamSlot = modeTeams, 4, 2, 0, 0
	g.teamScores, g.teamLines = make([]int, 2), make([]int, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.height()
	settled := wireCell{O: true, T: 1}
	for c := 0; c < g.w; c++ {
		at := cell{h - 1, c}
		g.seqs[at] = peerWrite(t, ctx, g, at, &settled)
		g.locked[at] = settled
	}
	// The teammate's O, settled on the row since our view of the board: its
	// landing's cells, and the footing under it written again as it is.
	theirs := wireCell{O: true, T: 4, Pi: 1}
	dest := [4]cell{{h - 3, 1}, {h - 3, 2}, {h - 2, 1}, {h - 2, 2}}
	for _, at := range dest {
		peerWrite(t, ctx, g, at, &theirs)
	}
	peerWrite(t, ctx, g, cell{h - 1, 1}, &settled)

	g.clearRows(ctx, []int{h - 1}, 0)

	if g.lines != 1 {
		t.Fatalf("lines %d, want the row cleared", g.lines)
	}
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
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
// and it is the landing's own cells that turn the lock away: they carry the
// sequences we hold. A lock with no expectation on them was written through
// the risen stack.
func TestLockDroppedWhenTheStackRoseIntoItsLanding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := sharedLockTestGame(t, ctx)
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
				g.seqs[at] = peerWrite(t, ctx, g, at, &settled)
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
			peerWrite(t, ctx, g, c, &settled)
		}
	}
	if g.lockPiece(ctx, dest) {
		t.Fatal("locked through the stack that rose into the landing")
	}
	if g.piece == nil || *g.piece != p {
		t.Errorf("our piece: %+v, want it standing at %+v", g.piece, p)
	}
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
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

// teamLockTestGame is sharedLockTestGame's game on a team's board: a board
// behind the gate.
func teamLockTestGame(t *testing.T, ctx context.Context) *Game {
	t.Helper()
	g := sharedLockTestGame(t, ctx)
	g.mode, g.playerCount, g.teamCount, g.team, g.teamSlot = modeTeams, 4, 2, 0, 0
	g.teamScores, g.teamLines = make([]int, 2), make([]int, 2)
	return g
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
			g.seqs[at] = peerWrite(t, ctx, g, at, &settled)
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
	g := teamLockTestGame(t, ctx)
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
	g := teamLockTestGame(t, ctx)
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
// the rows that had just come up.
func TestLockNotMadeIntoTheStackOurOwnRaiseBroughtUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := teamLockTestGame(t, ctx)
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
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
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
