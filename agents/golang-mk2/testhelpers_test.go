package main

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
)

// sharedTestGame is pipelineTestGame on a board (the crew's, or team 0's) of two
// seats. It has no consumers: a test publishes and folds its peers' cells
// itself.
func sharedTestGame(t *testing.T, ctx context.Context, mode int) *Game {
	t.Helper()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	a := g.a
	a.listings, a.invites, a.streams, a.stopCh = map[string]obj{}, map[string]obj{}, map[string]jetstream.Stream{}, make(chan struct{})
	g.mode, g.seatsOnPF, g.extra = mode, 2, minExtraColumns
	if mode == modeTeams {
		g.playerCount, g.teamCount = 4, 2
		g.teamScores, g.teamLines = make([]int, 2), make([]int, 2)
	}
	g.w, g.h = sharedWidth(2, minExtraColumns), sharedHeight(2, 0)
	g.spawnC = g.spawnColumn(nil)
	return g
}

// publishCell writes one cell straight to the stream, as a peer would, and
// returns its sequence.
func publishCell(t *testing.T, ctx context.Context, g *Game, at cell, wc *wireCell) uint64 {
	t.Helper()
	ack, err := g.a.js.Publish(ctx, g.cellSubject(at), payloadBytes(wc))
	if err != nil {
		t.Fatal(err)
	}
	g.noteStreamSeq(ack.Sequence)
	return ack.Sequence
}

// foldPeerPiece publishes seat pi's falling piece and folds it; returns the
// cells' sequences. Caller holds g.mu.
func foldPeerPiece(t *testing.T, ctx context.Context, g *Game, pi int, p active) map[cell]uint64 {
	t.Helper()
	seqs := map[cell]uint64{}
	for _, c := range p.cells() {
		wc := &wireCell{T: p.pt, A: true, R: p.orient, Ar: p.row, Ac: p.col, Pi: pi}
		seq := publishCell(t, ctx, g, c, wc)
		g.foldCell(c, *wc, seq)
		seqs[c] = seq
	}
	return seqs
}

// streamCells is the board as the stream has it.
func streamCells(t *testing.T, ctx context.Context, g *Game) map[cell]boardMsg {
	t.Helper()
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}
