package engine

import (
	"context"
	"maps"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// Lock delay: a piece locks config.LockDelay after landing. A successful shift or
// rotation at rest restarts the timer, up to config.LockDelayMoveResets times until the
// piece reaches a new lowest row. Leaving the stack stops it. A piece resting on
// another player's falling piece has not landed.
//
// All of it runs on runInput, so a lock never races the engine's own moves.

// lockDelayState times the current piece's lock (runInput only).
type lockDelayState struct {
	timer    *time.Timer
	fire     <-chan time.Time // nil while no lock is pending
	tracking bool
	gen      uint64 // spawnGen of the piece being timed
	lowest   int    // lowest row any of its cells has reached
	resets   int    // restarts since then
}

func (s *lockDelayState) arm(d time.Duration) {
	s.disarm()
	s.timer = time.NewTimer(d)
	s.fire = s.timer.C
}

func (s *lockDelayState) disarm() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.fire = nil
}

// pieceSnapshot is the piece before a move, to tell whether it moved. The zero value
// means no move was made.
type pieceSnapshot struct {
	p  game.Piece
	ok bool
}

func (e *Engine) activePieceSnapshot() pieceSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := e.projectionBase().ActivePieceForPlayer(e.playerIdx); p != nil {
		return pieceSnapshot{p: *p, ok: true}
	}
	return pieceSnapshot{}
}

func lowestRow(p game.Piece) int {
	low := -1
	for _, c := range p.Cells() {
		low = max(low, c[0])
	}
	return low
}

// updateLockDelay re-times the lock after anything that may have moved the piece or
// the stack. before is the piece before a move, if one was made.
func (e *Engine) updateLockDelay(before pieceSnapshot) {
	s := &e.lockState
	e.mu.Lock()
	// the piece as steered, steps in flight included
	base := e.projectionBase()
	p := base.ActivePieceForPlayer(e.playerIdx)
	var grounded bool
	if p != nil {
		down := *p
		down.Row++
		grounded = !game.CanPlace(down, base)
	}
	gen := e.spawnGen.Load() // changes under e.mu
	e.mu.Unlock()

	if p == nil {
		s.disarm()
		s.tracking = false
		return
	}
	low := lowestRow(*p)
	if !s.tracking || s.gen != gen {
		s.tracking, s.gen, s.lowest, s.resets = true, gen, low, 0
	} else if low > s.lowest {
		s.lowest, s.resets = low, 0
	}
	if !grounded {
		s.disarm()
		return
	}
	if s.fire == nil {
		s.arm(e.lockDelay) // just landed
		return
	}
	if before.ok && before.p != *p && s.resets < config.LockDelayMoveResets {
		s.resets++
		s.arm(e.lockDelay)
	}
}

// lockPieceIfGrounded locks the piece where it rests when the timer fires, unless the
// stack changed and it can fall again.
func (e *Engine) lockPieceIfGrounded(ctx context.Context) {
	// A repair's replay goes first; the lock is re-timed after it.
	if e.settlePipeline(ctx) {
		return
	}
	e.mu.Lock()
	p := e.playfield.ActivePieceForPlayer(e.playerIdx)
	if p == nil {
		e.mu.Unlock()
		return
	}
	down := *p
	down.Row++
	// With a transform in part it is no board to settle a piece on: the lock is
	// re-timed.
	if game.CanPlace(down, e.playfield) || e.sharedBoard() && e.transformOpenLocked() {
		e.mu.Unlock()
		return
	}
	e.noteHardDrop(*p, *p, true)
	affected := affectedRowsUnion(p, nil)
	rows := e.playfield.ProjectLock(affected, e.playerIdx)
	// Our stray cells go with the lock.
	maps.Copy(rows, e.playfield.ProjectMove(e.strayRowsLocked(e.playfield, affected), nil, e.playerIdx))
	cells := diffCells(e.playfield.Rows, rows)
	lock := e.intentLocked(*p, *p, cells, true)
	e.mu.Unlock()

	if e.sharedBoard() {
		// If the board moved under the lock nothing is written, and the piece falls on.
		if e.testHookBeforeLockPublish != nil {
			e.testHookBeforeLockPublish()
		}
		e.publishMergeRetry(ctx, cells, nil, p.Cells(), false, lock)
	} else {
		e.publishProjectedCellsNoCAS(ctx, cells)
	}
	e.noteLockSent(false)
}
