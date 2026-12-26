package nativeui

// Renders the login, lobby, game, replay and archive screens and a sample board
// to PNGs for inspection. Skipped unless FW_SNAPSHOT_DIR is set (needs a GPU):
//
//	FW_SNAPSHOT_DIR=/tmp go test ./internal/nativeui/ -run TestScreenSnapshots

import (
	"image"
	"image/png"
	"os"
	"testing"
	"time"

	"gioui.org/gpu/headless"
	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	"jetris/internal/prefs"
	"jetris/internal/render"
)

// snapshotPNG renders one frame into the standard 1200×820 window and writes it
// to dir/name.png.
func snapshotPNG(t *testing.T, w *headless.Window, dir, name string, frame func(gtx C)) {
	t.Helper()
	snapshotPNGSized(t, w, dir, name, image.Pt(1200, 820), frame)
}

// snapshotPNGSized is snapshotPNG for a window created at the given size. The
// frame gets a live input source: a zero Source counts as disabled, and Gio
// draws every widget of a disabled context washed grey.
func snapshotPNGSized(t *testing.T, w *headless.Window, dir, name string, size image.Point, frame func(gtx C)) {
	t.Helper()
	var ops op.Ops
	gtx := layout.Context{
		Ops:         &ops,
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Exact(size),
		Source:      new(input.Router).Source(),
	}
	frame(gtx)
	if err := w.Frame(&ops); err != nil {
		t.Fatalf("frame %s: %v", name, err)
	}
	img := image.NewRGBA(image.Rectangle{Max: size})
	if err := w.Screenshot(img); err != nil {
		t.Fatalf("screenshot %s: %v", name, err)
	}
	f, err := os.Create(dir + "/" + name + ".png")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

// sampleBoard shows every cell look: empty grid, locked stacks of several
// players, an active piece and a garbage row.
func sampleBoard() engine.BoardSnapshot {
	const w, h = 10, 16
	rows := make([]game.Row, h)
	for r := range rows {
		rows[r] = game.Row{Cells: make([]game.Cell, w)}
	}
	lock := func(r, c int, pt game.PieceType, pi int) {
		rows[r].Cells[c] = game.Cell{Occupied: true, PieceType: pt, PlayerIdx: pi}
	}
	active := func(r, c int, pt game.PieceType, pi int) {
		rows[r].Cells[c] = game.Cell{Active: true, PieceType: pt, PlayerIdx: pi}
	}
	active(3, 4, game.PieceT, 0)
	active(4, 3, game.PieceT, 0)
	active(4, 4, game.PieceT, 0)
	active(4, 5, game.PieceT, 0)
	for c := 0; c < 4; c++ {
		lock(13, c, game.PieceJ, 1)
	}
	for c := 2; c < 7; c++ {
		lock(14, c, game.PieceS, 0)
	}
	lock(12, 0, game.PieceL, 1)
	lock(12, 6, game.PieceI, 2)
	lock(13, 6, game.PieceI, 2)
	lock(13, 8, game.PieceO, 0)
	lock(14, 8, game.PieceO, 0)
	for c := 0; c < w; c++ {
		rows[15].Cells[c] = game.Cell{Occupied: true, Adversarial: true, PlayerIdx: 3}
	}
	return engine.BoardSnapshot{Width: w, Height: h, VisibleStart: 0, Rows: rows}
}

// sampleStreamMsgs is a log for the NATS messages strip: two multi-cell moves
// (one atomic batch each, so one tinted block each) around a single-message
// meta publish.
func sampleStreamMsgs() []streamMsg {
	base := time.Date(2026, 1, 1, 20, 15, 4, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	return []streamMsg{
		{ts: at(0), subject: "jetris.game.g1.playfield.cell.3.4", payload: `{"active":true,"pieceType":"T","playerIdx":0}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(1), subject: "jetris.game.g1.playfield.cell.4.3", payload: `{"active":true,"pieceType":"T","playerIdx":0}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(1), subject: "jetris.game.g1.playfield.cell.2.4", payload: `{}`, batch: "8f3a2c91d4", group: 1, batched: true},
		{ts: at(120), subject: "jetris.game.g1.meta", payload: `{"status":"in_progress","level":3,"score":1750}`, group: 2},
		{ts: at(240), subject: "jetris.game.g1.playfield.cell.4.4", payload: `{"occupied":true,"pieceType":"S","playerIdx":1}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(241), subject: "jetris.game.g1.playfield.cell.4.5", payload: `{"occupied":true,"pieceType":"S","playerIdx":1}`, batch: "b17e05aa62", group: 3, batched: true},
		{ts: at(241), subject: "jetris.game.g1.playfield.cell.3.5", payload: `{}`, batch: "b17e05aa62", group: 3, batched: true},
	}
}

func TestScreenSnapshots(t *testing.T) {
	dir := os.Getenv("FW_SNAPSHOT_DIR")
	if dir == "" {
		t.Skip("set FW_SNAPSHOT_DIR to render screen snapshots")
	}
	w, err := headless.NewWindow(1200, 820)
	if err != nil {
		t.Fatalf("headless window: %v", err)
	}
	defer w.Release()

	t.Run("login", func(t *testing.T) {
		a := NewWithPicker(config.Config{}, []string{"alpha", "beta", "demo"}, "beta", prefs.DefaultFavorites())
		a.th = newTestApp().th
		snapshotPNG(t, w, dir, "screen_login", func(gtx C) { a.layout(gtx) })
	})

	t.Run("lobby", func(t *testing.T) {
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.screen = screenLobby
		// A label long enough to be cut in the default window's header.
		a.connName, a.connURL = "Jetris (EU central)", "nats://172.105.76.148:4222"
		a.chatLog = []lobby.ChatMessage{
			{Name: "alice", Text: "ready when you are"},
			{Name: "bob", Text: "one more round"},
		}
		snapshotPNG(t, w, dir, "screen_lobby", func(gtx C) { a.layout(gtx) })
	})

	// An open game's Share over the lobby, and the login screen a nameless game
	// link lands on.
	t.Run("lobby_share", func(t *testing.T) {
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.screen = screenLobby
		a.connName, a.connURL = "Jetris EU central", "nats://eu-central.jetris.net:4222"
		a.favorites = prefs.DefaultFavorites()
		a.openGameShare("3f2a9b1c-7d4e-4a52-9b1e-0c8d6f2a1b3c")
		snapshotPNG(t, w, dir, "screen_lobby_share", func(gtx C) { a.layout(gtx) })
		login := NewWithPicker(config.Config{JoinGameID: "3f2a9b1c-7d4e-4a52-9b1e-0c8d6f2a1b3c"}, []string{"alpha", "beta", "demo"}, "beta", prefs.DefaultFavorites())
		login.th = newTestApp().th
		snapshotPNG(t, w, dir, "screen_login_join", func(gtx C) { login.layout(gtx) })
	})

	// A named game beside an unnamed one, whose generated ID is cut (shortID).
	t.Run("game_names", func(t *testing.T) {
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.screen = screenLobby
		now := time.Now()
		games := []lobby.GameListing{
			{
				GameID: "Friday-night", Mode: config.ModeCooperative,
				Status: config.GameStatusCreated, PlayerCount: 3, NextCount: 6, Hold: true,
				Players:   []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Ready: true}},
				CreatedAt: now,
			},
			{
				GameID: "3f2a9b1c-7d4e-4a52-9b1e-0c8d6f2a1b3c", Mode: config.ModeCompetitive,
				Status: config.GameStatusCreated, PlayerCount: 2, NextCount: 6, Hold: true,
				Players:   []lobby.PlayerSummary{{PlayerID: "bob", Name: "bob"}},
				CreatedAt: now.Add(-time.Minute),
			},
		}
		snapshotPNGSized(t, w, dir, "screen_lobby_game_names", image.Pt(1200, 200), func(gtx C) {
			a.lobbyGamesTab(gtx, games, nil)
		})
	})

	// On a display larger than the default window, the card and the columns
	// keep their dp size.
	t.Run("large_display", func(t *testing.T) {
		big, err := headless.NewWindow(1920, 1200)
		if err != nil {
			t.Fatalf("headless window: %v", err)
		}
		defer big.Release()
		size := image.Pt(1920, 1200)

		login := NewWithPicker(config.Config{}, []string{"alpha", "beta", "demo"}, "beta", prefs.DefaultFavorites())
		login.th = newTestApp().th
		snapshotPNGSized(t, big, dir, "screen_login_large", size, func(gtx C) { login.layout(gtx) })

		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.screen = screenLobby
		a.connName, a.connURL = "Jetris (EU central)", "nats://172.105.76.148:4222"
		a.chatLog = []lobby.ChatMessage{{Name: "alice", Text: "ready when you are"}}
		snapshotPNGSized(t, big, dir, "screen_lobby_large", size, func(gtx C) { a.layout(gtx) })
	})

	// The lobby while hosting the LAN party: the page's URL and the NATS one in
	// the menu, then the QR modal.
	t.Run("lobby_lan", func(t *testing.T) {
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.screen = screenLobby
		a.usingEmbedded = true
		a.embAddr, a.embWSAddr, a.embHTTPAddr, a.embHTTPScheme = "192.168.1.23:4222", "192.168.1.23:4223", "192.168.1.23:8080", "https"
		a.connName, a.connURL = connectionParts(config.Config{RunEmbedded: true, NATSURL: "nats://" + a.embAddr}, "nats://"+a.embAddr, "")
		ready := browserBuildReady
		browserBuildReady = func() bool { return true }
		defer func() { browserBuildReady = ready }()
		snapshotPNG(t, w, dir, "screen_lobby_lan", func(gtx C) { a.layout(gtx) })
		a.qrOpen = true
		snapshotPNG(t, w, dir, "screen_lobby_lan_qr", func(gtx C) { a.layout(gtx) })
		// A binary without the browser build: the NATS address alone, and why.
		a.qrOpen = false
		browserBuildReady = func() bool { return false }
		snapshotPNG(t, w, dir, "screen_lobby_lan_nobuild", func(gtx C) { a.layout(gtx) })
	})

	// The login screen on an upright phone, and with the keyboard up, when the
	// column scrolls in the third of the height left.
	t.Run("login_phone", func(t *testing.T) {
		for _, c := range []struct {
			name string
			size image.Point
		}{{"screen_login_phone", image.Pt(390, 844)}, {"screen_login_phone_keyboard", image.Pt(390, 330)}} {
			ph, err := headless.NewWindow(c.size.X, c.size.Y)
			if err != nil {
				t.Fatalf("headless window: %v", err)
			}
			a := NewWithPicker(config.Config{}, []string{"alpha", "beta", "demo"}, "beta", prefs.DefaultFavorites())
			a.th = newTestApp().th
			a.deviceHint, a.deviceHinted, a.touchUI = devicePhone, true, true
			snapshotPNGSized(t, ph, dir, c.name, c.size, func(gtx C) { a.layout(gtx) })
			ph.Release()
		}
	})

	// The LAN party tab.
	t.Run("login_lan", func(t *testing.T) {
		a := NewWithPicker(config.Config{}, []string{"alpha", "beta", "demo"}, "beta", prefs.DefaultFavorites())
		a.th = newTestApp().th
		a.connTab = connTabLAN
		a.lanIP = "192.168.1.23"
		a.connHostEd.SetText(a.lanIP)
		snapshotPNG(t, w, dir, "screen_login_lan", func(gtx C) { a.layout(gtx) })
	})

	t.Run("game", func(t *testing.T) {
		a := newTestApp()
		a.eng = engine.New(nil, "g1", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
		a.gamePlayers = []lobby.PlayerSummary{
			{PlayerID: "alice", Name: "alice", Ready: true},
			{PlayerID: "bob", Name: "bob"},
		}
		a.readyPlayers = a.gamePlayers
		a.screen = screenGame
		snapshotPNG(t, w, dir, "screen_game", func(gtx C) { a.layout(gtx) })
	})

	t.Run("game_award", func(t *testing.T) {
		// The award banner a third of a second after a Back-to-Back T-spin
		// double, over the crew's board.
		now := time.Date(2026, 9, 3, 10, 0, 0, 0, time.Local)
		a := newTestApp()
		a.eng = engine.New(nil, "g1", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
		a.gamePlayers = []lobby.PlayerSummary{
			{PlayerID: "alice", Name: "alice", Ready: true},
			{PlayerID: "bob", Name: "bob", Ready: true},
		}
		a.readyPlayers = a.gamePlayers
		a.screen = screenGame
		a.gameStatus, a.countdown = string(config.GameStatusInProgress), -1
		a.score, a.level = 6850, 1
		a.award = awardBanner{
			clear:  game.Clear{Lines: 2, Spin: game.TSpinFull, BackToBack: true, Combo: 2},
			points: 3700, player: "alice", own: true, at: now.Add(-350 * time.Millisecond),
		}
		snapshotPNG(t, w, dir, "screen_game_award", func(gtx C) {
			gtx.Now = now
			a.layout(gtx)
		})
	})

	t.Run("game_focus", func(t *testing.T) {

		// Keyboard focus in a game, through a real input.Router: the white
		// frame is on the board, then on the chat after a click into it.
		a := newTestApp()
		a.eng = engine.New(nil, "g1", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
		a.gamePlayers = []lobby.PlayerSummary{
			{PlayerID: "alice", Name: "alice", Ready: true},
			{PlayerID: "bob", Name: "bob"},
		}
		a.readyPlayers = a.gamePlayers
		a.screen = screenGame
		a.gameStatus = string(config.GameStatusInProgress)
		a.chatLog = []lobby.ChatMessage{{Name: "bob", Text: "good luck", GameID: "g1"}}
		var r input.Router
		frame := func(gtx C) {
			gtx.Source = r.Source()
			a.layout(gtx)
			r.Frame(gtx.Ops)
		}
		gameFrame(a, &r) // the keys go to the board
		snapshotPNG(t, w, dir, "screen_game_keys_board", frame)
		press(&r, chatBtnPressX, chatBtnPressY)
		gameFrame(a, &r)
		gameFrame(a, &r) // the bar's chat button opens the panel and takes the keys
		snapshotPNG(t, w, dir, "screen_game_keys_chat", frame)
	})

	t.Run("game_natsmsgs", func(t *testing.T) {
		a := newTestApp()
		a.eng = engine.New(nil, "g1", "alice", "bob", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
		a.gamePlayers = []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Ready: true}}
		a.screen = screenGame
		a.showMsgs.Value = true
		a.msgLog = sampleStreamMsgs()
		snapshotPNG(t, w, dir, "screen_game_natsmsgs", func(gtx C) { a.layout(gtx) })
	})

	t.Run("archive", func(t *testing.T) {
		a := newTestApp()
		rec := sampleReplayRecord() // the players with their stats tally
		rec.GameID = "g-done"
		a.openArchive(config.ArchiveRecord{
			Version:     rec.Version,
			GameID:      rec.GameID,
			Mode:        config.ModeCompetitive,
			PlayerCount: 2,
			StartedAt:   time.Date(2026, 7, 23, 14, 0, 0, 0, time.Local),
			FinishedAt:  time.Date(2026, 7, 23, 14, 6, 0, 0, time.Local),
			WinningTeam: -1,
			Players:     rec.Players,
			Chat: []config.ChatLine{
				{Name: "alice", Text: "good luck!", Timestamp: time.Date(2026, 7, 23, 14, 0, 10, 0, time.Local)},
				{Name: "bob", Text: "you too", Timestamp: time.Date(2026, 7, 23, 14, 0, 14, 0, time.Local)},
				{Name: "carol", Text: "go alice", Spectator: true},
			},
		})
		snapshotPNG(t, w, dir, "screen_archive", func(gtx C) { a.layout(gtx) })
	})

	t.Run("board", func(t *testing.T) {
		a := newTestApp()
		snap := sampleBoard()
		snapshotPNG(t, w, dir, "screen_board", func(gtx C) {
			layout.Center.Layout(gtx, a.boardWidget(snap, 0, 32, true, nil, gtx.Now, false))
			scanlines(gtx)
		})
	})

	// A teams spectator's two wells, each tinted and labelled in its team's
	// color.
	t.Run("board_team_tint", func(t *testing.T) {
		a := newTestApp()
		snap := sampleBoard()
		snapshotPNG(t, w, dir, "screen_board_team_tint", func(gtx C) {
			fillRect(gtx.Ops, image.Rectangle{Max: gtx.Constraints.Max}, colBg)
			layout.Center.Layout(gtx, func(gtx C) D {
				var items []layout.FlexChild
				for team, label := range []string{"TEAM A", "TEAM B"} {
					team, label := team, label
					col := render.PlayerColorRGBA(team)
					items = append(items, layout.Rigid(func(gtx C) D {
						return layout.Inset{Right: unit.Dp(24)}.Layout(gtx, func(gtx C) D {
							return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
								layout.Rigid(a.body(label, col)),
								layout.Rigid(spacer(4)),
								layout.Rigid(a.boardWidget(snap, -1, 28, true, &boardFX{tint: col}, gtx.Now, false)),
							)
						})
					}))
				}
				return layout.Flex{}.Layout(gtx, items...)
			})
			scanlines(gtx)
		})
	})

	// The lobby's panel with games on both tabs, drawn alone, as a lobby
	// without NATS has none to list.
	t.Run("lobby_panel", func(t *testing.T) {
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		for _, tab := range []string{lobbyTabGames, lobbyTabHistory, lobbyTabLog} {
			a.lobbyTab = tab
			snapshotPNG(t, w, dir, "screen_lobby_panel_"+tab, func(gtx C) {
				fillRect(gtx.Ops, image.Rectangle{Max: gtx.Constraints.Max}, colBg)
				layout.UniformInset(unit.Dp(12)).Layout(gtx, func(gtx C) D {
					return a.lobbyPanel(gtx, sampleLobbyGames(), map[string]bool{"gone-game-9999": true},
						a.archivesForDisplay(sampleLobbyArchives(), nonePinned), sampleServerLog())
				})
				scanlines(gtx)
			})
		}
	})

	// The games list on a phone.
	t.Run("lobby_games_phone", func(t *testing.T) {
		phone, err := headless.NewWindow(390, 620)
		if err != nil {
			t.Fatalf("headless window: %v", err)
		}
		defer phone.Release()
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.deviceHint, a.deviceHinted, a.touchUI = devicePhone, true, true
		a.form = screenForm{device: devicePhone, w: 390, h: 620, portrait: true, compact: true}
		snapshotPNGSized(t, phone, dir, "screen_lobby_games_phone", image.Pt(390, 620), func(gtx C) {
			fillRect(gtx.Ops, image.Rectangle{Max: gtx.Constraints.Max}, colBg)
			layout.UniformInset(unit.Dp(8)).Layout(gtx, func(gtx C) D {
				return a.lobbyPanel(gtx, sampleLobbyGames(), map[string]bool{"gone-game-9999": true},
					nil, sampleServerLog())
			})
			scanlines(gtx)
		})
	})

	// A history row with a replay.
	t.Run("history_row_replay", func(t *testing.T) {
		a := newTestApp()
		rec := sampleReplayRecord()
		var viewBtn, replayBtn widget.Clickable
		snapshotPNG(t, w, dir, "screen_history_row_replay", func(gtx C) {
			layout.Center.Layout(gtx, func(gtx C) D {
				gtx.Constraints.Max.X = 900
				return a.archiveHistoryRow(gtx, rec, &viewBtn, &replayBtn, false, false)
			})
			scanlines(gtx)
		})
	})

	// A top 10 row over a plain one, on the lobby's dark ground.
	t.Run("history_row_top10", func(t *testing.T) {
		a := newTestApp()
		rec := sampleReplayRecord()
		var viewBtn, replayBtn, viewBtn2, replayBtn2 widget.Clickable
		snapshotPNG(t, w, dir, "screen_history_row_top10", func(gtx C) {
			fillRect(gtx.Ops, image.Rectangle{Max: gtx.Constraints.Max}, colBg)
			layout.Center.Layout(gtx, func(gtx C) D {
				gtx.Constraints.Max.X = 900
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return a.archiveHistoryRow(gtx, rec, &viewBtn, &replayBtn, true, true) }),
					layout.Rigid(func(gtx C) D { return a.archiveHistoryRow(gtx, rec, &viewBtn2, &replayBtn2, false, false) }),
				)
			})
			scanlines(gtx)
		})
	})

	// The replay screen mid-playback.
	t.Run("replay", func(t *testing.T) {
		a := newTestApp()
		rv := loadedReplay(sampleReplayRecord())
		a.replayView = rv
		a.screen = screenReplay
		snapshotPNG(t, w, dir, "screen_replay", func(gtx C) { a.layout(gtx) })

		// Paused.
		rv.playing = false
		snapshotPNG(t, w, dir, "screen_replay_paused", func(gtx C) { a.layout(gtx) })

		// At 8×, near the end.
		rv.playing, rv.speed = true, 8
		rv.head = rv.tl.dur - 20*time.Second
		snapshotPNG(t, w, dir, "screen_replay_fast", func(gtx C) { a.layout(gtx) })
	})

	// The replay's NATS messages around the playhead, in the default window and
	// at 2560×1440, where the boards take the extra room.
	t.Run("replay_natsmsgs", func(t *testing.T) {
		a := newTestApp()
		rv := loadedReplay(sampleReplayRecord())
		seedReplayMsgs(rv)
		rv.playing = false
		a.replayView = rv
		a.screen = screenReplay
		a.replayMsgsShown = true
		snapshotPNG(t, w, dir, "screen_replay_natsmsgs", func(gtx C) { a.layout(gtx) })
		big, err := headless.NewWindow(2560, 1440)
		if err != nil {
			t.Fatalf("headless window: %v", err)
		}
		defer big.Release()
		snapshotPNGSized(t, big, dir, "screen_replay_natsmsgs_big", image.Pt(2560, 1440), func(gtx C) { a.layout(gtx) })
		a.replayMsgsShown = false
		snapshotPNGSized(t, big, dir, "screen_replay_big", image.Pt(2560, 1440), func(gtx C) { a.layout(gtx) })
	})

	// A spectator's NATS messages: the last transactions, over a NOW marker.
	t.Run("game_spectator_natsmsgs", func(t *testing.T) {
		a := newTestApp()
		a.eng = engine.New(nil, "g1", "spec", "", config.ModeCooperative, engine.ModeSpectator, 0, 0, 0)
		a.gamePlayers = []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Ready: true}}
		a.screen = screenGame
		a.showMsgs.Value = true
		a.msgLog = sampleStreamMsgs()
		snapshotPNG(t, w, dir, "screen_game_spectator_natsmsgs", func(gtx C) { a.layout(gtx) })
	})

	// The replay's Share, and the same modal for a server a browser cannot
	// reach.
	t.Run("replay_share", func(t *testing.T) {
		a := newTestApp()
		rv := loadedReplay(sampleReplayRecord())
		a.replayView = rv
		a.screen = screenReplay
		a.connName, a.connURL = "Jetris EU central", "nats://eu-central.jetris.net:4222"
		a.favorites = prefs.DefaultFavorites()
		a.openShareFor(rv.rec.GameID)
		snapshotPNG(t, w, dir, "screen_replay_share", func(gtx C) { a.layout(gtx) })
		a.connName, a.connURL = "nats://10.0.0.5:4222", ""
		a.favorites = nil
		a.openShareFor(rv.rec.GameID)
		snapshotPNG(t, w, dir, "screen_replay_share_nolink", func(gtx C) { a.layout(gtx) })
	})

	// The replay still loading: a progress bar and no transport.
	t.Run("replay_loading", func(t *testing.T) {
		a := newTestApp()
		rv := newReplayView(sampleReplayRecord())
		rv.loaded, rv.total = 3600, 9400
		a.replayView = rv
		a.screen = screenReplay
		snapshotPNG(t, w, dir, "screen_replay_loading", func(gtx C) { a.layout(gtx) })
	})

	// The recorded countdown over the replay's boards: a number mid-pop, then
	// GO!
	t.Run("replay_countdown", func(t *testing.T) {
		now := time.Date(2026, 7, 23, 14, 0, 0, 0, time.Local)
		cases := []struct {
			name string
			head time.Duration
		}{{"three", 2500 * time.Millisecond}, {"go", 5200 * time.Millisecond}}
		for _, tc := range cases {
			a := newTestApp()
			rv := loadedReplay(sampleReplayRecord())
			rv.head = tc.head
			a.replayView = rv
			a.screen = screenReplay
			// The first frame notices the number and starts its pop, the second
			// (200 ms on) draws it.
			snapshotPNG(t, w, dir, "screen_replay_countdown_"+tc.name, func(gtx C) {
				gtx.Now = now
				a.layout(gtx)
				gtx.Now = now.Add(200 * time.Millisecond)
				a.layout(gtx)
			})
		}
	})

	// A replay's ending three seconds into the winner show, with the trophy of
	// each rank: legendary (#1), epic (top 3), rare (top 10) and bronze.
	t.Run("spectate_done", func(t *testing.T) { snapshotSpectateDone(t, w, dir) })

	t.Run("game_won", func(t *testing.T) {
		// A winner's screen a few seconds after the win: the crown over the
		// board, beside the game-over box.
		now := time.Date(2026, 7, 23, 14, 6, 3, 300_000_000, time.Local)
		cases := []struct {
			name     string
			gmode    config.GameMode
			team     int
			rank, of int
		}{{"competitive_legendary", config.ModeCompetitive, 0, 1, 12}, {"teams_epic", config.ModeTeams, 1, 2, 12}}
		for _, tc := range cases {
			a := newTestApp()
			a.eng = engine.New(nil, "g1", "alice", "bob", tc.gmode, engine.ModePlayer, 0, tc.team, 0)
			a.eng.SetOwnTotalsForTest(4200, 33) // the legend's own row reads the engine live
			a.gamePlayers = []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Team: 1}, {PlayerID: "bob", Name: "bob", Agent: true}}
			a.screen = screenGame
			a.gameOver, a.won, a.score, a.level = true, true, 4200, 4
			a.gameStatus = string(config.GameStatusFinished) // over for everyone: the box offers Pin and Share
			a.teamScores, a.teamLevels = []int{3100, 4200}, []int{3, 4}
			a.fireworks = newFireworksShow(now.Add(-2500 * time.Millisecond))
			a.decidedAt, a.liveRank, a.liveOf, a.liveRankFinal = now.Add(-3300*time.Millisecond), tc.rank, tc.of, true
			snapshotPNG(t, w, dir, "screen_game_won_"+tc.name, func(gtx C) {
				gtx.Now = now
				a.layout(gtx)
			})
		}
		// The game-over box's Share stands above the crown.
		a := newTestApp()
		a.eng = engine.New(nil, "g1", "alice", "bob", config.ModeCompetitive, engine.ModePlayer, 0, 0, 0)
		a.eng.SetOwnTotalsForTest(4200, 33)
		a.gamePlayers = []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob", Agent: true}}
		a.screen = screenGame
		a.gameStatus = string(config.GameStatusFinished)
		a.gameOver, a.won, a.score, a.level = true, true, 4200, 4
		a.fireworks = newFireworksShow(now.Add(-2500 * time.Millisecond))
		a.decidedAt, a.liveRank, a.liveOf, a.liveRankFinal = now.Add(-3300*time.Millisecond), 1, 12, true
		a.connName, a.connURL = "My LAN", "ws://192.168.1.20:4223"
		a.openShareFor("g1")
		snapshotPNG(t, w, dir, "screen_game_won_share", func(gtx C) {
			gtx.Now = now
			a.layout(gtx)
		})
	})

	t.Run("replay_done", func(t *testing.T) {
		cases := []struct {
			name     string
			rec      config.ArchiveRecord
			rank, of int
		}{
			{"legendary", sampleReplayRecord(), 1, 12},
			{"plain", sampleReplayRecord(), 14, 40},
			{"teams_epic", sampleTeamsReplayRecord(), 2, 12},
			{"coop_rare", sampleCoopReplayRecord(), 7, 12},
		}
		for _, tc := range cases {
			a := newTestApp()
			rv := loadedReplay(tc.rec)
			rv.rank, rv.of = tc.rank, tc.of
			rv.head = rv.tl.dur // the playhead at the end IS the ending
			rv.done, rv.doneAt = true, time.Date(2026, 7, 23, 14, 6, 0, 0, time.Local)
			a.replayView = rv
			a.screen = screenReplay
			snapshotPNG(t, w, dir, "screen_replay_done_"+tc.name, func(gtx C) {
				gtx.Now = rv.doneAt.Add(3300 * time.Millisecond)
				a.layout(gtx)
			})
		}
	})
}

// A spectator's live ending three seconds in, for a competitive game
// (legendary) and a teams game ranked #2 (epic). An engine without a stream has
// no boards to show, so the strip is composed here from the sample board,
// wrapped as spectatorBoards does.
func snapshotSpectateDone(t *testing.T, w *headless.Window, dir string) {
	now := time.Date(2026, 7, 23, 14, 6, 3, 300_000_000, time.Local)
	at := now.Add(-3300 * time.Millisecond)
	cases := []struct {
		name  string
		gmode config.GameMode
		oc    liveOutcome
	}{
		{"competitive", config.ModeCompetitive, liveOutcome{decided: true, winners: map[string]bool{"alice": true}, winTeam: -1,
			scores: map[string]int{"alice": 4200, "bob": 3100}, banner: "WINNER", verdict: "ALICE WINS!", at: at, rank: 1, of: 12}},
		{"teams", config.ModeTeams, liveOutcome{decided: true, winners: map[string]bool{"carol": true, "dave": true}, winTeam: 1,
			banner: "WINNERS", verdict: "TEAM B WINS!", at: at, rank: 2, of: 12}},
	}
	for _, tc := range cases {
		a := newTestApp()
		eng := engine.New(nil, "g1", "spec", "", tc.gmode, engine.ModeSpectator, 0, 0, 0)
		roster := []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice"}, {PlayerID: "bob", Name: "bob", Agent: true}}
		if tc.gmode == config.ModeTeams {
			roster = []lobby.PlayerSummary{{PlayerID: "alice", Name: "alice", Team: 0}, {PlayerID: "bob", Name: "bob", Team: 0},
				{PlayerID: "carol", Name: "carol", Team: 1, Agent: true}, {PlayerID: "dave", Name: "dave", Team: 1}}
		}
		a.eng, a.gamePlayers, a.screen = eng, roster, screenGame
		a.gameStatus = string(config.GameStatusFinished) // the result box offers Pin and Share
		a.teamScores, a.teamLevels = []int{3100, 4200}, []int{3, 4}
		snapshotPNG(t, w, dir, "screen_spectate_done_"+tc.name, func(gtx C) {
			gtx.Now = now
			view := a.snapshotGame(now)
			view.outcome = tc.oc
			// The totals the outcome ranks by.
			view.playerScores, view.perSeat = tc.oc.scores, perSeatScored(tc.gmode, false)
			fillRect(gtx.Ops, image.Rectangle{Max: gtx.Constraints.Max}, colBg)
			layout.UniformInset(unit.Dp(20)).Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return a.legend(gtx, eng, view, tc.gmode) }),
					layout.Rigid(hSpacer(24)),
					layout.Flexed(1, func(gtx C) D {
						return layout.Center.Layout(gtx, func(gtx C) D {
							cell := gtx.Dp(20)
							var items []layout.FlexChild
							type well struct {
								label string
								col   colorN
								won   bool
								idx   int
							}
							wells := []well{{"alice", render.PlayerColorRGBA(0), true, 0}, {"bob [agent]", render.PlayerColorRGBA(1), false, 1}}
							if tc.gmode == config.ModeTeams {
								wells = []well{{"TEAM A", render.PlayerColorRGBA(0), false, -1}, {"TEAM B", render.PlayerColorRGBA(1), true, -1}}
							}
							for _, wl := range wells {
								wl := wl
								items = append(items, layout.Rigid(func(gtx C) D {
									return layout.Inset{Right: unit.Dp(16)}.Layout(gtx, func(gtx C) D {
										return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
											layout.Rigid(a.boardLabel(wl.label, wl.col, wl.won)),
											layout.Rigid(spacer(4)),
											layout.Rigid(func(gtx C) D {
												fx := &boardFX{}
												if wl.idx < 0 {
													fx.tint = wl.col
												}
												board := a.boardWidget(sampleBoard(), wl.idx, cell, true, fx, gtx.Now, false)
												if wl.won {
													return a.crownBoard(tc.oc.fx(), gtx.Now)(board, cell)(gtx)
												}
												return a.knockoutBoard(board, cell)(gtx)
											}),
										)
									})
								}))
							}
							return layout.Flex{}.Layout(gtx, items...)
						})
					}),
					layout.Rigid(func(gtx C) D {
						return a.spectatorEnding(gtx, eng, view, tc.gmode, func(gtx C) D {
							return a.spectatorResultBox(gtx, view, tc.oc, tc.gmode)
						})
					}),
				)
			})
			scanlines(gtx)
		})
	}
}

// loadedReplay is a replay two and a half minutes in: a timeline with a
// countdown, clear markers and a length, but no cells, so the boards keep what
// fillReplayBoards put there instead of being seeked.
func loadedReplay(rec config.ArchiveRecord) *replayView {
	rv := newReplayView(rec)
	fillReplayBoards(rv)
	tl := &replayTimeline{dur: 6 * time.Minute, startOff: 5700 * time.Millisecond}
	for i, n := range []int{5, 4, 3, 2, 1, 0} {
		tl.counts = append(tl.counts, countMark{off: time.Duration(i) * time.Second, n: n})
	}
	// A clear every eleven seconds or so, sizes and players cycling.
	for i := 0; i < 30; i++ {
		tl.marks = append(tl.marks, clearMark{
			off:   tl.startOff + time.Duration(i*11+3)*time.Second,
			color: i % max(len(rv.boards), 1),
			lines: []int{1, 1, 2, 1, 4, 1, 2, 3}[i%8],
		})
	}
	// Every seat's totals climb with the clears.
	if n := len(rec.Players); n > 0 {
		totals := make([]scoreMark, n)
		for i, m := range tl.marks {
			s := &totals[i%n]
			s.score += 100 * m.lines * (1 + i/10)
			s.lines += m.lines
			tl.scores = append(tl.scores, scoreMark{off: m.off, player: rec.Players[i%n].PlayerID, board: m.color, score: s.score, lines: s.lines})
		}
	}
	rv.tl = tl
	rv.head = 2*time.Minute + 30*time.Second
	rv.playing = true // a load hands the screen a replay already running
	return rv
}

// fillReplayBoards gives the first board the sample whole, the others its
// non-garbage cells.
func fillReplayBoards(rv *replayView) {
	src := sampleBoard()
	for r, row := range src.Rows {
		for c, cell := range row.Cells {
			for i, b := range rv.boards {
				br := r + b.visibleStart
				if br >= b.height || c >= b.width {
					continue
				}
				if i == 0 || (cell.Occupied && !cell.Adversarial) {
					b.rows[br].Cells[c] = cell
				}
			}
		}
	}
}

// sampleTeamsReplayRecord is a teams game won by team B, one of them an agent.
func sampleTeamsReplayRecord() config.ArchiveRecord {
	return config.ArchiveRecord{
		Version:     config.ArchiveRecordVersion,
		GameID:      "g-replay-teams",
		Mode:        config.ModeTeams,
		PlayerCount: 4,
		TeamSize:    2,
		StartedAt:   time.Date(2026, 7, 23, 14, 0, 0, 0, time.Local),
		FinishedAt:  time.Date(2026, 7, 23, 14, 6, 0, 0, time.Local),
		WinningTeam: 1,
		TeamScores:  []int{3100, 4200},
		TeamLevels:  []int{3, 4},
		Players: []config.PlayerResult{
			{PlayerID: "alice", Score: 1600, Level: 3, Team: 0, Lines: 14, PieceCount: 61,
				Stats: &config.PlayerStats{Singles: 6, Doubles: 4, Attack: 4, PlayedMs: 322_000}},
			{PlayerID: "bob", Score: 1500, Level: 3, Team: 0, Lines: 11, PieceCount: 58,
				Stats: &config.PlayerStats{Singles: 3, Doubles: 2, Quads: 1, BackToBacks: 0, MaxCombo: 1, Attack: 7, PlayedMs: 322_000}},
			{PlayerID: "carol", Score: 2200, Level: 4, Team: 1, Agent: true, Winner: true, Lines: 18, PieceCount: 70,
				Stats: &config.PlayerStats{Singles: 4, Doubles: 3, Quads: 2, TSpins: 1, BackToBacks: 1, MaxCombo: 2, Attack: 15, PlayedMs: 360_000}},
			{PlayerID: "dave", Score: 2000, Level: 4, Team: 1, Winner: true, Lines: 16, PieceCount: 66,
				Stats: &config.PlayerStats{Singles: 8, Doubles: 4, MiniTSpins: 1, MaxCombo: 1, Attack: 5, PlayedMs: 360_000}},
		},
	}
}

func sampleCoopReplayRecord() config.ArchiveRecord {
	return config.ArchiveRecord{
		Version:     config.ArchiveRecordVersion,
		GameID:      "g-replay-coop",
		Mode:        config.ModeCooperative,
		PlayerCount: 2,
		StartedAt:   time.Date(2026, 7, 23, 14, 0, 0, 0, time.Local),
		FinishedAt:  time.Date(2026, 7, 23, 14, 6, 0, 0, time.Local),
		WinningTeam: -1,
		TotalScore:  5200,
		FinalLevel:  5,
		Players: []config.PlayerResult{
			{PlayerID: "alice", Score: 2700, Level: 5, Lines: 22, PieceCount: 84,
				Stats: &config.PlayerStats{Singles: 8, Doubles: 4, Triples: 2, TSpins: 1, MaxCombo: 2, PlayedMs: 360_000}},
			{PlayerID: "bob", Score: 2500, Level: 5, Lines: 20, PieceCount: 80,
				Stats: &config.PlayerStats{Singles: 10, Doubles: 3, Quads: 1, MaxCombo: 1, PerfectClears: 1, PlayedMs: 360_000}},
		},
	}
}

func sampleReplayRecord() config.ArchiveRecord {
	return config.ArchiveRecord{
		Version:     config.ArchiveRecordVersion,
		GameID:      "g-replay",
		Mode:        config.ModeCompetitive,
		PlayerCount: 2,
		StartedAt:   time.Date(2026, 7, 23, 14, 0, 0, 0, time.Local),
		FinishedAt:  time.Date(2026, 7, 23, 14, 6, 0, 0, time.Local),
		WinningTeam: -1,
		Players: []config.PlayerResult{
			{PlayerID: "alice", Score: 4200, Level: 4, Lines: 31, PieceCount: 118, Winner: true,
				Stats: &config.PlayerStats{Singles: 9, Doubles: 5, Triples: 2, Quads: 3, TSpins: 2, MiniTSpins: 1, BackToBacks: 2, MaxCombo: 3, Attack: 21, PlayedMs: 360_000}},
			{PlayerID: "bob", Score: 3100, Level: 3, Lines: 24, PieceCount: 97,
				Stats: &config.PlayerStats{Singles: 12, Doubles: 3, Triples: 2, TSpins: 1, MaxCombo: 2, PerfectClears: 1, Attack: 9, PlayedMs: 341_500}},
		},
	}
}

// sampleServerLog is a server log with every kind of line.
func sampleServerLog() []config.LogEntry {
	t0 := time.Date(2026, 9, 4, 13, 2, 11, 0, time.Local)
	mk := func(i int, kind, name string, agent bool, mode config.GameMode, players int) config.LogEntry {
		return config.LogEntry{Kind: kind, PlayerID: name, Name: name, Agent: agent, Mode: mode, PlayerCount: players,
			Time: t0.Add(time.Duration(i) * 47 * time.Second), Seq: uint64(i + 1)}
	}
	return []config.LogEntry{
		mk(0, config.LogKindConnected, "Alice", false, 0, 0),
		mk(1, config.LogKindGameCreated, "Alice", false, config.ModeCompetitive, 2),
		mk(2, config.LogKindConnected, "Bob", false, 0, 0),
		mk(3, config.LogKindGameStarted, "Alice", false, config.ModeCompetitive, 2),
		mk(4, config.LogKindDisconnected, "Bob", false, 0, 0),
		mk(5, config.LogKindReconnected, "Alice", false, 0, 0),
		mk(6, config.LogKindGameCreated, "Alice", false, config.ModeCooperative, 3),
		mk(7, config.LogKindGameStarted, "golang-mk1-7f19-medium", true, config.ModeCooperative, 3),
	}
}
