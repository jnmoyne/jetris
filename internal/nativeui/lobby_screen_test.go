package nativeui

// The lobby screen: the bar's switches, the panel's tabs, and the shapes they
// put the screen in.

import (
	"context"
	"fmt"
	"image"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"

	"jetris/internal/config"
	"jetris/internal/lobby"
	"jetris/internal/voice"
)

// lobbyRig drives the lobby through a real Gio router, so taps hit what the
// screen draws.
type lobbyRig struct {
	a  *App
	r  *input.Router
	sz image.Point
}

func newLobbyRig(t *testing.T, sz image.Point, dev deviceKind) *lobbyRig {
	t.Helper()
	a := newTestApp()
	a.touchUI = dev != deviceDesktop
	a.deviceHint, a.deviceHinted = dev, true
	a.lobby = lobby.New(nil, nil, "tester", "tester")
	a.screen = screenLobby
	a.connName, a.connURL = "Jetris EU central", "wss://eu-central.jetris.example:443"
	g := &lobbyRig{a: a, r: new(input.Router), sz: sz}
	g.frame()
	return g
}

// frame lays the lobby out through the router and commits it, the way the
// window loop does.
func (g *lobbyRig) frame() {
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

// tap queues a touch press and release at a window position and runs the
// frames that dispatch it.
func (g *lobbyRig) tap(x, y float32) {
	touch(g.r, pointer.Press, 1, x, y, 0)
	touch(g.r, pointer.Release, 1, x, y, 60*time.Millisecond)
	g.frame()
	g.frame()
}

// barY is the middle of the lobby bar, measured because the banner above it
// differs by device. The bar's x positions are the game bar's (barMenuX and
// friends, gamescreen_test.go).
func (g *lobbyRig) barY() float32 {
	var ops op.Ops
	gtx := layout.Context{
		Ops:         &ops,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Constraints{Max: g.sz},
	}
	return float32(g.a.lobbyBanner(gtx).Size.Y) + barCenterY()
}

func lobbyPlayersBtnX(w int) float32 { return barPadX(w) }

// A desktop lobby opens with the players and the chat up and the menu away, and
// each bar button flips its own panel only.
func TestLobbyBarSwitches(t *testing.T) {
	const w, h = 1280, 820
	g := newLobbyRig(t, image.Pt(w, h), deviceDesktop)
	if g.a.form.compact {
		t.Fatalf("a %dx%d desktop window came out compact: %+v", w, h, g.a.form)
	}
	if g.a.lobbyMenuVisible() || !g.a.lobbyPlayersVisible() || !g.a.lobbyChatVisible() {
		t.Fatalf("the lobby did not open with the menu away and the rest up: menu=%v players=%v chat=%v",
			g.a.lobbyMenuVisible(), g.a.lobbyPlayersVisible(), g.a.lobbyChatVisible())
	}
	y := g.barY()
	g.tap(barMenuX(), y)
	if !g.a.lobbyMenuVisible() {
		t.Fatal("the menu button did not bring the menu up")
	}
	for _, c := range []struct {
		name string
		x    float32
		on   func() bool
		off  []func() bool
	}{
		{"menu", barMenuX(), g.a.lobbyMenuVisible, []func() bool{g.a.lobbyPlayersVisible, g.a.lobbyChatVisible}},
		{"players", lobbyPlayersBtnX(w), g.a.lobbyPlayersVisible, []func() bool{g.a.lobbyMenuVisible, g.a.lobbyChatVisible}},
		{"chat", barChatX(w), g.a.lobbyChatVisible, []func() bool{g.a.lobbyMenuVisible, g.a.lobbyPlayersVisible}},
	} {
		g.tap(c.x, y)
		if c.on() {
			t.Errorf("the %s button did not hide the %s", c.name, c.name)
		}
		for i, other := range c.off {
			if !other() {
				t.Errorf("hiding the %s put switch %d away with it", c.name, i)
			}
		}
		g.tap(c.x, y)
		if !c.on() {
			t.Errorf("the %s button did not bring the %s back", c.name, c.name)
		}
	}
}

// A phone's lobby opens with the same switches on. The menu is drawn over the
// panel, and its button still works.
func TestLobbyCompactOpensWhole(t *testing.T) {
	const w, h = 390, 844
	g := newLobbyRig(t, image.Pt(w, h), devicePhone)
	if !g.a.form.compact {
		t.Fatalf("a %dx%d phone did not get the compact form: %+v", w, h, g.a.form)
	}
	if g.a.lobbyMenuVisible() || !g.a.lobbyPlayersVisible() || !g.a.lobbyChatVisible() {
		t.Errorf("a phone's lobby opened with the menu up or a column away: menu=%v players=%v chat=%v",
			g.a.lobbyMenuVisible(), g.a.lobbyPlayersVisible(), g.a.lobbyChatVisible())
	}
	if g.a.lobbyMenuBeside(looseCtx(w, h)) {
		t.Errorf("a %d dp screen claims room for the menu column beside the panel", w)
	}
	y := g.barY()
	g.tap(barMenuX(), y)
	if !g.a.lobbyMenuVisible() {
		t.Error("the menu button did not open the menu on a phone")
	}
	g.tap(barMenuX(), y)
	if g.a.lobbyMenuVisible() {
		t.Error("the menu button did not close the menu on a phone")
	}
}

// A press on the bar while the wizard is up does nothing, then or after the
// wizard closes.
func TestLobbySwitchesUnderAModal(t *testing.T) {
	const w, h = 1280, 820
	g := newLobbyRig(t, image.Pt(w, h), deviceDesktop)
	y := g.barY()
	g.a.lobbyMenuShown = true
	g.a.createWizStep = wizStepType
	g.frame()
	g.tap(barMenuX(), y)
	if !g.a.lobbyMenuVisible() {
		t.Error("a press on the bar under the wizard hid the menu column")
	}
	g.a.createWizStep = 0
	g.frame()
	g.frame()
	if !g.a.lobbyMenuVisible() {
		t.Error("the press spent under the wizard arrived again once it closed")
	}
}

func TestLobbyTabs(t *testing.T) {
	g := newLobbyRig(t, image.Pt(1280, 820), deviceDesktop)
	if g.a.lobbyTab != lobbyTabGames {
		t.Fatalf("the lobby opened on tab %q, want %q", g.a.lobbyTab, lobbyTabGames)
	}
	g.a.lobbyTabBtns[1].Click()
	g.frame()
	if g.a.lobbyTab != lobbyTabHistory {
		t.Errorf("the history chip left the panel on %q", g.a.lobbyTab)
	}
	g.frame()
	g.a.lobbyTabBtns[0].Click()
	g.frame()
	if g.a.lobbyTab != lobbyTabGames {
		t.Errorf("the games chip left the panel on %q", g.a.lobbyTab)
	}
}

// The panel, on both tabs, full and empty, at the widths the columns leave it.
func TestLobbyPanelShapes(t *testing.T) {
	a := newTestApp()
	a.lobby = lobby.New(nil, nil, "tester", "tester")
	games, archives := sampleLobbyGames(), sampleLobbyArchives()
	abandoned := map[string]bool{"gone-game-9999": true}
	for _, sz := range []image.Point{{X: 620, Y: 700}, {X: 1256, Y: 700}, {X: 366, Y: 760}} {
		for _, tab := range []string{lobbyTabGames, lobbyTabHistory} {
			for _, empty := range []bool{false, true} {
				a.lobbyTab = tab
				gs, ar := games, archives
				if empty {
					gs, ar = nil, nil
				}
				gtx := testCtx(sz.X, sz.Y)
				d := a.lobbyPanel(gtx, gs, abandoned, ar, nil)
				if d.Size.X == 0 || d.Size.Y == 0 {
					t.Fatalf("panel %v tab %q empty=%v drew nothing", sz, tab, empty)
				}
			}
		}
	}
}

// The whole screen in each of the eight states of its switches, on a desktop
// and a phone.
func TestLobbyScreenShapes(t *testing.T) {
	for _, sz := range []image.Point{{X: 1280, Y: 820}, {X: 390, Y: 844}} {
		for _, switches := range [][3]bool{
			{false, false, false}, {true, false, false}, {false, true, false}, {false, false, true},
			{true, true, false}, {true, false, true}, {false, true, true}, {true, true, true},
		} {
			a := newTestApp()
			a.lobby = lobby.New(nil, nil, "tester", "tester")
			a.screen = screenLobby
			a.connName, a.connURL = "your embedded server", "nats://192.168.1.23:4222"
			a.usingEmbedded, a.embAddr = true, "192.168.1.23:4222"
			a.chatLog = []lobby.ChatMessage{{Name: "alice", Text: "ready when you are"}}
			a.lobbyMenuShown, a.lobbyPlayersShown, a.lobbyChatShown = switches[0], switches[1], switches[2]
			var ops op.Ops
			gtx := layout.Context{
				Ops:         &ops,
				Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
				Constraints: layout.Exact(sz),
			}
			if d := a.layout(gtx); d.Size.X == 0 || d.Size.Y == 0 {
				t.Fatalf("lobby %v switches %v drew nothing", sz, switches)
			}
		}
	}
}

// sampleLobbyGames and sampleLobbyArchives also feed the panel snapshots
// (screens_snapshot_test.go).
func sampleLobbyGames() []lobby.GameListing {
	now := time.Now()
	return []lobby.GameListing{
		{GameID: "open-game-abcdef", Mode: config.ModeCompetitive, Status: config.GameStatusCreated,
			PlayerCount: 3, MaxAgents: 1, NextCount: 1, Hold: true, CreatedAt: now,
			Players: []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Ready: true}, {PlayerID: "hal", Name: "hal", Agent: true}}},
		{GameID: "running-game-1234", Mode: config.ModeTeams, Status: config.GameStatusInProgress,
			PlayerCount: 4, TeamSize: 2, CreatedAt: now.Add(-time.Minute),
			Players: []lobby.PlayerSummary{{PlayerID: "bob", Name: "bob"}, {PlayerID: "carol", Name: "carol", Team: 1}}},
		{GameID: "gone-game-9999", Mode: config.ModeCooperative, Status: config.GameStatusCreated,
			PlayerCount: 2, CreatedAt: now.Add(-time.Hour)},
	}
}

func sampleLobbyArchives() []config.ArchiveRecord {
	now := time.Now()
	return []config.ArchiveRecord{
		{GameID: "done-1", Mode: config.ModeCompetitive, StartedAt: now.Add(-time.Hour), FinishedAt: now.Add(-50 * time.Minute),
			Players: []config.PlayerResult{{PlayerID: "alice", Score: 4200, Level: 5, Winner: true}, {PlayerID: "bob", Score: 900, Level: 2}}},
		{GameID: "done-2", Mode: config.ModeTeams, TeamSize: 1, WinningTeam: 0,
			StartedAt: now.Add(-2 * time.Hour), FinishedAt: now.Add(-100 * time.Minute),
			TeamScores: []int{700, 300}, TeamLevels: []int{3, 2},
			Players: []config.PlayerResult{{PlayerID: "carol"}, {PlayerID: "bot", Agent: true, Team: 1}}},
	}
}

// The history tab at a phone's width. A Gio Flex without enough room does not
// complain: a rigid child prints its text a letter per line, and a checkbox
// breaks its label into syllables.

// Under histRowW the rows fold onto two lines, and the header drops its PLAYERS
// column.
func TestHistoryTableFoldsOnANarrowPanel(t *testing.T) {
	a := newTestApp()
	rec := sampleLobbyArchives()[0]
	var view, replay widget.Clickable
	wide, narrow := looseCtx(900, 500), looseCtx(340, 500)
	if histStacked(wide) {
		t.Error("a 900 dp panel folded the table")
	}
	if !histStacked(narrow) {
		t.Error("a 340 dp panel ran the table on one line")
	}
	oneLine := a.archiveHistoryCells(wide, rec, &view, &replay, false, false)
	folded := a.archiveHistoryCells(narrow, rec, &view, &replay, false, false)
	if folded.Size.X > 340 {
		t.Errorf("the folded row is %d dp wide in a 340 dp panel", folded.Size.X)
	}
	if folded.Size.Y <= oneLine.Size.Y {
		t.Errorf("the folded row is %d dp tall and the one-line row %d: it did not fold",
			folded.Size.Y, oneLine.Size.Y)
	}
	// The roster and the actions both got room on the second line.
	if min := 3 * a.body("x", colFg)(looseCtx(340, 500)).Size.Y; folded.Size.Y < min {
		t.Errorf("the folded row is only %d dp tall, under the %d dp its two lines need", folded.Size.Y, min)
	}
	if a.archiveHistoryHeader(narrow).Size.X > 340 {
		t.Error("the folded header overflows the panel")
	}
}

// The sort order and the filters share a line where they fit, else take two,
// else a line per filter. Four stacked filters are shorter than four squeezed
// onto one line, so height tells them apart.
func TestHistoryControlsStackWhenTheyMust(t *testing.T) {
	a := newTestApp()
	box := a.checkBox(&a.histHumansCb, "Players only")(looseCtx(400, 200)).Size.Y
	stacked := layout.Flex{Axis: layout.Vertical}.Layout(looseCtx(340, 400),
		layout.Rigid(a.checkBox(&a.histHumansCb, "Players only")),
		layout.Rigid(a.checkBox(&a.histMixedCb, "Agents and players")),
		layout.Rigid(a.checkBox(&a.histAgentsOnlyCb, "Agents only")),
		layout.Rigid(a.checkBox(&a.histPinnedCb, "Pinned only")),
	).Size.Y
	if wide := a.historyControls(looseCtx(1200, 200)); wide.Size.Y > box {
		t.Errorf("the controls took %d dp at 1200 dp wide, past the one line (%d dp) they fit on", wide.Size.Y, box)
	}
	narrow := a.historyControls(looseCtx(340, 400))
	if narrow.Size.Y < stacked {
		t.Errorf("the controls took %d dp at 340 dp wide, under the %d dp the stacked filters need: they are still on one line",
			narrow.Size.Y, stacked)
	}
	if limit := box + 8 + stacked; narrow.Size.Y > limit {
		t.Errorf("the controls took %d dp at 340 dp wide, past the %d dp of a sort line over stacked filters: a label wrapped",
			narrow.Size.Y, limit)
	}
	if narrow.Size.X > 340 {
		t.Errorf("the controls are %d dp wide in a 340 dp panel", narrow.Size.X)
	}
}

// The standings stack where they do not fit on one line.
func TestTeamStandingsLineWraps(t *testing.T) {
	a := newTestApp()
	recs := []config.ArchiveRecord{}
	for i := 0; i < 8; i++ {
		recs = append(recs, config.ArchiveRecord{
			GameID: "t", Mode: config.ModeTeams, WinningTeam: i % 2,
			TeamScores: []int{2818, 1218}, TeamLevels: []int{4, 3},
		})
	}
	wide := a.teamStandingsLine(looseCtx(1200, 200), recs)
	narrow := a.teamStandingsLine(looseCtx(340, 400), recs)
	if wide.Size.Y == 0 || narrow.Size.Y == 0 {
		t.Fatal("the standings line drew nothing over eight teams games")
	}
	if narrow.Size.Y <= wide.Size.Y {
		t.Errorf("the standings line is %d dp tall at 340 dp and %d at 1200: it did not stack",
			narrow.Size.Y, wide.Size.Y)
	}
	// Three short lines, not one word printed downwards.
	if limit := 5 * wide.Size.Y; narrow.Size.Y > limit {
		t.Errorf("the standings line is %d dp tall at 340 dp, past the %d dp its three lines need — it is printing sideways",
			narrow.Size.Y, limit)
	}
	if narrow.Size.X > 340 {
		t.Errorf("the standings line is %d dp wide in a 340 dp panel", narrow.Size.X)
	}
}

// On a phone the version plate shares its row with the banner, so it is short.
func TestCompactVersionPlate(t *testing.T) {
	old := version
	version = "0.11.1-13-gf206014-dirty"
	t.Cleanup(func() { version = old })
	if got, want := versionLabelShort(""), "VER 0.11.1"; got != want {
		t.Errorf("versionLabelShort() = %q, want %q", got, want)
	}
	if got, want := versionLabelShort("v0.14.0"), "NEW 0.14.0"; got != want {
		t.Errorf("versionLabelShort(update) = %q, want %q", got, want)
	}
	if full := versionLabel("v0.14.0"); len(full) <= len(versionLabelShort("v0.14.0")) {
		t.Errorf("the full plate %q is no longer than the short one", full)
	}
}

// presence is n lobby players, most of them agents with long names.
func presence(n int) []lobby.PlayerPresence {
	base := []lobby.PlayerPresence{
		{PlayerID: "JNM", Name: "JNM"},
		{PlayerID: "Joe", Name: "Joe"},
		{PlayerID: "Testing123", Name: "Testing123", Status: lobby.StatusInGame},
		{PlayerID: "golang-mk1-65f7-medium", Name: "golang-mk1-65f7-medium", Agent: true},
		{PlayerID: "golang-mk1-a4a3-easy", Name: "golang-mk1-a4a3-easy", Agent: true},
		{PlayerID: "golang-mk1-e959-hard", Name: "golang-mk1-e959-hard", Agent: true},
	}
	out := make([]lobby.PlayerPresence, 0, n)
	for i := 0; i < n; i++ {
		p := base[i%len(base)]
		if i >= len(base) {
			p.Name = fmt.Sprintf("%s-%d", p.Name, i)
			p.PlayerID = p.Name
		}
		out = append(out, p)
	}
	return out
}

// The strip packs the players onto lines, more per line the wider it is, and
// stops growing at lobbyPlayersStripRows.
func TestPlayersStripWrapsAndCaps(t *testing.T) {
	a := newTestApp()
	wide := len(a.lobbyPlayersFlow(looseCtx(820, 300), presence(6), voice.Snapshot{Muted: true}))
	narrow := len(a.lobbyPlayersFlow(looseCtx(340, 300), presence(6), voice.Snapshot{Muted: true}))
	if wide >= 6 {
		t.Errorf("six players took %d lines in 820 dp: they are not being packed", wide)
	}
	if narrow <= wide {
		t.Errorf("six players took %d lines in 340 dp and %d in 820: the packing ignores the width", narrow, wide)
	}
	if wide < 1 || narrow < 1 {
		t.Fatalf("the flow produced no lines: %d wide, %d narrow", wide, narrow)
	}
	// Past the cap the height is three lines, however many players.
	h12 := a.lobbyPlayersStrip(looseCtx(390, 600), presence(12), voice.Snapshot{Muted: true}).Size.Y
	h30 := a.lobbyPlayersStrip(looseCtx(390, 600), presence(30), voice.Snapshot{Muted: true}).Size.Y
	if h12 != h30 {
		t.Errorf("the strip is %d dp tall with 12 players and %d with 30: it grows with the lobby", h12, h30)
	}
	one := a.lobbyPlayersStrip(looseCtx(390, 600), presence(1), voice.Snapshot{Muted: true}).Size.Y
	if h30 > lobbyPlayersStripRows*one {
		t.Errorf("the strip is %d dp tall with 30 players, past the %d dp of its %d lines",
			h30, lobbyPlayersStripRows*one, lobbyPlayersStripRows)
	}
}

// A named game's row shows the name whole.
func TestShortIDKeepsNames(t *testing.T) {
	if got := shortID("Friday-night"); got != "Friday-night" {
		t.Errorf("shortID(name) = %q, want it whole", got)
	}
	if got := shortID("550e8400-e29b-41d4-a716-446655440000"); got != "550e8400" {
		t.Errorf("shortID(uuid) = %q, want 550e8400", got)
	}
}

// buttonAt is the middle of the button labelled text in the last frame.
func (g *lobbyRig) buttonAt(t *testing.T, text string) (x, y float32) {
	t.Helper()
	for _, n := range g.r.AppendSemantics(nil) {
		for _, label := range n.Children {
			if label.Desc.Label == text {
				c := n.Desc.Bounds.Min.Add(n.Desc.Bounds.Max).Div(2)
				return float32(c.X), float32(c.Y)
			}
		}
	}
	t.Fatalf("no %q button on screen", text)
	return 0, 0
}

// A press on a game row's button under a modal's scrim is swallowed.
func TestLobbyRowButtonsUnderAModal(t *testing.T) {
	_, creator := linkedGameServer(t)
	id, err := creator.CreateGame(context.Background(), config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the game's listing", func() bool { _, ok := creator.Games()[id]; return ok })
	g := newLobbyRig(t, image.Pt(1280, 820), deviceDesktop)
	g.a.lobby = creator
	g.frame()
	x, y := g.buttonAt(t, "Invite")

	g.a.createWizStep = wizStepType
	g.frame()
	g.tap(x, y)
	if g.a.invitePickerGameID != "" {
		t.Error("a press on the row's Invite button went through the wizard's scrim")
	}
	g.a.invitePickerGameID, g.a.createWizStep = "", 0
	g.frame()
	g.tap(x, y)
	if g.a.invitePickerGameID != id {
		t.Error("the row's Invite button did not open the picker once the wizard closed")
	}
}
