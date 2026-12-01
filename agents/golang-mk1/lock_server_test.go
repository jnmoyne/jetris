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
