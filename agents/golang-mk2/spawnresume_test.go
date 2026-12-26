package main

import (
	"context"
	"testing"
)

// A live piece handed to us between cycles is resumed: a spawn over it would
// orphan its cells.
func TestSpawnResumesAdoptedPiece(t *testing.T) {
	adopted := active{pt: 1, orient: 0, row: 5, col: 4}
	p := adopted
	g := &Game{piece: &p}

	spawnT, placed, topped := g.spawn(context.Background())

	if !placed || topped {
		t.Fatalf("spawn with an adopted piece: placed=%v topped=%v, want placed=true topped=false", placed, topped)
	}
	if spawnT.IsZero() {
		t.Error("spawn should return a usable spawn time for the resumed piece")
	}
	if g.piece == nil || *g.piece != adopted {
		t.Errorf("spawn must not replace the adopted piece: got %+v, want %+v", g.piece, adopted)
	}
}
