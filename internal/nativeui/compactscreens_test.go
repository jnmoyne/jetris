package nativeui

// The screens at a phone's size. Where a Gio Flex runs out of room it does not
// complain: it squeezes its flexed child to nothing, wraps a label into stacked
// syllables, or reports less height than it draws.

import (
	"image"
	"testing"
	"time"

	"gioui.org/layout"

	"jetris/internal/config"
	"jetris/internal/lobby"
	"jetris/internal/prefs"
)

// A dialog gets the width it asks for, or the screen's less a margin.
func TestModalWidthFitsTheScreen(t *testing.T) {
	if got, want := modalW(looseCtx(1280, 820), 480), 480; got != want {
		t.Errorf("modalW on a desktop = %d, want the %d it asked for", got, want)
	}
	for _, w := range []int{390, 360, 320} {
		got := modalW(looseCtx(w, 844), 480)
		if got > w-12 {
			t.Errorf("modalW on a %d dp screen = %d, past the %d it has", w, got, w-12)
		}
		if got <= 0 {
			t.Errorf("modalW on a %d dp screen = %d", w, got)
		}
	}
}

// A picker row's name and status share a line where they fit and stack where
// they do not, and the cell reports the height it draws.
func TestInviteNameCellStacks(t *testing.T) {
	a := newTestApp()
	const name, status = "You (tester)", "spectating when the game starts"
	cell := a.inviteNameCell(name, status, colMuted)
	line := a.body("x", colFg)(looseCtx(400, 200)).Size.Y
	if wide := cell(looseCtx(600, 200)); wide.Size.Y > line {
		t.Errorf("the cell took %d dp in a 600 dp column, past the one line (%d dp) it fits on", wide.Size.Y, line)
	}
	// Reporting less would draw the cell over the row beneath it.
	const narrowW = 185
	narrow := looseCtx(narrowW, 200)
	want := a.body(name, colFg)(narrow).Size.Y + a.body(status, colMuted)(narrow).Size.Y
	got := cell(narrow)
	if got.Size.Y < want {
		t.Errorf("the cell reported %d dp in a %d dp column but its two lines draw %d: it overprints what is under it",
			got.Size.Y, narrowW, want)
	}
	if got.Size.X > narrowW {
		t.Errorf("the cell is %d dp wide in a %d dp column", got.Size.X, narrowW)
	}
}

// TestPhoneOverlaysLayout lays every screen and overlay a phone can reach
// out at a phone's viewport. A zero size means nothing was drawn.
func TestPhoneOverlaysLayout(t *testing.T) {
	sz := image.Pt(390, 844)
	form := screenForm{device: devicePhone, w: sz.X, h: sz.Y, portrait: true, compact: true}
	rec := config.ArchiveRecord{
		GameID: "g", Mode: config.ModeCompetitive,
		StartedAt: time.Now().Add(-time.Hour), FinishedAt: time.Now(),
		Players: []config.PlayerResult{{PlayerID: "alice", Score: 4200, Level: 5, Winner: true}, {PlayerID: "bob", Score: 900}},
		Boards:  []config.BoardPicture{{Label: "alice", Idx: 0, Width: 10, Height: 24}, {Label: "bob", Idx: 1, Width: 10, Height: 24}},
		Chat:    []config.ChatLine{{Name: "alice", Text: "gg", Timestamp: time.Now()}},
	}
	inv := lobby.Invitation{FromName: "carol", Mode: config.ModeTeams, Team: 1, GameID: "g-teams-1234"}

	newApp := func() *App {
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.deviceHint, a.deviceHinted, a.touchUI = devicePhone, true, true
		a.form = form
		return a
	}
	cases := []struct {
		name string
		draw func(*App) layout.Widget
	}{
		{"wizard-type", func(a *App) layout.Widget { a.createWizStep = wizStepType; return a.createWizardOverlay }},
		{"wizard-type-multiple", func(a *App) layout.Widget {
			a.createWizStep, a.boardsEnum.Value = wizStepType, "multiple"
			a.countEd.SetText("2")
			return a.createWizardOverlay
		}},
		{"wizard-rules", func(a *App) layout.Widget {
			a.createWizStep, a.rulesEnum.Value, a.boardsEnum.Value, a.lengthEnum.Value = wizStepRules, "custom", "multiple", "lines"
			a.countEd.SetText("2")
			return a.createWizardOverlay
		}},
		{"wizard-players-invite", func(a *App) layout.Widget {
			a.createWizStep, a.createJoinEnum.Value = wizStepPlayers, "invite"
			return a.createWizardOverlay
		}},
		{"wizard-players-open-agents", func(a *App) layout.Widget {
			a.createWizStep, a.createJoinEnum.Value, a.allowAgentsCb.Value = wizStepPlayers, "open", true
			return a.createWizardOverlay
		}},
		{"invite-picker-teams", func(a *App) layout.Widget {
			a.invitePickerGameID, a.invitePickerMode = "g", config.ModeTeams
			a.invitePickerPC, a.invitePickerTS = 4, 2
			a.invitePicker = map[string]*inviteChoice{
				"alice":                {playerID: "alice", name: "alice"},
				"golang-mk1-3f7a-hard": {playerID: "golang-mk1-3f7a-hard", name: "golang-mk1-3f7a-hard", agent: true},
			}
			return a.invitePickerOverlay
		}},
		{"incoming-invite", func(a *App) layout.Widget {
			return func(gtx C) D { return a.incomingInviteOverlay(gtx, &inv) }
		}},
		{"replay-loading", func(a *App) layout.Widget {
			a.replayView, a.screen = newReplayView(rec), screenReplay
			a.replayView.loaded, a.replayView.total = 900, 4000
			return a.layoutReplay
		}},
		{"replay-player", func(a *App) layout.Widget {
			a.replayView, a.screen = loadedReplay(rec), screenReplay
			return a.layoutReplay
		}},
		{"leave-game", func(a *App) layout.Widget { return a.confirmLeaveOverlay }},
		{"reset-favorites", func(a *App) layout.Widget { return a.confirmResetOverlay }},
		{"archive-viewer", func(a *App) layout.Widget {
			a.archiveSel, a.screen = &rec, screenArchive
			return a.layoutArchive
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp()
			w := c.draw(a)
			gtx := testCtx(sz.X, sz.Y)
			if d := w(gtx); d.Size.X == 0 || d.Size.Y == 0 {
				t.Fatalf("%s drew nothing at %v", c.name, sz)
			}
		})
	}
}

// The archive's roster and chat stand beside the boards only where the boards
// keep a usable width.
func TestArchiveColumnsFit(t *testing.T) {
	for _, c := range []struct {
		w    int
		want bool
	}{{1280, true}, {900, true}, {390, false}, {360, false}} {
		if got := archiveColumnsFit(looseCtx(c.w, 800)); got != c.want {
			t.Errorf("archiveColumnsFit at %d dp = %v, want %v (roster %d + chat %d + a %d dp board area)",
				c.w, got, c.want, archiveRosterW, archiveChatW, archiveBoardsMinW)
		}
	}
}

// A server row's probe readout goes under the name where they do not fit side
// by side, rather than squeeze the name to one letter per line.
func TestBrowserRowKeepsItsName(t *testing.T) {
	a := NewWithPicker(config.Config{}, nil, "", prefs.DefaultFavorites())
	a.th = newTestApp().th
	fav := prefs.DefaultFavorites()[0]
	e := connEntry{key: urlKey(fav.URL), label: fav.Label, detail: fav.URL, dialable: true, fav: 0}
	probes := map[string]probeResult{e.key: {ok: true, msg: "ok",
		rtt: 21 * time.Millisecond, players: 2, agents: 3, lobby: true}}
	line := a.body("x", colFg)(looseCtx(400, 200)).Size.Y
	for _, sel := range []bool{false, true} {
		a.connSel = ""
		if sel {
			a.connSel = e.key
		}
		narrow := a.entryRow(e, probes, map[string]bool{})(looseCtx(300, 400))
		wide := a.entryRow(e, probes, map[string]bool{})(looseCtx(900, 400))
		if wide.Size.Y > 3*line {
			t.Errorf("selected=%v: the row took %d dp at 900 dp wide, past the name over its URL", sel, wide.Size.Y)
		}
		// Three lines and their padding.
		if limit := 6 * line; narrow.Size.Y > limit {
			t.Errorf("selected=%v: the row took %d dp at 300 dp wide, past the %d dp of its three lines: the name is being set one letter at a time",
				sel, narrow.Size.Y, limit)
		}
	}
}

// The players' column stands beside the panel only while the panel keeps a
// readable width. Below that it becomes a strip over the chat.
func TestLobbyPlayersMoveUnderThePanel(t *testing.T) {
	a := newTestApp()
	for _, c := range []struct {
		w    int
		want bool
	}{{1280 - 340, true}, {700, true}, {490, false}, {366, false}} {
		if got := a.lobbyPlayersBeside(looseCtx(c.w, 800), c.w); got != c.want {
			t.Errorf("lobbyPlayersBeside in %d dp = %v, want %v (a %d dp column over a %d dp panel)",
				c.w, got, c.want, a.lobbyPlayersColW(looseCtx(c.w, 800), c.w), lobbyPanelMinW)
		}
	}
}

// The tagline breaks after "made with", never inside "JetStream".
func TestLoginTaglineWraps(t *testing.T) {
	a := newTestApp()
	wide := a.loginTagline(looseCtx(900, 200))
	narrow := a.loginTagline(looseCtx(340, 200))
	if wide.Size.Y == 0 || narrow.Size.Y == 0 {
		t.Fatal("the tagline drew nothing")
	}
	if narrow.Size.Y <= wide.Size.Y {
		t.Errorf("the tagline is %d dp tall at 340 dp and %d at 900: it did not break", narrow.Size.Y, wide.Size.Y)
	}
	// Two lines and the gap between them.
	if limit := 2 * wide.Size.Y; narrow.Size.Y > limit {
		t.Errorf("the tagline is %d dp tall at 340 dp, past the %d dp of the two lines it breaks into: a word is being split",
			narrow.Size.Y, limit)
	}
	if narrow.Size.X > 340 {
		t.Errorf("the tagline is %d dp wide in a 340 dp card", narrow.Size.X)
	}
}

// On a phone, a game row's info line wraps like words, and the buttons get a
// line of their own under it.
func TestGameRowFitsAPhone(t *testing.T) {
	a := newTestApp()
	a.lobby = lobby.New(nil, nil, "tester", "tester")
	g := lobby.GameListing{
		GameID:      "7ff7e353",
		Mode:        config.ModeCooperative,
		Status:      config.GameStatusCreated,
		PlayerCount: 6,
		CreatedAt:   time.Now(),
	}
	// A phone's screen, and the narrower widths the panel leaves a row.
	for _, w := range []int{390, 340, 300, 260} {
		gtx := looseCtx(w, 844)
		line := a.body("x", colFg)(gtx).Size.Y
		got := a.gameRow(gtx, g, false)
		if got.Size.X > w {
			t.Errorf("the row is %d dp wide in a %d dp column", got.Size.X, w)
		}
		if limit := 8 * line; got.Size.Y > limit {
			t.Errorf("the row is %d dp tall in a %d dp column, past the %d dp (8 lines) it has any business taking: its text is wrapping a letter per line",
				got.Size.Y, w, limit)
		}
	}
	// A desktop keeps the buttons beside the info, so the row is no taller than
	// the info alone.
	wide := looseCtx(1200, 844)
	if got, line := a.gameRow(wide, g, false), a.body("x", colFg)(wide).Size.Y; got.Size.Y > 4*line {
		t.Errorf("the row is %d dp tall in a 1200 dp column: the buttons dropped below the game's line", got.Size.Y)
	}
}
