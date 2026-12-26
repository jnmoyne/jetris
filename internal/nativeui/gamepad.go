package nativeui

import (
	"jetris/internal/engine"
	"jetris/internal/gamepad"
	"jetris/internal/prefs"
)

// The game controller. Its edges are dispatched like keys, through the same
// machines, knobs and drop guard, but the scheme (gamepadMap) is fixed.

// gamepadMap is the move each button makes. Buttons not listed make none.
var gamepadMap = map[gamepad.Button]prefs.KeyAction{
	gamepad.DPadLeft:   prefs.KeyMoveLeft,
	gamepad.StickLeft:  prefs.KeyMoveLeft,
	gamepad.DPadRight:  prefs.KeyMoveRight,
	gamepad.StickRight: prefs.KeyMoveRight,
	gamepad.DPadDown:   prefs.KeySoftDrop,
	gamepad.StickDown:  prefs.KeySoftDrop,
	gamepad.DPadUp:     prefs.KeyHardDrop,
	gamepad.North:      prefs.KeyHardDrop,
	gamepad.East:       prefs.KeyRotateCW,
	gamepad.South:      prefs.KeyRotateCCW,
	gamepad.West:       prefs.KeyRotate180,
	gamepad.LB:         prefs.KeyHold,
	gamepad.RB:         prefs.KeyHold,
	gamepad.LT:         prefs.KeyHold,
	gamepad.RT:         prefs.KeyHold,
}

// gamepadRows is the legend's GAMEPAD section.
func gamepadRows(hold bool) []controlsRow {
	rows := []controlsRow{
		{key: "DPAD ← → · STICK", move: "move · hold slides"},
		{key: "DPAD ↓ · STICK ↓", move: "soft drop · hold falls"},
		{key: "B ○", move: "rotate CW"},
		{key: "A ✕", move: "rotate CCW"},
		{key: "X □", move: "rotate 180"},
		{key: "DPAD ↑ · Y △", move: "hard drop"},
	}
	if hold {
		rows = append(rows, controlsRow{key: "LB RB LT RT", move: "hold"})
	}
	return rows
}

// handleGamepad drains the pad and, while active, dispatches its moves. Call it
// before handleAutoShift, which runs the repeats a press here starts.
func (a *App) handleGamepad(gtx C, eng *engine.Engine, active bool) {
	src := a.gamepad
	if src == nil {
		return
	}
	evs := src.Drain()
	a.gamepadSeen = a.gamepadSeen || len(evs) > 0 || src.Connected()
	if !active {
		return
	}
	if a.gamepadHeld == nil {
		a.gamepadHeld = map[prefs.KeyAction]int{}
	}
	edge := a.moveEdges(gtx, eng)
	for _, e := range evs {
		act, ok := gamepadMap[e.Button]
		if !ok {
			continue
		}
		// Two buttons can make one move (D-pad and stick): only the first press
		// and the last release are its edges.
		held := a.gamepadHeld[act]
		switch {
		case e.Pressed:
			a.gamepadHeld[act]++
			if held == 0 {
				edge(act, true)
			}
		case held > 0: // else a release never seen pressed
			a.gamepadHeld[act]--
			if held == 1 {
				edge(act, false)
			}
		}
	}
	if src.Pending() {
		// Edges landed while this frame ran.
		animate(gtx)
	}
}
