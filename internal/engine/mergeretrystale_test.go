package engine

import (
	"context"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// The merge-retry against a transform in its round trip: a step is made again only on the
// board it was decided on, and nothing goes over the stack.

// stepDownAfterATick waits for a gravity tick, the next being a full interval away, and returns
// the step a row down and its intent.
func stepDownAfterATick(t *testing.T, a *Engine) (pre, target game.Piece, cells map[game.CellPos]game.Cell, in *pieceIntent) {
	t.Helper()
	first := *a.Playfield().ActivePieceForPlayer(0)
	waitUntil(t, 5*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && *p != first
	}, "a gravity tick")
	a.mu.Lock()
	defer a.mu.Unlock()
	pre = *a.playfield.ActivePieceForPlayer(0)
	target = pre
	target.Row++
	rows := a.playfield.ProjectMove(affectedRowsUnion(&pre, &target), &target, 0)
	cells = diffCells(a.playfield.Rows, rows)
	return pre, target, cells, a.intentLocked(pre, target, cells, false)
}

// seatCellsNow counts seat's active cells on the stream, by anchor.
func seatCellsNow(t *testing.T, a *Engine, seat int) map[game.Piece]int {
	t.Helper()
	snap, _, _, _, err := a.fetchBoardSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[game.Piece]int{}
	for _, row := range snap.Rows {
		for _, c := range row.Cells {
			if c.Active && c.PlayerIdx == seat {
				out[game.Piece{Type: c.PieceType, Orientation: c.Orientation, Row: c.AnchorRow, Col: c.AnchorCol}]++
			}
		}
	}
	return out
}

// The stack rose into the step's cells: not merged through it, with an intent or without, and a
// vacate never empties a cell of the stack.
func TestStepNotMergedOverTheStack(t *testing.T) {
	const gameID = "crew-step-risen-stack"
	js, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	ctx := context.Background()
	pre, target, cells, in := stepDownAfterATick(t, a)

	// The stack, risen into the step's lowest cell.
	var risen game.CellPos
	for _, c := range target.Cells() {
		if c[0] >= risen.Row {
			risen = game.CellPos{Row: c[0], Col: c[1]}
		}
	}
	settled := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}
	data, _ := settled.Marshal()
	if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, risen.Row, risen.Col), data); err != nil {
		t.Fatal(err)
	}

	keys := orderedCellKeys(cells)
	_, mergedKeys, blocked, moved, ok := a.refetchAndMerge(ctx, keys, cells, nil, nil)
	if !ok || moved != nil || !blocked {
		t.Errorf("a write with no intent: ok %v moved %v blocked %v, want it blocked by the stack", ok, moved, blocked)
	}
	for _, k := range mergedKeys {
		if k == risen {
			t.Errorf("the merge writes through the settled cell %v", risen)
		}
	}
	vacate := map[game.CellPos]game.Cell{risen: {}}
	merged, _, blocked, _, ok := a.refetchAndMerge(ctx, []game.CellPos{risen}, vacate, nil, nil)
	if !ok || blocked || len(merged) != 0 {
		t.Errorf("a vacate of a cell the stack holds now: ok %v blocked %v, %d message(s), want it skipped", ok, blocked, len(merged))
	}

	committed, moved := a.publishMergeRetry(ctx, cells, nil, nil, false, in)
	if committed || moved == nil || moved.pos != risen {
		t.Errorf("the step: committed %v moved %+v, want it dropped at %v", committed, moved, risen)
	}
	snap, _, _, _, err := a.fetchBoardSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Rows[risen.Row].Cells[risen.Col]; got != settled {
		t.Errorf("the stack's cell %v on the stream: %+v", risen, got)
	}
	if got := seatCellsNow(t, a, 0); len(got) != 1 || got[pre] != 4 {
		t.Errorf("seat 0's active cells on the stream: %v, want the piece whole at %+v", got, pre)
	}
}

// A collapse carried the piece down in the step's round trip: made again, the step would put a
// second piece on the board.
func TestStepNotMergedBesideAPieceATransformMoved(t *testing.T) {
	const gameID = "crew-step-piece-moved"
	js, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	ctx := context.Background()
	pre, _, cells, in := stepDownAfterATick(t, a)

	// The piece two rows down: the new cells, then the vacates.
	carried := pre
	carried.Row += 2
	publishSeatCells(t, js, gameID, carried, 0)
	var left [][2]int
	for _, c := range pre.Cells() {
		kept := false
		for _, n := range carried.Cells() {
			kept = kept || n == c
		}
		if !kept {
			left = append(left, c)
		}
	}
	vacateCellsDirect(t, js, gameID, left)

	committed, moved := a.publishMergeRetry(ctx, cells, nil, nil, false, in)
	if committed || moved == nil {
		t.Errorf("the step: committed %v moved %+v, want it dropped", committed, moved)
	}
	if got := seatCellsNow(t, a, 0); len(got) != 1 || got[carried] != 4 {
		t.Errorf("seat 0's active cells on the stream: %v, want the piece whole where the collapse left it, %+v", got, carried)
	}
}

// The stack rises into the step's cell between its computation and its batch being built: the
// batch must expect the sequences of the board it was computed on.
func TestStepExpectsTheBoardItWasComputedOn(t *testing.T) {
	const gameID = "crew-step-decided-seqs"
	js, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	ctx := context.Background()
	pre, target, cells, in := stepDownAfterATick(t, a)

	var risen game.CellPos
	for _, c := range target.Cells() {
		if c[0] >= risen.Row {
			risen = game.CellPos{Row: c[0], Col: c[1]}
		}
	}
	a.mu.Lock()
	seqs := a.decidedSeqsLocked(cells)
	a.mu.Unlock()
	if seqs[risen] != in.seqs[risen] {
		t.Fatalf("the cell %v was not taken at the sequence of the computation: %d, %d", risen, seqs[risen], in.seqs[risen])
	}
	seqs = in.seqs // of the hold the step was computed in
	settled := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}
	data, _ := settled.Marshal()
	if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, risen.Row, risen.Col), data); err != nil {
		t.Fatal(err)
	}
	// The replica has it: a batch built now would read the new sequence.
	waitUntil(t, 2*time.Second, func() bool { return a.Playfield().Rows[risen.Row].Cells[risen.Col] == settled }, "the replica to take the risen cell in")

	keys := orderedCellKeys(cells)
	a.mu.Lock()
	now := a.playfield.CellLastSeq(risen.Row, risen.Col)
	ups := a.buildStepUpdates(keys, cells, seqs, false)
	a.mu.Unlock()
	for i, k := range keys {
		if k == risen && (ups[i].ExpectLastSeq != seqs[risen] || ups[i].ExpectLastSeq == now) {
			t.Errorf("a pipelined step expects %d for the cell the stack rose into, want the sequence it was computed on, %d (the replica is at %d)", ups[i].ExpectLastSeq, seqs[risen], now)
		}
	}
	if a.publishProjectedCells(ctx, cells, seqs, nil, nil, false) {
		t.Error("a player's step committed on the board it was not computed on")
	}
	snap, _, _, _, err := a.fetchBoardSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Rows[risen.Row].Cells[risen.Col]; got != settled {
		t.Errorf("the stack's cell %v on the stream: %+v", risen, got)
	}
	if got := seatCellsNow(t, a, 0); len(got) != 1 || got[pre] != 4 {
		t.Errorf("seat 0's active cells on the stream: %v, want the piece whole at %+v", got, pre)
	}
}
