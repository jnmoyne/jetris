package engine

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// The step pipeline.
//
// A step is one move of the falling piece: a shift, a rotation, a soft drop, a row
// of gravity. It goes out as one atomic batch. The PublishMode says how:
//
//   - Sync: publish, wait for the ack, take the next move.
//   - Async: send and take the next move at once. Each step is projected from the
//     acked replica plus the steps in flight (projectionBase). Expectations are
//     exact sequences, and a cell an unacked step wrote has none yet, so it goes
//     out with no expectation; every other cell keeps its CAS.
//   - Optimistic: as async, but such a cell expects the sequence its write is
//     predicted to get: the batch follows the stream's end as last seen, or the
//     batch in flight ahead of it. A wrong guess is a lost race like any other.
//     Predictions never enter the replica. Shared boards only: nobody else writes a
//     competitive board, so it pipelines as async does.
//
// When a step is lost, the steps behind it were computed on a false premise, and
// some may still commit. So:
//
//   - resolveStep flashes the lost step, marks the pipeline broken and remembers the
//     piece before it (pipeRollback). The moves of the steps behind it are kept to be
//     replayed (pipeReplay), with the lost step's own rows of gravity: only the
//     player's lost move is gone.
//   - repairPipeline, once nothing is in flight, puts the piece back and rewrites
//     every cell the episode touched (pipeTouched) in one batch, then puts the replay
//     at the head of the queue.
//
// A hard drop, a lock, a hold and a garbage raise are barriers: they settle the
// pipeline first, to be computed from converged state.
//
// A poisoned step may blank a cell another piece has moved into. Every cell carries
// its piece's anchor, so the owner's next step restores it.

// Moves coalesce: with InflightLimit batches out, moves wait in the queue and the
// run of steps at its head goes out as one batch when a slot frees. In sync mode the
// round trip itself is the wait. A hard drop or a hold is always a batch of its own.
//
// A solo game has no other writer and uses none of this: see solo.go.

// PublishMode is how a step's batch is committed (see above).
type PublishMode int32

const (
	PublishSync PublishMode = iota
	PublishAsync
	PublishOptimistic
)

func (m PublishMode) String() string {
	switch m {
	case PublishAsync:
		return "async"
	case PublishOptimistic:
		return "optimistic"
	}
	return "sync"
}

// noteStreamSeq raises streamSeqSeen to seq.
func (e *Engine) noteStreamSeq(seq uint64) {
	for {
		cur := e.streamSeqSeen.Load()
		if seq <= cur || e.streamSeqSeen.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// stepAckTimeout is how long an ack is waited for before the step counts as lost.
const stepAckTimeout = 10 * time.Second

// How many batches may be in flight.
const (
	DefaultInflightLimit = 4
	MaxInflightLimit     = 11
)

// SetInflightLimit sets the limit, clamped to 1..MaxInflightLimit.
func (e *Engine) SetInflightLimit(n int) {
	e.inflightLimit.Store(int32(min(max(n, 1), MaxInflightLimit)))
}

func (e *Engine) InflightLimit() int { return int(e.inflightLimit.Load()) }

func (e *Engine) pipelined() bool { return e.PublishMode() != PublishSync }

// pipelineFull reports whether queued moves must wait for a slot, and notes the
// hold (pipeHeld).
func (e *Engine) pipelineFull() bool {
	limit := e.InflightLimit()
	switch {
	case e.solo() && e.pipelined():
		return false
	case e.solo():
		limit = 1
	case !e.pipelined():
		return false // a sync step waits for itself
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.inflight) < limit {
		return false
	}
	e.pipeHeld = true
	return true
}

// coalescing reports whether the steps at the queue's head go out as one batch: the
// pipeline is or just was full, or the mode is sync.
func (e *Engine) coalescing() bool {
	if e.solo() || !e.pipelined() {
		return !e.pipelined()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.inflight) >= e.InflightLimit() || e.pipeHeld
}

// isBarrier reports a hard drop or a hold; any other move is a step, which only moves
// the piece.
func isBarrier(m MoveType) bool { return m == MoveHardDrop || m == MoveHold }

// QueuedPlayerMoves counts the queued moves without the rows of gravity.
func (e *Engine) QueuedPlayerMoves() int {
	e.bufferedMu.Lock()
	defer e.bufferedMu.Unlock()
	n := 0
	for _, m := range e.bufferedMoves {
		if m != MoveGravity {
			n++
		}
	}
	return n
}

// barrierQueued reports a hard drop or a hold in the queue: it must not wait for a
// full pipeline.
func (e *Engine) barrierQueued() bool {
	e.bufferedMu.Lock()
	defer e.bufferedMu.Unlock()
	return slices.ContainsFunc(e.bufferedMoves, isBarrier)
}

// freezePiece shows the piece where it stands while barrier m commits; a step
// unfreezes it.
func (e *Engine) freezePiece(m MoveType) {
	e.mu.Lock()
	e.pieceFrozen = m
	e.mu.Unlock()
}

// PieceCommitting reports a hard drop or a hold being committed: a move made now is
// the next piece's.
func (e *Engine) PieceCommitting() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return isBarrier(e.pieceFrozen)
}

// nextBatch is how many of the queued moves the next batch takes: the steps at the
// queue's head when coalescing, else one.
func nextBatch(moves []MoveType, coalesce bool) int {
	n := 1
	if coalesce {
		if n = slices.IndexFunc(moves, isBarrier); n < 0 {
			n = len(moves)
		}
	}
	return min(max(n, 1), len(moves))
}

// takeMoveGroup takes the next batch off the queue. more: others are behind.
func (e *Engine) takeMoveGroup(coalesce bool) (moves []MoveType, more bool) {
	e.bufferedMu.Lock()
	n := nextBatch(e.bufferedMoves, coalesce)
	moves = slices.Clone(e.bufferedMoves[:n])
	e.bufferedMoves = e.bufferedMoves[n:]
	if more = len(e.bufferedMoves) > 0; !more {
		e.bufferedMoves = nil // let a drained burst's backing array go
	}
	e.bufferedMu.Unlock()
	if n > 0 {
		e.batchesTaken.Add(1)
		if coalesce {
			e.mu.Lock()
			e.pipeHeld = false
			e.mu.Unlock()
		}
		e.emitUpdate(EngineUpdate{Kind: UpdateBufferedMoves})
	}
	return moves, more
}

// BatchesTaken counts the batches taken off the queue, the ordinal of the next one.
func (e *Engine) BatchesTaken() int { return int(e.batchesTaken.Load()) }

// BufferedBatches is the queue split into the batches it will go out as.
func (e *Engine) BufferedBatches() [][]MoveType {
	return splitBatches(e.BufferedMoves(), e.coalescing())
}

// splitBatches groups moves as takeMoveGroup takes them.
func splitBatches(moves []MoveType, coalesce bool) [][]MoveType {
	var out [][]MoveType
	for len(moves) > 0 {
		n := nextBatch(moves, coalesce)
		out = append(out, moves[:n])
		moves = moves[n:]
	}
	return out
}

// inflightStep is a batch sent and not yet acked. Guarded by e.mu.
type inflightStep struct {
	keys  []game.CellPos // in batch order
	cells map[game.CellPos]game.Cell
	pre   game.Piece           // the piece before the step
	piece game.Piece           // where the step takes it
	moves []MoveType           // the step's moves, gravity included
	t0    time.Time            // when the commit was sent
	fut   *natspkg.BatchFuture // nil for a sync step
	// The predicted sequence of the batch's last message, 0 if none.
	predEnd uint64
	hook    func() // test seam
	// The ack's outcome, held until the steps ahead of it are resolved.
	done bool
	seq  uint64
	err  error
}

// SetPublishMode switches the mode; steps already in flight land as they were sent.
func (e *Engine) SetPublishMode(m PublishMode) { e.publishMode.Store(int32(m)) }

func (e *Engine) PublishMode() PublishMode { return PublishMode(e.publishMode.Load()) }

// InflightSteps counts the batches sent and not yet acked.
func (e *Engine) InflightSteps() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.inflight)
}

// PipelineBroken reports a lost step not yet repaired.
func (e *Engine) PipelineBroken() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pipeBroken
}

// projectionBase is the board steps are projected from: the acked replica with the
// steps in flight on top. It may be e.playfield itself: do not mutate it. e.mu held.
func (e *Engine) projectionBase() *game.Playfield {
	if len(e.inflight) == 0 || e.solo() {
		return e.playfield
	}
	pf := e.playfield.Clone()
	for _, s := range e.inflight {
		for _, k := range s.keys {
			pf.Rows[k.Row].Cells[k.Col] = s.cells[k]
		}
	}
	return pf
}

// publishStep commits one step taking the piece from pre to target. seqs is what its
// cells must expect (decidedSeqsLocked). Runs on runInput.
func (e *Engine) publishStep(ctx context.Context, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, pre, target game.Piece, moves []MoveType) {
	if len(cells) == 0 {
		return
	}
	if e.solo() {
		e.publishLocal(ctx, cells, false)
		return
	}
	step := &inflightStep{keys: orderedCellKeys(cells), cells: cells, pre: pre, piece: target, moves: moves}
	if m := e.PublishMode(); m != PublishSync {
		e.publishStepAsync(ctx, step, seqs, m == PublishOptimistic && e.sharedBoard())
		return
	}
	// The mode was just switched: let pipelined steps land first.
	e.settlePipeline(ctx)

	e.mu.Lock()
	e.inflight = append(e.inflight, step)
	e.mu.Unlock()
	if e.sharedBoard() && slices.Contains(moves, MoveGravity) {
		// Gravity keeps falling under contention, so it is merge-retried, but only while
		// the piece is still where the step was computed.
		e.publishMergeRetry(ctx, cells, seqs, pre.Cells(), false, &pieceIntent{piece: pre, landing: target, seqs: seqs})
	} else {
		e.publishProjectedCells(ctx, cells, seqs, pre.Cells(), target.Cells(), false)
	}
	e.mu.Lock()
	e.removeInflight(step)
	e.mu.Unlock()
	e.emitUpdate(EngineUpdate{Kind: UpdateStepAcked})
	signal(e.pipeChanged)
}

// publishStepAsync sends the step and returns; awaitStep takes the ack. The step is in
// flight before it is sent, so the projection includes it from then on.
func (e *Engine) publishStepAsync(ctx context.Context, step *inflightStep, seqs map[game.CellPos]uint64, predict bool) {
	step.hook = e.testHookBeforeStepResolve
	e.mu.Lock()
	updates := e.buildStepUpdates(step.keys, step.cells, seqs, predict)
	e.inflight = append(e.inflight, step)
	// The batch follows the stream's end as seen, or the batch ahead of it.
	base := max(e.streamSeqSeen.Load(), e.pipePredictedEnd)
	for i, k := range step.keys {
		e.inflightCells[k]++
		e.pipeTouched[k] = true
		e.inflightSeq[k] = base + uint64(i) + 1
	}
	e.pipePredictedEnd = base + uint64(len(step.keys))
	step.predEnd = e.pipePredictedEnd
	e.mu.Unlock()

	if hook := e.testHookBeforeStepSend; hook != nil {
		hook(updates)
	}
	step.t0 = time.Now()
	fut, err := natspkg.PublishMoveAtomicallyAsync(e.js, updates)
	if err != nil {
		// It never left the client.
		log.Printf("send step batch: %v", err)
		e.mu.Lock()
		e.removeInflight(step)
		for _, k := range step.keys {
			e.releaseInflightCell(k)
		}
		e.mu.Unlock()
		e.emitCASFlash(step.pre.Cells(), step.piece.Cells())
		signal(e.pipeChanged)
		return
	}
	step.fut = fut
	go e.awaitStep(ctx, step)
}

// buildStepUpdates builds a step's batch. A cell in flight expects nothing or, with
// predict, its predicted sequence; any other the sequence it had when the step was
// computed (seqs), or the replica's if it was in flight then and is acked now. e.mu
// held.
func (e *Engine) buildStepUpdates(keys []game.CellPos, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, predict bool) []natspkg.CellUpdate {
	updates := make([]natspkg.CellUpdate, len(keys))
	for i, k := range keys {
		u := e.cellUpdate(k, cells[k])
		switch {
		case e.inflightCells[k] == 0:
			u.ExpectLastSeq = e.expectedSeqLocked(k, seqs)
		case predict:
			u.ExpectLastSeq = e.inflightSeq[k]
		default:
			u.Expect = natspkg.ExpectNone
		}
		updates[i] = u
	}
	return updates
}

func (e *Engine) awaitStep(ctx context.Context, s *inflightStep) {
	seq, err := s.fut.Wait(ctx, stepAckTimeout)
	if ctx.Err() != nil {
		return
	}
	if s.hook != nil {
		s.hook()
	}
	e.resolveStep(s, seq, err)
}

// resolveStep records an ack and folds every resolved step at the pipeline's head, in
// send order: the ack goroutines race for the lock. The first loss breaks the
// pipeline; the last ack of a broken one asks runInput for the repair.
func (e *Engine) resolveStep(s *inflightStep, seq uint64, err error) {
	var flashPre, flashTarget [][2]int
	var landed []*inflightStep
	solo := e.solo()
	e.mu.Lock()
	s.done, s.seq, s.err = true, seq, err
	for len(e.inflight) > 0 && e.inflight[0].done {
		x := e.inflight[0]
		e.inflight = e.inflight[1:]
		if solo {
			// A lost journal batch is the link's failure: noted, and journaled again
			// once nothing is in flight (resyncLocal).
			if x.err != nil {
				e.soloLost = true
				log.Printf("engine %s: journal batch lost: %v", e.playerID, x.err)
				continue
			}
			applyBatch(e.ackedField, x.keys, x.cells, x.seq)
			landed = append(landed, x)
			continue
		}
		// behind a lost step: undone by the repair, then played again
		poisoned := e.pipeBroken
		if poisoned {
			e.pipeReplay = append(e.pipeReplay, x.moves...)
		}
		for _, k := range x.keys {
			e.releaseInflightCell(k)
		}
		if x.err == nil {
			// a poisoned one too: it is on the stream until the repair
			applyBatch(e.playfield, x.keys, x.cells, x.seq)
			if x.predEnd != 0 && x.seq != x.predEnd {
				// The guess was wrong: predict the steps still in flight again,
				// from where this one landed.
				end := x.seq
				for _, s := range e.inflight {
					for i, k := range s.keys {
						e.inflightSeq[k] = end + uint64(i) + 1
					}
					end += uint64(len(s.keys))
					s.predEnd = end
				}
				if len(e.inflight) > 0 {
					e.pipePredictedEnd = end
				}
			}
			landed = append(landed, x)
			continue
		}
		if !poisoned {
			// The player's move is lost; the rows of gravity are replayed.
			e.pipeBroken = true
			e.pipeRollback = x.pre
			for _, m := range x.moves {
				if m == MoveGravity {
					e.pipeReplay = append(e.pipeReplay, m)
				} else {
					flashPre, flashTarget = x.pre.Cells(), x.piece.Cells()
				}
			}
			// The rotation the T-spin check remembers may be undone.
			e.spin = game.SpinState{}
		}

		if !errors.Is(x.err, natspkg.ErrCASFailure) {
			log.Printf("engine %s: step commit: %v", e.playerID, x.err)
		}
	}
	idle, broken := len(e.inflight) == 0, e.pipeBroken || e.soloLost
	if idle {
		// Predict from the stream's end again. A hold with moves still waiting is
		// not over: they go out together.
		e.pipePredictedEnd = 0
		e.bufferedMu.Lock()
		if len(e.bufferedMoves) == 0 {
			e.pipeHeld = false
		}
		e.bufferedMu.Unlock()
	}
	if idle && !broken {
		e.pipeTouched = make(map[game.CellPos]bool)
	}
	e.mu.Unlock()

	for _, x := range landed {
		e.trackRTT(x.t0, x.seq, len(x.keys))
	}
	if flashTarget != nil {
		e.emitCASFlash(flashPre, flashTarget)
	}
	if len(landed) > 0 {
		e.emitUpdate(EngineUpdate{Kind: UpdateStepAcked})
	}
	if idle && broken {
		signal(e.pipeRepair)
	}
	signal(e.pipeChanged)
	signal(e.moveReady) // a slot freed
}

// removeInflight drops s. e.mu held.
func (e *Engine) removeInflight(s *inflightStep) {
	e.inflight = slices.DeleteFunc(e.inflight, func(x *inflightStep) bool { return x == s })
}

// releaseInflightCell counts down the in-flight writes to k and drops its prediction
// with the last. e.mu held.
func (e *Engine) releaseInflightCell(k game.CellPos) {
	if e.inflightCells[k]--; e.inflightCells[k] <= 0 {
		delete(e.inflightCells, k)
		delete(e.inflightSeq, k)
	}
}

// settlePipeline waits until nothing is in flight and repairs a broken pipeline.
// repaired: the moves behind the loss are back in the queue, and a lock or a barrier
// must go after them. Runs on runInput.
func (e *Engine) settlePipeline(ctx context.Context) (repaired bool) {
	if e.solo() {
		e.settleLocal(ctx)
		return false
	}
	for {
		e.mu.Lock()
		idle, broken := len(e.inflight) == 0, e.pipeBroken
		e.mu.Unlock()
		if idle {
			if broken {
				e.repairPipeline(ctx)
			}
			return broken
		}
		select {
		case <-e.pipeChanged:
		case <-ctx.Done():
			return false
		}
	}
}

// settleBarrier is settlePipeline for a hard drop or a hold. deferred: m went back
// into the queue behind the replayed moves, and the caller must not commit it.
func (e *Engine) settleBarrier(ctx context.Context, m MoveType) (deferred bool) {
	if !e.settlePipeline(ctx) {
		return false
	}
	e.requeueAfterReplay(m)
	return true
}

// requeueAfterReplay puts m back right behind the moves the last repair replayed.
func (e *Engine) requeueAfterReplay(m MoveType) {
	e.mu.Lock()
	n := e.lastReplayLen
	e.mu.Unlock()
	e.queueMoves(n, m)
}

// PendingDrop reports a hard drop made and not yet landed, and where it will land.
// False during a repair: the drop is computed again after it.
func (e *Engine) PendingDrop() (game.Piece, bool) {
	e.bufferedMu.Lock()
	i := slices.IndexFunc(e.bufferedMoves, isBarrier)
	queued := i >= 0 && e.bufferedMoves[i] == MoveHardDrop
	e.bufferedMu.Unlock()
	e.mu.Lock()
	committing, broken := e.pieceFrozen == MoveHardDrop, e.pipeBroken
	e.mu.Unlock()
	if broken || (!queued && !committing) {
		return game.Piece{}, false
	}
	p, ok := e.IntentPiece()
	if !ok {
		return game.Piece{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	base := e.projectionBase()
	if e.sharedBoard() {
		return game.HardDropDestinationCoop(p, base, e.playerIdx), true
	}
	return game.HardDropDestination(p, base), true
}

// settleIfBroken repairs a broken pipeline before the next move. Runs on runInput.
func (e *Engine) settleIfBroken(ctx context.Context) {
	if e.solo() {
		e.settleLocal(ctx)
		return
	}
	e.mu.Lock()
	broken := e.pipeBroken
	e.mu.Unlock()
	if broken {
		e.settlePipeline(ctx)
	}
}

// repairPipeline publishes the rollback of a broken pipeline and queues the replay
// (see above). Runs on runInput with nothing in flight.
func (e *Engine) repairPipeline(ctx context.Context) {
	e.mu.Lock()
	if !e.pipeBroken || len(e.inflight) > 0 {
		e.mu.Unlock()
		return
	}
	p := e.pipeRollback
	touched := e.pipeTouched
	replay := e.pipeReplay
	e.pipeBroken, e.pipeRollback, e.pipeTouched, e.pipeReplay = false, game.Piece{}, make(map[game.CellPos]bool), nil
	e.inflightSeq, e.pipePredictedEnd = make(map[game.CellPos]uint64), 0 // every guess is void
	if e.getMode() != ModePlayer {
		e.mu.Unlock()
		return
	}
	// Our cells the episode did not touch: moved by a crewmate's collapse.
	affected := append(affectedRowsUnion(&p, nil), e.playfield.ActiveRowsForPlayer(e.playerIdx)...)
	for k := range touched {
		affected = append(affected, k.Row)
	}
	slices.Sort(affected)
	projected := e.playfield.ProjectMove(slices.Compact(affected), &p, e.playerIdx)
	cells := diffCells(e.playfield.Rows, projected)
	seqs := e.decidedSeqsLocked(cells)
	e.mu.Unlock()

	if len(cells) > 0 {
		if e.sharedBoard() {
			e.publishMergeRetry(ctx, cells, seqs, nil, false, nil)
		} else {
			e.publishProjectedCellsNoCAS(ctx, cells)
		}
		log.Printf("engine %s: pipeline repaired: piece back at (%d,%d), %d cells", e.playerID, p.Row, p.Col, len(cells))
	}
	e.mu.Lock()
	e.lastReplayLen = len(replay)
	if len(replay) > 0 {
		e.pipeHeld = true
	}
	e.mu.Unlock()
	if len(replay) > 0 {
		e.queueMoves(0, replay...)
	}
	e.emitUpdate(EngineUpdate{Kind: UpdateStepAcked})
}

// EchoSnapshot is the board as the stream has echoed it, without the engine's own
// write-through.
func (e *Engine) EchoSnapshot() BoardSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.echoField == nil {
		return e.snapshotLocked(e.playfield)
	}
	return e.snapshotLocked(e.echoField)
}

// IntentPiece is where the piece is headed: past the steps in flight and the queued
// moves, up to a hard drop or a hold, which freezes it where it stands. During a
// repair it is the rollback point. False with no piece on the board.
func (e *Engine) IntentPiece() (game.Piece, bool) {
	moves := e.BufferedMoves()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pipeBroken {
		return e.pipeRollback, true
	}
	base := e.projectionBase()
	p := base.ActivePieceForPlayer(e.playerIdx)
	if p == nil {
		return game.Piece{}, false
	}
	cur := *p
	if isBarrier(e.pieceFrozen) {
		return cur, true
	}
	for _, m := range moves {
		if isBarrier(m) {
			break
		}
		if next, _, ok := e.stepPiece(cur, m, base); ok {
			cur = next
		}
	}
	return cur, true
}

// AckedPiece is the piece on the acked replica, or the rollback point during a repair.
// False with no piece on it.
func (e *Engine) AckedPiece() (game.Piece, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pipeBroken {
		return e.pipeRollback, true
	}
	if p := e.ackedField.ActivePieceForPlayer(e.playerIdx); p != nil {
		return *p, true
	}
	return game.Piece{}, false
}

// stepPiece plays one step on p. kick is the SRS kick a rotation used.
func (e *Engine) stepPiece(p game.Piece, m MoveType, pf *game.Playfield) (next game.Piece, kick int, ok bool) {
	next = p
	switch m {
	case MoveLeft:
		next.Col--
	case MoveRight:
		next.Col++
	case MoveDown, MoveGravity:
		next.Row++
	default:
		if e.sharedBoard() {
			return game.RotateCoopKick(p, turnOf(m), pf, e.playerIdx)
		}
		return game.RotateKick(p, turnOf(m), pf)
	}
	return next, 0, e.canPlace(next, pf)
}

// SeedActivePiece puts p on the board without publishing, for the UI's tests and
// previews.
func (e *Engine) SeedActivePiece(p game.Piece) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.playfield.SetActivePieceForPlayer(p, e.playerIdx)
	if e.echoField != nil {
		e.echoField.SetActivePieceForPlayer(p, e.playerIdx)
	}
}
