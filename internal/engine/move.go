package engine

import (
	"context"
	"math"
	"slices"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// runInput is the only goroutine that writes gameplay for this seat: moves,
// gravity, the lock delay, garbage. Its own writes therefore never race each other.
//
// Gravity is a schedule, one row per game.GravityInterval; a late wake-up owes
// every row that fell due. Rows are queued (queueGravity) and go out with the
// player's steps, and a lost one is replayed by the repair (pipeline.go).
//
// A blocked downward step never locks: landing arms the lock delay
// (lockdelay.go). Only a hard drop locks at once.
func (e *Engine) runInput(ctx context.Context) {
	interval := game.GravityInterval(e.Level()) // a rejoin starts at its level
	next := time.Now().Add(interval)            // when the next row falls due
	gravity := time.NewTimer(interval)
	defer gravity.Stop()
	housekeeping := time.NewTicker(housekeepingInterval)
	defer housekeeping.Stop()
	defer e.lockState.disarm()

	// The rising floor's clock, armed by a kick: the game's start, or a raise's
	// echo, so every engine keeps phase with the stream. On a shared board the
	// tick publishes a CAS raise and leaves re-arming to its echo; a crew of one
	// re-arms itself. raiseAnchor is when the last raise landed. raiseArmedSeq is
	// the register's sequence at arming: if it has moved, a peer raised first.
	raise := time.NewTimer(time.Hour)
	raise.Stop()
	defer raise.Stop()
	var raiseAnchor time.Time
	var raiseArmedSeq uint64
	registerSeq := func() uint64 {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.garbageOwedSeq
	}
	armRaise := func(from time.Time, seq uint64) {
		if e.survival == config.SurvivalNone {
			return
		}
		raiseAnchor, raiseArmedSeq = from, seq
		raise.Reset(max(time.Until(from.Add(game.SurvivalInterval(e.survival, e.Level()))), time.Millisecond))
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-e.survivalKick:
			if e.getMode() != ModePlayer {
				continue
			}
			armRaise(time.Now(), registerSeq())
		case <-raise.C:
			if e.getMode() != ModePlayer || !e.gameStarted.Load() {
				continue
			}
			if !e.survivalRegisters() {
				e.raiseSolo(ctx)
				armRaise(time.Now(), 0)
				continue
			}
			e.mu.Lock()
			owed, seq, raises := e.garbageOwed, e.garbageOwedSeq, e.survivalRaises
			e.mu.Unlock()
			if seq != raiseArmedSeq {
				continue // a peer raised first; its kick re-arms the clock
			}
			go e.publishSurvivalRaise(ctx, owed, seq, raises)
		case <-e.moveReady:
			// One wake-up per batch, so the timers and echoes get their turn between
			// moves. With the in-flight limit reached the queue is held, and its steps
			// go out as one batch when a slot frees; a queued hard drop or hold sends
			// them now, to commit right behind them.
			if e.pipelineFull() && !e.barrierQueued() {
				continue
			}
			// The queue behind our own drop is the next piece's; spawnPiece wakes us.
			if e.AwaitingSpawn() {
				continue
			}
			// First: the repair puts the moves behind a lost step back at the
			// queue's head.
			if e.getMode() == ModePlayer {
				e.settleIfBroken(ctx)
			}
			moves, more := e.takeMoveGroup(e.coalescing())
			if len(moves) == 0 {
				continue
			}
			if more {
				signal(e.moveReady)
			}
			if e.getMode() != ModePlayer {
				continue
			}
			before := e.activePieceSnapshot()
			e.attemptMoves(ctx, moves)
			e.updateLockDelay(before)
		case <-e.pipeRepair:
			// The last in-flight step of a broken pipeline resolved.
			if e.getMode() != ModePlayer {
				continue
			}
			e.settlePipeline(ctx)
			e.updateLockDelay(pieceSnapshot{})
		case <-e.lockState.fire:
			e.lockState.disarm()
			if e.getMode() != ModePlayer {
				continue
			}
			e.lockPieceIfGrounded(ctx)
			e.updateLockDelay(pieceSnapshot{})
		case <-e.cellUpdated:
			// The stack may have changed under the piece.
			if e.getMode() != ModePlayer {
				continue
			}
			e.updateLockDelay(pieceSnapshot{})
		case <-e.applyGarbage:
			if e.getMode() != ModePlayer {
				continue
			}
			// On this goroutine, so a raise never races our own steps.
			e.applyOwedGarbage(ctx)
		case <-e.levelChanged:
			if e.getMode() != ModePlayer {
				continue
			}
			interval = game.GravityInterval(e.Level())
			next = time.Now().Add(interval)
			gravity.Reset(interval)
			if !raiseAnchor.IsZero() {
				armRaise(raiseAnchor, raiseArmedSeq)
			}
		case now := <-gravity.C:
			if e.getMode() != ModePlayer {
				return // out of the game: gravity and this loop end
			}
			// This row, and one per interval the wake-up is late. The schedule keeps
			// its phase.
			owed := max(1, 1+int(now.Sub(next)/interval))
			next = next.Add(time.Duration(owed) * interval)
			gravity.Reset(max(next.Sub(now), time.Millisecond))
			if e.queueGravity(owed) == 0 {
				e.updateLockDelay(pieceSnapshot{})
			}
		case <-housekeeping.C:
			if e.getMode() != ModePlayer {
				return
			}
			e.retrySpawnIfPending(ctx)

			if e.gameStarted.Load() {
				e.vacateIdlePeers(ctx)
			}

			// Owed garbage whose signal was used up by a lost gate.
			if e.gameMode != config.ModeCooperative || e.survivalRegisters() {
				e.mu.Lock()
				deficit := e.garbageOwed - e.txnApplied
				e.mu.Unlock()
				if deficit > 0 {
					signal(e.applyGarbage)
				}
			}

			// A raise lost with no echo leaves every clock unarmed: after two
			// intervals, start again.
			if e.survivalRegisters() && e.gameStarted.Load() && !raiseAnchor.IsZero() &&
				time.Since(raiseAnchor) > 2*game.SurvivalInterval(e.survival, e.Level()) {
				armRaise(time.Now(), registerSeq())
			}
		}
	}
}

// housekeepingInterval paces the backstops: deferred spawn, idle peers, garbage,
// raise clock.
const housekeepingInterval = time.Second

// queueGravity queues up to n rows of gravity, as many as the piece, once the
// queue is played out, can still fall; it returns how many. None while a hard drop
// or a hold is pending or the next piece is on its way: they would fall on the
// wrong piece.
func (e *Engine) queueGravity(n int) int {
	if e.AwaitingSpawn() || e.PieceCommitting() || e.barrierQueued() {
		return 0
	}
	p, ok := e.IntentPiece()
	if !ok {
		return 0
	}
	e.mu.Lock()
	base := e.projectionBase()
	room := 0
	for p.Row++; room < n && e.canPlace(p, base); p.Row++ {
		room++
	}
	e.mu.Unlock()
	if room > 0 {
		e.queueMoves(math.MaxInt, slices.Repeat([]MoveType{MoveGravity}, room)...)
	}
	return room
}

// dropQueuedGravity forgets rows owed to a piece that is gone. Safe under e.mu.
func (e *Engine) dropQueuedGravity() {
	e.dropQueued(func(m MoveType) bool { return m == MoveGravity })
}

// dropQueued takes the moves drop picks out of the queue, and returns how many. Safe
// under e.mu.
func (e *Engine) dropQueued(drop func(MoveType) bool) int {
	e.bufferedMu.Lock()
	before := len(e.bufferedMoves)
	e.bufferedMoves = slices.DeleteFunc(e.bufferedMoves, drop)
	dropped := before - len(e.bufferedMoves)
	e.bufferedMu.Unlock()
	if dropped > 0 {
		e.emitUpdate(EngineUpdate{Kind: UpdateBufferedMoves})
	}
	return dropped
}

// attemptMoves plays a run of steps on the optimistic board, a blocked one being a
// no-op, and publishes the whole way as one batch. A hard drop or a hold is always
// alone.
func (e *Engine) attemptMoves(ctx context.Context, moves []MoveType) {
	if m := moves[0]; isBarrier(m) {
		// Shown where it stands until the commit; keys pressed meanwhile are the next
		// piece's.
		e.freezePiece(m)
		defer e.freezePiece(MoveDown)
		switch {
		case m == MoveHold:
			e.attemptHold(ctx)
		case !e.activePieceSnapshot().ok:
		case e.sharedBoard():
			e.publishHardDropCoop(ctx)
		default:
			e.publishHardDrop(ctx)
		}
		return
	}
	e.mu.Lock()
	base := e.projectionBase()
	p := base.ActivePieceForPlayer(e.playerIdx)
	if p == nil {
		e.mu.Unlock()
		return
	}
	cur := *p
	for _, m := range moves {
		// Blocked by the stack, the lock delay takes over; by a teammate's falling
		// piece, the next tick tries again.
		if next, kick, ok := e.stepPiece(cur, m, base); ok {
			cur = next
			e.noteStep(m, kick)
		}
	}
	if cur == *p {
		e.mu.Unlock()
		return
	}
	affected := e.sweepRowsLocked(base, affectedRowsUnion(p, &cur))
	cells := diffCells(base.Rows, base.ProjectMove(affected, &cur, e.playerIdx))
	seqs := e.decidedSeqsLocked(cells)
	e.mu.Unlock()
	e.publishStep(ctx, cells, seqs, *p, cur, moves)
}

// strayRowsLocked returns the rows, outside affected, holding an active cell of
// this seat on a shared board: cells left behind, for the write to vacate in the
// same batch. Only with nothing in flight: a stray on a cell an unacked step wrote
// would go out with no expectation. e.mu held.
func (e *Engine) strayRowsLocked(base *game.Playfield, affected []int) []int {
	if !e.sharedBoard() || len(e.inflight) > 0 {
		return nil
	}
	var out []int
	for _, r := range base.ActiveRowsForPlayer(e.playerIdx) {
		if !slices.Contains(affected, r) {
			out = append(out, r)
		}
	}
	return out
}

// sweepRowsLocked adds the stray rows to affected. e.mu held.
func (e *Engine) sweepRowsLocked(base *game.Playfield, affected []int) []int {
	return append(affected, e.strayRowsLocked(base, affected)...)
}

// affectedRowsUnion returns the rows either piece touches; both may be nil.
func affectedRowsUnion(oldPiece, newPiece *game.Piece) []int {
	var rows []int
	for _, p := range []*game.Piece{oldPiece, newPiece} {
		if p == nil {
			continue
		}
		for _, c := range p.Cells() {
			if !slices.Contains(rows, c[0]) {
				rows = append(rows, c[0])
			}
		}
	}
	return rows
}

func (e *Engine) publishHardDrop(ctx context.Context) {
	// A repair's replay goes first: the drop is back in the queue.
	if e.settleBarrier(ctx, MoveHardDrop) {
		return
	}
	e.mu.Lock()
	p := e.playfield.ActivePieceForPlayer(e.playerIdx)
	if p == nil {
		e.mu.Unlock()
		return
	}
	dest := game.HardDropDestination(*p, e.playfield)
	e.noteHardDrop(*p, dest, true)
	cells := diffCells(e.playfield.Rows, e.playfield.ProjectHardDrop(affectedRowsUnion(p, &dest), dest, e.playerIdx, true))
	e.mu.Unlock()

	e.publishProjectedCellsNoCAS(ctx, cells)
	e.noteLockSent(true)
}

func (e *Engine) publishHardDropCoop(ctx context.Context) {
	if e.settleBarrier(ctx, MoveHardDrop) {
		return
	}
	// If the board moved under the lock, the piece is still falling: drop it again to
	// the landing that is there now, a few times at most.
	for attempt := 1; ; attempt++ {
		e.awaitTransformWhole(ctx)
		e.mu.Lock()
		p := e.playfield.ActivePieceForPlayer(e.playerIdx)
		if p == nil {
			e.mu.Unlock()
			return
		}
		dest := game.HardDropDestinationCoop(*p, e.playfield, e.playerIdx)
		below := dest
		below.Row++
		locks := !game.CanPlace(below, e.playfield) // not on another player's falling piece
		e.noteHardDrop(*p, dest, locks)
		affected := e.sweepRowsLocked(e.playfield, affectedRowsUnion(p, &dest))
		cells := diffCells(e.playfield.Rows, e.playfield.ProjectHardDrop(affected, dest, e.playerIdx, locks))
		lock := e.intentLocked(*p, dest, cells, locks)
		e.mu.Unlock()

		if e.testHookBeforeLockPublish != nil {
			e.testHookBeforeLockPublish()
		}
		_, moved := e.publishMergeRetry(ctx, cells, nil, p.Cells(), false, lock)
		if moved == nil {
			break
		}
		if attempt >= hardDropFootingRetries || !e.awaitMoved(ctx, moved) {
			e.emitCASFlash(p.Cells(), nil)
			break
		}
	}
	e.noteLockSent(true)
}

// hardDropFootingRetries bounds how often a hard drop is decided again.
const hardDropFootingRetries = 4

// footingCatchUp is how long the replica may take to receive a transform already
// on the stream.
const footingCatchUp = 250 * time.Millisecond

// awaitMoved waits for the replica to pass what turned a lock away and to hold no
// transform in part. False on timeout or stop.
func (e *Engine) awaitMoved(ctx context.Context, cell *movedCell) bool {
	return e.awaitReplica(ctx, func() bool {
		if e.transformOpenLocked() {
			return false
		}
		if cell.txn {
			return e.txnSeq != cell.seq
		}
		return e.playfield.CellLastSeq(cell.pos.Row, cell.pos.Col) != cell.seq
	})
}

// awaitTransformWhole waits for the replica to hold no transform in part.
func (e *Engine) awaitTransformWhole(ctx context.Context) bool {
	return e.awaitReplica(ctx, func() bool { return !e.transformOpenLocked() })
}

// awaitReplica polls ok under e.mu for footingCatchUp at most; false on timeout or
// stop.
func (e *Engine) awaitReplica(ctx context.Context, ok func() bool) bool {
	deadline := time.Now().Add(footingCatchUp)
	for {
		e.mu.Lock()
		done := ok()
		e.mu.Unlock()
		if done {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Millisecond):
		}
	}
}

// turnOf is a rotation move's turn.
func turnOf(m MoveType) game.Turn {
	switch m {
	case RotateCCW:
		return game.TurnCCW
	case Rotate180:
		return game.Turn180
	}
	return game.TurnCW
}
