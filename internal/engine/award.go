package engine

import "jetris/internal/game"

// lockAward is what a lock is worth beyond its lines. Armed by the publish that locks
// the piece and consumed by handleLockIn. Guarded by e.mu.
type lockAward struct {
	spin       game.TSpin
	dropPoints int
}

// noteStep records a step for the scoring: a rotation and its kick, for the T-spin
// check, forgotten by any other move; a player's soft drop earns a point. e.mu held.
func (e *Engine) noteStep(move MoveType, kick int) {
	switch move {
	case RotateCW, RotateCCW, Rotate180:
		e.spin = game.SpinState{Rotated: true, Kick: kick, Half: move == Rotate180}
		return
	case MoveDown:
		e.softDropCells++
	}
	e.spin.Rotated = false
}

// noteHardDrop records a drop from from to dest and, when it locks, arms the award; a
// piece locking where it stands drops nowhere. A drop of zero cells keeps the rotation,
// and so the T-spin. e.mu held.
func (e *Engine) noteHardDrop(from, dest game.Piece, locks bool) {
	fell := dest.Row - from.Row
	if fell > 0 {
		e.spin.Rotated = false
	}
	if locks {
		e.lockAward = lockAward{
			spin:       game.DetectSpin(dest, e.playfield, e.spin),
			dropPoints: game.DropPoints(e.softDropCells, fell),
		}
	}
}

// accountLock scores a lock that cleared lines rows and left the board as after. Any
// clear extends the combo; a quad or a T-spin clear extends the Back-to-Back chain and
// any other breaks it; a lock without a clear ends only the combo. level is the one
// before the clear. e.mu held.
func (e *Engine) accountLock(lines int, award lockAward, after []game.Row, level int) (game.Clear, int) {
	clear := game.Clear{Lines: lines, Spin: award.spin}
	if lines > 0 {
		clear.Combo = e.comboRun
		clear.Perfect = game.IsPerfectClear(after)
		clear.BackToBack = e.b2bChain && clear.Difficult()
		e.comboRun++
		e.b2bChain = clear.Difficult()
	} else {
		e.comboRun = 0
	}
	return clear, clear.Points(level) + award.dropPoints
}

// resetPieceScoring starts the account of a new piece. e.mu held.
func (e *Engine) resetPieceScoring() {
	e.spin = game.SpinState{}
	e.softDropCells = 0
	e.lockAward = lockAward{}
}

// awardFromEvent is the clear an event describes.
func awardFromEvent(ev GameEvent) game.Clear {
	return game.Clear{
		Lines:      ev.LinesCleared,
		Spin:       game.TSpin(ev.TSpin),
		BackToBack: ev.BackToBack,
		Combo:      ev.Combo,
		Perfect:    ev.Perfect,
	}
}
