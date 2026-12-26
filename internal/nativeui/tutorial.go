package nativeui

// The How to play tour: a walkthrough of the lobby, the create-game wizard, the
// invitation picker and the game screen, a callout beside the lit part of each
// and the rest dimmed.
//
// The screens are the real ones, but nothing on them is, and nothing reaches the
// server: the tour has its own lobby lists (tutorialLobby), picker roster and
// transport-less engine (tutorialEngine). Its scrim takes every press, the game
// screen's input handlers stand off while it is up (tutorialUp), and what it
// changes is put back when it closes (tutorial.restore).
//
// tutMark labels each part it can point at, and tutorialObserve reads the labels'
// rectangles back from the finished frame, so they are one frame old. A part
// scrolled out of view has its true position too, which tutorialScroll goes by.

import (
	"fmt"
	"image"
	"math"
	"slices"
	"strings"
	"time"

	"gioui.org/f32"
	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/semantic"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
)

// The parts tutMark labels. Of parts that share an id, the tour lights the union.
const (
	tutLobbyMenuBtn    = "lobby.bar.menu"
	tutLobbyMic        = "lobby.bar.mic"
	tutLobbyPlayersBtn = "lobby.bar.players"
	tutLobbyChatBtn    = "lobby.bar.chat"
	tutLobbyMenu       = "lobby.menu"    // the menu column, the viewport of what scrolls in it
	tutLobbyPlayers    = "lobby.players" // the players column or strip
	tutLobbyChat       = "lobby.chat"
	tutVoice           = "voice"    // the VOICE section of either menu
	tutControls        = "controls" // the KEYS and TOUCH legends, likewise
	tutLobbyTabGames   = "lobby.tab.games"
	tutLobbyTabHistory = "lobby.tab.history"
	tutLobbyTabLog     = "lobby.tab.log"
	tutHistoryActions  = "history.actions" // on the tour's own history row
	tutLobbyQuit       = "lobby.quit"      // Disconnect
	tutCreateBtn       = "lobby.create"
	tutHowToPlayBtn    = "lobby.howto"
	tutWizard          = "wizard"
	tutPicker          = "picker"
	tutPickerSelf      = "picker.self"
	tutPickerOthers    = "picker.others"
	tutGameReady       = "game.ready" // the TAP WHEN READY bar
	tutGameBoard       = "game.board"
	tutGameHold        = "game.hold"
	tutGameNext        = "game.next"
	tutGameStrip       = "game.strip"
	tutGamePad         = "game.pad"      // the D-pad
	tutGamePadFace     = "game.pad.face" // the face buttons
	tutGameChat        = "game.chat"
	tutGameBarMenu     = "game.bar.menu"
	tutGameBarMic      = "game.bar.mic"
	tutGameBarPad      = "game.bar.pad"
	tutGameBarChat     = "game.bar.chat"
	tutHUDColumn       = "hud.column" // the menu column, a viewport too
	tutHUDStats        = "hud.stats"
	tutHUDMsgs         = "hud.msgs"
	tutNatsPanel       = "game.natspanel"
	tutHUDLab          = "hud.lab"
	tutHUDDAS          = "hud.das"
	tutHUDARR          = "hud.arr"
	tutHUDSDF          = "hud.sdf"
	tutHUDGuard        = "hud.guard"
	tutGameBack        = "game.back" // Back to Lobby
)

// tutLabelPrefix keeps the tour's labels apart from the screens' own.
const tutLabelPrefix = "tut:"

const (
	tutGameID    = "tour-coop"
	tutArchiveID = "tour-top" // the history row the tour points at
	tutSelfName  = "Player 1"
)

// tutScene is what stands under the callout; the wizard and the picker are over
// the lobby.
type tutScene int

const (
	tutSceneLobby tutScene = iota
	tutSceneWizard
	tutScenePicker
	tutSceneGame
)

type tutStep struct {
	scene   tutScene
	title   string
	body    string
	targets []string // the parts lit; with none the callout is centered
	// prep puts the scene in the step's state, every frame.
	prep func(a *App)
	// scroll is the list the target scrolls in and the part that is its viewport.
	scroll func(a *App) (*widget.List, string)
}

type tutorial struct {
	step  int // from 1; 0 while the tour is closed
	steps []tutStep
	scene tutScene  // as set up now (tutorialSetScene)
	at    time.Time // when it opened: the fixtures' clock

	rects  map[string]image.Rectangle // the marked parts, in the window (tutorialObserve)
	router input.Router               // reads them

	scrollWant  int  // the offset the last scroll nudge asked for
	scrollStuck bool // the list went no further: the nudging is over

	tag                        int // the scrim's pointer area and the keys' focus
	nextBtn, backBtn, closeBtn widget.Clickable

	me       string         // the player's ID
	eng      *engine.Engine // the game scene's, a while in
	engReady *engine.Engine // and before its start
	preStart bool           // which of the two the step shows
	picker   map[string]*inviteChoice
	restore  []func() // puts back what the tour changes
}

func (a *App) tutorialUp() bool { return a.tut.step != 0 }

// tutorialScene is the scene that is set up, tutSceneLobby while the tour is closed.
func (a *App) tutorialScene() tutScene { return a.tut.scene }

// tutorialStep is the current step. The tour must be up.
func (a *App) tutorialStep() tutStep { return a.tut.steps[a.tut.step-1] }

// keep is a function that sets *p back to its value now.
func keep[T any](p *T) func() {
	v := *p
	return func() { *p = v }
}

// startTutorial opens the tour, from the lobby.
func (a *App) startTutorial() {
	lb := a.getLobby()
	if lb == nil || a.tutorialUp() {
		return
	}
	t := &a.tut
	t.steps, t.step = tutorialSteps(), 1
	t.at = time.Now()
	t.me = lb.PlayerID()
	t.picker = tutorialPicker()
	count := a.countEd.Text()
	t.restore = []func(){
		keep(&a.lobbyTab), keep(&a.lobbyMenuShown), keep(&a.lobbyPlayersShown), keep(&a.lobbyChatShown),
		keep(&a.hudShown), keep(&a.padShown), keep(&a.chatShown), keep(&a.oppShown), keep(&a.showMsgs.Value),
		keep(&a.lobbyMenuList.Position), keep(&a.hudList.Position),
		keep(&a.boardsEnum.Value), keep(&a.singleKindEnum.Value), keep(&a.lengthEnum.Value),
		keep(&a.rulesEnum.Value), keep(&a.createJoinEnum.Value),
		func() { a.countEd.SetText(count) },
	}
	a.invalidate()
}

func (a *App) endTutorial() {
	t := &a.tut
	if !a.tutorialUp() {
		return
	}
	a.tutorialSetScene(tutSceneLobby)
	for _, f := range t.restore {
		f()
	}
	t.step = 0
	t.eng, t.engReady, t.preStart = nil, nil, false
	t.picker, t.restore = nil, nil
	t.rects = nil
	a.invalidate()
}

// tutorialGo moves the tour to step n; past the last it closes.
func (a *App) tutorialGo(n int) {
	t := &a.tut
	if n > len(t.steps) {
		a.endTutorial()
		return
	}
	n = max(n, 1)
	if n == t.step {
		return
	}
	t.step = n
	t.scrollWant, t.scrollStuck = 0, false
	a.tutorialSetScene(t.steps[n-1].scene)
}

// tutorialSetScene takes the scene that is up down and sets up s.
func (a *App) tutorialSetScene(s tutScene) {
	t := &a.tut
	if s == t.scene {
		return
	}
	switch t.scene {
	case tutSceneWizard:
		a.createWizStep = 0
	case tutScenePicker:
		a.inviteSelfSel.Value = false
	case tutSceneGame:
		a.tutorialLeaveGame()
	}
	t.scene = s
	switch s {
	case tutSceneWizard:
		a.createWizStep = wizStepType
	case tutScenePicker:
		a.inviteSelfSel.Value = true
	case tutSceneGame:
		a.tutorialEnterGame()
	}
}

// tutorialEnterGame sets the game screen up as startGameScreen does, but leaves
// a.eng alone: nothing that acts on a live game can take the tour's for one.
// tutorialGameState does the rest.
func (a *App) tutorialEnterGame() {
	t := &a.tut
	if t.eng == nil {
		t.eng, t.engReady = tutorialEngine(t.me, true), tutorialEngine(t.me, false)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resetGame()
	a.gamePlayers = []lobby.PlayerSummary{{PlayerID: t.me, Name: tutSelfName, Ready: true}}
	a.msgLog = tutorialStreamMsgs()
}

// tutorialGameState puts the game scene before the game's start or a while in.
func (a *App) tutorialGameState(preStart bool) {
	t := &a.tut
	t.preStart = preStart
	status := string(config.GameStatusInProgress)
	if preStart {
		status = string(config.GameStatusCreated)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gameStatus == status {
		return
	}
	a.gameStatus = status
	a.myReady = !preStart
	a.readyPlayers = []lobby.PlayerSummary{{PlayerID: t.me, Name: tutSelfName, Ready: a.myReady}}
	a.score, a.level, a.rtt = 3400, 2, 23*time.Millisecond
	if preStart {
		a.score, a.level, a.rtt = 0, 0, 0
	}
}

// gameEngine is the engine the game scene stands on.
func (t *tutorial) gameEngine() *engine.Engine {
	if t.preStart {
		return t.engReady
	}
	return t.eng
}

func (a *App) tutorialLeaveGame() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resetGame()
	a.gamePlayers, a.readyPlayers = nil, nil
	a.myReady, a.msgShow = false, false
}

// tutorialUpdate takes the tour's input and sets its step up, before any screen is
// laid out.
func (a *App) tutorialUpdate(gtx C) {
	t := &a.tut
	if !a.tutorialUp() {
		return
	}
	if a.getScreen() != screenLobby || a.getLobby() == nil {
		a.endTutorial() // the lobby went away under the tour
		return
	}
	next, back, closeIt := false, false, false
	for t.nextBtn.Clicked(gtx) {
		next = true
	}
	for t.backBtn.Clicked(gtx) {
		back = true
	}
	for t.closeBtn.Clicked(gtx) {
		closeIt = true
	}
	for ke := range drain[key.Event](gtx,
		key.FocusFilter{Target: &t.tag},
		key.Filter{Focus: &t.tag, Name: key.NameEscape},
		key.Filter{Focus: &t.tag, Name: key.NameRightArrow},
		key.Filter{Focus: &t.tag, Name: key.NameReturn},
		key.Filter{Focus: &t.tag, Name: key.NameEnter},
		key.Filter{Focus: &t.tag, Name: key.NameSpace},
		key.Filter{Focus: &t.tag, Name: key.NameLeftArrow},
		key.Filter{Focus: &t.tag, Name: key.NameDeleteBackward},
		pointer.Filter{Target: &t.tag, Kinds: pointer.Press | pointer.Release | pointer.Scroll},
	) {
		if ke.State != key.Press {
			continue
		}
		switch ke.Name {
		case key.NameEscape:
			closeIt = true
		case key.NameRightArrow, key.NameReturn, key.NameEnter, key.NameSpace:
			next = true
		case key.NameLeftArrow, key.NameDeleteBackward:
			back = true
		}
	}
	switch {
	case closeIt:
		a.endTutorial()
		return
	case next:
		a.tutorialGo(t.step + 1)
		if !a.tutorialUp() {
			return
		}
	case back:
		a.tutorialGo(t.step - 1)
	}
	// The keys are the tour's while it is up. Asked for until it holds: the
	// focus filter above counts only from the frame after its first.
	if !gtx.Focused(&t.tag) {
		gtx.Execute(key.FocusCmd{Tag: &t.tag})
	}
	st := a.tutorialStep()
	st.prep(a)
	a.tutorialScroll(gtx, st)
}

// tutorialScroll moves the step's list a part of the way each frame until the
// target is in its viewport, or the list goes no further.
func (a *App) tutorialScroll(gtx C, st tutStep) {
	t := &a.tut
	if st.scroll == nil || t.scrollStuck {
		return
	}
	lst, viewport := st.scroll(a)
	if t.scrollWant != 0 && lst.Position.Offset != t.scrollWant {
		t.scrollStuck = true // the list clamped the last nudge
		return
	}
	vr, ok := t.rects[viewport]
	tr, has := a.tutorialTarget(st)
	if !ok || !has {
		return
	}
	margin := gtx.Dp(12)
	delta := 0
	switch {
	case tr.Dy() > vr.Dy()-2*margin:
		delta = tr.Min.Y - (vr.Min.Y + margin) // taller than the viewport: its top
	case tr.Max.Y > vr.Max.Y-margin:
		delta = tr.Max.Y - (vr.Max.Y - margin)
	case tr.Min.Y < vr.Min.Y+margin:
		delta = tr.Min.Y - (vr.Min.Y + margin)
	}
	if delta == 0 {
		t.scrollWant = 0
		return
	}
	step := max(gtx.Dp(28), abs(delta)/3)
	delta = min(max(delta, -step), step)
	lst.Position.BeforeEnd = true
	lst.Position.Offset += delta
	t.scrollWant = lst.Position.Offset
	animate(gtx)
}

// tutorialTargets is the step's parts on screen, those that overlap as one.
func (a *App) tutorialTargets(st tutStep) []image.Rectangle {
	var rs []image.Rectangle
	for _, id := range st.targets {
		if r, ok := a.tut.rects[id]; ok {
			rs = append(rs, r)
		}
	}
	return mergeRects(rs)
}

// tutorialTarget is the union of the step's parts, and whether any is on screen.
func (a *App) tutorialTarget(st tutStep) (image.Rectangle, bool) {
	return unionRects(a.tutorialTargets(st))
}

// mergeRects replaces overlapping rectangles by their union until none overlap.
func mergeRects(rs []image.Rectangle) []image.Rectangle {
	for i := range rs {
		for j := i + 1; j < len(rs); j++ {
			if rs[i].Overlaps(rs[j]) {
				rs[i] = rs[i].Union(rs[j])
				return mergeRects(slices.Delete(rs, j, j+1))
			}
		}
	}
	return rs
}

// unionRects is the rectangle covering rs, and whether there are any.
func unionRects(rs []image.Rectangle) (image.Rectangle, bool) {
	var u image.Rectangle
	for _, r := range rs {
		u = u.Union(r)
	}
	return u, len(rs) > 0
}

// tutorialObserve reads the marked parts' rectangles off a finished frame, by
// running its ops through a router of the tour's own and walking the semantic tree.
func (a *App) tutorialObserve(ops *op.Ops) {
	t := &a.tut
	if !a.tutorialUp() {
		return
	}
	t.router.Frame(ops)
	rects := map[string]image.Rectangle{}
	var walk func([]input.SemanticNode)
	walk = func(nodes []input.SemanticNode) {
		for _, n := range nodes {
			if id, ok := strings.CutPrefix(n.Desc.Label, tutLabelPrefix); ok && !n.Desc.Bounds.Empty() {
				rects[id] = rects[id].Union(n.Desc.Bounds)
			}
			walk(n.Children)
		}
	}
	walk(t.router.AppendSemantics(nil))
	t.rects = rects
}

// tutMark lays w out and labels its area with id. The label is on an empty clip
// under w, which so neither clips w's shadow nor covers its input.
func (a *App) tutMark(gtx C, id string, w layout.Widget) D {
	macro := op.Record(gtx.Ops)
	dims := w(gtx)
	call := macro.Stop()
	cl := clip.Rect{Max: dims.Size}.Push(gtx.Ops)
	semantic.LabelOp(tutLabelPrefix + id).Add(gtx.Ops)
	cl.Pop()
	call.Add(gtx.Ops)
	return dims
}

// tutMarked is tutMark as a widget.
func (a *App) tutMarked(id string, w layout.Widget) layout.Widget {
	return func(gtx C) D { return a.tutMark(gtx, id, w) }
}

// tutorialHistoryMark is the id on the actions of rec's history row, if it is the
// tour's.
func tutorialHistoryMark(rec config.ArchiveRecord) string {
	if rec.GameID == tutArchiveID {
		return tutHistoryActions
	}
	return ""
}

// tutorialOverlay is drawn over the screen: the picker if the scene is it, the
// scrim, which takes every press, with the target cut out, and the callout.
func (a *App) tutorialOverlay(gtx C) {
	t := &a.tut
	if !a.tutorialUp() {
		return
	}
	st := a.tutorialStep()
	gtx.Constraints.Min = gtx.Constraints.Max
	if st.scene == tutScenePicker {
		fillRect(gtx.Ops, image.Rectangle{Max: gtx.Constraints.Max}, withAlpha(colBg, 0.75))
		a.drawInvitePicker(gtx, a.tutorialPickerView())
	}
	pad := gtx.Dp(5)
	full := image.Rectangle{Max: gtx.Constraints.Max}
	var holes []image.Rectangle
	for _, r := range a.tutorialTargets(st) {
		if h := r.Inset(-pad).Intersect(full); !h.Empty() {
			holes = append(holes, h)
		}
	}
	holes = mergeRects(holes)
	pointerArea(gtx, &t.tag, func(gtx C) D {
		tutorialScrim(gtx.Ops, full, holes, withAlpha(colBg, 0.8))
		return D{Size: full.Max}
	})
	if len(holes) > 0 {
		phase := float64(gtx.Now.UnixNano()%int64(1200*time.Millisecond)) / float64(1200*time.Millisecond)
		mix := 0.5 + 0.5*math.Sin(2*math.Pi*phase)
		ring := lerpColor(colGold, colAccent, mix)
		for _, h := range holes {
			strokeRect(gtx.Ops, h, gtx.Dp(3), ring)
			strokeRect(gtx.Ops, h.Inset(-gtx.Dp(3)), gtx.Dp(2), withAlpha(ring, 0.4))
		}
		gtx.Execute(op.InvalidateCmd{At: gtx.Now.Add(40 * time.Millisecond)})
	} else if len(st.targets) > 0 {
		animate(gtx) // the last frame did not have the target yet
	}
	a.tutorialCallout(gtx, st, holes)
}

// tutorialScrim dims full but for the holes, which must not overlap: they are
// wound the other way, and the fill is by non-zero winding.
func tutorialScrim(ops *op.Ops, full image.Rectangle, holes []image.Rectangle, col colorN) {
	var p clip.Path
	p.Begin(ops)
	rect := func(r image.Rectangle, clockwise bool) {
		a := f32.Pt(float32(r.Min.X), float32(r.Min.Y))
		b := f32.Pt(float32(r.Max.X), float32(r.Min.Y))
		c := f32.Pt(float32(r.Max.X), float32(r.Max.Y))
		d := f32.Pt(float32(r.Min.X), float32(r.Max.Y))
		if !clockwise {
			b, d = d, b
		}
		p.MoveTo(a)
		p.LineTo(b)
		p.LineTo(c)
		p.LineTo(d)
		p.Close()
	}
	rect(full, true)
	for _, h := range holes {
		rect(h, false)
	}
	defer clip.Outline{Path: p.End()}.Op().Push(ops).Pop()
	paint.Fill(ops, col)
}

// tutorialCallout lays the step's box out where tutorialPlace has it: narrower if
// that fits it beside the lit parts, or as wide as the window, and so shorter, if
// that does.
func (a *App) tutorialCallout(gtx C, st tutStep, holes []image.Rectangle) {
	win := image.Rectangle{Max: gtx.Constraints.Max}
	gap := gtx.Dp(14)
	want, floor := modalW(gtx, 420), modalW(gtx, 300)
	w := want
	if target, has := unionRects(holes); has {
		if band := max(win.Max.X-target.Max.X, target.Min.X-win.Min.X) - 2*gap; band < want && band >= floor {
			w = band
		}
	}
	try := func(w int) (image.Point, op.CallOp, bool) {
		macro := op.Record(gtx.Ops)
		cgtx := gtx
		cgtx.Constraints = layout.Constraints{Max: image.Pt(w, gtx.Constraints.Max.Y)}
		dims := a.tutorialBox(cgtx, st)
		pos, clean := tutorialPlace(win, holes, dims.Size, gap)
		return pos, macro.Stop(), clean
	}
	pos, call, clean := try(w)
	if wide := win.Dx() - 2*gap; !clean && wide > w {
		if p, c, ok := try(wide); ok {
			pos, call = p, c
		}
	}
	defer op.Offset(pos).Push(gtx.Ops).Pop()
	call.Add(gtx.Ops)
}

// tutorialPlace is where a callout of size goes: beside the lit parts if it fits
// there, else along the bottom of the window, or the top if they are at the
// bottom; in the middle with nothing lit. clean reports that it covers none.
func tutorialPlace(win image.Rectangle, holes []image.Rectangle, size image.Point, gap int) (pos image.Point, clean bool) {
	inner := win.Inset(gap)
	clampX := func(x int) int { return min(max(x, inner.Min.X), max(inner.Min.X, inner.Max.X-size.X)) }
	clampY := func(y int) int { return min(max(y, inner.Min.Y), max(inner.Min.Y, inner.Max.Y-size.Y)) }
	target, has := unionRects(holes)
	if !has {
		return image.Pt(clampX((win.Dx()-size.X)/2), clampY((win.Dy()-size.Y)/2)), true
	}
	at := func(p image.Point) image.Rectangle { return image.Rectangle{Min: p, Max: p.Add(size)} }
	covers := func(p image.Point) bool { return slices.ContainsFunc(holes, at(p).Overlaps) }
	beside := func(r image.Rectangle) []image.Point {
		return []image.Point{
			{r.Max.X + gap, clampY(r.Min.Y)},
			{r.Min.X - gap - size.X, clampY(r.Min.Y)},
			{clampX(r.Min.X), r.Max.Y + gap},
			{clampX(r.Min.X), r.Min.Y - gap - size.Y},
		}
	}
	// Beside all of them together first, then beside any one.
	cands := beside(target)
	for _, h := range holes {
		cands = append(cands, beside(h)...)
	}
	for _, p := range cands {
		if at(p).In(inner) && !covers(p) {
			return p, true
		}
	}
	p := image.Pt(clampX((win.Dx()-size.X)/2), inner.Max.Y-size.Y)
	if covers(p) && target.Min.Y > win.Dy()/2 {
		p.Y = inner.Min.Y
	}
	p.Y = clampY(p.Y)
	return p, !covers(p)
}

// tutorialBox is the callout, at its own size.
func (a *App) tutorialBox(gtx C, st tutStep) D {
	t := &a.tut
	gtx.Constraints.Min = image.Point{}
	nextLabel := "Next"
	if t.step == len(t.steps) {
		nextLabel = "Finish"
	}
	return hardShadow(gtx, func(gtx C) D {
		return widget.Border{Color: colGold, Width: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
			return background(gtx, colBg, func(gtx C) D {
				return layout.UniformInset(unit.Dp(16)).Layout(gtx, func(gtx C) D {
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
								layout.Flexed(1, a.pixel(unit.Sp(8), "HOW TO PLAY", colMuted).Layout),
								layout.Rigid(a.pixel(unit.Sp(8), fmt.Sprintf("%d / %d", t.step, len(t.steps)), colMuted).Layout),
							)
						}),
						layout.Rigid(spacer(8)),
						layout.Rigid(a.pixel(unit.Sp(11), st.title, colGold).Layout),
						layout.Rigid(spacer(8)),
						layout.Rigid(a.body(st.body, colFg)),
						layout.Rigid(spacer(14)),
						layout.Rigid(func(gtx C) D {
							return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
								layout.Rigid(func(gtx C) D { return a.dangerButton(gtx, &t.closeBtn, "Close") }),
								layout.Flexed(1, func(gtx C) D {
									return layout.Center.Layout(gtx, func(gtx C) D {
										gtx.Constraints.Min = image.Point{}
										return a.pixelLabelFit(gtx, unit.Sp(7), "← →  ESC", colMuted)
									})
								}),
								layout.Rigid(func(gtx C) D {
									if t.step == 1 {
										return D{}
									}
									return layout.Inset{Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
										return a.secondaryButton(gtx, &t.backBtn, "Back")
									})
								}),
								layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, &t.nextBtn, nextLabel) }),
							)
						}),
					)
				})
			})
		})
	})
}

// tutorialLobby is the lobby's lists as the tour has them, the player as Player 1.
func (a *App) tutorialLobby() (games map[string]lobby.GameListing, players map[string]lobby.PlayerPresence, archives []config.ArchiveRecord, log []config.LogEntry) {
	at, me := a.tut.at, a.tut.me
	games = map[string]lobby.GameListing{
		"tour-open": {
			GameID: "tour-open", Mode: config.ModeCooperative, Status: config.GameStatusCreated, PlayerCount: 3,
			ExtraColumns: config.DefaultExtraColumns, NextCount: 6, Hold: true, CreatorID: "Player 2",
			Players:   []lobby.PlayerSummary{{PlayerID: "Player 2", Name: "Player 2"}, {PlayerID: "Player 3", Name: "Player 3", Ready: true}},
			CreatedAt: at.Add(-2 * time.Minute),
		},
		"tour-vs": {
			GameID: "tour-vs", Mode: config.ModeCompetitive, Status: config.GameStatusInProgress, PlayerCount: 2,
			NextCount: 6, Hold: true, GarbageHoles: 1, GuidelineGarbage: true, MaxAgents: 1, CreatorID: "Player 4",
			Players:   []lobby.PlayerSummary{{PlayerID: "Player 4", Name: "Player 4", Ready: true}, {PlayerID: "bot-mk1", Name: "bot-mk1", Ready: true, Agent: true}},
			CreatedAt: at.Add(-9 * time.Minute),
		},
		"tour-teams": {
			GameID: "tour-teams", Mode: config.ModeTeams, Status: config.GameStatusCreated, PlayerCount: 4, TeamCount: 2, TeamSize: 2,
			ExtraColumns: config.DefaultExtraColumns, NextCount: 6, Hold: true, GarbageHoles: 1, GuidelineGarbage: true,
			InviteOnly: true, CreatorID: "Player 5",
			Players:   []lobby.PlayerSummary{{PlayerID: "Player 5", Name: "Player 5", Team: 0}},
			CreatedAt: at.Add(-1 * time.Minute),
		},
	}
	players = map[string]lobby.PlayerPresence{
		me:         {PlayerID: me, Name: tutSelfName, Status: lobby.StatusInLobby},
		"Player 2": {PlayerID: "Player 2", Name: "Player 2", Status: lobby.StatusInLobby},
		"Player 3": {PlayerID: "Player 3", Name: "Player 3", Status: lobby.StatusInLobby},
		"Player 4": {PlayerID: "Player 4", Name: "Player 4", Status: lobby.StatusInGame, GameID: "tour-vs"},
		"Player 5": {PlayerID: "Player 5", Name: "Player 5", Status: lobby.StatusInLobby},
		"bot-mk1":  {PlayerID: "bot-mk1", Name: "bot-mk1", Status: lobby.StatusInGame, GameID: "tour-vs", Agent: true},
	}
	archives = []config.ArchiveRecord{
		{
			Version: config.ArchiveRecordVersion,
			GameID:  tutArchiveID, Mode: config.ModeCooperative, PlayerCount: 1,
			Players:   []config.PlayerResult{{PlayerID: tutSelfName, Score: 12400, Level: 5, Lines: 48}},
			StartedAt: at.Add(-40 * time.Minute), FinishedAt: at.Add(-34 * time.Minute),
			TotalScore: 12400, FinalLevel: 5, WinningTeam: -1,
		},
		{
			Version: config.ArchiveRecordVersion,
			GameID:  "tour-vs-done", Mode: config.ModeCompetitive, PlayerCount: 2,
			Players: []config.PlayerResult{
				{PlayerID: "Player 2", Score: 6100, Level: 3, Winner: true},
				{PlayerID: "Player 3", Score: 4300, Level: 2},
			},
			StartedAt: at.Add(-70 * time.Minute), FinishedAt: at.Add(-62 * time.Minute), WinningTeam: -1,
		},
		{
			Version: config.ArchiveRecordVersion,
			GameID:  "tour-teams-done", Mode: config.ModeTeams, PlayerCount: 4, TeamCount: 2, TeamSize: 2,
			Players: []config.PlayerResult{
				{PlayerID: "Player 2", Score: 4100, Level: 3, Team: 0, Winner: true},
				{PlayerID: "Player 3", Score: 4100, Level: 3, Team: 0, Winner: true},
				{PlayerID: "Player 4", Score: 3200, Level: 2, Team: 1},
				{PlayerID: "bot-mk1", Score: 2700, Level: 2, Team: 1, Agent: true},
			},
			StartedAt: at.Add(-3 * time.Hour), FinishedAt: at.Add(-3*time.Hour + 11*time.Minute),
			WinningTeam: 0, TeamScores: []int{8200, 5900}, TeamLevels: []int{4, 3},
		},
	}
	log = []config.LogEntry{
		{Kind: config.LogKindConnected, PlayerID: "Player 2", Name: "Player 2", Time: at.Add(-75 * time.Minute)},
		{Kind: config.LogKindConnected, PlayerID: "Player 3", Name: "Player 3", Time: at.Add(-74 * time.Minute)},
		{Kind: config.LogKindGameStarted, PlayerID: "Player 2", Name: "Player 2", GameID: "tour-vs-done", Mode: config.ModeCompetitive, PlayerCount: 2, Time: at.Add(-70 * time.Minute)},
		{Kind: config.LogKindConnected, PlayerID: "bot-mk1", Name: "bot-mk1", Agent: true, Time: at.Add(-30 * time.Minute)},
		{Kind: config.LogKindConnected, PlayerID: "Player 4", Name: "Player 4", Time: at.Add(-12 * time.Minute)},
		{Kind: config.LogKindGameCreated, PlayerID: "Player 4", Name: "Player 4", GameID: "tour-vs", Mode: config.ModeCompetitive, PlayerCount: 2, Time: at.Add(-10 * time.Minute)},
		{Kind: config.LogKindGameStarted, PlayerID: "Player 4", Name: "Player 4", GameID: "tour-vs", Mode: config.ModeCompetitive, PlayerCount: 2, Time: at.Add(-9 * time.Minute)},
		{Kind: config.LogKindGameCreated, PlayerID: "Player 2", Name: "Player 2", GameID: "tour-open", Mode: config.ModeCooperative, PlayerCount: 3, Time: at.Add(-2 * time.Minute)},
		{Kind: config.LogKindConnected, PlayerID: me, Name: tutSelfName, Time: at.Add(-time.Minute)},
	}
	return games, players, archives, log
}

// The lobby's HasReplay and IsTopRanked over the tour's history.
func tutorialHasReplay(id string) bool { return id == tutArchiveID }
func tutorialTopRanked(id string) bool { return id == tutArchiveID }

// tutorialPicker is the picker's roster: the others in the tour's lobby.
func tutorialPicker() map[string]*inviteChoice {
	picker := map[string]*inviteChoice{}
	for _, p := range []struct {
		id    string
		agent bool
	}{{"Player 2", false}, {"Player 3", false}, {"Player 5", false}, {"bot-mk1", true}} {
		picker[p.id] = &inviteChoice{playerID: p.id, name: p.id, agent: p.agent}
	}
	return picker
}

func (a *App) tutorialPickerView() pickerView {
	t := &a.tut
	g := lobby.GameListing{
		GameID: tutGameID, Mode: config.ModeCooperative, Status: config.GameStatusCreated, PlayerCount: 1,
		NextCount: 6, Hold: true, InviteOnly: true, CreatorID: t.me,
		Players:   []lobby.PlayerSummary{{PlayerID: t.me, Name: tutSelfName}},
		CreatedAt: t.at,
	}
	return pickerView{
		gameID: tutGameID, picker: t.picker, mode: config.ModeCooperative,
		pc: 1, g: g, selfName: tutSelfName,
	}
}

// tutorialEngine is the engine of the tour's game, before its start or a while in.
func tutorialEngine(me string, started bool) *engine.Engine {
	pf := game.NewPlayfieldWithHeight(config.StandardWidth, config.TotalRows)
	g := engine.OfflineGame{
		GameID: tutGameID, PlayerID: me, Mode: config.ModeCooperative,
		Board: pf, Rules: config.ModernRules(), Seed: 7,
	}
	if !started {
		return engine.Offline(g)
	}
	stack := []string{
		"..OO......",
		"..OOTTT...",
		"JJJ.TLSS..",
		"JSSLLSSII.",
		"ZZSLJJJII.",
		".ZZLJZZTL.",
		"IIIIZZTTL.",
		"TTTOOSSTL.",
		".TOOOOSSLL",
	}
	types := map[rune]game.PieceType{'I': game.PieceI, 'O': game.PieceO, 'T': game.PieceT, 'S': game.PieceS, 'Z': game.PieceZ, 'J': game.PieceJ, 'L': game.PieceL}
	top := config.TotalRows - len(stack)
	for i, line := range stack {
		for c, letter := range line {
			if pt, ok := types[letter]; ok {
				pf.Rows[top+i].Cells[c] = game.Cell{Occupied: true, PieceType: pt}
			}
		}
	}
	pf.SetActivePieceForPlayer(game.Piece{Type: game.PieceT, Row: config.VisibleRowStart + 2, Col: 3}, 0)
	held := game.PieceI
	g.Held = &held
	return engine.Offline(g)
}

// tutorialStreamMsgs is the NATS panel's traffic: two moves, a batch of cells each,
// and the meta between.
func tutorialStreamMsgs() []streamMsg {
	base := time.Now().Add(-2 * time.Second)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	cell := func(r, c int) string { return config.CoopCellSubject(tutGameID, r, c) }
	return []streamMsg{
		{ts: at(0), subject: cell(5, 4), payload: `{"a":true,"t":2,"r":0,"ar":5,"ac":3}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(1), subject: cell(6, 3), payload: `{"a":true,"t":2,"r":0,"ar":5,"ac":3}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(1), subject: cell(6, 4), payload: `{"a":true,"t":2,"r":0,"ar":5,"ac":3}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(1), subject: cell(6, 5), payload: `{"a":true,"t":2,"r":0,"ar":5,"ac":3}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(2), subject: cell(4, 4), payload: `{}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(2), subject: cell(5, 3), payload: `{}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(2), subject: cell(5, 5), payload: `{}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(310), subject: config.MetaSubject(tutGameID), payload: `{"status":"in_progress","level":2,"score":3400}`, group: 2},
		{ts: at(520), subject: cell(6, 4), payload: `{"a":true,"t":2,"r":0,"ar":6,"ac":3}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(521), subject: cell(7, 3), payload: `{"a":true,"t":2,"r":0,"ar":6,"ac":3}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(521), subject: cell(7, 4), payload: `{"a":true,"t":2,"r":0,"ar":6,"ac":3}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(521), subject: cell(7, 5), payload: `{"a":true,"t":2,"r":0,"ar":6,"ac":3}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(522), subject: cell(5, 4), payload: `{}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(522), subject: cell(6, 3), payload: `{}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(522), subject: cell(6, 5), payload: `{}`, batch: "b17e05aa62", group: 3, batched: true},
	}
}

func tutorialSteps() []tutStep {
	lobbyOn := func(tab string) func(*App) {
		return func(a *App) {
			a.lobbyTab = tab
			a.lobbyMenuShown, a.lobbyPlayersShown, a.lobbyChatShown = true, true, true
		}
	}
	wizard := func(step int) func(*App) {
		return func(a *App) {
			lobbyOn(lobbyTabGames)(a)
			a.createWizStep = step
			a.boardsEnum.Value, a.singleKindEnum.Value = "single", "coop"
			if a.countEd.Text() != "1" {
				a.countEd.SetText("1")
			}
			a.lengthEnum.Value = "topout"
			a.rulesEnum.Value = "modern"
			a.createJoinEnum.Value = "invite"
		}
	}
	picker := func(a *App) {
		lobbyOn(lobbyTabGames)(a)
		a.inviteSelfSel.Value = true
	}
	gameOn := func(preStart, msgs bool) func(*App) {
		return func(a *App) {
			a.hudShown, a.padShown, a.chatShown, a.oppShown = true, true, true, true
			a.showMsgs.Value = msgs
			a.tutorialGameState(preStart)
		}
	}
	menuScroll := func(a *App) (*widget.List, string) { return &a.lobbyMenuList, tutLobbyMenu }
	hudScroll := func(a *App) (*widget.List, string) { return &a.hudList, tutHUDColumn }
	lobbyStep := func(title, body string, targets ...string) tutStep {
		return tutStep{scene: tutSceneLobby, title: title, body: body, targets: targets, prep: lobbyOn(lobbyTabGames)}
	}
	gameStep := func(title, body string, targets ...string) tutStep {
		return tutStep{scene: tutSceneGame, title: title, body: body, targets: targets, prep: gameOn(false, false)}
	}
	readyStep := func(title, body string, targets ...string) tutStep {
		return tutStep{scene: tutSceneGame, title: title, body: body, targets: targets, prep: gameOn(true, false)}
	}
	hudStep := func(title, body string, targets ...string) tutStep {
		s := gameStep(title, body, targets...)
		s.scroll = hudScroll
		return s
	}
	return []tutStep{
		lobbyStep("WELCOME TO JETRIS",
			"This tour walks through the lobby, creating a game, and the game screen. "+
				"Next and Back move through it (or the ← → keys); Close, or Esc, leaves it at any point."),
		lobbyStep("THE MENU BUTTON",
			"The ☰ button shows and hides the menu column: your name and the server you are on, the voice chat, and the controls legend. "+
				"It is a switch — the button that shows a column is the only thing that hides it — and it remembers your choice from one session to the next.",
			tutLobbyMenuBtn, tutLobbyMenu),
		lobbyStep("VOICE CHAT",
			"The mic button is the voice switch: the slash through the microphone means you are muted, which is how every visit to a server starts. Tap it to open your microphone to everyone in the lobby — in a game, to your team or to the whole table. "+
				"Muted, open, or lit green while your voice is going out: the button shows which. The switch follows you into the games you join and back.",
			tutLobbyMic),
		{scene: tutSceneLobby, title: "GATE AND PLAY VOICE", targets: []string{tutVoice}, prep: lobbyOn(lobbyTabGames), scroll: menuScroll,
			body: "The VOICE section holds the rest. GATE is how much louder than the room you must be before anything is sent: OPEN at 0 sends whenever the mic is on, a higher setting keeps the keyboard's clatter to yourself, and the meter shows your level against it. " +
				"Play voice is whether you hear the others — off, you still see who is talking, by the speaker mark beside their name."},
		lobbyStep("PLAYERS",
			"Everyone on this server who is in the lobby, in a game, or spectating — the agents (the bots) marked as such. The button shows and hides the column; on a narrow screen the players become a strip above the chat instead.",
			tutLobbyPlayersBtn, tutLobbyPlayers),
		lobbyStep("CHAT",
			"The lobby's chat strip. Type a line and press Enter, or Send: everyone in the lobby reads it, and the players in a game see it prefixed @lobby. The dot on the button marks unread messages while the strip is put away.",
			tutLobbyChatBtn, tutLobbyChat),
		lobbyStep("GAMES",
			"The games on offer right now, newest first: each row names the mode, the seats filled, the board's width and the rules. "+
				"Join takes a seat (one button per team in a teams game), Spectate watches a running or full game, and an invite-only game offers Join only to the players invited to it.",
			tutLobbyTabGames),
		{scene: tutSceneLobby, title: "GAME HISTORY", targets: []string{tutLobbyTabHistory}, prep: lobbyOn(lobbyTabHistory),
			body: "Every game finished on this server: its score, time, mode and players, the winner first. Sort the table by score or by date, and filter it by crew — players only, agents and players, or agents only. TOP 10 marks a game in its bucket's all-time top ten."},
		{scene: tutSceneLobby, title: "VIEW BOARD AND REPLAY", targets: []string{tutHistoryActions}, prep: lobbyOn(lobbyTabHistory),
			body: "View board opens a finished game's final playfields and its chat. Replay plays the whole game back from its stream, with a tape deck: play and pause, the speed, and a bar to scrub through it. The top games keep their replay; the rest keep their final board."},
		{scene: tutSceneLobby, title: "SERVER LOG", targets: []string{tutLobbyTabLog}, prep: lobbyOn(lobbyTabLog),
			body: "The journal every client writes to: who connected, disconnected or came back, and which games were created and started — newest first."},
		{scene: tutSceneLobby, title: "KEYS AND TOUCH", targets: []string{tutControls}, prep: lobbyOn(lobbyTabGames), scroll: menuScroll,
			body: "How the piece is played. Keys: ← → (or A D) move it, ↓ (S) soft-drops, ↑ (or W) rotates it clockwise, X or Ctrl counter-clockwise, Z turns it half way round, Space hard-drops, C or Shift holds, and Tab moves the keys between the board and the chat. " +
				"Those are the defaults: click a line of the KEYS legend to swap any of its keys for another — one no other move has — and the game keeps your keys from then on. " +
				"Touch: swipe left or right to move, tap the left or right half of the board to rotate, tap with two fingers to turn it half way round, drag down to soft-drop, flick down to hard-drop, swipe up to hold. The gestures cannot be changed."},
		lobbyStep("CREATE A NEW GAME",
			"This button opens the wizard that sets a game up, one choice at a time. Let's create one: a co-op game for a crew of one, on modern rules, by invitation.",
			tutCreateBtn),
		{scene: tutSceneWizard, title: "GAME TYPE", targets: []string{tutWizard}, prep: wizard(wizStepType),
			body: "A single playfield: everyone plays one shared board — co-op, all scoring together, or competitive, each player scored on their own with the top score winning. Multiple playfields: a team on each, every team scoring together, every line a team clears sending garbage to the others, the last playfield standing winning; one player per playfield is a board each. " +
				"Players is the seat count — per playfield, when there are several. One seat on a single playfield is a solo run for the high score, which is the game this tour creates."},
		{scene: tutSceneWizard, title: "GAME RULES", targets: []string{tutWizard}, prep: wizard(wizStepRules),
			body: "The game length: until someone tops out, or until a playfield has cleared a number of lines — forty, the classic sprint, unless you say otherwise. Then the rules. Modern sets every one to its modern setting: six pieces shown in the NEXT well, the ghost that marks where a hard drop lands, and the hold queue. " +
				"Custom lets you set each one yourself — how much wider and taller a shared board grows per player, the bag the pieces are dealt from: the 7-bag, a double bag of fourteen, or no bag at all — whether the hidden rows above the playfield show through smoked glass, and, with several playfields, how many holes a garbage row has, whether the rows of one attack line them up, and whether attacks follow the modern attack table: a single sends nothing, a double one row, a triple two, a quad four."},
		{scene: tutSceneWizard, title: "PLAYERS", targets: []string{tutWizard}, prep: wizard(wizStepPlayers),
			body: "Invite only: you choose the players, and only they can take a seat; the game starts once every seat is filled and ready. Open: anyone in the lobby can take a free seat, and players can enter and leave at any time, while the game runs too — it starts as soon as every playfield has a ready player; whether agents may join, and how many, is decided right here. Choose players… creates the game and opens the invitation picker."},
		{scene: tutScenePicker, title: "INVITE PLAYERS", targets: []string{tutPickerSelf}, prep: picker,
			body: "The picker lists everyone in the lobby. The first row is you: Play takes a seat for yourself — ticked here, since you are playing this one; unticked, you host the game and spectate it. With one seat and you in it, the game is full."},
		{scene: tutScenePicker, title: "INVITING THE OTHERS", targets: []string{tutPickerOthers}, prep: picker,
			body: "Ticking a name sends the invitation on the spot, and unticking retracts it; each row says where it stands — invited and waiting, declined, or joined — and the tally at the top counts the seats. " +
				"The game starts on its own once every seat is filled and every player has tapped READY, so a one-seat game starts as soon as you do. Next: the game screen."},
		readyStep("THE MENU BUTTON",
			"Every seat filled, the game screen opens: an empty board, and a bar with the lobby's buttons. ☰ shows and hides the menu column: the players, the stats, and every setting the rest of this tour goes through. Nothing in it stops play — once the game is on, the piece keeps falling while the menu is open.",
			tutGameBarMenu),
		readyStep("VOICE",
			"The mic button is the same switch as in the lobby, on the game's own room: your team's in a teams game — the VOICE section can widen it to everyone — and the whole table otherwise. It comes in as you left it in the lobby; the lobby's room is not heard from here.",
			tutGameBarMic),
		readyStep("THE PAD SWITCH",
			"Shows and hides the on-screen pad. In a competitive or teams game a boards button stands beside it, for the opponents' playfields down the side of yours.",
			tutGameBarPad),
		readyStep("GAME CHAT",
			"Shows and hides the chat strip: this game's players and spectators, with the lobby's messages folded in and marked @lobby. Click into it, or press Tab, to type; click the board, or press Esc or Tab, to play on. A line that starts with @lobby answers the lobby.",
			tutGameBarChat, tutGameChat),
		readyStep("TAP WHEN READY",
			"Over the board, until the start, this button — and the menu column lists who has tapped it. Tap it when you are ready, and again to take it back. "+
				"Once the last player has, the game counts down 3, 2, 1, GO! over the board and the first piece falls. In a one-seat game that last player is you.",
			tutGameReady),
		gameStep("THE PLAYFIELD",
			"Your board, a while in. In co-op every teammate's piece is on it at once, each in its own color, and no two can ever overlap: players steer around each other. The white frame says the keys are driving the piece, and the faint copy under it is the ghost: where a hard drop would land it.",
			tutGameBoard),
		gameStep("HOLD AND NEXT",
			"NEXT shows the pieces to come, in order. HOLD sets the falling piece aside — C, Shift, a swipe up, or a tap on the box — and brings it back later, once per piece: the box dims until the next piece spawns.",
			tutGameHold, tutGameNext),
		gameStep("THE MOVE BUFFER",
			"Every move is a transaction on the game's stream, and the moves you make while one is in flight queue up here. On a far-away server the strip fills; each color is one batch that goes out together. The bar's readout shows the round trip.",
			tutGameStrip),
		gameStep("THE ON-SCREEN PAD",
			"The whole keyboard scheme as buttons: the D-pad moves (its ▲ rotates clockwise), the face buttons rotate either way or half round, DROP hard-drops and HOLD holds. On a touch screen it grows to thumb size — and the swipes work on the playfield with or without it.",
			tutGamePad, tutGamePadFace),
		gameStep("BACK TO LOBBY",
			"On its own line under the bar, wherever the menu is: leaves the game screen. In the middle of a game you are asked to confirm — the seat is kept, the board plays on, and the lobby's row offers Rejoin. Once a game is over, the lobby's history has its result.",
			tutGameBack),
		hudStep("PLAYERS AND STATS",
			"The menu column opens with the roster in its board colors, then SCORE and LEVEL — one shared pair in co-op, one per team in teams — and Batch RTT: the round trip from publishing a move to seeing it come back from the server, colored as it grows. "+
				"LINK LOST shows here if the connection drops; the moves you make meanwhile land once it is back.",
			tutHUDStats),
		hudStep("MOVE PUBLISHING",
			"Two ways to play the round trip. Pessimistic sync ☹ shows a move only once the server has committed it and sent it back. Optimistic async ☺, the default, draws the piece where you steer it at once and pipelines the publishing; a lost race snaps it back and replays the moves behind it. Flip between them to feel what each costs.",
			tutHUDLab),
		hudStep("HANDLING: DAS",
			"DAS — Delayed Auto Shift: how long you hold ← or → before the piece starts sliding on its own, in milliseconds. Lower starts the slide sooner.",
			tutHUDDAS),
		hudStep("ARR",
			"ARR — Auto Repeat Rate: once the slide has started, the time between one step and the next. At 0 ms the piece goes straight to the wall.",
			tutHUDARR),
		hudStep("SDF",
			"SDF — Soft Drop Factor: how many times faster than gravity the piece falls while ↓ is held. MAX takes it to the floor at once, without locking it.",
			tutHUDSDF),
		hudStep("GUARD",
			"The accidental-drop guard: after a piece locks on its own, hard drop is refused for this long, so a Space meant for the last piece does not drop the next one. OFF at 0.",
			tutHUDGuard),
		hudStep("SHOW NATS MESSAGES",
			"Ticked, a panel opens along the bottom of the screen with the raw stream traffic: every cell written, as it happens. Let's turn it on.",
			tutHUDMsgs),
		{scene: tutSceneGame, title: "THE NATS MESSAGES", targets: []string{tutNatsPanel}, prep: gameOn(false, true),
			body: "Each line is one message on the game's stream: its time, its subject and its JSON payload. The rows of one color are one atomic batch — a move, published and committed as a whole. This is the blackboard everyone plays on. Drag the bar over the panel to resize it."},
		gameStep("THAT'S THE TOUR",
			"Create a game, invite a friend or an agent, and play. The lobby's menu column keeps the controls legend, and every setting you saw is one tap away. Have fun!"),
	}
}
