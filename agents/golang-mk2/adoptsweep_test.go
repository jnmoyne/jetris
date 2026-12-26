package main

import (
	"context"
	"testing"
	"time"
)

// crewSeatGame is a crew game's seat 1 with no server.
func crewSeatGame() *Game {
	g := newGame(&Agent{name: "me"}, "g", 1)
	g.mode, g.w, g.h = modeCooperative, 14, 24
	return g
}

// foldPiece folds p's cells, or the given ones of them, as ours.
func foldPiece(g *Game, seq *uint64, p active, cells ...cell) {
	if len(cells) == 0 {
		cs := p.cells()
		cells = cs[:]
	}
	for _, c := range cells {
		*seq++
		g.foldCell(c, wireCell{T: p.pt, A: true, R: p.orient, Ar: p.row, Ac: p.col, Pi: g.idx}, *seq)
	}
}

// A piece a crewmate's transform moved is adopted once the stream holds all
// four cells there (from a part, a stray copy could orphan the live piece), and
// never with batches of ours in flight.
func TestAdoptOwnPieceWholeOnly(t *testing.T) {
	g := crewSeatGame()
	var seq uint64
	a := active{pt: 2, orient: 0, row: 5, col: 4}
	foldPiece(g, &seq, a)
	if g.piece == nil || *g.piece != a {
		t.Fatalf("our piece off the stream: %+v, want %+v", g.piece, a)
	}

	// Three cells of another anchor: not adopted, and all strays.
	b := active{pt: 2, orient: 0, row: 8, col: 4}
	bc := b.cells()
	foldPiece(g, &seq, b, bc[:3]...)
	if *g.piece != a {
		t.Fatalf("adopted a piece in part: %+v", g.piece)
	}
	if strays := g.strayOwnCells(); len(strays) != 3 {
		t.Fatalf("strays with a piece in part on the stream: %v, want its three cells", strays)
	}

	// The fourth: the piece is whole, and the old anchor's cells are strays.
	foldPiece(g, &seq, b, bc[3])
	if *g.piece != b {
		t.Fatalf("a whole piece at a new anchor not adopted: %+v, want %+v", g.piece, b)
	}
	strays := g.strayOwnCells()
	ac := a.cells()
	if len(strays) != 4 {
		t.Fatalf("strays after the adoption: %v, want the old anchor's four cells %v", strays, ac)
	}
	for _, c := range ac {
		found := false
		for _, s := range strays {
			found = found || s == c
		}
		if !found {
			t.Fatalf("old cell %v is not a stray: %v", c, strays)
		}
	}

	// An echo catching up to our projection.
	g.inflight = 1
	c := active{pt: 2, orient: 0, row: 11, col: 4}
	foldPiece(g, &seq, c)
	if *g.piece != b {
		t.Fatalf("adopted with a batch in flight: %+v", g.piece)
	}
}

// A write of the piece vacates its old cells AND every stray, in the one batch.
func TestMoveBatchSweepsStrays(t *testing.T) {
	g := crewSeatGame()
	var seq uint64
	a := active{pt: 2, orient: 0, row: 5, col: 4}
	b := active{pt: 2, orient: 0, row: 8, col: 4}
	foldPiece(g, &seq, a)
	foldPiece(g, &seq, b)
	if *g.piece != b {
		t.Fatalf("our piece: %+v, want %+v", g.piece, b)
	}

	to := b
	to.col--
	cells, old := g.rewrite(to.cells(), pieceCell(to, g.idx))
	vacated := map[cell]bool{}
	written := map[cell]bool{}
	for _, u := range cells {
		if u.c == nil {
			vacated[u.at] = true
		} else if u.c.A && u.c.Ar == to.row && u.c.Ac == to.col {
			written[u.at] = true
		}
	}
	for _, c := range to.cells() {
		if !written[c] {
			t.Fatalf("the move does not write %v", c)
		}
	}
	newSet := cellSet(to.cells())
	for _, c := range b.cells() {
		if !newSet[c] && !vacated[c] {
			t.Fatalf("the move leaves the piece's old cell %v", c)
		}
	}
	for _, c := range a.cells() {
		if !vacated[c] {
			t.Fatalf("the move leaves the stray %v", c)
		}
	}
	if len(old) != 8 {
		t.Fatalf("the cells the move leaves (what flashes if it is lost): %d, want the piece's four and the four strays", len(old))
	}
}

// Twice in a batch, the stray's cell could never commit.
func TestSpawnOverAnOwnStray(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.mu.Lock()
	defer g.mu.Unlock()
	want := active{g.pieceAt(0), 0, spawnRow, g.spawnC}
	stray := pieceCell(want.at(spawnRow-1), g.idx)
	if err := g.publishBatch(ctx, []cellUpd{{at: want.cells()[0], c: stray}}, true); err != nil {
		t.Fatal(err)
	}
	if _, placed, topped := g.spawn(ctx); !placed || topped || g.piece == nil || *g.piece != want {
		t.Fatalf("spawn: placed %v topped %v piece %+v, want %+v", placed, topped, g.piece, want)
	}
	assertConverged(t, ctx, g)
}

// Out of a team's game, nothing of ours stays on its board, strays included.
func TestVacateTakesTheStraysToo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.mode, g.teamScores, g.teamLines = modeTeams, make([]int, 2), make([]int, 2)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, placed, _ := g.spawn(ctx); !placed {
		t.Fatal("no spawn")
	}
	if err := g.publishBatch(ctx, []cellUpd{{at: cell{10, 0}, c: pieceCell(active{0, 0, 10, 0}, g.idx)}}, true); err != nil {
		t.Fatal(err)
	}
	g.vacateOwnPiece(ctx)
	assertConverged(t, ctx, g)
}
