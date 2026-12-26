package nativeui

// Auto-shift (DAS/ARR) for the held ← → ↓, in place of the OS key repeat:
//
//	press           one step at once
//	held DAS ms     the ← → repeat starts (↓ has no charge, softDAS)
//	every ARR ms    one more step
//	ARR = 0         the whole slide at once, then glued to whatever stops it:
//	                a gap that opens is taken the same frame
//
// ↓ repeats at SDF times the level's gravity (softARR), instantly at maxSDF.
//
// The rules:
//
//   - A press of a key already down is the OS auto-repeat: ignored.
//   - The latest press is the active direction. Releasing it resumes the
//     other key if still held, on its own press time, so at full charge.
//   - Repeats that cannot land (a wall, a full buffer, no piece) are dropped,
//     never banked: no burst follows a stall. The charge survives, so a held
//     key snaps the next piece over as it spawns.
//   - Losing the focus resets everything, since the release will not be seen.
//
// A burst of steps goes out as one batch (engine takeMoveGroup), so a slide
// costs one or two round trips.

import (
	"fmt"
	"time"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/prefs"
)

const (
	// The knobs' ranges and defaults, owned by the prefs store.
	maxHandlingMs      = prefs.MaxHandlingMs
	defaultDASMs       = prefs.DefaultDASMs
	defaultARRMs       = prefs.DefaultARRMs
	minSDF             = prefs.MinSDF
	maxSDF             = prefs.MaxSDF
	defaultSDF         = prefs.DefaultSDF
	defaultDropGuardMs = prefs.DefaultDropGuardMs
	// maxAutoShiftPerFrame caps a slow frame's catch-up.
	maxAutoShiftPerFrame = 10
	// softDAS is the ↓ key's charge: a soft drop repeats without delay.
	softDAS = 0
)

// autoShift is one axis's machine: ← (-1) and → (+1), or ↓ alone (+1). UI
// goroutine only.
type autoShift struct {
	// The physical state of the axis's two keys, by the sign of their
	// direction.
	negDown, posDown bool
	// Each key's press time, its DAS charge.
	negAt, posAt time.Time
	// dir is the active direction: the most recent press still held.
	dir int
	// When the next repeat is due: never before now on leaving step.
	nextDue time.Time
}

func (s *autoShift) down(dir int) bool {
	if dir < 0 {
		return s.negDown
	}
	return s.posDown
}

func (s *autoShift) pressedAt(dir int) time.Time {
	if dir < 0 {
		return s.negAt
	}
	return s.posAt
}

// press feeds a key-down edge.
func (s *autoShift) press(dir int, now time.Time, das, arr time.Duration, emit func(int)) {
	if s.down(dir) {
		return
	}
	if dir < 0 {
		s.negDown, s.negAt = true, now
	} else {
		s.posDown, s.posAt = true, now
	}
	s.activate(dir, now, das, arr, emit)
}

// release feeds a key-up edge. A release of a key not seen down is a stray.
func (s *autoShift) release(dir int, now time.Time, das, arr time.Duration, emit func(int)) {
	if !s.down(dir) {
		return
	}
	if dir < 0 {
		s.negDown = false
	} else {
		s.posDown = false
	}
	if s.dir != dir {
		return
	}
	if other := -dir; s.down(other) {
		s.activate(other, now, das, arr, emit)
	} else {
		s.dir = 0
	}
}

// activate makes dir the active direction: one step at once, the next when its
// charge expires, or one ARR from now if it already has.
func (s *autoShift) activate(dir int, now time.Time, das, arr time.Duration, emit func(int)) {
	s.dir = dir
	emit(dir)
	due := s.pressedAt(dir).Add(das)
	if !due.After(now) {
		due = now.Add(arr)
	}
	s.nextDue = due
}

// step runs a frame of the repeat. room is how many moves the buffer may take;
// possible is how many steps the piece can still take toward dir, negative when
// none can land now, and is only called once a repeat is due. It returns the
// room left and either a wake time or that the caller must look again next
// frame.
func (s *autoShift) step(now time.Time, arr time.Duration, room int,
	possible func() int, emit func(int)) (roomLeft int, wake time.Time, everyFrame bool) {
	if s.dir == 0 {
		return room, time.Time{}, false
	}
	if now.Before(s.nextDue) {
		return room, s.nextDue, false
	}
	p := possible()
	if p < 0 {
		// No piece, or a drop committing: wait without banking repeats.
		if s.nextDue.Before(now) {
			s.nextDue = now
		}
		return room, time.Time{}, true
	}
	var n int
	if arr <= 0 {
		n = p // the instant slide: all the board allows
	} else {
		n = min(1+int(now.Sub(s.nextDue)/arr), maxAutoShiftPerFrame)
	}
	n = min(n, p, room)
	for range n {
		emit(s.dir)
	}
	if arr <= 0 {
		s.nextDue = now // always due: re-measured every frame
		return room - n, time.Time{}, true
	}
	s.nextDue = s.nextDue.Add(time.Duration(n) * arr)
	if !s.nextDue.After(now) {
		s.nextDue = now
		return room - n, time.Time{}, true
	}
	return room - n, s.nextDue, false
}

// shiftEmit dispatches a shift, or holds it for the next piece in the
// lock-to-spawn gap (heldMoves).
func (a *App) shiftEmit(eng *engine.Engine) func(int) {
	// Not in the gap behind the player's own hard drop: there the engine holds
	// the moves itself, in the order they were made.
	noPiece := eng.Started() && !eng.HasActivePiece() && !eng.AwaitingSpawn()
	return func(dir int) {
		if !noPiece {
			shift(eng, dir)
			return
		}
		if len(a.heldMoves) < maxHeldMoves {
			m := engine.MoveLeft
			if dir > 0 {
				m = engine.MoveRight
			}
			a.heldMoves = append(a.heldMoves, m)
		}
	}
}

func shift(eng *engine.Engine, dir int) {
	if dir < 0 {
		eng.MoveLeft()
	} else {
		eng.MoveRight()
	}
}

// softInterval is the soft drop's repeat interval: the level's gravity over the
// SDF knob, 0 (instant) at maxSDF. The 1 ms floor keeps a fast level from
// rounding down to instant.
func softInterval(sdf, level int) time.Duration {
	if sdf >= maxSDF {
		return 0
	}
	return max(game.GravityInterval(level)/time.Duration(max(sdf, minSDF)), time.Millisecond)
}

// softARR is softInterval at the engine's level.
func (a *App) softARR(eng *engine.Engine) time.Duration {
	return softInterval(a.sdf, eng.Level())
}

// softEmit dispatches a soft-drop step. With no piece on the board it is
// dropped, not held: it would push the next piece down before the player saw
// it.
func (a *App) softEmit(eng *engine.Engine) func(int) {
	noPiece := eng.Started() && !eng.HasActivePiece()
	return func(int) {
		if !noPiece {
			eng.MoveDown()
		}
	}
}

// handlePadShift feeds the pad's ← → ↓ arms to the same machines, on the press.
// Pressed() is state, so edges are found against the last frame's reading; a
// tap whose press and release fall in one frame shows only as a click. Call it
// before handleAutoShift.
func (a *App) handlePadShift(gtx C, eng *engine.Engine, active bool) {
	edge := a.moveEdges(gtx, eng)
	for _, p := range [...]struct {
		btn *widget.Clickable
		was *bool
		act prefs.KeyAction
	}{
		{&a.padLeft, &a.padLeftWas, prefs.KeyMoveLeft},
		{&a.padRight, &a.padRightWas, prefs.KeyMoveRight},
		{&a.padDown, &a.padDownWas, prefs.KeySoftDrop},
	} {
		clicked := false
		for p.btn.Clicked(gtx) {
			clicked = true
		}
		down := active && p.btn.Pressed()
		switch {
		case down != *p.was:
			edge(p.act, down)
		case clicked && !down && active:
			// The whole tap inside one frame.
			edge(p.act, true)
			edge(p.act, false)
		}
		*p.was = down
	}
}

// padFocused reports whether a pad button holds the keys: for one frame after a
// press, which must not read as the board losing the keyboard.
func (a *App) padFocused(gtx C) bool {
	for _, b := range []*widget.Clickable{
		&a.padUp, &a.padLeft, &a.padDown, &a.padRight,
		&a.padCCW, &a.pad180, &a.padCW, &a.padDrop, &a.padHold, &a.holdBoxBtn,
	} {
		if gtx.Source.Focused(b) {
			return true
		}
	}
	return false
}

// autoShiftPossible is how many steps of (dRow, dCol) the piece can still take,
// negative when none can land now. Measured from IntentPiece, which has the
// queued moves played out, so re-measuring each frame is idempotent.
// CanPlaceCoop: on a shared board a teammate's falling piece blocks like a
// wall.
func (a *App) autoShiftPossible(eng *engine.Engine, dRow, dCol int) int {
	if eng.PieceCommitting() {
		return -1
	}
	p, ok := eng.IntentPiece()
	if !ok {
		return -1
	}
	pf, idx := eng.Playfield(), eng.PlayerIdx()
	limit := pf.Width
	if dRow != 0 {
		limit = pf.Height
	}
	n := 0
	for n < limit {
		p.Row += dRow
		p.Col += dCol
		if !game.CanPlaceCoop(p, pf, idx) {
			break
		}
		n++
	}
	return n
}

// handleAutoShift runs the frame's repeats, after every handler that feeds the
// machines. An inactive frame resets everything held. The shift goes first: a
// slide under way should not lose its cells to the soft drop.
func (a *App) handleAutoShift(gtx C, eng *engine.Engine, active bool) {
	if !active {
		a.releaseKeys()
		clear(a.gamepadHeld)
		return
	}
	if a.shift.dir == 0 && a.soft.dir == 0 {
		return
	}
	room := max(0, gestureBufferCap-eng.QueuedPlayerMoves())
	var wake time.Time
	everyFrame := false
	// Runs one machine on the room left and folds in its wake-up, the earliest
	// winning.
	step := func(s *autoShift, arr time.Duration, dRow, dCol int, emit func(int)) {
		possible := func() int { return a.autoShiftPossible(eng, dRow*s.dir, dCol*s.dir) }
		var w time.Time
		var every bool
		room, w, every = s.step(gtx.Now, arr, room, possible, emit)
		everyFrame = everyFrame || every
		if !w.IsZero() && (wake.IsZero() || w.Before(wake)) {
			wake = w
		}
	}
	step(&a.shift, millis(a.arrMs), 0, 1, func(dir int) { shift(eng, dir) })
	step(&a.soft, a.softARR(eng), 1, 0, func(int) { eng.MoveDown() })
	switch {
	case everyFrame:
		animate(gtx)
	case !wake.IsZero():
		gtx.Execute(op.InvalidateCmd{At: wake})
	}
}

func millis(v int) time.Duration { return time.Duration(v) * time.Millisecond }

// knobRange maps a slider's 0..1 position to its knob's value and back,
// snapping to the knob's steps.
type knobRange struct{ lo, hi, step int }

var (
	msRange  = knobRange{0, maxHandlingMs, 5}
	sdfRange = knobRange{minSDF, maxSDF, 1}
)

func (r knobRange) value(pos float32) int {
	return r.lo + int(pos*float32(r.hi-r.lo)/float32(r.step)+0.5)*r.step
}

func (r knobRange) pos(v int) float32 {
	return float32(r.clamp(v)-r.lo) / float32(r.hi-r.lo)
}

func (r knobRange) clamp(v int) int { return min(max(v, r.lo), r.hi) }

// SetHandling sets the knobs (DAS, ARR and the drop guard in ms, SDF a multiple
// of gravity), clamped, and moves the sliders to match. Call it before Run.
func (a *App) SetHandling(dasMs, arrMs, sdf, dropGuardMs int) {
	a.dasMs, a.arrMs = msRange.clamp(dasMs), msRange.clamp(arrMs)
	a.sdf = sdfRange.clamp(sdf)
	a.dropGuardMs = msRange.clamp(dropGuardMs)
	a.dasFloat.Value = msRange.pos(a.dasMs)
	a.arrFloat.Value = msRange.pos(a.arrMs)
	a.sdfFloat.Value = sdfRange.pos(a.sdf)
	a.dropGuardFloat.Value = msRange.pos(a.dropGuardMs)
}

// A failed save is silent: the values still drive this session.
func (a *App) persistHandling() {
	if a.handlingSave != nil {
		_ = a.handlingSave(prefs.Handling{
			DASMs:       a.dasMs,
			ARRMs:       a.arrMs,
			SDF:         a.sdf,
			DropGuardMs: a.dropGuardMs,
		})
	}
}

// handlingKnobs is the menu's HANDLING section. The machines read the knobs
// every frame, so a change applies at once.
func (a *App) handlingKnobs(gtx C) D {
	row := func(label string, f *widget.Float, val *int, r knobRange, text func(int) string) layout.Widget {
		return func(gtx C) D {
			if f.Update(gtx) {
				*val = r.value(f.Value)
				f.Value = r.pos(*val) // the thumb snaps too
				a.handlingDirty = true
			}
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					// As wide as the longest label, so the sliders line up.
					gtx.Constraints.Min.X = gtx.Dp(50)
					return a.pixelLabelFit(gtx, unit.Sp(10), label, colFg)
				}),
				layout.Flexed(1, func(gtx C) D {
					gtx.Constraints.Max.Y = gtx.Dp(20)
					s := material.Slider(a.th, f)
					s.Color = colAccent
					return s.Layout(gtx)
				}),
				layout.Rigid(hSpacer(6)),
				layout.Rigid(func(gtx C) D {
					return a.pixelLabelFit(gtx, unit.Sp(10), text(*val), colMuted)
				}),
			)
		}
	}
	// Save once, when every thumb is at rest.
	if a.handlingDirty && !a.dasFloat.Dragging() && !a.arrFloat.Dragging() &&
		!a.sdfFloat.Dragging() && !a.dropGuardFloat.Dragging() {
		a.handlingDirty = false
		a.persistHandling()
	}
	// All readouts are the same width, so the sliders end on one column.
	ms := func(v int) string { return fmt.Sprintf("%3d ms", v) }
	factor := func(v int) string {
		if v >= maxSDF {
			return "   MAX"
		}
		return fmt.Sprintf("%5dx", v)
	}
	guard := func(v int) string {
		if v <= 0 {
			return "   OFF"
		}
		return ms(v)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.tutMarked(tutHUDDAS, a.header("HANDLING"))),
		layout.Rigid(a.tutMarked(tutHUDDAS, row("DAS", &a.dasFloat, &a.dasMs, msRange, ms))),
		layout.Rigid(spacer(4)),
		layout.Rigid(a.tutMarked(tutHUDARR, row("ARR", &a.arrFloat, &a.arrMs, msRange, ms))),
		layout.Rigid(spacer(4)),
		layout.Rigid(a.tutMarked(tutHUDSDF, row("SDF", &a.sdfFloat, &a.sdf, sdfRange, factor))),
		layout.Rigid(spacer(4)),
		layout.Rigid(a.tutMarked(tutHUDGuard, row("GUARD", &a.dropGuardFloat, &a.dropGuardMs, msRange, guard))),
	)
}
