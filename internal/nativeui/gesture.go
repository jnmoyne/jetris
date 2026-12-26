package nativeui

// Touch gestures on the playfield and the empty room around it:
//
//	swipe left / right  shift the piece, a column per cell of travel
//	tap the left half   rotate counter-clockwise
//	tap the right half  rotate clockwise
//	tap, two fingers    half turn
//	drag down           soft drop, a row per cell of travel
//	flick down          hard drop
//	swipe up            hold (games with the hold rule)
//
// Only touch presses gesture: a mouse click on the board just takes the keys
// back (handleGameFocus). Every finger is its own gesture, except two pressed
// within chordWindow of each other: their only move is the two-finger tap,
// fired by the first to lift, and once either leaves the slop or holds too long
// both are inert. (Do not rely on seeing a pointer id twice: Gio's browser
// backend never reuses one on iOS.)
//
// A move is a round trip, so a drag steps toward a target set by the finger's
// whole travel and queues only a few moves ahead: the piece follows where the
// finger is, not where it has been. While a finger is fast and heading down
// nothing steps, so a flick is a clean hard drop and not one behind a burst of
// soft drops.

import (
	"image"
	"math"
	"slices"
	"time"

	"gioui.org/f32"
	"gioui.org/io/event"
	"gioui.org/io/pointer"
	"gioui.org/io/semantic"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"

	"jetris/internal/engine"
)

const (
	// How far a finger may wander and still be tapping.
	gestureSlop = unit.Dp(12)
	// The upward travel that holds the piece.
	holdSwipe = unit.Dp(48)
	// The longest press that still rotates on release.
	tapMaxDur = 300 * time.Millisecond
	// The longest gap between two presses that make a two-finger tap: a thumb
	// resting on the board's edge is no partner.
	chordWindow = 100 * time.Millisecond
	// A flick needs both this downward speed (dp/ms, over velocityWindow) and
	// this travel, since a hard drop cannot be undone.
	flickVelocity  = 1.2
	flickMinTravel = unit.Dp(40)
	velocityWindow = 80 * time.Millisecond
	// How long after its press a gesture can still be a flick. Past it a fast
	// finger is a fast soft drop, and steps.
	flickWindow = 200 * time.Millisecond
	// A finger that sent no event for this long has stopped: a still one sends
	// nothing, so its last speed would stand.
	gestureStill = 120 * time.Millisecond
	// How many moves a drag queues ahead of the engine.
	gestureBufferCap = 6
	gestureSamples   = 8
	// Past it the oldest finger is forgotten: its release never came.
	maxFingers = 4
	// The most moves held for the next piece.
	maxHeldMoves = 12
	// The surface's semantic label, which the tests find it by.
	playfieldLabel = "playfield"
)

// gesturePhase is a finger's state between press and release.
type gesturePhase uint8

const (
	gestureUndecided gesturePhase = iota // within the slop: a tap unless it moves
	gestureDrag                          // the piece follows the finger
	gestureUp                            // a hold once it reaches holdSwipe, a drag if it turns
	gestureDone                          // made its one move: inert until release
)

type gestureSample struct {
	pos f32.Point
	t   time.Duration
}

// boardGesture is the recognizer: a pure state machine fed pointer events,
// reporting moves through a callback. UI goroutine only.
type boardGesture struct {
	// The playfield's width and cell in px, set by the last layout.
	fieldW, cell int
	// The fingers down, oldest first.
	fingers []*fingerGesture
}

// fingerGesture is one finger's gesture, press to release.
type fingerGesture struct {
	id          pointer.ID
	phase       gesturePhase
	start, last f32.Point
	t0          time.Duration
	// The drag began sideways, so a column takes half a cell of travel. One
	// that began downward needs a whole cell, so a soft drop's wobble never
	// shifts the piece.
	horiz bool
	// The steps emitted so far: signed columns, and rows.
	stepsX, stepsY int
	// A ring of the latest positions, for the velocity, and the frame time of
	// the latest event.
	samples [gestureSamples]gestureSample
	n       int
	seenAt  time.Time
}

// setField records the playfield's geometry. A change under a finger drops the
// gestures in flight rather than mixing two frames of reference.
func (g *boardGesture) setField(w, cell int) {
	if w != g.fieldW || cell != g.cell {
		g.reset()
	}
	g.fieldW, g.cell = w, cell
}

// reset forgets every finger but not the geometry.
func (g *boardGesture) reset() { g.fingers = nil }

// finger is the tracked finger of pointer id, nil if none.
func (g *boardGesture) finger(id pointer.ID) *fingerGesture {
	for _, f := range g.fingers {
		if f.id == id {
			return f
		}
	}
	return nil
}

func (g *boardGesture) forget(id pointer.ID) {
	g.fingers = slices.DeleteFunc(g.fingers, func(f *fingerGesture) bool { return f.id == id })
}

// partners are the other fingers of f's chord: pressed within chordWindow of it
// and still undecided.
func (g *boardGesture) partners(f *fingerGesture) []*fingerGesture {
	var ps []*fingerGesture
	for _, p := range g.fingers {
		if p == f || p.phase != gestureUndecided {
			continue
		}
		if gap := p.t0 - f.t0; gap > chordWindow || gap < -chordWindow {
			continue
		}
		ps = append(ps, p)
	}
	return ps
}

// feed advances the recognizer by one event. room is how many steps the move
// buffer can take; the room left is returned. A release's own move ignores it.
func (g *boardGesture) feed(ev pointer.Event, m unit.Metric, now time.Time, room int, emit func(engine.MoveType)) int {
	if ev.Kind == pointer.Cancel {
		// No pointer named: the browser's touchcancel, or the router's own.
		g.reset()
		return room
	}
	if ev.Source != pointer.Touch {
		return room
	}
	switch ev.Kind {
	case pointer.Press:
		// A tracked finger pressing again lost its release: start it over.
		g.forget(ev.PointerID)
		if len(g.fingers) >= maxFingers {
			g.fingers = g.fingers[1:]
		}
		f := &fingerGesture{id: ev.PointerID, start: ev.Position, last: ev.Position, t0: ev.Time}
		f.sample(ev.Position, ev.Time, now)
		g.fingers = append(g.fingers, f)
	case pointer.Drag:
		if f := g.finger(ev.PointerID); f != nil {
			room = f.drag(g, ev, m, now, room, emit)
		}
	case pointer.Release:
		if f := g.finger(ev.PointerID); f != nil {
			room = f.release(g, ev, m, now, room, emit)
			g.forget(ev.PointerID)
		}
	}
	return room
}

// step emits the moves that bring the piece up to every finger's targets, at
// most room of them, and returns the room left. Called every frame, so a drag
// that outran the buffer or stopped catches up.
func (g *boardGesture) step(m unit.Metric, now time.Time, room int, emit func(engine.MoveType)) int {
	for _, f := range g.fingers {
		room = f.step(g, m, now, room, emit)
	}
	return room
}

// pending reports steps asked for and not emitted yet.
func (g *boardGesture) pending() bool {
	for _, f := range g.fingers {
		if f.pending(g) {
			return true
		}
	}
	return false
}

func (f *fingerGesture) sample(pos f32.Point, t time.Duration, now time.Time) {
	f.samples[f.n%gestureSamples] = gestureSample{pos: pos, t: t}
	f.n++
	f.seenAt = now
}

// velocity is the finger's recent speed in dp/ms: the newest sample against the
// oldest within velocityWindow, or against the one before it.
func (f *fingerGesture) velocity(m unit.Metric) f32.Point {
	if f.n < 2 || m.PxPerDp <= 0 {
		return f32.Point{}
	}
	newest := f.samples[(f.n-1)%gestureSamples]
	oldest := f.samples[(f.n-2)%gestureSamples]
	for i := 3; i <= min(f.n, gestureSamples); i++ {
		s := f.samples[(f.n-i)%gestureSamples]
		if newest.t-s.t > velocityWindow {
			break
		}
		oldest = s
	}
	dt := float32(newest.t-oldest.t) / float32(time.Millisecond)
	if dt <= 0 {
		return f32.Point{}
	}
	d := newest.pos.Sub(oldest.pos)
	return f32.Pt(d.X/dt/m.PxPerDp, d.Y/dt/m.PxPerDp)
}

// fast reports a possible flick in progress, during which nothing steps.
func (f *fingerGesture) fast(m unit.Metric, now time.Time) bool {
	if now.Sub(f.seenAt) > gestureStill || f.samples[(f.n-1)%gestureSamples].t-f.t0 > flickWindow {
		return false
	}
	v := f.velocity(m)
	return v.Y >= flickVelocity && v.Y > absf(v.X)
}

// flick reports a release that hard-drops.
func (f *fingerGesture) flick(m unit.Metric, now time.Time) bool {
	return f.fast(m, now) && f.last.Y-f.start.Y >= float32(m.Dp(flickMinTravel))
}

// targets are the columns (signed) and rows the finger's travel asks for.
// Rising never counts as rows.
func (f *fingerGesture) targets(g *boardGesture) (tx, ty int) {
	d, c := f.last.Sub(f.start), float64(g.cell)
	x := float64(d.X) / c
	if f.horiz {
		x = math.Round(x)
	}
	return int(x), int(float64(max(0, d.Y)) / c)
}

// step is flush unless the finger may be flicking.
func (f *fingerGesture) step(g *boardGesture, m unit.Metric, now time.Time, room int, emit func(engine.MoveType)) int {
	if f.fast(m, now) {
		return room
	}
	return f.flush(g, room, emit)
}

// flush emits the moves up to the finger's targets, whatever its speed: a drag
// released short of a flick is still owed its travel.
func (f *fingerGesture) flush(g *boardGesture, room int, emit func(engine.MoveType)) int {
	if f.phase != gestureDrag || g.cell <= 0 {
		return room
	}
	tx, ty := f.targets(g)
	for room > 0 && f.stepsX < tx {
		emit(engine.MoveRight)
		f.stepsX++
		room--
	}
	for room > 0 && f.stepsX > tx {
		emit(engine.MoveLeft)
		f.stepsX--
		room--
	}
	for room > 0 && f.stepsY < ty {
		emit(engine.MoveDown)
		f.stepsY++
		room--
	}
	return room
}

func (f *fingerGesture) pending(g *boardGesture) bool {
	if f.phase != gestureDrag || g.cell <= 0 {
		return false
	}
	tx, ty := f.targets(g)
	return f.stepsX != tx || f.stepsY < ty
}

// strayed reports a finger past the slop.
func (f *fingerGesture) strayed(m unit.Metric) bool {
	d, slop := f.last.Sub(f.start), float32(m.Dp(gestureSlop))
	return d.X*d.X+d.Y*d.Y > slop*slop
}

func (f *fingerGesture) drag(g *boardGesture, ev pointer.Event, m unit.Metric, now time.Time, room int, emit func(engine.MoveType)) int {
	f.last = ev.Position
	f.sample(ev.Position, ev.Time, now)
	d := ev.Position.Sub(f.start)
	if f.phase == gestureUndecided {
		if !f.strayed(m) {
			return room
		}
		if ps := g.partners(f); len(ps) > 0 {
			// Two fingers swiping are no gesture: the chord is over.
			f.phase = gestureDone
			for _, p := range ps {
				p.phase = gestureDone
			}
			return room
		}
		if -d.Y > absf(d.X) {
			f.phase = gestureUp
		} else {
			f.phase = gestureDrag
			f.horiz = absf(d.X) >= absf(d.Y)
		}
	}
	if f.phase == gestureUp {
		if -d.Y >= float32(m.Dp(holdSwipe)) {
			emit(engine.MoveHold)
			f.phase = gestureDone
		} else if -d.Y <= absf(d.X) {
			// Turned sideways or came back down: a drag after all, measured
			// from the press.
			f.phase = gestureDrag
			f.horiz = absf(d.X) >= absf(d.Y)
		}
	}
	return f.step(g, m, now, room, emit)
}

func (f *fingerGesture) release(g *boardGesture, ev pointer.Event, m unit.Metric, now time.Time, room int, emit func(engine.MoveType)) int {
	f.last = ev.Position
	f.sample(ev.Position, ev.Time, now)
	switch f.phase {
	case gestureUndecided:
		// Whatever this finger made, the others of its chord make nothing.
		ps := g.partners(f)
		for _, p := range ps {
			p.phase = gestureDone
		}
		switch {
		case ev.Time-f.t0 > tapMaxDur || f.strayed(m):
		case len(ps) > 0:
			emit(engine.Rotate180)
		case f.start.X < float32(g.fieldW)/2:
			emit(engine.RotateCCW)
		default:
			emit(engine.RotateCW)
		}
	case gestureDrag:
		if f.flick(m, now) {
			// The steps the flick held back are moot.
			emit(engine.MoveHardDrop)
		} else {
			room = f.flush(g, room, emit)
		}
	}
	return room
}

func absf(x float32) float32 {
	if x < 0 {
		return -x
	}
	return x
}

// moveFor is the engine call that makes each move.
var moveFor = map[engine.MoveType]func(*engine.Engine){
	engine.MoveLeft:     (*engine.Engine).MoveLeft,
	engine.MoveRight:    (*engine.Engine).MoveRight,
	engine.MoveDown:     (*engine.Engine).MoveDown,
	engine.RotateCW:     (*engine.Engine).RotateCW,
	engine.RotateCCW:    (*engine.Engine).RotateCCW,
	engine.Rotate180:    (*engine.Engine).Rotate180,
	engine.MoveHardDrop: (*engine.Engine).HardDrop,
	engine.MoveHold:     (*engine.Engine).Hold,
}

// handleGestures drains the playfield's touch events and, while active,
// dispatches their moves. Call it after handleGameFocus and the pad's click
// handlers. The filter takes the drags and the release too, so no press is left
// undrained for a command to replay.
func (a *App) handleGestures(gtx C, eng *engine.Engine, active bool) {
	g := &a.gest
	room := 0
	if active {
		room = max(0, gestureBufferCap-eng.QueuedPlayerMoves())
	}
	// With no piece on the board a dispatched move is a no-op, so a gesture's
	// moves are held and fly when the next piece appears. Not a hard drop: it
	// was meant for the piece that just locked. The gap behind the player's OWN
	// hard drop is different: there the engine holds the moves itself, a drop
	// included.
	gap := active && eng.Started() && !eng.HasActivePiece()
	noPiece := gap && !eng.AwaitingSpawn()
	// For the touch diagnostic (view_js.go).
	switch {
	case gap && a.pieceGapStart.IsZero():
		a.pieceGapStart = gtx.Now
	case !gap && !a.pieceGapStart.IsZero():
		a.spawnGapLast = gtx.Now.Sub(a.pieceGapStart)
		a.spawnGapMax = max(a.spawnGapMax, a.spawnGapLast)
		a.pieceGapStart = time.Time{}
	}
	if active && !noPiece {
		for _, m := range a.heldMoves {
			moveFor[m](eng)
		}
		a.heldMoves = a.heldMoves[:0]
	}
	emit := func(m engine.MoveType) {
		switch {
		case !active:
		case m == engine.MoveHardDrop:
			if !noPiece {
				a.hardDrop(gtx, eng)
			}
		case !noPiece:
			moveFor[m](eng)
		case len(a.heldMoves) < maxHeldMoves:
			a.heldMoves = append(a.heldMoves, m)
			a.heldPeak = max(a.heldPeak, len(a.heldMoves))
		}
	}
	for pe := range drain[pointer.Event](gtx, pointer.Filter{Target: &a.fieldTag, Kinds: pointer.Press | pointer.Drag | pointer.Release | pointer.Cancel}) {
		room = g.feed(pe, gtx.Metric, gtx.Now, room, emit)
	}
	if !active {
		g.reset()
		a.heldMoves = a.heldMoves[:0]
		return
	}
	g.step(gtx.Metric, gtx.Now, room, emit)
	if g.pending() || len(a.heldMoves) > 0 {
		animate(gtx)
	}
}

// gestureSurface registers the touch surface over r and the geometry its events
// are measured in. r must be centered on the playfield: a tap rotates by the
// half of r it lands in.
func (a *App) gestureSurface(gtx C, r image.Rectangle, cell int) {
	a.gest.setField(r.Dx(), cell)
	defer op.Offset(r.Min).Push(gtx.Ops).Pop()
	defer clip.Rect{Max: r.Size()}.Push(gtx.Ops).Pop()
	event.Op(gtx.Ops, &a.fieldTag)
	semantic.LabelOp(playfieldLabel).Add(gtx.Ops)
}
