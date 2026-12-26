package engine

import (
	"context"
	"log"
	"maps"
	"slices"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// The solo journal.
//
// A one-seat cooperative game has one writer, so nothing is guarded: the game is
// played on the local board (e.playfield) at once, clears and spawns included, and
// every write goes out behind it as a batch with no expectation, not waited for.
// Batches leave under e.mu, so the stream has them in the order played.
//
// ackedField and echoField trail the local board, for display. The echo drives
// nothing: publishLocal detects the lock-in itself.
//
// Sync mode lets one batch out at a time, the moves made meanwhile going out
// together; the other modes have no in-flight limit.
//
// A batch that does not commit is the link's failure. The local board is never rolled
// back: soloLost is noted and, once nothing is in flight, the cells the stream lacks
// are journaled again (resyncLocal).

// solo reports whether this engine is the only writer to its game. False before Start
// has read the seat count, and for a spectator.
func (e *Engine) solo() bool {
	return e.gameMode == config.ModeCooperative && e.playerCount == 1 && e.initialMode == ModePlayer
}

// publishLocal writes cells to the local board and sends them as one batch, under e.mu
// (locked: the caller holds it). It also detects the lock-in, so a lock, its clear and
// the next spawn follow each other in the journal.
func (e *Engine) publishLocal(ctx context.Context, cells map[game.CellPos]game.Cell, locked bool) {
	if len(cells) == 0 {
		return
	}
	keys := orderedCellKeys(cells)
	updates := make([]natspkg.CellUpdate, len(keys))
	rows := make(map[int]bool, 4)
	e.lockUnless(locked)
	for i, k := range keys {
		updates[i] = e.cellUpdate(k, cells[k])
		updates[i].Expect = natspkg.ExpectNone
		e.playfield.Apply(k.Row, k.Col, cells[k], 0) // seq 0: taken unconditionally
		rows[k.Row] = true
	}
	step := &inflightStep{keys: keys, cells: cells, hook: e.testHookBeforeStepResolve}
	e.inflight = append(e.inflight, step)
	if hook := e.testHookBeforeStepSend; hook != nil {
		hook(updates)
	}
	step.t0 = time.Now()
	fut, err := natspkg.PublishMoveAtomicallyAsync(e.js, updates)
	if err != nil {
		log.Printf("engine %s: journal batch: %v", e.playerID, err)
		e.removeInflight(step)
		e.soloLost = true
	} else {
		step.fut = fut
		go e.awaitStep(ctx, step)
	}
	// Cleared first: the clear and the spawn come back through here.
	hasActive := e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
	if e.hadActivePiece && !hasActive && e.getMode() == ModePlayer {
		e.hadActivePiece = false
		e.handleLockIn(ctx)
		hasActive = e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
	}
	e.hadActivePiece = hasActive
	e.unlockUnless(locked)
	e.emitUpdate(EngineUpdate{Kind: UpdatePlayfield, ChangedRows: slices.Sorted(maps.Keys(rows))})
}

// settleLocal is the solo settlePipeline: sync mode waits for the batch in flight, and
// once nothing is, a lost batch is journaled again. Runs on runInput.
func (e *Engine) settleLocal(ctx context.Context) {
	for {
		e.mu.Lock()
		idle, lost := len(e.inflight) == 0, e.soloLost
		e.mu.Unlock()
		if idle {
			if lost {
				e.resyncLocal(ctx)
			}
			return
		}
		if e.PublishMode() != PublishSync {
			return
		}
		select {
		case <-e.pipeChanged:
		case <-ctx.Done():
			return
		}
	}
}

// resyncLocal journals every cell the acked replica lacks. Runs on runInput with
// nothing in flight.
func (e *Engine) resyncLocal(ctx context.Context) {
	e.mu.Lock()
	if !e.soloLost || len(e.inflight) > 0 {
		e.mu.Unlock()
		return
	}
	e.soloLost = false
	cells := changedCells(e.ackedField.Rows, e.playfield.Rows)
	e.publishLocal(ctx, cells, true)
	e.mu.Unlock()
	log.Printf("engine %s: local board journaled again after a lost batch: %d cells", e.playerID, len(cells))
}

// raiseSolo raises the floor of a crew of one on the local board, with the rows and
// holes a crew's board would get from the same seed.
func (e *Engine) raiseSolo(ctx context.Context) {
	rows := game.SurvivalRaiseRows(e.survival, e.seed, e.soloRaises+1)
	if rows <= 0 {
		return
	}
	e.mu.Lock()
	holes := game.SurvivalHoles(e.playfield.Width, e.garbageHoles, e.soloRaised, rows, e.randomGarbageHoles, e.seed)
	projected, topped, full := e.playfield.ProjectShrinkCascade(rows, e.playerIdx, holes)
	out := full || slices.Contains(topped, e.playerIdx)
	if out {
		e.hadActivePiece = false
	}
	e.soloRaises++
	e.soloRaised += rows
	e.publishLocal(ctx, changedCells(e.playfield.Rows, projected), true)
	e.mu.Unlock()
	e.emitFullBoardRerender()
	if out {
		e.handleTopOut(ctx, false)
		return
	}
	// The stack may have met the piece.
	e.updateLockDelay(pieceSnapshot{})
}

// publishEvent sends a game event without waiting: the ack would put a round trip
// before the next piece. The connection keeps the events in order.
func (e *Engine) publishEvent(subject string, data []byte) {
	if _, err := e.js.PublishAsync(subject, data); err != nil {
		log.Printf("engine %s: publish event: %v", e.playerID, err)
	}
}
