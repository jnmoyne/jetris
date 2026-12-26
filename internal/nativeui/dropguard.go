package nativeui

// The accidental-drop guard: the HANDLING section's GUARD knob, in ms (0 =
// off). When a piece locks on its own, a hard drop pressed for it would take
// the next piece instead. So after a lock the player did not make, the hard
// drop is refused until the next piece is on the board and for the knob's
// window past that. A lock from the player's own hard drop guards nothing.
// Every other move can be undone and is never refused.

import (
	"time"

	"jetris/internal/engine"
)

// dropGuard watches one board's pieces go by. The piece index says a lock went
// by even when no frame saw the board without a piece; on a far server frames
// do see the gap, for a round trip after the index moved. Each hard drop the
// player makes is owed one lock-in, and a lock nobody owes is the accident. UI
// goroutine only.
type dropGuard struct {
	seen  bool      // idx has been read: the first frame arms nothing
	idx   uint64    // Engine.PieceIdx
	owed  int       // the player's hard drops whose lock-ins have not come back
	own   bool      // the last lock-in was owed: the gap behind it is the player's
	armed bool      // a lock nobody owed: waiting for the next piece
	until time.Time // the window past that piece's arrival
}

// observe feeds the guard a frame; d is the knob.
func (g *dropGuard) observe(idx uint64, hasPiece bool, now time.Time, d time.Duration) {
	if !g.seen {
		g.seen, g.idx = true, idx
		return
	}
	if idx != g.idx {
		g.idx = idx
		if g.owed > 0 {
			g.owed, g.own = g.owed-1, true
		} else {
			g.own, g.armed = false, g.armed || d > 0
		}
	}
	if !hasPiece {
		// The gap of a lock the player did not make.
		g.armed = g.armed || g.owed == 0 && !g.own && d > 0
		return
	}
	g.own = false
	if g.armed {
		g.armed, g.until = false, now.Add(d)
	}
}

// blocked reports whether a hard drop must be refused now.
func (g *dropGuard) blocked(now time.Time, d time.Duration) bool {
	return d > 0 && (g.armed || now.Before(g.until))
}

// spend counts a hard drop the player made.
func (g *dropGuard) spend() { g.owed++ }

// observeDropGuard feeds the guard the frame's board. Call it before any
// handler that can hard-drop. Inactive frames reset it, so the last lock of one
// game cannot refuse the first drop of the next.
func (a *App) observeDropGuard(gtx C, eng *engine.Engine, active bool) {
	if !active {
		a.dropGuard = dropGuard{}
		return
	}
	// An engine that has not started has an empty board, not a gap.
	hasPiece := !eng.Started() || eng.HasActivePiece()
	a.dropGuard.observe(eng.PieceIdx(), hasPiece, gtx.Now, millis(a.dropGuardMs))
}

// hardDrop is every hard drop the player makes, whatever the input: the guard
// sits here. A refused drop is not held for the next piece.
func (a *App) hardDrop(gtx C, eng *engine.Engine) {
	if a.dropGuard.blocked(gtx.Now, millis(a.dropGuardMs)) {
		return
	}
	a.dropGuard.spend()
	eng.HardDrop()
}
