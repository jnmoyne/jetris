package nativeui

import (
	"image"
	"slices"
	"testing"
	"time"

	"gioui.org/f32"
	"gioui.org/io/event"
	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/prefs"
)

// Without a key.FocusFilter the board tag cannot take the focus, and no key
// arrives.
func TestBoardKeyFiltersIncludeFocusFilter(t *testing.T) {
	var tag int
	fs := boardKeyFilters(&tag, newKeyBinds(prefs.DefaultKeymap()).names())

	hasFocus := false
	names := map[key.Name]bool{}
	for _, f := range fs {
		switch ff := f.(type) {
		case key.FocusFilter:
			if ff.Target == event.Tag(&tag) {
				hasFocus = true
			}
		case key.Filter:
			names[ff.Name] = true
			// Every key must match while Shift or Ctrl, game keys themselves,
			// is held.
			if want := key.ModShift | key.ModCtrl; ff.Optional&want != want {
				t.Errorf("boardKeyFilters: %q does not tolerate Shift/Ctrl (Optional=%v); it will not match while either is held", ff.Name, ff.Optional)
			}
		}
	}
	if !hasFocus {
		t.Fatal("boardKeyFilters missing key.FocusFilter{Target: tag}; focus will never stick and controls won't work")
	}
	for _, n := range []key.Name{
		key.NameLeftArrow, key.NameRightArrow, key.NameDownArrow,
		key.NameUpArrow, key.NameSpace, "Z", "X", "C",
		"W", "A", "S", "D",
		key.NameCtrl, key.NameShift,
	} {
		if !names[n] {
			t.Errorf("boardKeyFilters missing key.Filter for %q", n)
		}
	}
}

// Every action's press reaches the engine as its move, and no release does.
func TestMoveEdges(t *testing.T) {
	a := newTestApp()
	eng := queuedEngine()
	want := map[prefs.KeyAction]engine.MoveType{
		prefs.KeyMoveLeft:  engine.MoveLeft,
		prefs.KeyMoveRight: engine.MoveRight,
		prefs.KeySoftDrop:  engine.MoveDown,
		prefs.KeyRotateCW:  engine.RotateCW,
		prefs.KeyRotateCCW: engine.RotateCCW,
		prefs.KeyRotate180: engine.Rotate180,
		prefs.KeyHardDrop:  engine.MoveHardDrop,
		prefs.KeyHold:      engine.MoveHold,
	}
	edge := a.moveEdges(C{Now: time.Unix(1000, 0)}, eng)
	for i, act := range prefs.KeyActions {
		edge(act, true)
		edge(act, false)
		if got := eng.BufferedMoves(); len(got) != i+1 || got[i] != want[act] {
			t.Fatalf("after %s the buffered moves are %v, want %v last of %d", act, got, want[act], i+1)
		}
	}
}

// The default scheme: the Guideline's keys and their WASD twins.
func TestDefaultKeysActions(t *testing.T) {
	b := newKeyBinds(prefs.DefaultKeymap())
	for _, c := range []struct {
		in   key.Name
		want prefs.KeyAction
	}{
		{key.NameLeftArrow, prefs.KeyMoveLeft}, {"A", prefs.KeyMoveLeft},
		{key.NameRightArrow, prefs.KeyMoveRight}, {"D", prefs.KeyMoveRight},
		{key.NameDownArrow, prefs.KeySoftDrop}, {"S", prefs.KeySoftDrop},
		{key.NameUpArrow, prefs.KeyRotateCW}, {"W", prefs.KeyRotateCW},
		{"X", prefs.KeyRotateCCW}, {key.NameCtrl, prefs.KeyRotateCCW},
		{"Z", prefs.KeyRotate180},
		{key.NameSpace, prefs.KeyHardDrop},
		{"C", prefs.KeyHold}, {key.NameShift, prefs.KeyHold},
	} {
		if got, ok := b.actionFor(c.in); !ok || got != c.want {
			t.Errorf("actionFor(%q) = %q, %v; want %q", c.in, got, ok, c.want)
		}
	}
	if _, ok := b.actionFor("Q"); ok {
		t.Error("actionFor(\"Q\"): ok=true, want false for an unbound key")
	}
}

// With boardKeyFilters a queued key press reaches the focused tag of a real
// router.
func TestBoardKeysDeliverWhenFocused(t *testing.T) {
	var r input.Router
	var tag int
	names := newKeyBinds(prefs.DefaultKeymap()).names()
	register := func() []event.Event {
		return slices.Collect(drain[event.Event](C{Source: r.Source()}, boardKeyFilters(&tag, names)...))
	}
	// Focus-gated keys only route to a tag in the frame's ops.
	frame := func() {
		ops := new(op.Ops)
		event.Op(ops, &tag)
		r.Frame(ops)
	}

	register()
	r.Source().Execute(key.FocusCmd{Tag: &tag})
	frame()
	if !slices.Contains(register(), event.Event(key.FocusEvent{Focus: true})) {
		t.Fatal("tag did not gain focus; key.FocusFilter is not making it focusable")
	}

	r.Queue(key.Event{Name: key.NameLeftArrow, State: key.Press})
	if got := register(); !slices.Contains(got, event.Event(key.Event{Name: key.NameLeftArrow, State: key.Press})) {
		t.Fatalf("LeftArrow press was not delivered while focused; got %#v", got)
	}
}

// gameFrame lays the screen out through r and commits the frame as the window
// loop does.
func gameFrame(a *App, r *input.Router) {
	ops := new(op.Ops)
	gtx := layout.Context{
		Ops:         ops,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(image.Pt(1200, 820)),
		Source:      r.Source(),
	}
	a.layout(gtx)
	r.Frame(ops)
}

// press queues a mouse click.
func press(r *input.Router, x, y float32) {
	r.Queue(
		pointer.Event{Kind: pointer.Press, Source: pointer.Mouse, Buttons: pointer.ButtonPrimary, Position: f32.Pt(x, y)},
		pointer.Event{Kind: pointer.Release, Source: pointer.Mouse, Position: f32.Pt(x, y)},
	)
}

// Window positions, in the 1200×820 window, for the focus tests.
const (
	// The bar's chat button, and a point clear of it, the pad and the chat
	// strip.
	chatBtnPressX, chatBtnPressY = 1200 - 6 - (gameBarH-14)/2, gameBarH / 2
	boardPressX, boardPressY     = 250, gameBarH + 40
	// Widgets inside the chat strip, which consume the press themselves.
	editorPressX, editorPressY = 600, 788
	sendPressX, sendPressY     = 1147, 787
)

// The first touch press sizes the pad for thumbs, for good; a mouse press never
// does.
func TestTouchPressSizesPad(t *testing.T) {
	a := newTestApp()
	enterGame(a, queuedEngine(), seatAlice)
	var r input.Router
	gameFrame(a, &r)
	press(&r, boardPressX, boardPressY)
	gameFrame(a, &r)
	if a.touchUI {
		t.Fatal("a mouse press switched the pad to touch size")
	}
	r.Queue(
		pointer.Event{Kind: pointer.Press, Source: pointer.Touch, PointerID: 1, Position: f32.Pt(boardPressX, boardPressY)},
		pointer.Event{Kind: pointer.Release, Source: pointer.Touch, PointerID: 1, Position: f32.Pt(boardPressX, boardPressY)},
	)
	gameFrame(a, &r)
	if !a.touchUI {
		t.Fatal("a touch press did not switch the pad to touch size")
	}
	press(&r, boardPressX, boardPressY)
	gameFrame(a, &r)
	if !a.touchUI {
		t.Fatal("a later mouse press switched the pad back")
	}
}

// Clicks, Escape and Tab move the keys between the board and the chat, only
// once the game is playable.
func TestGameFocusFollowsClicks(t *testing.T) {
	a := newTestApp()
	enterGame(a, queuedEngine(), seatAlice, seatBob)
	var r input.Router

	a.gameStatus = string(config.GameStatusCreated)
	gameFrame(a, &r)
	press(&r, boardPressX, boardPressY)
	gameFrame(a, &r)
	if r.Source().Focused(&a.boardTag) {
		t.Fatal("board took the keys before the game started")
	}

	// Start.
	a.gameStatus = string(config.GameStatusInProgress)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("board did not take the keys when the game became playable")
	}

	// The bar's button shows and hides the strip, and never moves the keys.
	if !a.chatVisible() {
		t.Fatal("a 1200x820 window does not show the chat strip by default")
	}
	toggleChat := func() {
		press(&r, chatBtnPressX, chatBtnPressY)
		gameFrame(a, &r)
		gameFrame(a, &r)
	}
	toggleChat()
	if a.chatVisible() {
		t.Fatal("the bar's chat button did not hide the strip")
	}
	toggleChat()
	if !a.chatVisible() {
		t.Fatal("the bar's chat button did not show the strip again")
	}
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("showing and hiding the chat strip moved the keys off the board")
	}

	press(&r, editorPressX, editorPressY)
	gameFrame(a, &r)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.gameChatEd) {
		t.Fatal("a click in the chat strip did not hand it the keys")
	}
	if r.Source().Focused(&a.boardTag) {
		t.Fatal("board kept the keys while the chat panel was open")
	}
	// The strip stays up.
	press(&r, boardPressX, boardPressY)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("a press on the board did not hand the keys back to it")
	}
	if !a.chatVisible() {
		t.Fatal("a press on the board hid the chat strip")
	}

	press(&r, editorPressX, editorPressY)
	gameFrame(a, &r)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.gameChatEd) {
		t.Fatal("a second click in the chat strip did not hand it the keys")
	}
	r.Queue(key.Event{Name: key.NameEscape, State: key.Press})
	gameFrame(a, &r)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("Escape in the chat did not hand the keys back to the board")
	}
	if !a.chatVisible() {
		t.Fatal("Escape hid the chat strip; it only moves the keys")
	}

	// The window delivers Tab as an input.SystemEvent, which would drive Gio's
	// focus traversal if unclaimed.
	tab := input.SystemEvent{Event: key.Event{Name: key.NameTab, State: key.Press}}
	shiftTab := input.SystemEvent{Event: key.Event{Name: key.NameTab, Modifiers: key.ModShift, State: key.Press}}
	r.Queue(tab)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.gameChatEd) {
		t.Fatal("Tab on the board did not hand the keys to the chat editor")
	}
	r.Queue(tab)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("Tab in the chat did not hand the keys back to the board")
	}
	r.Queue(shiftTab)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.gameChatEd) {
		t.Fatal("Shift-Tab on the board did not hand the keys to the chat editor")
	}
	r.Queue(shiftTab)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("Shift-Tab in the chat did not hand the keys back to the board")
	}

	// The Send button takes the keys itself for the press frame, and they reach
	// the editor the frame after.
	for _, pt := range []struct {
		name string
		x, y float32
	}{{"editor", editorPressX, editorPressY}, {"Send button", sendPressX, sendPressY}} {
		press(&r, boardPressX, boardPressY)
		gameFrame(a, &r)
		gameFrame(a, &r)
		press(&r, pt.x, pt.y)
		gameFrame(a, &r)
		gameFrame(a, &r)
		if !r.Source().Focused(&a.gameChatEd) {
			t.Fatalf("a press on the %s did not leave the keys with the chat editor", pt.name)
		}
		gameFrame(a, &r)
		if !r.Source().Focused(&a.gameChatEd) {
			t.Fatalf("the chat editor did not keep the keys after a press on the %s", pt.name)
		}
	}
	press(&r, boardPressX, boardPressY)
	gameFrame(a, &r)
	gameFrame(a, &r)

	// A new engine is a new game screen: its start edge gives the board the
	// keys.
	a.eng = engine.New(nil, "g2", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	gameFrame(a, &r)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("board did not take the keys on a fresh game screen")
	}
}
