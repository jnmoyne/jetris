package nativeui

import (
	"iter"

	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"

	"jetris/internal/engine"
	"jetris/internal/prefs"
)

// boardKeyFilters are the board's event filters. The FocusFilter is required:
// without one Gio does not treat the tag as focusable, and the key filters
// never match.
func boardKeyFilters(tag event.Tag, names []key.Name) []event.Filter {
	// Shift and Ctrl can be game keys themselves, so every filter tolerates
	// both: a filter that names no modifier drops an event carrying one. ⌘ and
	// Alt chords are the platform's.
	const mods = key.ModShift | key.ModCtrl
	fs := []event.Filter{key.FocusFilter{Target: tag}}
	for _, n := range names {
		fs = append(fs, key.Filter{Focus: tag, Name: n, Optional: mods})
	}
	return fs
}

// handleKeys dispatches the bound keys while the board holds the keyboard. Call
// it every frame of play: it also registers the filters. A key is turned into
// its move first, so two keys bound to one move share one machine.
// ← → and ↓ feed the auto-shift machines (autoshift.go). A hard drop is one per
// physical press, ignoring the OS repeat, and goes through the drop guard.
// Shift as the hold key acts on its RELEASE, and a Tab in between disarms it
// (handleGameFocus): a shifted Tab goes to the chat without spending the hold.
// Any other key acts on the press.
func (a *App) handleKeys(gtx C, eng *engine.Engine) {
	tag := &a.boardTag
	if !gtx.Source.Focused(tag) && !gtx.Source.Focused(&a.gameChatEd) {
		gtx.Source.Execute(key.FocusCmd{Tag: tag})
	}
	edge := a.moveEdges(gtx, eng)
	for ev := range drain[event.Event](gtx, boardKeyFilters(tag, a.keys.names())...) {
		switch e := ev.(type) {
		case key.FocusEvent:
			// Not on a pad press's one-frame focus flap: it would kill the hold
			// the press began. Otherwise the board will not see the releases.
			if !e.Focus && !a.padFocused(gtx) {
				a.releaseKeys()
			}
		case key.Event:
			act, ok := a.keys.actionFor(e.Name)
			if !ok {
				continue
			}
			pressed := e.State == key.Press
			switch {
			case act == prefs.KeyHold && e.Name == key.NameShift:
				if !pressed && a.holdArmed {
					eng.Hold()
				}
				a.holdArmed = pressed
			case act == prefs.KeyHardDrop:
				// A press with no release since the last one is the OS repeat.
				// One the guard refuses is spent too: it must not fire when the
				// guard lifts under a held key.
				if !a.dropHeld {
					edge(act, pressed)
				}
				a.dropHeld = pressed
			default:
				edge(act, pressed)
			}
		}
	}
}

// releaseKeys forgets every key held on the board.
func (a *App) releaseKeys() {
	a.shift, a.soft = autoShift{}, autoShift{}
	a.dropHeld, a.holdArmed = false, false
}

// moveEdges returns the dispatch of a key's or a button's press or release to
// the move it makes. The knobs and the board are read once, now.
func (a *App) moveEdges(gtx C, eng *engine.Engine) func(act prefs.KeyAction, pressed bool) {
	shiftEmit, softEmit := a.shiftEmit(eng), a.softEmit(eng)
	das, arr, sarr := millis(a.dasMs), millis(a.arrMs), a.softARR(eng)
	return func(act prefs.KeyAction, pressed bool) {
		feed := (*autoShift).release
		if pressed {
			feed = (*autoShift).press
		}
		switch act {
		case prefs.KeyMoveLeft:
			feed(&a.shift, -1, gtx.Now, das, arr, shiftEmit)
		case prefs.KeyMoveRight:
			feed(&a.shift, +1, gtx.Now, das, arr, shiftEmit)
		case prefs.KeySoftDrop:
			feed(&a.soft, +1, gtx.Now, softDAS, sarr, softEmit)
		}
		if !pressed {
			return
		}
		switch act {
		case prefs.KeyHardDrop:
			a.hardDrop(gtx, eng)
		case prefs.KeyRotateCW:
			eng.RotateCW()
		case prefs.KeyRotateCCW:
			eng.RotateCCW()
		case prefs.KeyRotate180:
			eng.Rotate180()
		case prefs.KeyHold:
			eng.Hold()
		}
	}
}

// handleGameFocus moves the keyboard between the playfield and the chat. The
// chat panel lies inside the board's area, and pointerArea sees a press on any
// widget within it: a press in the chat gives it the keys, any other gives them
// to the board, as do Escape and the start of play. Tab, shifted or not,
// toggles; claiming it here keeps Gio from cycling the focus through every
// widget.
// playing means the keys drive the piece. Otherwise the presses are only
// drained, so that none fires stale at the start.
// Call it FIRST in the frame. Gio defers a command issued after a handler has
// finished its events, so a later widget's focus command would win; and a
// command issued with a press undrained makes the router replay the press
// without its release, after which the chat panel would stop seeing clicks.
func (a *App) handleGameFocus(gtx C, eng *engine.Engine, playing bool) {
	if a.playingSeenEng != eng {
		// A fresh game screen: its first playable frame is a start edge.
		a.playingSeenEng, a.playingSeen = eng, false
	}
	var target event.Tag
	for pe := range drain[pointer.Event](gtx, pointer.Filter{Target: &a.boardTag, Kinds: pointer.Press}) {
		if pe.Kind != pointer.Press {
			continue // a Cancel comes whatever the filter
		}
		target = &a.boardTag
		if pe.Source == pointer.Touch {
			// A finger: lay the pad out at thumb size from here on.
			a.touchUI = true
			a.touchPresses++ // the touch diagnostic's count
		}
	}
	for pe := range drain[pointer.Event](gtx, pointer.Filter{Target: &a.chatTag, Kinds: pointer.Press}) {
		// The press reaches the enclosing board area too: the chat wins.
		if pe.Kind == pointer.Press {
			target = &a.gameChatEd
		}
	}
	for ke := range drain[key.Event](gtx, key.Filter{Focus: &a.gameChatEd, Name: key.NameEscape}) {
		if ke.State == key.Press {
			target = &a.boardTag
		}
	}
	for _, sw := range []struct{ from, to event.Tag }{
		{&a.boardTag, &a.gameChatEd},
		{&a.gameChatEd, &a.boardTag},
	} {
		for ke := range drain[key.Event](gtx, key.Filter{Focus: sw.from, Name: key.NameTab, Optional: key.ModShift}) {
			if ke.State != key.Press {
				continue
			}
			// Even when the Tab moves nothing below.
			a.holdArmed = false
			// Tab never shows a hidden chat.
			if sw.to == &a.boardTag || a.chatVisible() {
				target = sw.to
			}
		}
	}
	if playing && !a.playingSeen {
		target = &a.boardTag
	}
	// A chat just hidden gives the keys back, unless a press this frame says
	// otherwise.
	if target == nil && !a.chatVisible() && gtx.Source.Focused(&a.gameChatEd) {
		target = &a.boardTag
	}
	a.playingSeen = playing
	act := playing
	if target == nil && gtx.Source.Focused(&a.gameChatBtn) {
		// A mouse press focuses the Send button: pass the keys on to the
		// editor, playing or not.
		target, act = &a.gameChatEd, true
	}
	if target == nil || !act || gtx.Source.Focused(target) {
		return
	}
	gtx.Source.Execute(key.FocusCmd{Tag: target})
	animate(gtx) // the focus outline moves
}

// pointerArea lays out w inside a pointer area of its exact size. As an
// ancestor of w's own handlers, tag sees every press inside, even one that a
// widget consumed.
func pointerArea(gtx C, tag event.Tag, w layout.Widget) D {
	macro := op.Record(gtx.Ops)
	dims := w(gtx)
	call := macro.Stop()
	defer clip.Rect{Max: dims.Size}.Push(gtx.Ops).Pop()
	event.Op(gtx.Ops, tag)
	call.Add(gtx.Ops)
	return dims
}

// drain is the frame's events of type E that match the filters.
func drain[E event.Event](gtx C, filters ...event.Filter) iter.Seq[E] {
	return func(yield func(E) bool) {
		for {
			ev, ok := gtx.Source.Event(filters...)
			if !ok {
				return
			}
			if e, ok := ev.(E); ok && !yield(e) {
				return
			}
		}
	}
}
