//go:build js

package nativeui

import (
	"syscall/js"

	"gioui.org/app"
	"gioui.org/layout"
)

// Browser keyboard focus. Gio's browser backend takes its keys from a hidden
// text element beside the canvas, and blurs it whenever a non-editor tag (the
// board, a button) takes the focus. Nothing would focus it again until the
// player clicks into an editor, so the game would go deaf. Here the element
// keeps the browser's focus for as long as the page is the active document.
// Touch-first devices are left alone, as focusing it raises the on-screen
// keyboard.

// attachView wires the page to the window once the backend has built its
// elements.
func (a *App) attachView(e app.ViewEvent) {
	je, ok := e.(app.JSViewEvent)
	if !ok || !je.Valid() {
		return
	}
	if mediaMatches("(any-pointer: coarse)") {
		// Lay the control pad out at thumb size from the first frame, not after
		// the first tap.
		a.touchUI = true
	}
	a.deviceHint, a.deviceHinted = browserDevice(), true
	// The page sets this when opened with ?touchdebug=1, and shows its own
	// count of DOM touch events beside ours (touchDebugFrame), to tell where a
	// touch is lost.
	a.touchDebug = js.Global().Get("jetrisTouchDebug").Truthy()
	// Gio v0.10 uses a <textarea>, v0.8 an <input>.
	a.bv.keyInput = je.Element.Call("querySelector", "textarea, input")
	keepKeyboardFocus(a.bv.keyInput, je.Element.Call("querySelector", "canvas"))
	// Closing the tab gives no DestroyEvent: leave the lobby on pagehide, best
	// effort. If that fails, the presence TTL reports the departure.
	if !a.bv.unloadHooked {
		a.bv.unloadHooked = true
		js.Global().Get("window").Call("addEventListener", "pagehide", js.FuncOf(func(js.Value, []js.Value) any {
			go a.teardown()
			return nil
		}))
	}
}

// frameBegin and frameEnd tell the page (window.jetrisInFrame) that a frame is
// in progress. A frame can park on an engine lock, which returns to the
// browser's event loop. An input event delivered then would reach Gio's router
// after this frame's handlers have drained, and Router.Frame would discard it.
// The page's touch shim (web/index.html) holds such events until frameEnd.
func (a *App) frameBegin() { js.Global().Set("jetrisInFrame", true) }
func (a *App) frameEnd(gtx layout.Context) {
	js.Global().Set("jetrisInFrame", false)
	a.syncEnterKey(gtx)
}

// syncEnterKey labels the phone keyboard's return key for the focused editor
// (enterKeyHint); Gio sets no enterkeyhint. Call it right after the window has
// focused the hidden element, in the same task, so that the keyboard comes up
// with the label.
func (a *App) syncEnterKey(gtx layout.Context) {
	if !a.bv.keyInput.Truthy() {
		return
	}
	if hint := a.enterKeyHint(gtx); hint != a.bv.enterKey {
		a.bv.enterKey = hint
		a.bv.keyInput.Call("setAttribute", "enterkeyhint", hint)
	}
}

type browserView struct {
	keyInput     js.Value
	enterKey     string
	unloadHooked bool // the pagehide handler is registered
}

// touchDebugFrame reports the game's side of the touch diagnostic to the page
// once per frame, as window.jetrisTouch.
func (a *App) touchDebugFrame() {
	if !a.touchDebug {
		return
	}
	queued, watchdog, unblocks := 0, int64(0), int64(0)
	if eng := a.getEngine(); eng != nil {
		queued, watchdog, unblocks = eng.QueuedPlayerMoves(), eng.WatchdogSpawns(), eng.SpawnUnblocks()
	}
	js.Global().Set("jetrisTouch", map[string]any{
		"presses": a.touchPresses, "frames": a.frames, "queued": queued,
		// casDrops counts moves the server rejected, watchdogSpawns pieces the
		// watchdog had to force, spawnUnblocks spawn boxes cleared of a stale
		// piece.
		"casDrops": a.casFlashes.Load(), "watchdogSpawns": watchdog, "spawnUnblocks": unblocks,
		// The time a board went without a piece, and the moves held for the
		// next one (handleGestures).
		"spawnGapLast": a.spawnGapLast.Milliseconds(), "spawnGapMax": a.spawnGapMax.Milliseconds(),
		"held": len(a.heldMoves), "heldPeak": a.heldPeak,
	})
}

// browserDevice tells the machine from its pointer, then its screen's short
// side in CSS pixels. Not the window's: a phone's viewport shrinks for the URL
// bar and the keyboard, and half a tablet's screen is still a tablet.
func browserDevice() deviceKind {
	if !mediaMatches("(any-pointer: coarse)") {
		return deviceDesktop
	}
	scr := js.Global().Get("screen")
	if !scr.Truthy() {
		return deviceTablet
	}
	w, h := scr.Get("width"), scr.Get("height")
	if w.Truthy() && h.Truthy() && min(w.Int(), h.Int()) <= phoneShortSideDp {
		return devicePhone
	}
	return deviceTablet
}

// mediaMatches evaluates a CSS media query, false where there is no matchMedia.
func mediaMatches(query string) bool {
	win := js.Global().Get("window")
	if !win.Get("matchMedia").Truthy() {
		return false
	}
	mq := win.Call("matchMedia", query)
	return mq.Truthy() && mq.Get("matches").Bool()
}

// keepKeyboardFocus makes Gio's hidden text element the page's standing focus
// target.
func keepKeyboardFocus(input, canvas js.Value) {
	doc := js.Global().Get("document")
	win := js.Global().Get("window")
	if !input.Truthy() || !canvas.Truthy() || mediaMatches("(pointer: coarse)") {
		return
	}
	focusOpts := map[string]any{"preventScroll": true}
	focus := js.FuncOf(func(this js.Value, args []js.Value) any {
		if doc.Call("hasFocus").Bool() && !doc.Get("activeElement").Equal(input) {
			input.Call("focus", focusOpts)
		}
		return nil
	})
	// Undo a blur once it has settled, unless the page itself lost the focus:
	// the window's focus event then brings the keys back.
	refocus := js.FuncOf(func(this js.Value, args []js.Value) any {
		win.Call("setTimeout", focus, 0)
		return nil
	})
	// Tab is the in-game board/chat switch and must not walk the focus out of
	// the page. Gio's own keydown listener still sees it.
	swallowTab := js.FuncOf(func(this js.Value, args []js.Value) any {
		if ev := args[0]; ev.Get("key").String() == "Tab" {
			ev.Call("preventDefault")
		}
		return nil
	})
	input.Call("addEventListener", "blur", refocus)
	input.Call("addEventListener", "keydown", swallowTab)
	canvas.Call("addEventListener", "mousedown", focus)
	win.Call("addEventListener", "focus", focus)
	focus.Invoke()
}
