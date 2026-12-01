package engine

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// vacateCoopRows empties the given rows of the crew's board on the stream,
// a cell at a time: what a crewmate's clear of them leaves, as far as the
// cells under a landing go.
func vacateCoopRows(t *testing.T, e *Engine, gameID string, rows []int, width int) {
	t.Helper()
	empty, _ := game.Cell{}.Marshal()
	for _, r := range rows {
		for c := 0; c < width; c++ {
			if _, err := e.js.Publish(context.Background(), config.CoopCellSubject(gameID, r, c), empty); err != nil {
				t.Error(err)
			}
		}
	}
}

// stackUnder fills the columns lo..hi of the board's four bottom rows and
// waits for the engine's replica to hold them.
func stackUnder(t *testing.T, e *Engine, gameID string, lo, hi int) []int {
	t.Helper()
	pf := e.Playfield()
	rows := []int{pf.Height - 4, pf.Height - 3, pf.Height - 2, pf.Height - 1}
	cells := make([]game.Cell, pf.Width)
	for c := lo; c <= hi; c++ {
		cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}
	}
	for _, r := range rows {
		publishCoopRowCells(t, e.js, gameID, r, cells)
	}
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, r := range rows {
			for _, c := range e.Playfield().Rows[r].Cells {
				if c.Occupied {
					n++
				}
			}
		}
		return n == 4*(hi-lo+1)
	}, "the stack to apply")
	return rows
}

// settledRows is the rows the board holds settled cells in.
func settledRows(pf *game.Playfield) map[int]int {
	out := map[int]int{}
	for r, row := range pf.Rows {
		for _, c := range row.Cells {
			if c.Occupied && !c.Active {
				out[r]++
			}
		}
	}
	return out
}

// TestHardDropFollowsAClearUnderIt: a hard drop whose landing was decided on
// a stack a crewmate's clear then took — between the decision and the
// publish — does not settle the piece in the air over where the stack was.
// The cells the lock writes are as empty after the clear as before it, so
// nothing about them turns the lock away: its footing does (the settled
// cell under the landing, asserted with the batch), and the drop is made
// again on the board as it is — the piece goes on down to the floor.
func TestHardDropFollowsAClearUnderIt(t *testing.T) {
	const gameID = "crew-lock-footing"
	_, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	pf := a.Playfield()
	bottom := pf.Height - 1
	waitUntil(t, 5*time.Second, func() bool { return a.Playfield().ActivePieceForPlayer(0) != nil }, "a's piece")
	rows := stackUnder(t, a, gameID, 0, pf.Width/2)
	idx0 := a.PieceIdx()

	var once sync.Once
	a.testHookBeforeLockPublish = func() {
		once.Do(func() { vacateCoopRows(t, a, gameID, rows, pf.Width) })
	}
	a.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return a.PieceIdx() > idx0 }, "a's piece to lock")
	waitUntil(t, 3*time.Second, func() bool {
		got := settledRows(a.Playfield())
		n := 0
		for _, k := range got {
			n += k
		}
		return n == 4
	}, "the board to hold the piece alone")
	for r := range settledRows(a.Playfield()) {
		if r < bottom-1 {
			t.Errorf("a settled cell in row %d: the piece locked in the air (the floor is row %d)", r, bottom)
		}
	}
}

// TestLockDelayFollowsAClearUnderIt: the same for the lock the lock delay
// makes where the piece rests — the rows it rests on taken between the
// decision and the publish: nothing is written, the piece is still the
// player's, and gravity takes it down to the floor.
func TestLockDelayFollowsAClearUnderIt(t *testing.T) {
	const gameID = "crew-lock-footing-delay"
	_, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	pf := a.Playfield()
	bottom := pf.Height - 1
	waitUntil(t, 5*time.Second, func() bool { return a.Playfield().ActivePieceForPlayer(0) != nil }, "a's piece")
	rows := stackUnder(t, a, gameID, 0, pf.Width/2)
	idx0 := a.PieceIdx()

	var once sync.Once
	fired := make(chan struct{})
	a.testHookBeforeLockPublish = func() {
		once.Do(func() {
			vacateCoopRows(t, a, gameID, rows, pf.Width)
			close(fired)
		})
	}
	// Down onto the stack, a row at a time: the lock delay arms there.
	waitUntil(t, 10*time.Second, func() bool {
		select {
		case <-fired:
			return true
		default:
		}
		a.MoveDown()
		return false
	}, "the lock delay's lock on the stack")
	waitUntil(t, 20*time.Second, func() bool { return a.PieceIdx() > idx0 }, "a's piece to lock")
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, k := range settledRows(a.Playfield()) {
			n += k
		}
		return n == 4
	}, "the board to hold the piece alone")
	for r := range settledRows(a.Playfield()) {
		if r < bottom-1 {
			t.Errorf("a settled cell in row %d: the piece locked in the air (the floor is row %d)", r, bottom)
		}
	}
}

// TestHardDropNotMergedIntoARisenStack: a teammate applies a garbage raise
// between a hard drop's landing being decided and its lock being published.
// The stack comes up into the landing, so the lock loses its CAS — and the
// cells under the landing are alike (one piece's cells, garbage on garbage),
// so the footing reads exactly as it did: the cell that rose into its place
// is its image, and the raise, which writes only what changes, never wrote
// it. A retry that judged the footing by its content merged the lock onto
// the board that was there, through the stack that had risen. The retry
// looks at the landing: a settled cell in it turns the lock away, and the
// drop is made again on the risen board.
func TestHardDropNotMergedIntoARisenStack(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p0, p1 := engines[0], engines[1]
	pf := p0.Playfield()
	bottom := pf.Height - 1
	// Two rows of like cells under p0's landing, clear of p1's columns.
	dest := game.HardDropDestinationCoop(*pf.ActivePieceForPlayer(0), pf, 0)
	cells := make([]game.Cell, pf.Width)
	stack := 0
	for _, c := range dest.Cells() {
		if cells[c[1]] == (game.Cell{}) {
			cells[c[1]] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
			stack += 2
		}
	}
	publishTeamRowCells(t, js, gameID, 0, bottom-1, cells)
	publishTeamRowCells(t, js, gameID, 0, bottom, cells)
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, k := range settledRows(p0.Playfield()) {
			n += k
		}
		return n == stack
	}, "the stack to apply")
	idx0 := p0.PieceIdx()

	var once sync.Once
	p0.testHookBeforeLockPublish = func() {
		once.Do(func() {
			// The raise is the teammate's to apply: p0's own writes wait here.
			payload, _ := json.Marshal(GarbageRegister{Total: 1, By: 2})
			if _, err := js.Publish(context.Background(), config.TeamGarbageSubject(gameID, 0), payload); err != nil {
				t.Error(err)
			}
			waitUntil(t, 5*time.Second, func() bool { return p1.Playfield().AdversarialRowCount() == 1 }, "the teammate's raise")
		})
	}
	p0.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return p0.PieceIdx() > idx0 }, "p0's piece to lock")
	time.Sleep(300 * time.Millisecond)

	snap, _, _, _, err := p0.fetchBoardSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	kept, piece := 0, 0
	for _, row := range snap.Rows {
		for _, c := range row.Cells {
			switch {
			case !c.Occupied || c.Active || c.Adversarial:
			case c.PieceType == game.PieceL:
				kept++
			default:
				piece++
			}
		}
	}
	if kept != stack || piece != 4 {
		t.Errorf("the stream holds %d of the stack's %d cells and %d of the piece's 4: the lock was written through the risen stack", kept, stack, piece)
	}
	if n := snap.AdversarialRowCount(); n != 1 {
		t.Errorf("%d garbage rows on the board, want 1", n)
	}
}

// TestLockNotMadeBesideAPieceAClearMoved: a piece tucked under an overhang
// that is the image of its footing, and a crewmate's clear of two rows under
// it. The collapse carries the piece down with the stack — and brings the
// overhang down into the footing's cell, which therefore reads as it did
// and was never written: the footing says nothing moved. A lock made again
// on that word settled a copy of the piece where it had been decided, and
// left the piece itself falling two rows down. The retry looks at the piece:
// its cells are not where the lock was decided, and the lock is not made.
func TestLockNotMadeBesideAPieceAClearMoved(t *testing.T) {
	const gameID = "crew-lock-piece-moved"
	js, es := startCrewGame(t, gameID, 2, 1, 4)
	a := es[0]
	pf := a.Playfield()
	bottom := pf.Height - 1
	ctx := context.Background()
	// Two rows a cell short of full, under the piece.
	settled := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}
	row := make([]game.Cell, pf.Width)
	for c := 0; c < pf.Width-1; c++ {
		row[c] = settled
	}
	publishCoopRowCells(t, js, gameID, bottom-1, row)
	publishCoopRowCells(t, js, gameID, bottom, row)
	waitUntil(t, 3*time.Second, func() bool { return a.Playfield().Rows[bottom].Cells[0].Occupied }, "the stack to apply")
	idx0 := a.PieceIdx()

	var once sync.Once
	a.testHookBeforeLockPublish = func() {
		once.Do(func() {
			// The crewmate completes both rows and collapses them: the
			// collapse as any peer publishes it, the cells it changes.
			last := make([]game.Cell, pf.Width)
			last[pf.Width-1] = settled
			publishCoopRowCells(t, js, gameID, bottom-1, last)
			publishCoopRowCells(t, js, gameID, bottom, last)
			snap, _, _, _, err := a.fetchBoardSnapshot(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			rows := game.CompletedRows(snap)
			if len(rows) != 2 {
				t.Errorf("completed rows %v, want two", rows)
				return
			}
			diff := changedCells(snap.Rows, snap.ProjectClearRows(rows, true), 0, snap.Height)
			var batch []natspkg.CellUpdate
			for _, k := range orderedCellKeys(diff) {
				data, _ := diff[k].Marshal()
				batch = append(batch, natspkg.CellUpdate{Subject: config.CoopCellSubject(gameID, k.Row, k.Col), Payload: data})
			}
			if _, err := natspkg.PublishCellsAtomicallyNoCAS(ctx, js, batch); err != nil {
				t.Error(err)
			}
		})
	}

	// Down onto the stack, then the overhang over the footing's column —
	// the footing's image, two rows above it, beside the piece.
	var dest game.Piece
	waitUntil(t, 10*time.Second, func() bool {
		cur := a.Playfield()
		p := cur.ActivePieceForPlayer(0)
		if p == nil {
			return false
		}
		dest = game.HardDropDestinationCoop(*p, cur, 0)
		if *p == dest {
			return true
		}
		a.MoveDown()
		return false
	}, "the piece to rest on the stack")
	a.mu.Lock()
	foot := a.lockFootingLocked(dest)
	a.mu.Unlock()
	if foot == nil {
		t.Fatal("the landing has no footing")
	}
	over := game.CellPos{Row: foot.pos.Row - 2, Col: foot.pos.Col}
	for _, c := range dest.Cells() {
		if c[0] == over.Row && c[1] == over.Col {
			t.Fatalf("the cell over the footing's column, %v, is the piece's own", over)
		}
	}
	data, _ := foot.cell.Marshal()
	if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, over.Row, over.Col), data); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool { return a.Playfield().Rows[over.Row].Cells[over.Col].Occupied }, "the overhang to apply")
	a.HardDrop()

	waitUntil(t, 20*time.Second, func() bool { return a.PieceIdx() > idx0 }, "a's piece to lock")
	time.Sleep(300 * time.Millisecond)
	snap, _, _, _, err := a.fetchBoardSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mine, strays := 0, map[[2]int]int{}
	for r, row := range snap.Rows {
		for _, c := range row.Cells {
			if c.PlayerIdx != 0 || (!c.Occupied && !c.Active) {
				continue
			}
			if c.Active {
				strays[[2]int{c.AnchorRow, c.AnchorCol}]++
				continue
			}
			mine++
			if r < bottom-1 {
				t.Errorf("a settled cell of the piece in row %d: a copy of it locked where the lock was decided (the floor is row %d)", r, bottom)
			}
		}
	}
	if mine != 4 {
		t.Errorf("%d settled cells of seat 0 on the stream, want the piece's 4", mine)
	}
	if len(strays) > 1 {
		t.Errorf("seat 0 has active cells of %d pieces on the stream: %v", len(strays), strays)
	}
}

// TestHardDropNotMadePastARisenStack: a raise that changes none of the cells
// a lock names. Under the landing the stack is a cell, a hole, a cell — the
// two cells alike — and a teammate raises it two rows in the drop's round
// trip: what comes up into the landing's rows is the hole, and what comes
// into the footing's place is the footing's image, so every cell the lock
// writes or rewrites reads, and is sequenced, exactly as it was decided.
// The lock committed where it was decided: standing on the stack, clear of
// it, and under the cell that had risen into the piece's way down. On a
// board behind the gate the lock asserts the txn register too — that no
// transform committed since its landing was decided — and the drop is made
// again on the board the raise left: the piece lands on what rose.
func TestHardDropNotMadePastARisenStack(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p0, p1 := engines[0], engines[1]
	pf := p0.Playfield()
	bottom := pf.Height - 1
	piece := *pf.ActivePieceForPlayer(0)
	// The column under the piece's leftmost cell: a cell on the floor, a
	// hole, a cell like the first.
	col := pf.Width
	for _, c := range piece.Cells() {
		col = min(col, c[1])
	}
	like := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
	row := make([]game.Cell, pf.Width)
	row[col] = like
	publishTeamRowCells(t, js, gameID, 0, bottom, row)
	publishTeamRowCells(t, js, gameID, 0, bottom-2, row)
	waitUntil(t, 3*time.Second, func() bool {
		cur := p0.Playfield()
		return cur.Rows[bottom].Cells[col].Occupied && cur.Rows[bottom-2].Cells[col].Occupied
	}, "the stack to apply")
	decided := game.HardDropDestinationCoop(piece, p0.Playfield(), 0)
	idx0 := p0.PieceIdx()

	var once sync.Once
	p0.testHookBeforeLockPublish = func() {
		once.Do(func() {
			payload, _ := json.Marshal(GarbageRegister{Total: 2, By: 2})
			if _, err := js.Publish(context.Background(), config.TeamGarbageSubject(gameID, 0), payload); err != nil {
				t.Error(err)
			}
			waitUntil(t, 5*time.Second, func() bool { return p1.Playfield().AdversarialRowCount() == 2 }, "the teammate's raise")
		})
	}
	p0.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return p0.PieceIdx() > idx0 }, "p0's piece to lock")
	time.Sleep(300 * time.Millisecond)

	snap, _, _, _, err := p0.fetchBoardSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n := snap.AdversarialRowCount(); n != 2 {
		t.Fatalf("%d garbage rows on the board, want 2", n)
	}
	// The stack, two rows up: the overhang is now right over the landing
	// that was decided, and the piece belongs on top of it.
	risen := bottom - 4
	if got := snap.Rows[risen].Cells[col]; got != like {
		t.Fatalf("the risen cell (%d,%d) on the stream: %+v", risen, col, got)
	}
	lowest, cells := -1, 0
	for r, rw := range snap.Rows {
		for _, c := range rw.Cells {
			if c.Occupied && !c.Active && !c.Adversarial && c.PieceType == piece.Type {
				cells++
				lowest = max(lowest, r)
			}
		}
	}
	if cells != 4 {
		t.Fatalf("%d settled cells of the piece on the stream, want 4", cells)
	}
	if lowest >= risen {
		t.Errorf("the piece settled down to row %d — where it was decided (row %d), past the cell that rose to row %d", lowest, lowestRow(decided), risen)
	}
}

// TestLockWaitsForATransformToArriveWhole: a crewmate's transform reaches
// the replica a message at a time, its txn register first. Between that and
// the batch's last message the board is neither the one before the
// transform nor the one after, while the register the lock would assert is
// already the transform's own: no lock is made on it.
func TestLockWaitsForATransformToArriveWhole(t *testing.T) {
	const gameID = "team-transform-in-part"
	js, a := startOneTeamEngine(t, gameID)
	ctx := context.Background()
	idx0 := a.PieceIdx()
	waitUntil(t, 10*time.Second, func() bool {
		cur := a.Playfield()
		p := cur.ActivePieceForPlayer(0)
		if p == nil {
			return false
		}
		if *p == game.HardDropDestinationCoop(*p, cur, 0) {
			return true
		}
		a.MoveDown()
		return false
	}, "the piece to rest on the floor")
	a.mu.Lock()
	a.transformOpen, a.transformOpenAt = "a-batch-in-part", time.Now()
	a.mu.Unlock()
	a.lockPieceIfGrounded(ctx)
	if a.PieceIdx() != idx0 || a.Playfield().ActivePieceForPlayer(0) == nil {
		t.Fatal("the piece locked on a board that held a transform in part")
	}

	// The transform, whole: a teammate's batch of the register and a cell.
	// Its last message closes it on the replica, and the lock is made.
	cell, _ := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}.Marshal()
	reg, _ := json.Marshal(TxnRegister{Applied: 0, Op: txnOpVacate, By: 1})
	if _, err := natspkg.PublishMoveAtomically(ctx, js, []natspkg.CellUpdate{
		{Subject: config.TeamTxnSubject(gameID, 0), Payload: reg, ExpectLastSeq: 0},
		{Subject: config.TeamCellSubject(gameID, 0, a.Playfield().Height-1, a.Playfield().Width-1), Payload: cell, Expect: natspkg.ExpectNone},
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.txnSeq != 0 && !a.transformOpenLocked()
	}, "the transform to arrive whole")
	waitUntil(t, 5*time.Second, func() bool { return a.PieceIdx() > idx0 }, "the piece to lock")
}
