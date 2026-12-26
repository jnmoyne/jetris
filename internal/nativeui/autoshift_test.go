package nativeui

import (
	"image"
	"slices"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/prefs"
)

// shiftRig drives an autoShift alone, with synthetic key edges and frames at
// offsets from base, and collects the dirs it emits.
type shiftRig struct {
	s        autoShift
	base     time.Time
	das, arr time.Duration
	dirs     []int
}

func newShiftRig(das, arr time.Duration) *shiftRig {
	return &shiftRig{base: time.Unix(2000, 0), das: das, arr: arr}
}

func (r *shiftRig) emit(dir int) { r.dirs = append(r.dirs, dir) }

func (r *shiftRig) press(dir int, at time.Duration) {
	r.s.press(dir, r.base.Add(at), r.das, r.arr, r.emit)
}

func (r *shiftRig) release(dir int, at time.Duration) {
	r.s.release(dir, r.base.Add(at), r.das, r.arr, r.emit)
}

// step is a frame with the given buffer room and slide space; possible < 0
// means no shift can land.
func (r *shiftRig) step(at time.Duration, room, possible int) (wake time.Time, every bool) {
	_, wake, every = r.s.step(r.base.Add(at), r.arr, room, func() int { return possible }, r.emit)
	return wake, every
}

func (r *shiftRig) want(t *testing.T, dirs ...int) {
	t.Helper()
	if !slices.Equal(r.dirs, dirs) {
		t.Fatalf("emitted %v, want %v", r.dirs, dirs)
	}
}

// wantDue checks that repeats are dropped, not banked: nextDue is never in the
// past.
func (r *shiftRig) wantDue(t *testing.T, at time.Duration) {
	t.Helper()
	if r.s.dir != 0 && r.s.nextDue.Before(r.base.Add(at)) {
		t.Fatalf("nextDue %v is before now %v: banked repeats", r.s.nextDue, r.base.Add(at))
	}
}

func TestAutoShiftTapMovesOnce(t *testing.T) {
	r := newShiftRig(60*ms, 0)
	r.press(-1, 0)
	r.release(-1, 30*ms)
	r.step(100*ms, 6, 9)
	r.want(t, -1)

	// The layout tests' frames: the zero time, press and release in one frame.
	r = newShiftRig(60*ms, 0)
	r.base = time.Time{}
	r.press(-1, 0)
	r.release(-1, 0)
	r.step(0, 6, 9)
	r.want(t, -1)
}

func TestAutoShiftDASThenARR(t *testing.T) {
	r := newShiftRig(60*ms, 50*ms)
	r.press(-1, 0)
	r.want(t, -1) // the press's own shift

	wake, every := r.step(30*ms, 6, 9) // DAS still charging
	r.want(t, -1)
	if every || !wake.Equal(r.base.Add(60*ms)) {
		t.Fatalf("charging: wake = %v, every = %v; want the DAS expiry", wake, every)
	}

	wake, _ = r.step(60*ms, 6, 9) // the first repeat
	r.want(t, -1, -1)
	if !wake.Equal(r.base.Add(110 * ms)) {
		t.Fatalf("first repeat: wake = %v, want +110ms", wake)
	}

	r.step(160*ms, 6, 9) // a slow frame: 2 owed
	r.want(t, -1, -1, -1, -1)
	r.wantDue(t, 160*ms)

	r.release(-1, 200*ms)
	r.step(300*ms, 6, 9)
	r.want(t, -1, -1, -1, -1)
}

func TestAutoShiftARRZeroSnapsAndGlues(t *testing.T) {
	r := newShiftRig(60*ms, 0)
	r.press(-1, 0)
	r.want(t, -1)

	_, every := r.step(60*ms, 6, 9) // the slide, capped by the room
	r.want(t, -1, -1, -1, -1, -1, -1, -1)
	if !every {
		t.Fatal("glued slide must re-measure every frame")
	}

	r.step(76*ms, 3, 3) // only what remains
	r.want(t, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1)

	_, every = r.step(92*ms, 6, 0) // at the wall
	r.want(t, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1)
	if !every {
		t.Fatal("at the wall the slide keeps watching for a gap")
	}

	r.step(108*ms, 6, 2) // a gap opens on a shared board
	r.want(t, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1, -1)
}

func TestAutoShiftInstantDAS(t *testing.T) {
	r := newShiftRig(0, 0)
	r.press(1, 0)
	r.want(t, 1)
	r.step(0, 6, 4)
	r.want(t, 1, 1, 1, 1, 1)
}

func TestAutoShiftOSRepeatIgnored(t *testing.T) {
	r := newShiftRig(60*ms, 50*ms)
	r.press(-1, 0)
	r.press(-1, 33*ms) // the OS repeat: no Release between
	r.press(-1, 47*ms)
	r.want(t, -1)

	wake, _ := r.step(50*ms, 6, 9)
	if !wake.Equal(r.base.Add(60 * ms)) {
		t.Fatalf("wake = %v, want the ORIGINAL press's DAS expiry", wake)
	}
}

func TestAutoShiftMostRecentPressWins(t *testing.T) {
	r := newShiftRig(60*ms, 50*ms)
	r.press(-1, 0)
	r.press(1, 20*ms) // the newer press drives
	r.want(t, -1, 1)

	r.step(70*ms, 6, 9) // right's DAS runs to 80
	r.want(t, -1, 1)

	r.release(-1, 75*ms) // the inactive key
	r.press(-1, 90*ms)   // newer again, with a fresh charge
	r.want(t, -1, 1, -1)

	r.release(-1, 100*ms) // right resumes, its charge long spent
	r.want(t, -1, 1, -1, 1)
	r.step(150*ms, 6, 9) // one ARR after resuming
	r.want(t, -1, 1, -1, 1, 1)

	r.release(1, 200*ms)
	r.step(300*ms, 6, 9)
	r.want(t, -1, 1, -1, 1, 1)

	// A stray release.
	r.release(-1, 310*ms)
	r.step(400*ms, 6, 9)
	r.want(t, -1, 1, -1, 1, 1)
}

func TestAutoShiftGapRetainsCharge(t *testing.T) {
	// ARR 0: the next piece snaps over the frame it appears.
	r := newShiftRig(60*ms, 0)
	r.press(-1, 0)
	_, every := r.step(60*ms, 6, -1) // no piece to shift
	r.want(t, -1)
	if !every {
		t.Fatal("the gap must be watched every frame for the spawn")
	}
	r.step(200*ms, 6, -1)
	r.want(t, -1)
	r.step(216*ms, 6, 4) // the spawn
	r.want(t, -1, -1, -1, -1, -1)

	// ARR > 0: the spawn gets one shift, then the cadence.
	r = newShiftRig(60*ms, 50*ms)
	r.press(1, 0)
	r.step(60*ms, 6, -1)
	r.step(200*ms, 6, -1)
	r.want(t, 1)
	r.step(216*ms, 6, 9)
	r.want(t, 1, 1)
	r.wantDue(t, 216*ms)
}

func TestAutoShiftBackPressure(t *testing.T) {
	// The repeat waits for room without banking.
	r := newShiftRig(60*ms, 50*ms)
	r.press(-1, 0)
	_, every := r.step(60*ms, 0, 9) // due, but no room
	r.want(t, -1)
	if !every {
		t.Fatal("a full buffer must be retried every frame")
	}
	r.wantDue(t, 60*ms)
	r.step(76*ms, 3, 9) // one repeat, not the backlog
	r.want(t, -1, -1)
}

// gameFrameAt is gameFrame with a clock.
func gameFrameAt(a *App, r *input.Router, now time.Time) {
	ops := new(op.Ops)
	gtx := layout.Context{
		Ops:         ops,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(image.Pt(1200, 820)),
		Now:         now,
		Source:      r.Source(),
	}
	a.layout(gtx)
	r.Frame(ops)
}

// A held ← through a real router: one shift, then the slide to the wall at the
// DAS expiry, and nothing once the chat has the keys.
func TestAutoShiftKeyboardDAS(t *testing.T) {
	a := pieceApp()
	a.SetHandling(60, 0, defaultSDF, defaultDropGuardMs)
	var r input.Router
	base := time.Unix(3000, 0)

	gameFrameAt(a, &r, base) // the board takes the keys
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("board did not take the keys")
	}

	buffered := func() int { return len(a.eng.BufferedMoves()) }

	r.Queue(key.Event{Name: key.NameLeftArrow, State: key.Press})
	gameFrameAt(a, &r, base.Add(10*ms))
	if buffered() != 1 {
		t.Fatalf("after the press: %d moves buffered, want 1", buffered())
	}

	// The OS repeat.
	r.Queue(key.Event{Name: key.NameLeftArrow, State: key.Press})
	gameFrameAt(a, &r, base.Add(40*ms))
	if buffered() != 1 {
		t.Fatalf("after the OS repeat's press: %d moves buffered, want still 1", buffered())
	}

	// DAS runs from the press's frame, at +10ms.
	gameFrameAt(a, &r, base.Add(80*ms))
	if buffered() != 4 {
		t.Fatalf("after the DAS expiry: %d moves buffered, want 4 (the slide to the wall)", buffered())
	}

	gameFrameAt(a, &r, base.Add(100*ms))
	gameFrameAt(a, &r, base.Add(200*ms))
	if buffered() != 4 {
		t.Fatalf("glued at the wall: %d moves buffered, want still 4", buffered())
	}

	// Tab hands the keys to the chat with ← still down.
	r.Queue(input.SystemEvent{Event: key.Event{Name: key.NameTab, State: key.Press}})
	gameFrameAt(a, &r, base.Add(210*ms))
	gameFrameAt(a, &r, base.Add(300*ms))
	gameFrameAt(a, &r, base.Add(400*ms))
	if buffered() != 4 {
		t.Fatalf("after losing the keys: %d moves buffered, want still 4", buffered())
	}
	if a.shift.dir != 0 || a.shift.negDown {
		t.Fatal("losing the keys did not reset the auto-shift machine")
	}
}

// The letters make the arrow keys' moves.
func TestWASDKeysDriveThePiece(t *testing.T) {
	a := pieceApp()
	a.SetHandling(60, 0, defaultSDF, defaultDropGuardMs)
	var r input.Router
	base := time.Unix(4000, 0)

	gameFrameAt(a, &r, base) // the board takes the keys
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("board did not take the keys")
	}

	at := base
	for _, k := range []key.Name{"A", "D", "W", "S"} {
		at = at.Add(10 * ms)
		r.Queue(key.Event{Name: k, State: key.Press})
		gameFrameAt(a, &r, at)
		at = at.Add(10 * ms)
		r.Queue(key.Event{Name: k, State: key.Release})
		gameFrameAt(a, &r, at)
	}
	want := []engine.MoveType{engine.MoveLeft, engine.MoveRight, engine.RotateCW, engine.MoveDown}
	if got := a.eng.BufferedMoves(); !slices.Equal(got, want) {
		t.Fatalf("after tapping A D W S: BufferedMoves = %v, want %v", got, want)
	}
}

// A and ← are one key to the shift machine: a ← pressed while A is held is
// ignored like an OS repeat.
func TestWASDSharesTheArrowsAutoShift(t *testing.T) {
	a := pieceApp()
	a.SetHandling(60, 0, defaultSDF, defaultDropGuardMs)
	var r input.Router
	base := time.Unix(5000, 0)

	gameFrameAt(a, &r, base)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("board did not take the keys")
	}
	buffered := func() int { return len(a.eng.BufferedMoves()) }

	r.Queue(key.Event{Name: "A", State: key.Press})
	gameFrameAt(a, &r, base.Add(10*ms))
	if buffered() != 1 {
		t.Fatalf("after the press of A: %d moves buffered, want 1", buffered())
	}

	r.Queue(key.Event{Name: key.NameLeftArrow, State: key.Press})
	gameFrameAt(a, &r, base.Add(40*ms))
	if buffered() != 1 {
		t.Fatalf("← pressed while A was held: %d moves buffered, want still 1 (one key, not two)", buffered())
	}

	gameFrameAt(a, &r, base.Add(80*ms))
	if buffered() != 4 {
		t.Fatalf("after the DAS expiry: %d moves buffered, want 4 (the slide to the wall)", buffered())
	}

	// The arrow's own release leaves nothing running either.
	r.Queue(key.Event{Name: "A", State: key.Release})
	gameFrameAt(a, &r, base.Add(90*ms))
	r.Queue(key.Event{Name: key.NameLeftArrow, State: key.Release})
	gameFrameAt(a, &r, base.Add(200*ms))
	gameFrameAt(a, &r, base.Add(400*ms))
	if buffered() != 4 {
		t.Fatalf("after releasing A: %d moves buffered, want still 4", buffered())
	}
	if a.shift.dir != 0 || a.shift.negDown {
		t.Fatal("releasing A did not stop the shift machine")
	}
}

// Ctrl rotates on its press and Shift holds on its release, each event carrying
// its own modifier bit, and the keys pressed while Shift is down still arrive.
func TestModifierKeysRotateAndHold(t *testing.T) {
	a := pieceApp()
	var r input.Router
	base := time.Unix(6000, 0)

	gameFrameAt(a, &r, base)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("board did not take the keys")
	}

	at := base
	for _, e := range []key.Event{
		{Name: key.NameCtrl, Modifiers: key.ModCtrl, State: key.Press},
		{Name: key.NameCtrl, Modifiers: key.ModCtrl, State: key.Release},
		{Name: key.NameShift, Modifiers: key.ModShift, State: key.Press},
		{Name: "Z", Modifiers: key.ModShift, State: key.Press},
		{Name: "Z", Modifiers: key.ModShift, State: key.Release},
		{Name: key.NameLeftArrow, Modifiers: key.ModShift, State: key.Press},
		{Name: key.NameLeftArrow, Modifiers: key.ModShift, State: key.Release},
		{Name: key.NameSpace, Modifiers: key.ModShift, State: key.Press},
		{Name: key.NameSpace, Modifiers: key.ModShift, State: key.Release},
		{Name: key.NameShift, Modifiers: key.ModShift, State: key.Release},
	} {
		at = at.Add(10 * ms)
		r.Queue(e)
		gameFrameAt(a, &r, at)
	}
	want := []engine.MoveType{
		engine.RotateCCW,
		engine.Rotate180, engine.MoveLeft, engine.MoveHardDrop,
		engine.MoveHold,
	}
	if got := a.eng.BufferedMoves(); !slices.Equal(got, want) {
		t.Fatalf("Ctrl, Shift, then Z ← Space under a held Shift: BufferedMoves = %v, want %v", got, want)
	}
}

// A shifted Tab goes to the chat and must not spend the hold.
func TestShiftTabHoldsNothing(t *testing.T) {
	a := pieceApp()
	enterGame(a, a.eng, seatAlice, seatBob)
	var r input.Router
	base := time.Unix(7000, 0)

	gameFrameAt(a, &r, base)
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("board did not take the keys")
	}
	if !a.chatVisible() {
		t.Fatal("a 1200x820 window does not show the chat strip by default")
	}

	r.Queue(key.Event{Name: key.NameShift, Modifiers: key.ModShift, State: key.Press})
	gameFrameAt(a, &r, base.Add(10*ms))
	if !a.holdArmed {
		t.Fatal("the press of Shift did not arm the hold")
	}
	r.Queue(input.SystemEvent{Event: key.Event{Name: key.NameTab, Modifiers: key.ModShift, State: key.Press}})
	gameFrameAt(a, &r, base.Add(20*ms))
	if a.holdArmed {
		t.Fatal("the shifted Tab left the hold armed")
	}
	if !r.Source().Focused(&a.gameChatEd) {
		t.Fatal("the shifted Tab did not hand the keys to the chat editor")
	}
	// The release spends nothing, wherever it lands.
	r.Queue(key.Event{Name: key.NameShift, State: key.Release})
	gameFrameAt(a, &r, base.Add(30*ms))
	if got := a.eng.BufferedMoves(); len(got) != 0 {
		t.Fatalf("a shifted Tab moved the piece: BufferedMoves = %v, want none", got)
	}

	r.Queue(input.SystemEvent{Event: key.Event{Name: key.NameTab, State: key.Press}})
	gameFrameAt(a, &r, base.Add(40*ms))
	if !r.Source().Focused(&a.boardTag) {
		t.Fatal("Tab did not hand the keys back to the board")
	}
	r.Queue(key.Event{Name: key.NameShift, Modifiers: key.ModShift, State: key.Press})
	gameFrameAt(a, &r, base.Add(50*ms))
	if got := a.eng.BufferedMoves(); len(got) != 0 {
		t.Fatalf("the press alone held the piece: BufferedMoves = %v, want none until the release", got)
	}
	r.Queue(key.Event{Name: key.NameShift, State: key.Release})
	gameFrameAt(a, &r, base.Add(60*ms))
	want := []engine.MoveType{engine.MoveHold}
	if got := a.eng.BufferedMoves(); !slices.Equal(got, want) {
		t.Fatalf("a Shift tap on the board: BufferedMoves = %v, want %v", got, want)
	}

	// Losing the keys any other way with Shift down disarms it too.
	r.Queue(key.Event{Name: key.NameShift, Modifiers: key.ModShift, State: key.Press})
	gameFrameAt(a, &r, base.Add(70*ms))
	press(&r, editorPressX, editorPressY)
	gameFrameAt(a, &r, base.Add(80*ms))
	gameFrameAt(a, &r, base.Add(90*ms))
	if !r.Source().Focused(&a.gameChatEd) {
		t.Fatal("the click in the chat strip did not hand it the keys")
	}
	if a.holdArmed {
		t.Fatal("losing the keys left the hold armed")
	}
	if got := a.eng.BufferedMoves(); !slices.Equal(got, want) {
		t.Fatalf("losing the keys spent the hold: BufferedMoves = %v, want %v", got, want)
	}
}

// The pad's ← arm moves on the press and repeats like the key, and lifting the
// finger fires no second move.
func TestAutoShiftPadHold(t *testing.T) {
	a := pieceApp()
	a.SetHandling(60, 0, defaultSDF, defaultDropGuardMs)
	a.touchUI = true
	a.padShown = true
	var r input.Router
	base := time.Unix(4000, 0)

	gameFrameAt(a, &r, base)
	pl, ok := semanticBounds(&r, padLeftLabel)
	if !ok {
		t.Fatal("no ← arm in the semantic tree — the pad is not on screen")
	}
	cx, cy := float32(pl.Min.X+pl.Dx()/2), float32(pl.Min.Y+pl.Dy()/2)
	buffered := func() int { return len(a.eng.BufferedMoves()) }

	touch(&r, pointer.Press, 1, cx, cy, 0)
	gameFrameAt(a, &r, base.Add(10*ms))
	if buffered() != 1 {
		t.Fatalf("after the arm's press: %d moves buffered, want 1", buffered())
	}

	// The arm's Clickable holds the keys for this frame, which must not reset
	// the hold.
	gameFrameAt(a, &r, base.Add(40*ms))
	if buffered() != 1 {
		t.Fatalf("holding the arm before DAS: %d moves buffered, want still 1", buffered())
	}

	gameFrameAt(a, &r, base.Add(80*ms)) // the last 3 columns
	if buffered() != 4 {
		t.Fatalf("after the DAS expiry: %d moves buffered, want 4 (the slide to the wall)", buffered())
	}
	gameFrameAt(a, &r, base.Add(100*ms))
	if buffered() != 4 {
		t.Fatalf("glued at the wall: %d moves buffered, want still 4", buffered())
	}

	touch(&r, pointer.Release, 1, cx, cy, 110*ms)
	gameFrameAt(a, &r, base.Add(120*ms))
	gameFrameAt(a, &r, base.Add(300*ms))
	if buffered() != 4 {
		t.Fatalf("after the release: %d moves buffered, want still 4 (no click double-fire, no repeats)", buffered())
	}
	if a.shift.dir != 0 || a.shift.negDown {
		t.Fatal("lifting the finger did not release the machine")
	}
}

func TestAutoShiftResetClearsEverything(t *testing.T) {
	r := newShiftRig(60*ms, 0)
	r.press(-1, 0)
	r.want(t, -1)
	r.s = autoShift{} // the board lost the keys mid-hold
	if r.s.dir != 0 || r.s.negDown {
		t.Fatal("reset must forget the held key")
	}
	r.step(100*ms, 6, 9)
	r.want(t, -1)
	r.press(-1, 200*ms) // not an "OS repeat"
	r.want(t, -1, -1)
}

// A held space drops once, whatever the OS repeat sends.
func TestHardDropOncePerPress(t *testing.T) {
	a := pieceApp()
	var r input.Router
	base := time.Unix(5000, 0)

	gameFrameAt(a, &r, base) // the board takes the keys
	buffered := func() int { return len(a.eng.BufferedMoves()) }

	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(10*ms))
	if buffered() != 1 {
		t.Fatalf("after the press: %d moves buffered, want 1", buffered())
	}
	if m := a.eng.BufferedMoves()[0]; m != engine.MoveHardDrop {
		t.Fatalf("space buffered %v, want a hard drop", m)
	}

	// The OS repeat, and frames for any repeat machine to run.
	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(60*ms))
	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(200*ms))
	gameFrameAt(a, &r, base.Add(400*ms))
	if buffered() != 1 {
		t.Fatalf("holding space: %d moves buffered, want still 1", buffered())
	}

	r.Queue(key.Event{Name: key.NameSpace, State: key.Release})
	gameFrameAt(a, &r, base.Add(410*ms))
	r.Queue(key.Event{Name: key.NameSpace, State: key.Press})
	gameFrameAt(a, &r, base.Add(420*ms))
	if buffered() != 2 {
		t.Fatalf("after the re-press: %d moves buffered, want 2", buffered())
	}
}

// ↓ repeats at SDF times the level's gravity, on its own axis and with no DAS.
func TestSoftDropAutoRepeat(t *testing.T) {
	a := pieceApp()
	// ↓ must ignore the DAS and the ARR; at SDF 20 a row takes 50ms of the
	// 1000ms at level 1.
	a.SetHandling(150, 20, 20, defaultDropGuardMs)
	if got := a.softARR(a.eng); got != 50*ms {
		t.Fatalf("soft drop interval = %v, want 50ms (level 1 gravity / SDF 20)", got)
	}
	var r input.Router
	base := time.Unix(6000, 0)

	gameFrameAt(a, &r, base)
	buffered := func() int { return len(a.eng.BufferedMoves()) }

	r.Queue(key.Event{Name: key.NameDownArrow, State: key.Press})
	gameFrameAt(a, &r, base.Add(10*ms))
	if buffered() != 1 {
		t.Fatalf("after the press: %d moves buffered, want 1", buffered())
	}
	if m := a.eng.BufferedMoves()[0]; m != engine.MoveDown {
		t.Fatalf("↓ buffered %v, want a soft drop", m)
	}

	r.Queue(key.Event{Name: key.NameDownArrow, State: key.Press})
	gameFrameAt(a, &r, base.Add(30*ms))
	if buffered() != 1 {
		t.Fatalf("inside the first interval: %d moves buffered, want still 1", buffered())
	}

	// One interval after the press: still short of a DAS.
	gameFrameAt(a, &r, base.Add(70*ms))
	if buffered() != 2 {
		t.Fatalf("one interval after the press: %d moves buffered, want 2 (no DAS on ↓)", buffered())
	}
	// The rows due at +110ms and +160ms.
	gameFrameAt(a, &r, base.Add(160*ms))
	if buffered() != 4 {
		t.Fatalf("after two more rows: %d moves buffered, want 4", buffered())
	}

	r.Queue(key.Event{Name: key.NameDownArrow, State: key.Release})
	gameFrameAt(a, &r, base.Add(170*ms))
	gameFrameAt(a, &r, base.Add(600*ms))
	if buffered() != 4 {
		t.Fatalf("after the release: %d moves buffered, want still 4", buffered())
	}
	if a.soft.dir != 0 || a.soft.posDown {
		t.Fatal("the release did not stop the soft-drop machine")
	}
	if a.shift.dir != 0 {
		t.Fatal("the ↓ key drove the ← → machine")
	}
}

// The pad's ↓ arm repeats like the key, and lifting the finger fires no second
// drop.
func TestPadDownArmSoftDrops(t *testing.T) {
	a := pieceApp()
	a.SetHandling(150, 20, 20, defaultDropGuardMs) // one row per 50ms
	a.touchUI = true
	a.padShown = true
	var r input.Router
	base := time.Unix(7000, 0)

	gameFrameAt(a, &r, base)
	pd, ok := semanticBounds(&r, padDownLabel)
	if !ok {
		t.Fatal("no ↓ arm in the semantic tree — the pad is not on screen")
	}
	cx, cy := float32(pd.Min.X+pd.Dx()/2), float32(pd.Min.Y+pd.Dy()/2)
	buffered := func() int { return len(a.eng.BufferedMoves()) }

	touch(&r, pointer.Press, 1, cx, cy, 0)
	gameFrameAt(a, &r, base.Add(10*ms))
	if buffered() != 1 {
		t.Fatalf("after the arm's press: %d moves buffered, want 1", buffered())
	}
	// The arm's Clickable holds the keys for this frame, which must not reset
	// the hold.
	gameFrameAt(a, &r, base.Add(40*ms))
	if buffered() != 1 {
		t.Fatalf("inside the first interval: %d moves buffered, want still 1", buffered())
	}
	gameFrameAt(a, &r, base.Add(70*ms)) // one interval past the press
	if buffered() != 2 {
		t.Fatalf("one interval after the arm's press: %d moves buffered, want 2", buffered())
	}

	touch(&r, pointer.Release, 1, cx, cy, 80*ms)
	gameFrameAt(a, &r, base.Add(90*ms))
	gameFrameAt(a, &r, base.Add(600*ms))
	if buffered() != 2 {
		t.Fatalf("after the release: %d moves buffered, want still 2 (no click double-fire)", buffered())
	}
	if a.soft.dir != 0 || a.soft.posDown {
		t.Fatal("lifting the finger did not release the soft-drop machine")
	}
}

// The rate follows the level's gravity, instant at the top of the knob and
// never by rounding.
func TestSoftARRFollowsGravity(t *testing.T) {
	for _, c := range []struct {
		sdf, level int
		want       time.Duration
	}{
		{sdf: 20, level: 1, want: 50 * ms}, // 1000ms gravity / 20
		{sdf: 10, level: 1, want: 100 * ms},
		{sdf: 1, level: 1, want: 1000 * ms}, // gravity itself
		{sdf: 20, level: 6, want: game.GravityInterval(6) / 20},
		{sdf: 20, level: game.MaxLevel, want: 1 * ms}, // 7 ms a row: floored
		{sdf: maxSDF, level: 1, want: 0},
		{sdf: maxSDF, level: game.MaxLevel, want: 0},
	} {
		if got := softInterval(c.sdf, c.level); got != c.want {
			t.Errorf("SDF %d at level %d: interval %v, want %v", c.sdf, c.level, got, c.want)
		}
	}
}

// Each slider's position and its knob agree.
func TestHandlingKnobsRoundTrip(t *testing.T) {
	a := newTestApp()
	var saved prefs.Handling
	a.handlingSave = func(h prefs.Handling) error { saved = h; return nil }

	a.SetHandling(85, 35, 12, 45)
	if a.dasMs != 85 || a.arrMs != 35 || a.sdf != 12 || a.dropGuardMs != 45 {
		t.Fatalf("knobs = %d/%d/%d/%d, want 85/35/12/45", a.dasMs, a.arrMs, a.sdf, a.dropGuardMs)
	}
	for _, c := range []struct {
		name string
		pos  float32
		r    knobRange
		want int
	}{
		{"DAS", a.dasFloat.Value, msRange, 85},
		{"ARR", a.arrFloat.Value, msRange, 35},
		{"SDF", a.sdfFloat.Value, sdfRange, 12},
		{"GUARD", a.dropGuardFloat.Value, msRange, 45},
	} {
		if got := c.r.value(c.pos); got != c.want {
			t.Errorf("%s slider at %v reads back as %d, want %d", c.name, c.pos, got, c.want)
		}
	}
	// Clamped on the way in.
	a.SetHandling(9000, -5, 9000, 9000)
	if a.dasMs != maxHandlingMs || a.arrMs != 0 || a.sdf != maxSDF || a.dropGuardMs != maxHandlingMs {
		t.Fatalf("clamped knobs = %d/%d/%d/%d, want %d/0/%d/%d",
			a.dasMs, a.arrMs, a.sdf, a.dropGuardMs, maxHandlingMs, maxSDF, maxHandlingMs)
	}
	if got := sdfRange.value(a.sdfFloat.Value); got != maxSDF {
		t.Errorf("SDF slider at the top reads back as %d, want %d", got, maxSDF)
	}

	a.persistHandling()
	want := prefs.Handling{DASMs: maxHandlingMs, ARRMs: 0, SDF: maxSDF, DropGuardMs: maxHandlingMs}
	if saved != want {
		t.Fatalf("persisted %+v, want %+v", saved, want)
	}
}
