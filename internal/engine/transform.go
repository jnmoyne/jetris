package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// gatedProjection projects a gated transform off pf; ok is false when nothing is
// left to do.
//
// A gated transform is a bulk change of a board (a garbage raise, a line clear, a
// vacate) published as one atomic batch: the txn register first, under CAS, then the
// changed cells. Of two racing appliers one is rejected whole and computes again off a
// fresh snapshot, so a transform applies exactly once.
//
// On a private board the cells carry no expectations: a raise overrides the player's
// own move in flight.
//
// On a shared board the gate does not see a teammate's move, spawn or lock, so every
// cell expects its snapshot sequence. Two cases are left:
//
//   - a teammate's piece the transform does not touch: one message carries the
//     expectation of that piece's first cell in place of its own. Only the write of an
//     interior cell can lend its expectation (interiorCell): no spawn or lock since the
//     snapshot can have written it.
//   - a piece that spawned and locked since the snapshot: its lock rewrote its footing
//     (lockFootingLocked), a cell every transform moving that stack writes too.
type gatedProjection func(pf *game.Playfield, owed GarbageRegister, txn TxnRegister) (rows []game.Row, newTxn TxnRegister, ok bool)

// gatedUpdate is one message of the batch and the cell it writes; isTxn marks the
// register's.
type gatedUpdate struct {
	u     natspkg.CellUpdate
	pos   game.CellPos
	isTxn bool
	// Which expectations an oversized batch gives up, last first
	// (splitGatedItems). gatedKeep: never, the gate and the piece and headroom
	// guards. gatedStack: a stack cell a spawn or a lock may have written since.
	// gatedInterior: one it cannot have.
	rank int
}

const (
	gatedKeep = iota
	gatedStack
	gatedInterior
)

const (
	// The server's default limit on an atomic batch.
	gatedBatchLimit = 1000
	// Losing the gate is common on a busy team board, and giving up is costly: a
	// clear loses its score, a vacate leaves a ghost piece in everyone's way.
	gatedTransformMaxAttempts = 24
)

// gatedRetryBackoff is the pause before a retry (1-based), about 5 s over all of
// them.
func gatedRetryBackoff(attempt int) time.Duration {
	return min(time.Duration(attempt*attempt)*2*time.Millisecond, 300*time.Millisecond)
}

func (e *Engine) txnSubject() string {
	switch e.gameMode {
	case config.ModeTeams:
		return config.TeamTxnSubject(e.gameID, e.teamIdx)
	case config.ModeCooperative:
		return config.CoopTxnSubject(e.gameID)
	}
	return config.CompetitiveTxnSubject(e.gameID, e.playerID)
}

// publishGatedTransform projects, publishes, and on a lost gate projects again off a
// fresh snapshot; the first attempt uses the replica. Returns whether a batch
// committed; the caller has the outcome from its last project call. locked: the
// caller holds e.mu.
func (e *Engine) publishGatedTransform(ctx context.Context, op string, locked bool, project gatedProjection) bool {
	var lastErr error
	for attempt := range gatedTransformMaxAttempts {
		if attempt > 0 {
			select {
			case <-time.After(gatedRetryBackoff(attempt)):
			case <-ctx.Done():
				return false
			}
		}

		var (
			snap   *game.Playfield
			owed   GarbageRegister
			txn    TxnRegister
			txnSeq uint64
		)
		if attempt == 0 {
			e.lockUnless(locked)
			snap = e.playfield.Clone()
			owed = GarbageRegister{Total: e.garbageOwed, By: e.garbageOwedBy}
			txn = TxnRegister{Applied: e.txnApplied}
			txnSeq = e.txnSeq
			e.unlockUnless(locked)
		} else {
			var err error
			snap, owed, txn, txnSeq, err = e.fetchBoardSnapshot(ctx)
			if err != nil {
				log.Printf("gated %s: refetch: %v", op, err)
				return false
			}
		}

		rows, newTxn, ok := project(snap, owed, txn)
		if !ok {
			return false
		}
		newTxn.Op = op
		newTxn.By = e.playerIdx

		changed := changedCells(snap.Rows, rows)
		if len(changed) == 0 && newTxn.Applied == txn.Applied {
			return false
		}
		items := e.buildGatedItems(snap, changed, newTxn, txnSeq)

		if hook := e.testHookBeforeGatedCommit; hook != nil {
			hook(op)
		}

		committed, retryErr := e.publishGatedItems(ctx, op, items, changed, newTxn, locked)
		if committed {
			return true
		}
		if retryErr == nil {
			return false
		}
		lastErr = retryErr
	}
	log.Printf("gated %s: gave up after %d attempts (last: %v)", op, gatedTransformMaxAttempts, lastErr)
	return false
}

// fetchBoardSnapshot fetches the own board and its registers off the stream, into a
// detached playfield.
func (e *Engine) fetchBoardSnapshot(ctx context.Context) (*game.Playfield, GarbageRegister, TxnRegister, uint64, error) {
	msgs, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, e.snapshotSubjects())
	if err != nil {
		return nil, GarbageRegister{}, TxnRegister{}, 0, err
	}
	pf := game.NewPlayfieldWithHeight(e.playfield.Width, e.playfield.Height)
	var owed GarbageRegister
	var txn TxnRegister
	var txnSeq uint64
	for _, m := range msgs {
		if m.Row < 0 {
			switch {
			case config.IsGarbageSubject(m.Subject):
				_ = json.Unmarshal(m.Payload, &owed)
			case config.IsTxnSubject(m.Subject):
				_ = json.Unmarshal(m.Payload, &txn)
				txnSeq = m.Seq
			}
			continue
		}
		c, err := game.UnmarshalCell(m.Payload)
		if err != nil {
			return nil, GarbageRegister{}, TxnRegister{}, 0, err
		}
		pf.Apply(m.Row, m.Col, c, m.Seq)
	}
	return pf, owed, txn, txnSeq, nil
}

// buildGatedItems builds the batch: the txn register, then the cells in
// orderedCellKeys order, with their guards on a shared board (see gatedProjection).
func (e *Engine) buildGatedItems(snap *game.Playfield, cells map[game.CellPos]game.Cell, newTxn TxnRegister, txnSeq uint64) []gatedUpdate {
	payload, _ := json.Marshal(newTxn)
	gate := natspkg.CellUpdate{Subject: e.txnSubject(), Payload: payload, ExpectLastSeq: txnSeq}
	items := append(make([]gatedUpdate, 0, len(cells)+1), gatedUpdate{u: gate, isTxn: true})

	// The other seats' pieces: one the transform writes is guarded by those writes,
	// one it leaves alone needs a carrier for its first cell's expectation.
	shared := e.sharedBoard()
	guarded := make(map[game.CellPos]bool)
	var unguarded []game.CellPos
	if shared {
		byPlayer := make(map[int][]game.CellPos)
		for r, row := range snap.Rows {
			for c, cell := range row.Cells {
				if cell.Active && cell.PlayerIdx != e.playerIdx {
					byPlayer[cell.PlayerIdx] = append(byPlayer[cell.PlayerIdx], game.CellPos{Row: r, Col: c})
				}
			}
		}
		for _, piece := range byPlayer {
			written := slices.ContainsFunc(piece, func(pos game.CellPos) bool { _, ok := cells[pos]; return ok })
			if !written {
				unguarded = append(unguarded, piece[0])
				continue
			}
			for _, pos := range piece {
				guarded[pos] = true
			}
		}
	}

	for _, k := range orderedCellKeys(cells) {
		it := gatedUpdate{u: e.cellUpdate(k, cells[k]), pos: k}
		keep := guarded[k] || k.Row < e.visibleRowStart
		switch {
		case !shared:
			it.u.Expect = natspkg.ExpectNone
		case !keep && interiorCell(snap, k) && len(unguarded) > 0:
			// lends its message to a held piece's guard
			c := unguarded[0]
			unguarded = unguarded[1:]
			it.u.Expect = natspkg.ExpectForSubject
			it.u.ExpectSubject = e.cellSubject(c.Row, c.Col)
			it.u.ExpectLastSeq = snap.CellLastSeq(c.Row, c.Col)
		default:
			it.u.ExpectLastSeq = snap.CellLastSeq(k.Row, k.Col)
			if !keep {
				it.rank = gatedStack
				if interiorCell(snap, k) {
					it.rank = gatedInterior
				}
			}
		}
		items = append(items, it)
	}

	// Left without an interior write to carry it: rewrite the cell as it is, under its
	// own CAS.
	for _, c := range unguarded {
		it := gatedUpdate{u: e.cellUpdate(c, snap.Rows[c.Row].Cells[c.Col]), pos: c}
		it.u.ExpectLastSeq = snap.CellLastSeq(c.Row, c.Col)
		items = append(items, it)
	}
	return items
}

// interiorCell reports a settled cell with a settled cell above it: no spawn or lock
// since the snapshot can have written it.
func interiorCell(snap *game.Playfield, k game.CellPos) bool {
	settled := func(r, c int) bool {
		cell := snap.Rows[r].Cells[c]
		return cell.Occupied && !cell.Active
	}
	return k.Row > 0 && settled(k.Row, k.Col) && settled(k.Row-1, k.Col)
}

// publishGatedItems publishes the batch, an oversized one as a gated head and a tail
// without expectations (splitGatedItems). A non-nil error asks for a recompute; false
// with nil is a hard failure, already logged.
func (e *Engine) publishGatedItems(ctx context.Context, op string, items []gatedUpdate, cells map[game.CellPos]game.Cell, newTxn TxnRegister, locked bool) (bool, error) {
	head, tail := splitGatedItems(items)
	t0 := time.Now()
	seq, err := natspkg.PublishMoveAtomically(ctx, e.js, gatedMessages(head))
	if err != nil {
		if errors.Is(err, natspkg.ErrCASFailure) || errors.Is(err, natspkg.ErrBatchTransient) {
			return false, err
		}
		log.Printf("gated %s: publish: %v", op, err)
		return false, nil
	}
	e.trackRTT(t0, seq, len(head))
	e.applyGatedItems(head, cells, newTxn, seq, locked)

	for chunk := range slices.Chunk(tail, gatedBatchLimit) {
		t0 := time.Now()
		seq, err := natspkg.PublishCellsAtomicallyNoCAS(ctx, e.js, gatedMessages(chunk))
		if err != nil {
			log.Printf("gated %s: tail chunk: %v", op, err)
			return true, nil // half applied: the next transform starts from converged state
		}
		e.trackRTT(t0, seq, len(chunk))
		e.applyGatedItems(chunk, cells, newTxn, seq, locked)
	}
	return true, nil
}

func gatedMessages(items []gatedUpdate) []natspkg.CellUpdate {
	updates := make([]natspkg.CellUpdate, len(items))
	for i, it := range items {
		updates[i] = it.u
	}
	return updates
}

// splitGatedItems splits a batch over the server's limit. The head keeps the register
// and every gatedKeep guard, then stack and interior expectations, then plain cells, as
// far as they fit; the rest goes to the tail with no expectation. Both keep the order.
func splitGatedItems(items []gatedUpdate) (head, tail []gatedUpdate) {
	if len(items) <= gatedBatchLimit {
		return items, nil
	}
	log.Printf("gated batch of %d messages exceeds the %d-message limit; splitting into gate head + NoCAS tail", len(items), gatedBatchLimit)
	const plain = gatedInterior + 1
	inHead := make([]bool, len(items))
	budget := gatedBatchLimit
	for rank := gatedKeep; rank <= plain; rank++ {
		for i, it := range items {
			if it.u.Expect == natspkg.ExpectNone {
				it.rank = plain
			}
			if it.rank == rank && (rank == gatedKeep || budget > 0) {
				inHead[i] = true
				budget--
			}
		}
	}
	for i, it := range items {
		if inHead[i] {
			head = append(head, it)
			continue
		}
		it.u.Expect, it.u.ExpectLastSeq, it.u.ExpectSubject = natspkg.ExpectNone, 0, ""
		tail = append(tail, it)
	}
	return head, tail
}

// applyGatedItems writes a committed batch through into the replica, and the txn
// mirror with it (applyPublishedCells).
func (e *Engine) applyGatedItems(items []gatedUpdate, cells map[game.CellPos]game.Cell, newTxn TxnRegister, commitSeq uint64, locked bool) {
	if commitSeq == 0 {
		return
	}
	e.lockUnless(locked)
	defer e.unlockUnless(locked)
	for i, it := range items {
		seq := commitSeq - uint64(len(items)-1-i)
		if it.isTxn {
			if seq > e.txnSeq {
				e.txnSeq = seq
				e.txnApplied = newTxn.Applied
			}
			continue
		}
		c, ok := cells[it.pos]
		if !ok { // a carrier's rewrite: same content, new sequence
			c = e.playfield.Rows[it.pos.Row].Cells[it.pos.Col]
		}
		e.playfield.Apply(it.pos.Row, it.pos.Col, c, seq)
	}
}
