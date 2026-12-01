package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// This file implements the GATED BULK TRANSFORM: the single publish path for
// every whole-board state change on a competitive or team board — garbage
// application ("shrink"), line-clear collapse, and the teams elimination
// vacate.
//
// A transform is one atomic batch:
//
//	[ txn register (per-subject CAS — the gate) | changed cells ]
//
// The txn register's CAS expectation makes the transform exactly-once: when
// two appliers race (teammates applying the same garbage, or a clear racing a
// shrink on the same board), the server atomically rejects the LOSER'S ENTIRE
// batch — nothing of it is stored — and the loser recomputes from a freshly
// fetched consistent snapshot. On a board of the player's own the cells carry
// no expectations: nobody else writes them, and a raise overrides the
// player's in-flight move by design (the move's own per-subject CAS then
// fails against the transform's committed cells, and the move is dropped and
// flashed — the existing discipline).
//
// On a SHARED board (a team's, a crew's whose floor rises through the gate)
// the gate is not enough: it orders transforms against each other, and a
// teammate's move, spawn or lock is no transform. So there EVERY cell the
// transform writes carries its per-subject CAS at the snapshot sequence —
// the batch is what the snapshot says, or it is nothing:
//
//   - a write to a cell of another player's snapshot piece, or to a headroom
//     row (where a teammate's fresh spawn can land after the snapshot), fails
//     on that teammate's move/lock/spawn;
//   - a write to a cell of the stack fails on a lock the snapshot did not
//     see. A teammate's piece that spawned AND locked between the snapshot
//     and the batch is in no snapshot piece to guard; without the stack's
//     expectations the transform committed behind it and moved the stack
//     without the piece — a collapse left it in the air over the rows that
//     came down, a raise wrote the risen stack through its bottom rows. The
//     lock wrote its landing's cells and rewrote its footing (gameplays §3,
//     publishLockCells): the footing is the cell the transform meets, the
//     settled cell right under the landing, which every transform that moves
//     the stack there rewrites;
//   - every foreign piece the transform leaves completely untouched
//     contributes one expectation "carrier" — a batch message asserting that
//     piece's first cell is still at its snapshot sequence (the batch never
//     writes that cell, so the assertion is legal at any batch position). A
//     message carries one expectation, so a carrier takes the place of the
//     own expectation of an INTERIOR cell's write — a settled cell with a
//     settled cell right above it in the snapshot, which no spawn or lock
//     made since can have written (a landing is not settled, a footing has
//     the landing over it): the one kind of cell whose expectation only the
//     gate's already covers.
//
// Any teammate move/lock/spawn that committed between the snapshot and the
// batch therefore rejects the whole batch, and the recompute sees the
// teammate's new reality — a stale projection can never bury or duplicate a
// mid-flight piece, nor leave a settled one behind.
type gatedProjection func(pf *game.Playfield, owed GarbageRegister, txn TxnRegister) (rows []game.Row, newTxn TxnRegister, ok bool)

// gatedUpdate pairs a batch message with the cell it writes (isTxn for the
// register message, which has no cell) so write-through can track sequences
// through batch splits.
type gatedUpdate struct {
	u     natspkg.CellUpdate
	pos   game.CellPos
	isTxn bool
	// rank orders the expectations an oversized batch gives up, last first
	// (splitGatedItems): gatedKeep is never given up — the gate, the guards
	// of the other players' pieces and of the headroom; gatedStack is a
	// shared board's stack cell a spawn or a lock made since the snapshot
	// can have written; gatedInterior one none can have.
	rank int
}

const (
	gatedKeep = iota
	gatedStack
	gatedInterior
)

const (
	// gatedBatchLimit mirrors the server's default max atomic batch size. A
	// gated batch above it is split into a gate head plus NoCAS tail chunks
	// (see publishGatedItems) — only reachable on the largest shared boards.
	gatedBatchLimit = 1000
	// gatedTransformMaxAttempts bounds gate-rejection recomputes. Contention
	// is NOT rare: on a busy team board, teammate moves keep bumping the
	// guarded cells and the server can reject batches under inflight-batch
	// pressure, so a transform must ride out several seconds of noise (with
	// the capped backoff below) before quitting. Giving up is not free —
	// an abandoned CLEAR loses the score/attack until someone's next lock
	// re-detects the rows, and an abandoned VACATE strands a dead player's
	// active cells as a ghost obstacle every falling piece then hovers on
	// (the "frozen piece" bug).
	gatedTransformMaxAttempts = 24
)

// gatedRetryBackoff returns the pause before retry `attempt` (1-based):
// quadratic growth capped at 300ms — quick for one-off races, patient under
// sustained contention. Total across all attempts ≈ 5s.
func gatedRetryBackoff(attempt int) time.Duration {
	d := time.Duration(attempt*attempt) * 2 * time.Millisecond
	if d > 300*time.Millisecond {
		d = 300 * time.Millisecond
	}
	return d
}

// txnSubject returns the own board's txn register subject.
func (e *Engine) txnSubject() string {
	switch e.gameMode {
	case config.ModeTeams:
		return config.TeamTxnSubject(e.gameID, e.teamIdx)
	case config.ModeCooperative:
		return config.CoopTxnSubject(e.gameID)
	}
	return config.CompetitiveTxnSubject(e.gameID, e.playerID)
}

// publishGatedTransform runs one bulk transform to completion: project →
// gated atomic batch → on gate rejection, recompute from a fresh server-side
// snapshot and try again. project is called once per attempt — against the
// live replica on the first, against the fetched snapshot on retries — and
// returns ok=false when the transform has nothing left to do (deficit closed,
// rows already cleared by someone else), which ends the transform as a no-op.
//
// locked reports whether the caller already holds e.mu (handleLockIn runs
// under the consumer's lock). Returns true when a batch committed; the
// caller reads the outcome from whatever its last project call captured.
func (e *Engine) publishGatedTransform(ctx context.Context, op string, locked bool, project gatedProjection) bool {
	var lastErr error
	for attempt := 0; attempt < gatedTransformMaxAttempts; attempt++ {
		if attempt > 0 {
			// Let the winning transform's echo settle (and any server-side
			// batch pressure drain) before recomputing.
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
			if !locked {
				e.mu.Lock()
			}
			snap = e.playfield.Clone()
			owed = GarbageRegister{Total: e.garbageOwed, By: e.garbageOwedBy}
			txn = TxnRegister{Applied: e.txnApplied}
			txnSeq = e.txnSeq
			if !locked {
				e.mu.Unlock()
			}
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

		changed := changedCells(snap.Rows, rows, 0, snap.Height)
		if len(changed) == 0 && newTxn.Applied == txn.Applied {
			return false // nothing to write and nothing to record
		}
		items, err := e.buildGatedItems(snap, changed, newTxn, txnSeq)
		if err != nil {
			log.Printf("gated %s: build batch: %v", op, err)
			return false
		}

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

// fetchBoardSnapshot fetches a consistent server-side snapshot of the own
// board — full cell contents with their sequences plus both registers — for a
// gate-rejection recompute. It builds a detached playfield, so no lock is
// needed (board dimensions are immutable after Start).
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
		c, uErr := game.UnmarshalCell(m.Payload)
		if uErr != nil {
			return nil, GarbageRegister{}, TxnRegister{}, 0, uErr
		}
		pf.Apply(m.Row, m.Col, c, m.Seq)
	}
	return pf, owed, txn, txnSeq, nil
}

// buildGatedItems assembles the transform batch: the txn register first, then
// the changed cells in orderedCellKeys order (active → locked → empty, so a
// consumer never sees a piece with zero active cells mid-batch) — on a shared
// board every one of them with its expectation, as described at the top of
// the file.
func (e *Engine) buildGatedItems(snap *game.Playfield, cells map[game.CellPos]game.Cell, newTxn TxnRegister, txnSeq uint64) ([]gatedUpdate, error) {
	txnPayload, err := json.Marshal(newTxn)
	if err != nil {
		return nil, err
	}
	items := make([]gatedUpdate, 0, len(cells)+1)
	items = append(items, gatedUpdate{
		u: natspkg.CellUpdate{
			Subject:       e.txnSubject(),
			Payload:       txnPayload,
			ExpectLastSeq: txnSeq, // ExpectOwnSubject: the gate
		},
		isTxn: true,
	})

	// Teammate guards (shared boards only — a team's, or a crew's whose
	// floor rises through the gate): collect the other players' pieces
	// from the snapshot, split them into "moved by this transform" (any of
	// their cells is rewritten → those writes' expectations guard them) and
	// "held untouched" (no cell rewritten → one expectation carrier per
	// piece).
	shared := e.sharedBoard()
	guardedCells := make(map[game.CellPos]bool)
	type heldGuard struct {
		pos game.CellPos
		seq uint64
	}
	var carriers []heldGuard
	if shared {
		byPlayer := make(map[int][]game.CellPos)
		for r := range snap.Rows {
			for c := range snap.Rows[r].Cells {
				cc := snap.Rows[r].Cells[c]
				if cc.Active && cc.PlayerIdx != e.playerIdx {
					byPlayer[cc.PlayerIdx] = append(byPlayer[cc.PlayerIdx], game.CellPos{Row: r, Col: c})
				}
			}
		}
		for _, pieceCells := range byPlayer {
			moved := false
			for _, pos := range pieceCells {
				if _, inDiff := cells[pos]; inDiff {
					moved = true
					break
				}
			}
			if moved {
				for _, pos := range pieceCells {
					guardedCells[pos] = true
				}
			} else {
				pos := pieceCells[0]
				carriers = append(carriers, heldGuard{pos: pos, seq: snap.CellLastSeq(pos.Row, pos.Col)})
			}
		}
	}

	carrierIdx := 0
	for _, k := range orderedCellKeys(cells) {
		data, mErr := cells[k].Marshal()
		if mErr != nil {
			return nil, mErr
		}
		it := gatedUpdate{pos: k, u: natspkg.CellUpdate{
			Subject: e.cellSubject(k.Row, k.Col),
			Payload: data,
			Expect:  natspkg.ExpectNone,
		}}
		if shared {
			// The write is what the snapshot says, or the batch is nothing:
			// a teammate's move, spawn or lock since rejects it whole.
			it.u.Expect = natspkg.ExpectOwnSubject
			it.u.ExpectLastSeq = snap.CellLastSeq(k.Row, k.Col)
			switch {
			case guardedCells[k] || k.Row < e.visibleRowStart:
				// A moved foreign piece's snapshot cell, or a headroom cell
				// a teammate's spawn could have claimed.
			case !interiorCell(snap, k):
				it.rank = gatedStack
			case carrierIdx < len(carriers):
				// An interior cell's own expectation guards nothing the
				// gate does not: its message carries a held piece's instead
				// (the batch never writes the asserted subject, so position
				// doesn't matter).
				c := carriers[carrierIdx]
				carrierIdx++
				it.u.Expect = natspkg.ExpectForSubject
				it.u.ExpectSubject = e.cellSubject(c.pos.Row, c.pos.Col)
				it.u.ExpectLastSeq = c.seq
			default:
				it.rank = gatedInterior
			}
		}
		items = append(items, it)
	}

	// More held-piece carriers than interior writes to ride on (a raise
	// under a low stack, a tiny diff on a crowded board): re-write one
	// snapshot cell of each remaining held piece with its unchanged content
	// under per-subject CAS — an equivalent guard. Idempotent content, so
	// consumers see no change.
	for ; carrierIdx < len(carriers); carrierIdx++ {
		c := carriers[carrierIdx]
		content := snap.Rows[c.pos.Row].Cells[c.pos.Col]
		data, mErr := content.Marshal()
		if mErr != nil {
			return nil, mErr
		}
		items = append(items, gatedUpdate{
			u: natspkg.CellUpdate{
				Subject:       e.cellSubject(c.pos.Row, c.pos.Col),
				Payload:       data,
				ExpectLastSeq: c.seq, // ExpectOwnSubject
			},
			pos: c.pos,
		})
	}
	return items, nil
}

// interiorCell reports a settled cell of the snapshot with a settled cell
// right above it: one no spawn and no lock made since the snapshot can have
// written — a piece moves through cells that are not settled and lands in
// them, and the footing its lock rewrites has the landing right over it.
func interiorCell(snap *game.Playfield, k game.CellPos) bool {
	settled := func(r, c int) bool {
		cell := snap.Rows[r].Cells[c]
		return cell.Occupied && !cell.Active
	}
	return k.Row > 0 && settled(k.Row, k.Col) && settled(k.Row-1, k.Col)
}

// publishGatedItems publishes an assembled transform. Batches above the
// server limit are split into a gate head (the txn register, every
// expectation-carrying message, and as many leading plain cells as fit) and
// NoCAS tail chunks — winning the gate excludes concurrent bulk transforms,
// and racing moves are still caught by their own per-subject CAS, so the tail
// stays consistent. Returns (committed, retryErr): retryErr is non-nil on a
// CAS-class or transient rejection (retry with a recompute), nil on success or
// a hard error (already logged).
func (e *Engine) publishGatedItems(ctx context.Context, op string, items []gatedUpdate, cells map[game.CellPos]game.Cell, newTxn TxnRegister, locked bool) (bool, error) {
	head, tail := splitGatedItems(items)
	updates := make([]natspkg.CellUpdate, len(head))
	for i, it := range head {
		updates[i] = it.u
	}
	t0 := time.Now()
	seq, err := natspkg.PublishMoveAtomically(ctx, e.js, updates)
	if err != nil {
		if errors.Is(err, natspkg.ErrCASFailure) || errors.Is(err, natspkg.ErrBatchTransient) {
			return false, err
		}
		log.Printf("gated %s: publish: %v", op, err)
		return false, nil
	}
	e.trackRTT(t0, seq, len(head))
	e.applyGatedItems(head, cells, newTxn, seq, locked)

	// NoCAS tail chunks (oversized boards only — the gate above has already
	// excluded every concurrent bulk transform).
	for start := 0; start < len(tail); start += gatedBatchLimit {
		chunk := tail[start:min(start+gatedBatchLimit, len(tail))]
		chunkUpdates := make([]natspkg.CellUpdate, len(chunk))
		for i, it := range chunk {
			chunkUpdates[i] = it.u
		}
		t0 := time.Now()
		chunkSeq, chunkErr := natspkg.PublishCellsAtomicallyNoCAS(ctx, e.js, chunkUpdates)
		if chunkErr != nil {
			log.Printf("gated %s: tail chunk: %v", op, chunkErr)
			return true, nil // the gate batch committed; the transform stands partially — the next transform recomputes from converged state
		}
		e.trackRTT(t0, chunkSeq, len(chunk))
		e.applyGatedItems(chunk, cells, newTxn, chunkSeq, locked)
	}
	return true, nil
}

// splitGatedItems returns the transform's gate head and NoCAS tail. Batches
// within the server limit come back whole. An oversized one keeps in the
// head the txn register and every expectation that is never given up
// (gatedKeep: a guard in a NoCAS tail would be no guard at all), then as
// many of a shared board's stack expectations as fit — the cells a spawn or
// a lock can have written first (gatedStack), the interior ones after
// (gatedInterior) — then the leading plain cells; whatever is left spills to
// the tail with no expectation, relative order preserved on both sides. On
// such a board the stack's guard is as wide as the batch limit lets it be.
func splitGatedItems(items []gatedUpdate) (head, tail []gatedUpdate) {
	if len(items) <= gatedBatchLimit {
		return items, nil
	}
	log.Printf("gated batch of %d messages exceeds the %d-message limit; splitting into gate head + NoCAS tail", len(items), gatedBatchLimit)
	plain := func(it gatedUpdate) bool { return !it.isTxn && it.u.Expect == natspkg.ExpectNone }
	budget := gatedBatchLimit
	for _, it := range items {
		if !plain(it) && it.rank == gatedKeep {
			budget--
		}
	}
	inHead := make([]bool, len(items))
	for _, pass := range []func(gatedUpdate) bool{
		func(it gatedUpdate) bool { return !plain(it) && it.rank == gatedKeep },
		func(it gatedUpdate) bool { return !plain(it) && it.rank == gatedStack },
		func(it gatedUpdate) bool { return !plain(it) && it.rank == gatedInterior },
		plain,
	} {
		for i, it := range items {
			if inHead[i] || !pass(it) {
				continue
			}
			if it.rank != gatedKeep || plain(it) {
				if budget <= 0 {
					continue
				}
				budget--
			}
			inHead[i] = true
		}
	}
	head = make([]gatedUpdate, 0, gatedBatchLimit)
	tail = make([]gatedUpdate, 0, len(items)-gatedBatchLimit)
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

// applyGatedItems write-throughs one committed gated publish into e.playfield
// (content + the inferred consecutive sequences) and advances the txn mirror
// when the batch carried the register — the same optimistic write-through the
// move paths use, so the later consumer echo of these sequences is a no-op.
func (e *Engine) applyGatedItems(items []gatedUpdate, cells map[game.CellPos]game.Cell, newTxn TxnRegister, commitSeq uint64, locked bool) {
	if commitSeq == 0 || len(items) == 0 {
		return
	}
	if !locked {
		e.mu.Lock()
		defer e.mu.Unlock()
	}
	n := len(items)
	for i, it := range items {
		seq := commitSeq - uint64(n-1-i)
		if it.isTxn {
			if seq > e.txnSeq {
				e.txnSeq = seq
				e.txnApplied = newTxn.Applied
			}
			continue
		}
		if c, ok := cells[it.pos]; ok {
			e.playfield.Apply(it.pos.Row, it.pos.Col, c, seq)
		} else {
			// A carrier-fallback rewrite: same content, higher sequence.
			e.playfield.Apply(it.pos.Row, it.pos.Col, e.playfield.Rows[it.pos.Row].Cells[it.pos.Col], seq)
		}
	}
}
