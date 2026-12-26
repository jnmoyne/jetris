package nativeui

import (
	"context"
	"encoding/json"
	"image"
	"os"
	"slices"
	"testing"
	"time"

	"gioui.org/gpu/headless"
	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/semantic"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
	"jetris/internal/voice"
)

var (
	seatAlice = lobby.PlayerSummary{PlayerID: "alice", Name: "alice", Ready: true}
	seatBob   = lobby.PlayerSummary{PlayerID: "bob", Name: "bob"}
)

// queuedEngine is alice's engine with no transport: it never drains its queue,
// so BufferedMoves is exactly what the screen fed it.
func queuedEngine() *engine.Engine {
	return engine.New(nil, "g1", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
}

// enterGame puts the app on the game screen of eng's running game.
func enterGame(a *App, eng *engine.Engine, players ...lobby.PlayerSummary) {
	a.eng = eng
	a.gamePlayers, a.readyPlayers = players, players
	a.screen = screenGame
	a.gameStatus = string(config.GameStatusInProgress)
}

// pieceApp is alice's running game on a queuedEngine, a T high on the empty
// board with 4 columns of room to its left.
func pieceApp() *App {
	a := newTestApp()
	enterGame(a, queuedEngine(), seatAlice)
	a.eng.SeedActivePiece(game.Piece{Type: game.PieceT, Row: 8, Col: 4})
	return a
}

// gameServer is a client of an embedded server of its own.
func gameServer(t *testing.T) jetstream.JetStream {
	t.Helper()
	url, _ := testutil.StartServer(t)
	return gameClient(t, url)
}

func gameClient(t *testing.T, url string) jetstream.JetStream {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}

// publishGame creates alice's game with meta's rules, running since its
// StartedAt (now, when zero).
func publishGame(t *testing.T, js jetstream.JetStream, gameID string, meta config.GameMeta) {
	t.Helper()
	meta.GameID, meta.CreatorID, meta.Status = gameID, "alice", config.GameStatusInProgress
	meta.CreatedAt = time.Now()
	if meta.StartedAt.IsZero() {
		meta.StartedAt = meta.CreatedAt
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := natspkg.CreateGameStream(t.Context(), js, gameID); err != nil {
		t.Fatal(err)
	}
	if err := natspkg.PublishMeta(t.Context(), js, gameID, data, 0); err != nil {
		t.Fatal(err)
	}
}

// snapshotDir is where an opt-in test writes its PNGs. Unset, the test is
// skipped.
func snapshotDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("FW_SNAPSHOT_DIR")
	if dir == "" {
		t.Skip("set FW_SNAPSHOT_DIR to render the snapshots")
	}
	return dir
}

func snapshotWindow(t *testing.T, size image.Point) *headless.Window {
	t.Helper()
	w, err := headless.NewWindow(size.X, size.Y)
	if err != nil {
		t.Fatalf("headless window: %v", err)
	}
	t.Cleanup(w.Release)
	return w
}

func startEngine(t *testing.T, eng *engine.Engine) {
	t.Helper()
	if err := eng.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
}

// liveEngine is alice's engine on a game of its own server, its first piece
// spawned and its preview filled. Only such a board has its real size: an engine
// without a transport never learns its visible row start and draws all 40 rows.
func liveEngine(t *testing.T, gameID string, gmode config.GameMode) *engine.Engine {
	t.Helper()
	js := gameServer(t)
	publishGame(t, js, gameID, config.GameMeta{Mode: gmode, PlayerCount: 2, NextCount: 3, Hold: true, Seed: 7})
	eng := engine.New(js, gameID, "alice", "bob", gmode, engine.ModePlayer, 0, 0, 0)
	startEngine(t, eng)
	time.Sleep(300 * time.Millisecond)
	return eng
}

// screenRig drives a game screen of a given size through a real router.
type screenRig struct {
	a  *App
	r  *input.Router
	sz image.Point
}

func newScreenRig(t *testing.T, sz image.Point, dev deviceKind, eng *engine.Engine) *screenRig {
	t.Helper()
	a := newTestApp()
	a.touchUI = dev != deviceDesktop
	a.deviceHint, a.deviceHinted = dev, true
	enterGame(a, eng, seatAlice, seatBob)
	g := &screenRig{a: a, r: new(input.Router), sz: sz}
	g.frame()
	return g
}

// frame lays the screen out and commits it, as the window loop does.
func (g *screenRig) frame() {
	ops := new(op.Ops)
	gtx := layout.Context{
		Ops:         ops,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(g.sz),
		Source:      g.r.Source(),
	}
	g.a.layout(gtx)
	g.r.Frame(ops)
}

// bare puts the four panels away: a board column with nothing beside or under
// it.
func (g *screenRig) bare() *screenRig {
	g.a.hudShown, g.a.oppShown, g.a.padShown, g.a.chatShown = false, false, false, false
	g.frame()
	return g
}

// tap is a touch press and release, and the frames that dispatch it.
func (g *screenRig) tap(x, y float32) {
	touch(g.r, pointer.Press, 1, x, y, 0)
	touch(g.r, pointer.Release, 1, x, y, 60*time.Millisecond)
	g.frame()
	g.frame()
}

// press is the same for a key.
func (g *screenRig) press(name key.Name) {
	g.r.Queue(key.Event{Name: name, State: key.Press}, key.Event{Name: name, State: key.Release})
	g.frame()
	g.frame()
}

// field is the touch-gesture surface on screen.
func (g *screenRig) field(t *testing.T) image.Rectangle {
	t.Helper()
	r, ok := semanticBounds(g.r, playfieldLabel)
	if !ok {
		t.Fatal("no playfield in the semantic tree")
	}
	return r
}

// boardPx is the playfield's drawn size at the laid out cell (drawBoard's
// arithmetic).
func (g *screenRig) boardPx() image.Point {
	snap := g.a.eng.Snapshot()
	cell := g.a.gest.cell
	fw := max(cell/8, 2)
	return image.Pt(snap.Width*cell+2*fw, (snap.Height-snap.VisibleStart)*cell+2*fw)
}

// The bar's buttons in a 1 px/dp window.
func barCenterY() float32    { return gameBarH / 2 }
func barMenuX() float32      { return 6 + (gameBarH-14)/2 }
func barChatX(w int) float32 { return float32(w) - barMenuX() }
func barPadX(w int) float32  { return float32(w) - barMenuX() - (gameBarH - 14) - 6 }
func barMicX() float32       { return barMenuX() + (gameBarH - 14) + 6 }

// Without the wells and the pad, a phone's board column fits a bigger cell.
func TestCompactWellsAndPadBuyTheBoardRoom(t *testing.T) {
	const cols, rows = 10, 24
	a := newTestApp()
	a.touchUI = true
	a.form = screenForm{device: devicePhone, w: 390, h: 844, portrait: true, compact: true}
	wells := sideWells{hold: true, next: true}
	// What a phone's compact screen hands the playfield.
	col := looseCtx(382, 780)
	full := a.fitBoardAndPad(col, cols, rows, wells, true, true, true)
	bare := a.fitBoardAndPad(col, cols, rows, sideWells{}, true, false, true)
	if bare.cell <= full.cell {
		t.Fatalf("cell without the wells and the pad %d px, with them %d px: the compact screen bought nothing",
			bare.cell, full.cell)
	}
	if got, want := bare.cell*cols, 382*2/3; got < want {
		t.Errorf("the bare playfield is %d px wide in a %d px column, under two thirds of it", got, 382)
	}
}

// On a phone the swipe surface is wider than the playfield, out to the edges of
// the board column.
func TestCompactBoardSpansThePhone(t *testing.T) {
	const w, h = 390, 844
	g := newScreenRig(t, image.Pt(w, h), devicePhone, liveEngine(t, "compact-span", config.ModeCompetitive))
	if !g.a.form.compact {
		t.Fatalf("a %dx%d phone did not get the compact screen: %+v", w, h, g.a.form)
	}
	g.bare()
	if g.a.padVisible() {
		t.Fatal("the pad button did not put the pad away")
	}
	board, field := g.boardPx(), g.field(t)
	if board.X*2 <= w {
		t.Errorf("playfield %d px wide on a %d px phone: under half the screen", board.X, w)
	}
	if field.Dx() <= board.X {
		t.Errorf("swipe surface %d px, playfield %d px: no room gained", field.Dx(), board.X)
	}
	// Across the ground under the wells: only the column's inset is missing.
	if slack := w - field.Dx(); slack > 16 {
		t.Errorf("swipe surface %d px on a %d px phone: %d px of it unreachable", field.Dx(), w, slack)
	}
	if g.a.gest.fieldW != field.Dx() {
		t.Errorf("recognizer width %d, surface on screen %v", g.a.gest.fieldW, field)
	}
}

// The wells stand either side of the playfield on a phone too, centered on its
// height at a reduced cell, and the HOLD box still holds although the gesture
// surface runs underneath.
func TestCompactWellsFlankTheBoard(t *testing.T) {
	const w, h = 390, 844
	g := newScreenRig(t, image.Pt(w, h), devicePhone, liveEngine(t, "compact-wells", config.ModeCompetitive))
	if !g.a.form.compact {
		t.Fatalf("a %dx%d phone did not get the compact screen", w, h)
	}
	g.bare()
	cell := g.a.gest.cell
	if wc := g.a.wellCell(cell); wc >= cell || wc < narrowWellMinCell {
		t.Fatalf("well cell %d px against a %d px board cell: want it smaller but legible", wc, cell)
	}
	board := g.boardPx()
	field := g.field(t)
	wellW := g.a.wellWidth(cell)
	// The playfield is centered in the surface.
	bx0 := field.Min.X + (field.Dx()-board.X)/2
	if margin := bx0 - field.Min.X; margin < wellW {
		t.Fatalf("only %d px left of the playfield for a %d px well", margin, wellW)
	}
	// The NEXT well only to within the rows its I tiles are short of the height
	// it is placed by.
	hold, okH := semanticBounds(g.r, tutLabelPrefix+tutGameHold)
	next, okN := semanticBounds(g.r, tutLabelPrefix+tutGameNext)
	if !okH || !okN {
		t.Fatalf("HOLD box on screen %v, NEXT well on screen %v: want both", okH, okN)
	}
	mid := field.Min.Y + board.Y/2
	if off := mid - (hold.Min.Y+hold.Max.Y)/2; off < -2 || off > 2 {
		t.Errorf("HOLD box %v centred %d px over the playfield's middle", hold, off)
	}
	slack := len(g.a.eng.NextPieces()) * g.a.wellCell(cell) / 2
	if off := mid - (next.Min.Y+next.Max.Y)/2; off < -2 || off > slack+2 {
		t.Errorf("NEXT well %v centred %d px over the playfield's middle", next, off)
	}
	// Checked on the held piece: a live engine drains the move queue.
	if _, has := g.a.eng.HeldPiece(); has {
		t.Fatal("a piece is held before anything was tapped")
	}
	g.tap(float32(hold.Min.X+hold.Max.X)/2, float32(hold.Min.Y+hold.Max.Y)/2)
	waitFor(t, "the tapped HOLD box to hold", func() bool {
		g.frame()
		_, has := g.a.eng.HeldPiece()
		return has
	})
}

// Toggling the pad leaves the playfield where it is, to the pixel, while the
// cell stays the same.
func TestPadToggleKeepsThePlayfieldStill(t *testing.T) {
	eng := liveEngine(t, "pad-still", config.ModeCompetitive)
	for _, c := range []struct {
		sz  image.Point
		dev deviceKind
	}{
		{image.Pt(1280, 820), deviceDesktop}, {image.Pt(1281, 821), deviceDesktop},
		{image.Pt(1440, 900), deviceDesktop}, {image.Pt(1920, 1080), deviceDesktop},
		{image.Pt(2560, 1440), deviceDesktop}, {image.Pt(1180, 740), deviceTablet},
	} {
		for i := range 4 {
			opps, menu := i&1 != 0, i&2 != 0
			g := newScreenRig(t, c.sz, c.dev, eng)
			g.a.hudShown, g.a.oppShown = menu, opps
			at := func(pad bool) (image.Rectangle, int) {
				g.a.padShown = pad
				g.frame()
				r, ok := semanticBounds(g.r, tutLabelPrefix+tutGameBoard)
				if !ok {
					t.Fatal("no playfield on screen")
				}
				return r, g.a.gest.cell
			}
			off, offCell := at(false)
			on, onCell := at(true)
			t.Logf("%v opponents=%v menu=%v: cell %d→%d, playfield %v→%v", c.sz, opps, menu, offCell, onCell, off, on)
			if onCell == offCell && on != off {
				t.Errorf("%v opponents=%v menu=%v: the pad moved the playfield from %v to %v", c.sz, opps, menu, off, on)
			}
			if d := (on.Min.X + on.Max.X) - (off.Min.X + off.Max.X); onCell != offCell && !opps && (d < -2 || d > 2) {
				t.Errorf("%v: the pad moved the playfield's middle by %d half-pixels", c.sz, d)
			}
		}
	}
}

// The bar's boards switch shows and hides the opponents, whose column costs a
// phone's board some width.
func TestCompactOpponentsToggle(t *testing.T) {
	const w, h = 390, 844
	g := newScreenRig(t, image.Pt(w, h), devicePhone, liveEngine(t, "compact-opps", config.ModeCompetitive))
	g.bare()
	if g.a.oppVisible() {
		t.Fatal("the boards switch did not put the opponents away")
	}
	if !g.a.hasOpponents(g.a.eng, engine.ModePlayer, config.ModeCompetitive) {
		t.Skip("no opponent snapshot arrived yet")
	}
	without := g.a.gest.cell
	g.a.oppShown = true
	g.frame()
	if g.a.gest.cell >= without {
		t.Fatalf("with the opponents shown the cell is %d px, not under the %d px it had without", g.a.gest.cell, without)
	}
	g.a.oppShown = false
	g.frame()
	if g.a.gest.cell != without {
		t.Fatalf("cell back to %d px, want the %d px it had before", g.a.gest.cell, without)
	}
	// No opposing board in co-op.
	if g.a.hasOpponents(g.a.eng, engine.ModePlayer, config.ModeCooperative) {
		t.Error("co-op offers an opponents switch")
	}
	if g.a.hasOpponents(g.a.eng, engine.ModeSpectator, config.ModeCompetitive) {
		t.Error("a spectator, who already sees every board, is offered the switch")
	}
}

// A tap rotates by the side of the playfield's middle it fell on, even out in
// the margins.
func TestSwipeSurfaceRotateSplitFollowsTheWell(t *testing.T) {
	probe := newScreenRig(t, image.Pt(390, 844), devicePhone, queuedEngine()).bare()
	field := probe.field(t)
	cell := probe.a.gest.cell
	cx := float32(field.Min.X + field.Dx()/2)
	cy := float32(field.Min.Y + field.Dy()/2)
	for _, c := range []struct {
		name string
		x    float32
		want engine.MoveType
	}{
		{"just left of the well's middle", cx - float32(cell), engine.RotateCCW},
		{"just right of the well's middle", cx + float32(cell), engine.RotateCW},
		{"off the board, at the surface's left edge", float32(field.Min.X) + 3, engine.RotateCCW},
		{"off the board, at the surface's right edge", float32(field.Max.X) - 3, engine.RotateCW},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newScreenRig(t, image.Pt(390, 844), devicePhone, queuedEngine()).bare()
			g.tap(c.x, cy)
			if got := g.a.eng.BufferedMoves(); !slices.Equal(got, []engine.MoveType{c.want}) {
				t.Fatalf("tap %s: moves %v, want exactly [%v]", c.name, got, c.want)
			}
		})
	}
}

// Only the bar's buttons show and hide the menu column and the chat strip.
func TestBarSwitchesShowAndHideTheColumns(t *testing.T) {
	const w, h = 390, 844
	g := newScreenRig(t, image.Pt(w, h), devicePhone, liveEngine(t, "compact-panels", config.ModeCompetitive))
	if g.a.hudVisible() {
		t.Fatal("the menu column is up to begin with")
	}
	g.tap(barMenuX(), barCenterY())
	if !g.a.hudVisible() {
		t.Fatal("the menu button did not show the menu column")
	}
	g.tap(barMenuX(), barCenterY())
	if g.a.hudVisible() {
		t.Fatal("the menu button did not hide the column it showed")
	}
	g.tap(barMenuX(), barCenterY())
	if !g.a.hudVisible() {
		t.Fatal("the menu button did not show the column it hid")
	}
	// A tap on the playfield.
	field := g.field(t)
	g.tap(float32(field.Max.X-6), float32(field.Min.Y+field.Dy()/2))
	if !g.a.hudVisible() {
		t.Fatal("a tap on the board closed the menu column")
	}
	g.tap(barMenuX(), barCenterY())
	if g.a.hudVisible() {
		t.Fatal("the menu button did not hide the column it showed")
	}

	// Both can be up at once.
	if !g.a.chatVisible() {
		t.Fatal("the chat strip is not up to begin with")
	}
	g.tap(barChatX(w), barCenterY())
	if g.a.chatVisible() {
		t.Fatal("the chat button did not hide the strip")
	}
	g.tap(barChatX(w), barCenterY())
	if !g.a.chatVisible() {
		t.Fatal("the chat button did not show the strip again")
	}
	g.tap(barMenuX(), barCenterY())
	if !g.a.chatVisible() || !g.a.hudVisible() {
		t.Fatalf("menu and chat cannot be up together: chat=%v menu=%v", g.a.chatVisible(), g.a.hudVisible())
	}
}

// With the menu open the piece still takes taps and keys.
func TestMenuColumnLeavesTheGamePlayable(t *testing.T) {
	const w, h = 1280, 820
	eng := queuedEngine()
	g := newScreenRig(t, image.Pt(w, h), deviceDesktop, eng)
	g.a.padShown = false // its buttons lie over the gesture surface
	g.tap(barMenuX(), barCenterY())
	if !g.a.hudVisible() {
		t.Fatal("the menu button did not bring the menu column up")
	}
	// Beside the menu, the surface starts clear of its column.
	field := g.field(t)
	if !g.a.hudBeside(boardAreaCtx(w, h)) {
		t.Fatalf("a %dx%d window has no room for the menu beside the board", w, h)
	}
	if want := g.a.hudColW(boardAreaCtx(w, h)); field.Min.X < want {
		t.Errorf("the swipe surface starts at x=%d, inside the %d px menu column", field.Min.X, want)
	}
	before := len(eng.BufferedMoves())
	g.tap(float32(field.Min.X+field.Dx()/4), float32(field.Min.Y+field.Dy()/2))
	got := eng.BufferedMoves()
	if len(got) == before {
		t.Fatal("a tap on the playfield beside the open menu queued no move")
	}
	if got[len(got)-1] != engine.RotateCCW {
		t.Fatalf("tap left of the well's middle queued %v, want a counter-clockwise rotation", got[len(got)-1])
	}
	// The keys are still the board's.
	before = len(eng.BufferedMoves())
	g.press(key.NameLeftArrow)
	if got := eng.BufferedMoves(); len(got) == before || got[len(got)-1] != engine.MoveLeft {
		t.Fatalf("the arrow key queued %v with the menu open, want a left move", got[before:])
	}
}

// A radio in the menu takes the keys for the frame of its press, and the board
// must have them back on the next.
func TestLabSwitchFlipsWithoutTakingTheKeys(t *testing.T) {
	eng := queuedEngine()
	g := newScreenRig(t, image.Pt(1280, 820), deviceDesktop, eng)
	g.tap(barMenuX(), barCenterY())
	if !g.a.hudVisible() {
		t.Fatal("the menu button did not bring the menu column up")
	}
	if g.a.labEnum.Value == labSync {
		t.Fatal("the lab switch starts on Pessimistic sync; this test flips onto it")
	}
	r, ok := semanticClassBounds(g.r, semantic.RadioButton)
	if !ok {
		t.Fatal("no radio button in the open menu — the lab switches are not on screen")
	}
	g.tap(float32(r.Min.X+r.Dx()/2), float32(r.Min.Y+r.Dy()/2))
	if g.a.labEnum.Value != labSync {
		t.Fatalf("the lab switch reads %q after a click on its first radio, want %q", g.a.labEnum.Value, labSync)
	}
	if !g.a.hudVisible() {
		t.Fatal("flipping a switch inside the menu closed it")
	}
	before := len(eng.BufferedMoves())
	g.press(key.NameLeftArrow)
	if got := eng.BufferedMoves(); len(got) == before || got[len(got)-1] != engine.MoveLeft {
		t.Fatalf("after flipping a lab switch the arrow key queued %v, want a left move — the menu kept the keys", got[before:])
	}
}

// The mic button gives the keys back too, and a new game screen opens a session
// of its own with the microphone as the player left it.
func TestMicButtonFlipsWithoutTakingTheKeys(t *testing.T) {
	eng := queuedEngine()
	g := newScreenRig(t, image.Pt(1280, 820), deviceDesktop, eng)
	dev := &voice.FakeDevice{}
	g.a.voiceDevice = func() voice.Device { return dev }
	g.a.startVoice(eng, context.Background(), nil)
	t.Cleanup(g.a.stopVoice)
	if !g.a.getVoice().Muted() {
		t.Fatal("a new game screen's voice is not muted")
	}
	g.frame()
	g.tap(barMicX(), barCenterY())
	if g.a.getVoice().Muted() || !dev.Capturing() {
		t.Fatal("tapping the mic button did not open the microphone")
	}
	before := len(eng.BufferedMoves())
	g.press(key.NameLeftArrow)
	if got := eng.BufferedMoves(); len(got) == before || got[len(got)-1] != engine.MoveLeft {
		t.Fatalf("after the mic button the arrow key queued %v, want a left move — the button kept the keys", got[before:])
	}
	g.tap(barMicX(), barCenterY())
	if !g.a.getVoice().Muted() || dev.Capturing() {
		t.Fatal("tapping the mic button again did not mute")
	}
	// Unmuted, then a new game screen.
	g.tap(barMicX(), barCenterY())
	if g.a.getVoice().Muted() {
		t.Fatal("the third tap did not unmute")
	}
	first := g.a.getVoice()
	newGame := func(id string) {
		next := engine.New(nil, id, "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
		g.a.mu.Lock()
		g.a.eng = next
		g.a.mu.Unlock()
		g.a.startVoice(next, context.Background(), nil)
	}
	newGame("mic-switch-2")
	if s := g.a.getVoice(); s == first || s.Config().GameID != "mic-switch-2" {
		t.Fatal("the new game screen kept the old session")
	}
	if g.a.getVoice().Muted() || !dev.Capturing() {
		t.Fatal("a new game screen did not open the microphone the last one had open")
	}
	// Muted, then another.
	g.frame()
	g.tap(barMicX(), barCenterY())
	if !g.a.getVoice().Muted() {
		t.Fatal("the fourth tap did not mute")
	}
	newGame("mic-switch-3")
	if !g.a.getVoice().Muted() || dev.Capturing() {
		t.Fatal("a new game screen opened a microphone the last one had muted")
	}
}

// semanticClassBounds is the rectangle of the first widget of a semantic class
// in the last frame. (A radio button carries its label as a child.)
func semanticClassBounds(r *input.Router, class semantic.ClassOp) (image.Rectangle, bool) {
	var find func([]input.SemanticNode) (image.Rectangle, bool)
	find = func(nodes []input.SemanticNode) (image.Rectangle, bool) {
		for _, n := range nodes {
			if n.Desc.Class == class {
				return n.Desc.Bounds, true
			}
			if b, ok := find(n.Children); ok {
				return b, true
			}
		}
		return image.Rectangle{}, false
	}
	return find(r.AppendSemantics(nil))
}

// boardAreaCtx is the context the board area is laid out in: the window less
// the bar and the area's inset.
func boardAreaCtx(w, h int) C { return testCtx(w-8, h-gameBarH-8) }

// The menu takes its width off the board where there is room, and is drawn over
// it, moving nothing, where there is not.
func TestMenuColumnNeverPushesTheBoardOffScreen(t *testing.T) {
	for _, c := range []struct {
		name   string
		sz     image.Point
		dev    deviceKind
		beside bool
	}{
		{"phone portrait", image.Pt(390, 844), devicePhone, false},
		{"phone landscape", image.Pt(844, 390), devicePhone, true},
		{"tablet portrait", image.Pt(820, 1180), deviceTablet, true},
		{"desktop", image.Pt(1280, 820), deviceDesktop, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newScreenRig(t, c.sz, c.dev, queuedEngine())
			g.a.hudShown = false
			g.frame()
			was, wasCell := g.field(t), g.a.gest.cell
			gtx := boardAreaCtx(c.sz.X, c.sz.Y)
			if got := g.a.hudBeside(gtx); got != c.beside {
				t.Fatalf("hudBeside = %v, want %v (column %d px of %d, strip %d px)",
					got, c.beside, g.a.hudColW(gtx), gtx.Constraints.Max.X, g.a.stripWidth(gtx))
			}
			g.tap(barMenuX(), barCenterY())
			now := g.field(t)
			// Only across: a column too short for a whole playfield overflows
			// downwards anyway (fitCellPx's floor).
			if now.Min.X < 0 || now.Max.X > c.sz.X {
				t.Errorf("with the menu open the playfield surface spans x %d..%d, outside the %d px window", now.Min.X, now.Max.X, c.sz.X)
			}
			switch {
			case c.beside:
				if now.Min.X <= was.Min.X || now.Dx() >= was.Dx() {
					t.Errorf("the menu stands beside the board and took nothing off it: surface %v, was %v", now, was)
				}
			default:
				if now != was || g.a.gest.cell != wasCell {
					t.Errorf("the menu drawn over the board moved it: surface %v (cell %d), was %v (cell %d)",
						now, g.a.gest.cell, was, wasCell)
				}
			}
		})
	}
}

// On a small phone the pad is stacked under the board and costs it cell size.
// (A tall phone's cell is settled by the width instead.)
func TestCompactPadButtonTogglesThePad(t *testing.T) {
	const w, h = 390, 700
	g := newScreenRig(t, image.Pt(w, h), devicePhone, liveEngine(t, "compact-pad", config.ModeCompetitive))
	if !g.a.padVisible() {
		t.Fatal("the pad does not start on")
	}
	with := g.a.gest.cell
	g.tap(barPadX(w), barCenterY())
	if g.a.padVisible() {
		t.Fatal("the pad button did not switch the pad off")
	}
	if g.a.gest.cell <= with {
		t.Fatalf("without the pad the cell is %d px, not over the %d px it had with it", g.a.gest.cell, with)
	}
	g.tap(barPadX(w), barCenterY())
	if !g.a.padVisible() {
		t.Fatal("the pad button did not switch the pad back on")
	}
	if g.a.gest.cell != with {
		t.Fatalf("cell back to %d px, want the %d px it had before the pad went and came back", g.a.gest.cell, with)
	}
}

// A desktop window has the phone's bar and switches, with room for the
// opponents by default and for full-size wells.
func TestOneScreenEverywhere(t *testing.T) {
	eng := liveEngine(t, "one-screen", config.ModeCompetitive)
	wide := newScreenRig(t, image.Pt(1280, 820), deviceDesktop, eng)
	if wide.a.form.compact {
		t.Fatal("a 1280x820 window reports itself as compact")
	}
	if wide.a.hudVisible() {
		t.Fatal("a wide window starts with the menu column up")
	}
	wide.tap(barMenuX(), barCenterY())
	if !wide.a.hudVisible() {
		t.Fatal("the desktop window has no working menu button")
	}
	wide.tap(barMenuX(), barCenterY())
	if wide.a.hudVisible() {
		t.Fatal("the menu button did not take away the column it showed")
	}
	if !wide.a.oppVisible() {
		t.Error("a wide window hides the opponents by default")
	}
	if wide.a.narrowWells() {
		t.Error("a wide window shrinks its wells")
	}
	if c := wide.a.gest.cell; wide.a.wellCell(c) != c {
		t.Errorf("well cell %d px against a %d px board cell on a wide window: want them equal", wide.a.wellCell(c), c)
	}
}

// The playfield is centered on the strip, so the strip must fit the narrowest
// phone.
func TestCompactStripFitsTheScreen(t *testing.T) {
	a := newTestApp()
	for _, w := range []int{320, 360, 390} {
		gtx := testCtx(w, 780)
		a.form = screenForm{device: devicePhone, w: w, h: 780, portrait: true, compact: true}
		if sw := a.stripWidth(gtx); sw > w {
			t.Errorf("compact strip %d px wide in a %d px display", sw, w)
		}
		batches := [][]engine.MoveType{{engine.MoveLeft, engine.MoveDown}, {engine.MoveHardDrop}}
		if d := a.bufferedMovesStrip(testCtx(w, 780), batches, 1); d.Size.X != a.stripWidth(gtx) {
			t.Errorf("compact strip laid out %d px wide, want %d", d.Size.X, a.stripWidth(gtx))
		}
	}
	wide := testCtx(1280, 820)
	a.form = screenForm{device: deviceDesktop, w: 1280, h: 820, compact: true}
	compact := a.stripWidth(wide)
	a.form.compact = false
	if full := a.stripWidth(wide); full <= compact {
		t.Errorf("full strip %d px, compact %d px: the compact one should be the narrower", full, compact)
	}
}

// The compact screen lays out in every state, mode and role, with each panel
// up.
func TestCompactScreensLayoutWithoutPanic(t *testing.T) {
	for _, sz := range []image.Point{{X: 390, Y: 844}, {X: 844, Y: 390}, {X: 820, Y: 1180}} {
		for _, st := range []config.GameStatus{config.GameStatusCreated, config.GameStatusInProgress, config.GameStatusFinished} {
			for _, gmode := range []config.GameMode{config.ModeCooperative, config.ModeCompetitive, config.ModeTeams} {
				for _, m := range []engine.Mode{engine.ModePlayer, engine.ModeSpectator} {
					for panels := range 4 {
						a := newTestApp()
						a.touchUI = true
						a.deviceHint, a.deviceHinted = devicePhone, true
						enterGame(a, engine.New(nil, "g1", "alice", "bob", gmode, m, 0, 0, 0), seatAlice, seatBob)
						a.gameStatus = string(st)
						a.gameOver = st == config.GameStatusFinished
						a.hudShown, a.chatShown = panels&1 != 0, panels&2 != 0
						a.showMsgs.Value = true
						if d := a.layout(testCtx(sz.X, sz.Y)); d.Size.X == 0 || d.Size.Y == 0 {
							t.Fatalf("%v %s %v %v menu=%v chat=%v: zero-size screen", sz, st, gmode, m, a.hudShown, a.chatShown)
						}
					}
				}
			}
		}
	}
}

// Messages count as seen only while the chat is shown.
func TestCompactChatUnreadMark(t *testing.T) {
	a := newTestApp()
	a.touchUI = true
	a.deviceHint, a.deviceHinted = devicePhone, true
	enterGame(a, queuedEngine(), seatAlice)
	a.chatLog = []lobby.ChatMessage{{GameID: "g1", Name: "bob", Text: "gl hf"}}
	a.chatShown = false
	a.layout(testCtx(390, 844))
	if a.chatSeen != 0 {
		t.Fatalf("chatSeen = %d with the strip hidden, want 0 — the dot would never show", a.chatSeen)
	}
	a.chatShown = true
	a.layout(testCtx(390, 844))
	if a.chatSeen != 1 {
		t.Fatalf("chatSeen = %d after showing the panel, want the 1 message it showed", a.chatSeen)
	}
}

// The panel lists this game's messages and the lobby's.
func TestGameChatLogFolds(t *testing.T) {
	a := newTestApp()
	a.chatLog = []lobby.ChatMessage{
		{GameID: "g1", Name: "alice", Text: "mine"},
		{GameID: "", Name: "bob", Text: "lobby"},
		{GameID: "g2", Name: "carol", Text: "another game"},
	}
	want := []string{"mine", "lobby"}
	var texts []string
	for _, m := range a.gameChatLog("g1") {
		texts = append(texts, m.Text)
	}
	if !slices.Equal(texts, want) {
		t.Fatalf("game chat = %v, want %v", texts, want)
	}
}

// A new game starts the unread mark over, and the player's switches carry
// across.
func TestPanelsResetOnANewGame(t *testing.T) {
	a := newTestApp()
	a.touchUI = true
	a.deviceHint, a.deviceHinted = devicePhone, true
	enterGame(a, queuedEngine(), seatAlice)
	a.chatLog = []lobby.ChatMessage{{GameID: "g1", Name: "bob", Text: "gl hf"}}
	a.layout(testCtx(390, 844)) // the first frame
	a.hudShown = true
	a.layout(testCtx(390, 844))
	if !a.hudVisible() || a.chatSeen != 1 {
		t.Fatalf("first game: menu up=%v seen=%d, want it up with the one message read", a.hudVisible(), a.chatSeen)
	}
	a.eng = engine.New(nil, "g2", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	a.layout(testCtx(390, 844))
	if a.chatSeen != 0 {
		t.Errorf("chatSeen = %d on the new game, want 0", a.chatSeen)
	}
	if !a.hudVisible() {
		t.Error("the player's menu choice did not carry into the next game")
	}
	if !a.chatVisible() {
		t.Error("the player's chat choice did not carry into the next game")
	}
	a.padShown = false
	a.eng = engine.New(nil, "g3", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	a.layout(testCtx(390, 844))
	if a.padVisible() {
		t.Error("the player's pad choice did not carry into the next game")
	}
}

// The opponents' column is a share of the board area, its cell bound by the
// height, by oppCellMaxDp and by the playfield's own cell, with a floor.
func TestOpponentColumnGrowsWithTheWindow(t *testing.T) {
	const width, vis = 10, 20
	const unbounded = 1 << 20 // no playfield to keep under
	// The board area of the default window with the menu beside it.
	def := looseCtx(932, 586)
	share := def.Constraints.Max.X * oppColPct / 100
	oppW, cell := oppColumnFit(def, width, vis, 1, unbounded)
	if cell < 17 || cell > 19 {
		t.Fatalf("default window, one opponent: cell %d px, want about 17 (the 13 px it used to be, a little larger)", cell)
	}
	if oppW > share || oppW < width*cell {
		t.Fatalf("default window: column %d px for a %d px cell, want the thumbnail's width within the %d px share", oppW, cell, share)
	}
	bigW, big := oppColumnFit(looseCtx(2212, 1206), width, vis, 1, unbounded)
	if big != looseCtx(1, 1).Dp(oppCellMaxDp) {
		t.Fatalf("2560×1440 window: cell %d px, want the %d dp cap", big, oppCellMaxDp)
	}
	if bigW <= oppW {
		t.Fatalf("2560×1440 window: column %d px, want wider than the default window's %d px", bigW, oppW)
	}
	// Three stacked: each board with its frame and its label must fit the
	// height.
	_, three := oppColumnFit(def, width, vis, 3, unbounded)
	if three >= cell {
		t.Fatalf("three opponents: cell %d px, want under one opponent's %d px", three, cell)
	}
	if fw := max(three/8, 2); 3*(vis*three+2*fw)+3*def.Dp(16)+2*def.Dp(8) > def.Constraints.Max.Y {
		t.Fatalf("three opponents at %d px cells stand taller than the %d px area", three, def.Constraints.Max.Y)
	}
	// A phone's sliver.
	if _, phone := oppColumnFit(looseCtx(390, 700), width, vis, 1, unbounded); phone < 8 {
		t.Fatalf("a 390 px wide area: cell %d px, want at least 8", phone)
	}
	if cappedW, capped := oppColumnFit(def, width, vis, 1, 12); capped != 12 || cappedW >= oppW {
		t.Fatalf("under a 12 px playfield: cell %d px in a %d px column, want 12 in a column narrower than %d", capped, cappedW, oppW)
	}
}

// On the whole screen too, the thumbnails' cell never passes the playfield's.
func TestOpponentNeverTallerThanThePlayfield(t *testing.T) {
	for _, sz := range []image.Point{{X: 1280, Y: 820}, {X: 2560, Y: 1440}} {
		g := newScreenRig(t, sz, deviceDesktop, liveEngine(t, "opp-cap", config.ModeCompetitive))
		if !g.a.hasOpponents(g.a.eng, engine.ModePlayer, config.ModeCompetitive) {
			t.Skip("no opponent snapshot arrived yet")
		}
		g.a.oppShown = true
		g.frame()
		if g.a.oppCell == 0 || g.a.oppCell > g.a.gest.cell {
			t.Fatalf("%v: opponents' cell %d px, the playfield's %d px — want thumbnails drawn, and no larger", sz, g.a.oppCell, g.a.gest.cell)
		}
	}
}

// A spectator's boards grow with the window like the player's own.
func TestSpectatorBoardsGrowWithTheWindow(t *testing.T) {
	bob := lobby.PlayerSummary{PlayerID: "bob", Name: "bob", Ready: true, Team: 1}
	for _, gmode := range []config.GameMode{config.ModeCompetitive, config.ModeTeams} {
		last := 0
		for _, sz := range []image.Point{{X: 1280, Y: 820}, {X: 2560, Y: 1440}} {
			a := newTestApp()
			enterGame(a, engine.New(nil, "g1", "spec", "", gmode, engine.ModeSpectator, 0, 0, 0), seatAlice, bob)
			if d := a.layout(testCtx(sz.X, sz.Y)); d.Size.X == 0 || d.Size.Y == 0 {
				t.Fatalf("%v spectator screen at %v rendered zero-size", gmode, sz)
			}
			if a.specCell <= last {
				t.Fatalf("%v spectator at %v: cell %d px, want more than the %d px of the smaller window", gmode, sz, a.specCell, last)
			}
			last = a.specCell
		}
		if last <= 40 {
			t.Fatalf("%v spectator at 2560x1440: cell %d px, want past the 40 dp the strips used to cap at", gmode, last)
		}
	}
}
