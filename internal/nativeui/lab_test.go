package nativeui

import (
	"testing"

	"jetris/internal/engine"
	"jetris/internal/game"
)

// The default is Optimistic async, and both settings reach the engine every
// frame.
func TestLabSwitch(t *testing.T) {
	a := newTestApp()
	if !a.labAsync() {
		t.Fatal("a new App must start on Optimistic async")
	}
	if publishModeOf(true) != engine.PublishOptimistic || publishModeOf(false) != engine.PublishSync {
		t.Fatal("publishModeOf: async must be optimistic, sync sync")
	}
	enterGame(a, queuedEngine(), seatAlice)
	renderOnce(t, a)
	if got := a.eng.PublishMode(); got != engine.PublishOptimistic {
		t.Fatalf("async: the engine publishes %v, want optimistic", got)
	}
	if got := a.eng.InflightLimit(); got != labInflight {
		t.Fatalf("async: %d in flight, want %d", got, labInflight)
	}
	a.labEnum.Value = labSync
	renderOnce(t, a)
	if got := a.eng.PublishMode(); got != engine.PublishSync {
		t.Fatalf("sync: the engine publishes %v, want sync", got)
	}
}

func TestGameScreenLabModes(t *testing.T) {
	for _, v := range []string{labSync, labAsync} {
		a := newTestApp()
		enterGame(a, queuedEngine(), seatAlice)
		a.eng.SeedActivePiece(game.Piece{Type: game.PieceL, Row: 2, Col: 3})
		a.eng.MoveLeft()
		a.eng.MoveDown()
		a.labEnum.Value = v
		renderOnce(t, a)
		if got, want := a.eng.PublishMode(), publishModeOf(v == labAsync); got != want {
			t.Fatalf("%s: engine publish mode %v, want %v", v, got, want)
		}
	}
}

// The piece is drawn where it is steered, moved and not duplicated, with the
// acks' outline only when that is elsewhere.
func TestOptimisticBoard(t *testing.T) {
	eng := queuedEngine()
	p := game.Piece{Type: game.PieceT, Row: 3, Col: 4}
	eng.SeedActivePiece(p)
	count := func(snap engine.BoardSnapshot, cells [][2]int) int {
		n := 0
		for _, rc := range cells {
			if c := snap.Rows[rc[0]].Cells[rc[1]]; c.Active && c.PlayerIdx == 0 {
				n++
			}
		}
		return n
	}

	snap, steered, outline := optimisticBoard(eng, eng.Snapshot(), 0)
	if outline != nil || len(steered) != 4 || count(snap, p.Cells()) != 4 {
		t.Fatalf("idle: grey outline %v, white outline %v, piece cells %d; want no grey, white on the piece where it is", outline, steered, count(snap, p.Cells()))
	}

	eng.MoveLeft()
	left := p
	left.Col--
	snap, steered, outline = optimisticBoard(eng, eng.Snapshot(), 0)
	if count(snap, left.Cells()) != 4 {
		t.Fatalf("the piece was not drawn at the intent %+v", left)
	}
	for _, rc := range left.Cells() {
		if !steered[rc] {
			t.Fatalf("white outline %v misses the steered cell %v", steered, rc)
		}
	}
	if len(outline) != 4 {
		t.Fatalf("grey outline = %v, want the acked piece's 4 cells", outline)
	}
	for _, rc := range p.Cells() {
		if !outline[rc] {
			t.Fatalf("outline %v misses the acked cell %v", outline, rc)
		}
	}
	total := 0
	for _, row := range snap.Rows {
		for _, c := range row.Cells {
			if c.Active && c.PlayerIdx == 0 {
				total++
			}
		}
	}
	if total != 4 {
		t.Fatalf("%d active cells of ours on the drawn board, want 4 (moved, not duplicated)", total)
	}
}

// A queued hard drop shows the piece already locked where it will land.
func TestOptimisticBoardPendingDrop(t *testing.T) {
	eng := queuedEngine()
	p := game.Piece{Type: game.PieceT, Row: 3, Col: 4}
	eng.SeedActivePiece(p)
	eng.MoveLeft()
	eng.HardDrop()
	dest, ok := eng.PendingDrop()
	if !ok {
		t.Fatal("no pending drop")
	}
	snap, steered, outline := optimisticBoard(eng, eng.Snapshot(), 0)
	for _, rc := range dest.Cells() {
		if c := snap.Rows[rc[0]].Cells[rc[1]]; !c.Occupied || c.Active || c.PieceType != p.Type {
			t.Fatalf("landing cell %v = %+v, want a locked cell of the piece", rc, c)
		}
		if !steered[rc] {
			t.Fatalf("white outline %v misses the landing cell %v", steered, rc)
		}
	}
	for _, row := range snap.Rows {
		for _, c := range row.Cells {
			if c.Active && c.PlayerIdx == 0 {
				t.Fatal("an active cell of ours left on the board while the piece is shown dropped")
			}
		}
	}
	if len(outline) != 4 {
		t.Fatalf("outline = %v, want the acked piece's 4 cells", outline)
	}
}
