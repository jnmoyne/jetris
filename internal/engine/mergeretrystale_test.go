package engine

import (
	"context"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// The merge-retry against a transform in its round trip: a step of the piece
// that lost its CAS is made again only on the board it was decided on, and
// nothing the merge-retry publishes goes over the stack.

// stepDownAfterATick waits for a gravity tick — the next one is a full
// interval away — and returns the piece, the piece a row down, and the
// step's batch with its intent, as attemptMoveCoop computes them.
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

// seatCellsNow is seat's active cells on the stream, by anchor.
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

// TestStepNotMergedOverTheStack: the stack came up into the cells a gravity
// step was going to — a teammate's raise, in the step's round trip. The step
// is not merged through it, with its intent (the piece's own step) or
// without (any other write: a spawn, a repair); and a cell of the stack is
// never vacated by a batch that meant to empty what was there before.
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
	_, _, mergedKeys, blocked, moved, ok := a.refetchAndMerge(ctx, keys, cells, nil, nil)
	if !ok || moved != nil || !blocked {
		t.Errorf("a write with no intent: ok %v moved %v blocked %v, want it blocked by the stack", ok, moved, blocked)
	}
	for _, k := range mergedKeys {
		if k == risen {
			t.Errorf("the merge writes through the settled cell %v", risen)
		}
	}
	vacate := map[game.CellPos]game.Cell{risen: {}}
	merged, _, _, blocked, _, ok := a.refetchAndMerge(ctx, []game.CellPos{risen}, vacate, nil, nil)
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

// TestStepNotMergedBesideAPieceATransformMoved: a crewmate's collapse carried
// the piece down with the stack in a gravity step's round trip. The step,
// computed from where the piece was, is not made again there: it would put
// a second piece on the wire a row under the old one, beside the piece the
// collapse moved.
func TestStepNotMergedBesideAPieceATransformMoved(t *testing.T) {
	const gameID = "crew-step-piece-moved"
	js, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	ctx := context.Background()
	pre, _, cells, in := stepDownAfterATick(t, a)

	// The collapse: the piece two rows down — where it goes, then what it leaves.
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

// TestStepExpectsTheBoardItWasComputedOn: the replica is let go between a
// step's computation and its batch being built, and the consumer applied a
// crewmate's write in that gap — the stack, risen into the cell the step is
// going to. Built then, the batch read the cell's new sequence off the
// replica: fresh, it matched, and the step committed through the stack. The
// batch expects the sequences of the board the step was computed on, so the
// step is turned away — a player's move dropped, a pipelined step's batch
// carrying the sequence of then.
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
	seqs = in.seqs // the sequences of the hold the step was computed in
	settled := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}
	data, _ := settled.Marshal()
	if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, risen.Row, risen.Col), data); err != nil {
		t.Fatal(err)
	}
	// The replica has it: a batch built now reads the cell's new sequence.
	waitUntil(t, 2*time.Second, func() bool { return a.Playfield().Rows[risen.Row].Cells[risen.Col] == settled }, "the replica to take the risen cell in")

	keys := orderedCellKeys(cells)
	a.mu.Lock()
	now := a.playfield.CellLastSeq(risen.Row, risen.Col)
	ups, err := a.buildStepUpdates(keys, cells, seqs, false)
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for i, k := range keys {
		if k == risen && (ups[i].ExpectLastSeq != seqs[risen] || ups[i].ExpectLastSeq == now) {
			t.Errorf("a pipelined step expects %d for the cell the stack rose into, want the sequence it was computed on, %d (the replica is at %d)", ups[i].ExpectLastSeq, seqs[risen], now)
		}
	}
	if a.publishProjectedCellsFlash(ctx, cells, seqs, nil, nil, false) {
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
