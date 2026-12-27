package nativeui

import (
	"cmp"
	"fmt"
	"image"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gioui.org/font"
	"gioui.org/io/event"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/lobby"
	"jetris/internal/voice"
)

// The lobby screen, built like the game screen (gamescreen.go): the brand
// banner, a slim bar with a switch for each side panel, a line of action
// buttons, and one panel with the games, the history and the server log on
// tabs. No switch or list can take the action buttons away. The panels, chat
// included, are part of the layout and not windows: only the bar's buttons show
// and hide them.

func (a *App) layoutLobby(gtx C) D {
	lb := a.getLobby()
	if lb == nil {
		a.mu.Lock()
		a.screen = screenLogin
		a.mu.Unlock()
		return D{}
	}

	// The modals, dispatched before anything under them. The scrim keeps presses
	// off the screen below, but not Enter from a focused button: hence modal.
	wizOpen := a.handleCreateWizard(gtx)
	pickerOpen := a.handleInvitePicker(gtx)
	pendingInvite, inviteOpen := a.handleIncomingInvite(gtx)
	qrOpen := a.handleQRModal(gtx, wizOpen || pickerOpen || inviteOpen)
	keysOpen := a.handleKeysModal(gtx, wizOpen || pickerOpen || inviteOpen || qrOpen)
	shareOpen := a.handleShareModal(gtx)
	tour := a.tutorialUp()
	modal := wizOpen || pickerOpen || inviteOpen || qrOpen || keysOpen || shareOpen || tour
	// Drained before the layout, so that a panel shown or hidden this frame is
	// already in it.
	a.handleLobbyBarClicks(gtx, modal)
	if a.quitBtn.Clicked(gtx) && !modal {
		go a.quit()
	}
	// The wizard keeps the previous run's choices as defaults.
	if a.createBtn.Clicked(gtx) && !modal {
		a.createWizStep = wizStepType
		a.mu.Lock()
		a.lobbyErr = ""
		a.mu.Unlock()
		wizOpen = true
	}
	if a.tutBtn.Clicked(gtx) && !modal {
		a.startTutorial()
	}
	a.handleChatSubmit(gtx)

	gamesByID, presence, archiveRecs, logEntries := lb.Games(), lb.Players(), lb.Archives(), lb.LogEntries()
	abandoned := lb.AbandonedGames()
	if tour {
		// The tour's own lobby, so that every row it points at is there.
		gamesByID, presence, archiveRecs, logEntries = a.tutorialLobby()
		abandoned = nil
	}
	games := sortedGames(gamesByID)
	players := sortedPlayers(presence)
	vs := a.voiceFrame(voice.ChannelAll)
	voiceRepaints(gtx, vs, a.lobbyMenuVisible())

	// Messages with a GameID belong to that game's screen.
	a.mu.Lock()
	chat := make([]lobby.ChatMessage, 0, len(a.chatLog))
	for _, m := range a.chatLog {
		if m.GameID == "" {
			chat = append(chat, m)
		}
	}
	connName, connURL := a.connName, a.connURL
	msg := a.lobbyErr
	a.mu.Unlock()

	for _, g := range games {
		btns := a.gameButtons(g.GameID)
		if btns.join.Clicked(gtx) {
			go a.joinGame(g.GameID, 0)
		}
		for t := range g.Teams() {
			if btns.joinTeam[t].Clicked(gtx) {
				go a.joinGame(g.GameID, t)
			}
		}
		if btns.spectate.Clicked(gtx) {
			go a.spectateGame(g.GameID)
		}
		if btns.share.Clicked(gtx) && !modal {
			a.openGameShare(g.GameID)
			shareOpen = true
		}
		if btns.reinvite.Clicked(gtx) {
			a.reopenInvitePicker(g)
		}
		if btns.del.Clicked(gtx) {
			a.confirmDeleteID = g.GameID
		}
		if btns.delYes.Clicked(gtx) {
			a.confirmDeleteID = ""
			go a.deleteGame(g.GameID)
		}
		if btns.delNo.Clicked(gtx) {
			a.confirmDeleteID = ""
		}
	}

	archives := a.archivesForDisplay(archiveRecs, a.isPinned)
	// Under the bar: the panel with the columns that are on, then the chat.
	body := func(gtx C) D {
		menuOn, playersOn := a.lobbyMenuVisible(), a.lobbyPlayersVisible()
		// The menu takes its width first; the players stand beside the panel
		// only if what is left is still a panel.
		menuBeside, menuW := menuOn && a.lobbyMenuBeside(gtx), a.lobbyMenuW(gtx)
		rowW := gtx.Constraints.Max.X
		if menuBeside {
			rowW -= menuW
		}
		playersBeside := playersOn && a.lobbyPlayersBeside(gtx, rowW)

		panel := func(gtx C) D {
			return layout.UniformInset(unit.Dp(12)).Layout(gtx, func(gtx C) D {
				return a.lobbyPanel(gtx, games, abandoned, archives, logEntries)
			})
		}
		content := func(gtx C) D {
			if playersBeside {
				// Their width comes off the panel before it fits itself.
				pw := a.lobbyPlayersColW(gtx, gtx.Constraints.Max.X)
				return layout.Flex{}.Layout(gtx,
					layout.Flexed(1, panel),
					layout.Rigid(a.tutMarked(tutLobbyPlayers, func(gtx C) D {
						gtx.Constraints.Min = image.Pt(pw, gtx.Constraints.Max.Y)
						gtx.Constraints.Max.X = pw
						return a.lobbyPlayersColumn(gtx, players, vs)
					})),
				)
			}
			d := panel(gtx)
			if !playersOn {
				// With the players put away, whoever is heard is named in a
				// strip over the panel's bottom-left corner, as on the game
				// screen.
				gtx.Constraints = layout.Constraints{Max: d.Size}
				macro := op.Record(gtx.Ops)
				strip := a.voiceStrip(gtx, vs, lobbySpeakerName(players))
				call := macro.Stop()
				defer op.Offset(image.Pt(0, d.Size.Y-strip.Size.Y)).Push(gtx.Ops).Pop()
				call.Add(gtx.Ops)
			}
			return d
		}
		menu := a.tutMarked(tutLobbyMenu, func(gtx C) D {
			gtx.Constraints.Min = image.Pt(menuW, gtx.Constraints.Max.Y)
			gtx.Constraints.Max.X = menuW
			return a.lobbyMenuColumn(gtx, lb.PlayerName(), connName, connURL, vs)
		})
		middle := content
		switch {
		case menuBeside:
			middle = func(gtx C) D {
				return layout.Flex{}.Layout(gtx, layout.Rigid(menu), layout.Flexed(1, content))
			}
		case menuOn:
			// No room beside the panel (a phone held portrait): draw the menu
			// over it. Its own pointer area keeps its presses off the rows
			// underneath.
			middle = func(gtx C) D {
				return layout.Stack{}.Layout(gtx,
					layout.Expanded(func(gtx C) D {
						// A Stack gives its expanded children a zero minimum,
						// and the panel would jump when the menu came over it.
						gtx.Constraints.Min = gtx.Constraints.Max
						return content(gtx)
					}),
					layout.Expanded(func(gtx C) D {
						return layout.W.Layout(gtx, func(gtx C) D {
							return pointerArea(gtx, &a.lobbyMenuTag, menu)
						})
					}),
				)
			}
		}
		children := []layout.FlexChild{layout.Flexed(1, middle)}
		if playersOn && !playersBeside {
			children = append(children, layout.Rigid(a.tutMarked(tutLobbyPlayers, func(gtx C) D {
				return a.lobbyPlayersStrip(gtx, players, vs)
			})))
		}
		if a.lobbyChatVisible() {
			children = append(children, layout.Rigid(a.tutMarked(tutLobbyChat, func(gtx C) D {
				return a.lobbyChatStrip(gtx, chat)
			})))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	}
	base := layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.lobbyBanner),
		layout.Rigid(func(gtx C) D {
			return a.lobbyBar(gtx, lb.PlayerName(), connName, len(chat) > a.lobbyChatSeen, vs)
		}),
		layout.Rigid(a.lobbyActions),
		layout.Rigid(func(gtx C) D {
			if msg == "" {
				return D{}
			}
			return layout.Center.Layout(gtx, func(gtx C) D {
				return layout.UniformInset(unit.Dp(6)).Layout(gtx, a.pixel(unit.Sp(9), msg, colErr).Layout)
			})
		}),
		layout.Flexed(1, body),
	)
	var modalUp layout.Widget
	switch {
	case inviteOpen:
		modalUp = func(gtx C) D { return a.incomingInviteOverlay(gtx, pendingInvite) }
	case pickerOpen:
		modalUp = a.invitePickerOverlay
	case qrOpen:
		modalUp = a.qrOverlay
	case keysOpen:
		modalUp = a.keysOverlay
	case shareOpen:
		modalUp = a.shareOverlay
	case wizOpen:
		modalUp = a.createWizardOverlay
	default:
		return base
	}
	return a.modalOver(gtx, func(C) D { return base }, modalUp)
}

// The lobby's tabs.
const (
	lobbyTabGames   = "games"
	lobbyTabHistory = "history"
	lobbyTabLog     = "log"
)

const (
	// lobbyPanelMinW is the panel's least width (dp): room for a game's info
	// line beside its Join and Spectate buttons. Where a column would leave it
	// less, the column goes elsewhere.
	lobbyPanelMinW = 420
	// The players column is a share of the row between these bounds, and at
	// most a third of it.
	lobbyPlayersPct  = 26
	lobbyPlayersMaxW = 260
	lobbyPlayersMinW = 170
	// lobbyPlayersStripRows is how many lines the players strip shows before it
	// scrolls.
	lobbyPlayersStripRows = 3
)

// lobbyPlayersColW is the players column's width in w px of room.
func (a *App) lobbyPlayersColW(gtx C, w int) int {
	cw := min(w*lobbyPlayersPct/100, gtx.Dp(lobbyPlayersMaxW))
	return min(max(cw, gtx.Dp(lobbyPlayersMinW)), w/3)
}

// handleLobbyBarClicks applies the bar's switches and the panel's tabs. While a
// modal is up, clicks are drained but not answered, so that none arrives the
// frame it closes.
func (a *App) handleLobbyBarClicks(gtx C, modal bool) {
	clicked := func(btn *widget.Clickable) bool {
		any := false
		for btn.Clicked(gtx) {
			any = true
		}
		return any && !modal
	}
	flipped := false
	flip := func(btn *widget.Clickable, shown *bool) {
		if clicked(btn) {
			*shown, flipped = !*shown, true
		}
	}
	flip(&a.barLobbyMenuBtn, &a.lobbyMenuShown)
	flip(&a.barLobbyPlayersBtn, &a.lobbyPlayersShown)
	flip(&a.barLobbyChatBtn, &a.lobbyChatShown)
	if flipped {
		a.persistPanels()
	}
	// The mic is toggled in the click's own frame, as a browser opens the
	// microphone only on the player's gesture. The switch is not saved.
	if clicked(&a.barMicBtn) {
		a.toggleMic()
	}
	for i, tab := range []string{lobbyTabGames, lobbyTabHistory, lobbyTabLog} {
		if clicked(&a.lobbyTabBtns[i]) {
			a.lobbyTab = tab
		}
	}
}

// lobbyBar is the lobby's permanent row, the same height and buttons as the
// game's (gamescreen.go), so the chrome does not move between the screens.
func (a *App) lobbyBar(gtx C, playerName, connName string, unread bool, vs voice.Snapshot) D {
	barH := gtx.Dp(gameBarH)
	kids := []layout.FlexChild{
		layout.Rigid(a.tutMarked(tutLobbyMenuBtn, func(gtx C) D {
			return a.barButton(gtx, &a.barLobbyMenuBtn, glyphMenu, a.lobbyMenuVisible())
		})),
		layout.Rigid(hSpacer(6)),
		layout.Rigid(a.tutMarked(tutLobbyMic, func(gtx C) D { return a.micButton(gtx, vs) })),
		layout.Flexed(1, func(gtx C) D {
			return layout.Inset{Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
				return a.lobbyBarLine(gtx, playerName, connName)
			})
		}),
		layout.Rigid(hSpacer(6)),
		layout.Rigid(a.tutMarked(tutLobbyPlayersBtn, func(gtx C) D {
			return a.barButton(gtx, &a.barLobbyPlayersBtn, glyphPlayers, a.lobbyPlayersVisible())
		})),
		layout.Rigid(hSpacer(6)),
		layout.Rigid(a.tutMarked(tutLobbyChatBtn, func(gtx C) D {
			d := a.barButton(gtx, &a.barLobbyChatBtn, glyphChat, a.lobbyChatVisible())
			// Unread mark: messages arrived since the strip last showed them.
			if unread && !a.lobbyChatVisible() {
				dot := gtx.Dp(7)
				fillRect(gtx.Ops, image.Rect(d.Size.X-dot, 0, d.Size.X, dot), colGold)
			}
			return d
		})),
	}
	gtx.Constraints.Min.X = gtx.Constraints.Max.X
	gtx.Constraints.Min.Y, gtx.Constraints.Max.Y = barH, barH
	return background(gtx, colPanel, func(gtx C) D {
		d := layout.Inset{Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx, kids...)
		})
		fillRect(gtx.Ops, image.Rect(0, barH-gtx.Dp(2), d.Size.X, barH), colBorder)
		return D{Size: image.Pt(d.Size.X, barH)}
	})
}

// lobbyBarLine is the player and server names. The server's is shown whole or
// not at all; the menu column has it in full.
func (a *App) lobbyBarLine(gtx C, playerName, connName string) D {
	return layout.W.Layout(gtx, func(gtx C) D {
		// A label handed a minimum height takes it and sits at its top.
		gtx.Constraints.Min.Y = 0
		if connName == "" {
			return a.pixelLabelFit(gtx, unit.Sp(10), playerName, colFg)
		}
		return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return a.pixelLabelFit(gtx, unit.Sp(10), playerName, colFg) }),
			layout.Flexed(1, func(gtx C) D {
				txt := "  @ " + connName
				if a.pixelWidth(gtx, unit.Sp(8), txt) > gtx.Constraints.Max.X {
					return D{}
				}
				return a.pixel(unit.Sp(8), txt, colMuted).Layout(gtx)
			}),
		)
	})
}

// lobbyMenuBeside reports whether the menu column fits beside the panel. Where
// it does not, it is drawn over it.
func (a *App) lobbyMenuBeside(gtx C) bool {
	return gtx.Constraints.Max.X-a.hudColBesideW(gtx) >= gtx.Dp(lobbyPanelMinW)
}

// lobbyMenuW is the menu column's width, by the game menu's own policy.
func (a *App) lobbyMenuW(gtx C) int {
	if a.lobbyMenuBeside(gtx) {
		return a.hudColBesideW(gtx)
	}
	return min(gtx.Constraints.Max.X*hudOverPct/100, gtx.Dp(hudColMaxW))
}

func (a *App) lobbyPlayersBeside(gtx C, w int) bool {
	return w-a.lobbyPlayersColW(gtx, w) >= gtx.Dp(lobbyPanelMinW)
}

// lobbyMenuColumn is the menu in its column. The content scrolls, as with the
// legend it is taller than a short window.
func (a *App) lobbyMenuColumn(gtx C, playerName, connName, connURL string, vs voice.Snapshot) D {
	return background(gtx, colPanel, func(gtx C) D {
		d := material.List(a.th, &a.lobbyMenuList).Layout(gtx, 1, func(gtx C, _ int) D {
			return layout.UniformInset(unit.Dp(10)).Layout(gtx, func(gtx C) D {
				return a.lobbyMenu(gtx, playerName, connName, connURL, vs)
			})
		})
		fillRect(gtx.Ops, image.Rect(d.Size.X-gtx.Dp(2), 0, d.Size.X, d.Size.Y), colBorder)
		return d
	})
}

// lobbyMenu is the menu's contents: the player, the server, the addresses to
// share while hosting, the voice section and the controls. Everything stacks,
// as the column is narrow. Disconnect is on the action line instead, where a
// closed menu cannot hide it.
func (a *App) lobbyMenu(gtx C, playerName, connName, connURL string, vs voice.Snapshot) D {
	line := func(top unit.Dp, size unit.Sp, txt string, col colorN) layout.FlexChild {
		return layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: top}.Layout(gtx, func(gtx C) D {
				return a.pixelLabelFit(gtx, size, txt, col)
			})
		})
	}
	note := func(txt string) layout.FlexChild {
		return layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, a.body(txt, colMuted))
		})
	}
	// While hosting, the NATS address is also the URL we are connected to, so
	// it is shown once, below.
	addr, _, _ := a.lanAddrs()
	children := []layout.FlexChild{line(0, 11, playerName, colAccent)}
	if connName != "" {
		children = append(children, line(6, 9, "@ "+connName, colMuted))
		if connURL != "" && addr == "" {
			children = append(children, line(3, 8, connURL, colMuted))
		}
	}
	if addr != "" && browserBuildReady() {
		children = append(children,
			layout.Rigid(spacer(14)),
			layout.Rigid(a.header("YOUR SERVER'S URLS ARE")),
			line(0, 10, strings.TrimSuffix(a.lanPageURL(), "/"), colNATSGreen),
			line(4, 10, "nats://"+addr, colNATSGreen),
			note("Browsers open the first; desktop builds and agents dial the second."),
			layout.Rigid(spacer(8)),
			layout.Rigid(func(gtx C) D { return a.secondaryButton(gtx, &a.qrShowBtn, "Show QR code") }),
		)
	} else if addr != "" {
		// No browser build in this binary, so no page and no QR code.
		children = append(children,
			layout.Rigid(spacer(14)),
			layout.Rigid(a.header("YOUR SERVER'S URL IS")),
			line(0, 10, "nats://"+addr, colNATSGreen),
			note("Share this address so others can join you. No browser build in this binary: run scripts/build-wasm.sh before building to serve one."),
		)
	}
	children = append(children,
		layout.Rigid(spacer(14)),
		layout.Rigid(func(gtx C) D { return a.voiceSection(gtx, vs, "LOBBY") }),
	)
	// Hold is left out: whether there is a hold queue is a rule of a game not
	// chosen yet. This legend's KEYS lines open the key bindings dialog.
	for _, sec := range a.controlsSections(false, true) {
		children = append(children,
			layout.Rigid(spacer(16)),
			layout.Rigid(a.tutMarked(tutControls, func(gtx C) D {
				// A key label handed the column's width as its minimum
				// reports it, and controlsHint lines the moves up past the
				// widest key.
				gtx.Constraints.Min = image.Point{}
				return a.controlsHint(gtx, sec)
			})),
		)
	}
	// The parts at their own heights: the column scrolls the whole.
	gtx.Constraints.Min.Y = 0
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
}

// lobbyPlayersColumn lists the players in a column beside the panel, each name
// over what that player is doing.
func (a *App) lobbyPlayersColumn(gtx C, players []lobby.PlayerPresence, vs voice.Snapshot) D {
	return background(gtx, colPanel, func(gtx C) D {
		d := layout.UniformInset(unit.Dp(10)).Layout(gtx, func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(a.header(fmt.Sprintf("PLAYERS (%d)", len(players)))),
				layout.Flexed(1, func(gtx C) D {
					if len(players) == 0 {
						return a.body("Nobody else is here.", colMuted)(gtx)
					}
					return material.List(a.th, &a.playerList).Layout(gtx, len(players), func(gtx C, i int) D {
						return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3)}.Layout(gtx, a.lobbyPlayer(players[i], vs))
					})
				}),
			)
		})
		fillRect(gtx.Ops, image.Rect(0, 0, gtx.Dp(2), d.Size.Y), colBorder)
		return d
	})
}

// lobbyPlayersStrip lists the players across the full width above the chat,
// where a column does not fit (lobbyPlayersBeside). It packs them onto as few
// lines as it can and scrolls past lobbyPlayersStripRows.
func (a *App) lobbyPlayersStrip(gtx C, players []lobby.PlayerPresence, vs voice.Snapshot) D {
	return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12), Bottom: unit.Dp(6)}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.header(fmt.Sprintf("PLAYERS (%d)", len(players)))),
			layout.Rigid(func(gtx C) D {
				if len(players) == 0 {
					return a.body("Nobody else is here.", colMuted)(gtx)
				}
				return bordered(gtx, func(gtx C) D {
					rows := a.lobbyPlayersFlow(gtx, players, vs)
					gtx.Constraints.Max.Y = min(gtx.Constraints.Max.Y, lobbyPlayersStripRows*measureWidget(gtx, rows[0]).Y)
					return material.List(a.th, &a.playerStripLst).Layout(gtx, len(rows), func(gtx C, i int) D {
						return rows[i](gtx)
					})
				})
			}),
		)
	})
}

// lobbyPlayersFlow packs the players onto lines, each entry as wide as its name
// wants, up to a column's worth.
func (a *App) lobbyPlayersFlow(gtx C, players []lobby.PlayerPresence, vs voice.Snapshot) []layout.Widget {
	items := make([]layout.Widget, 0, len(players))
	for _, p := range players {
		items = append(items, func(gtx C) D {
			gtx.Constraints.Min.X = 0
			gtx.Constraints.Max.X = min(gtx.Constraints.Max.X, gtx.Dp(lobbyPlayersMaxW))
			return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3), Left: unit.Dp(6)}.Layout(gtx, a.lobbyPlayer(p, vs))
		})
	}
	return flowRows(gtx, gtx.Dp(14), items)
}

// flowRows packs widgets along a line, gap px apart, starting a new line where
// the next would not fit. Gio has no flow layout, so each is measured first.
func flowRows(gtx C, gap int, items []layout.Widget) []layout.Widget {
	avail := gtx.Constraints.Max.X
	var rows, line []layout.Widget
	x := 0
	for _, w := range items {
		need := measureWidget(gtx, w).X
		if len(line) > 0 && x+gap+need > avail {
			rows = append(rows, flowLine(line, gap))
			line, x = nil, 0
		}
		if len(line) > 0 {
			x += gap
		}
		line = append(line, w)
		x += need
	}
	if len(line) > 0 {
		rows = append(rows, flowLine(line, gap))
	}
	return rows
}

// buttonLine is a row of buttons that wraps onto further lines, where a Flex
// would squeeze them.
func buttonLine(gtx C, gap int, items ...layout.Widget) D {
	rows := flowRows(gtx, gap, items)
	kids := make([]layout.FlexChild, 0, 2*len(rows))
	for i, r := range rows {
		if i > 0 {
			kids = append(kids, layout.Rigid(spacer(8)))
		}
		kids = append(kids, layout.Rigid(r))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
}

// lobbyPlayer is a player's name, with the speaker mark while they are heard,
// over what they are doing.
func (a *App) lobbyPlayer(p lobby.PlayerPresence, vs voice.Snapshot) layout.Widget {
	return func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(a.body(agentName(p.Name, p.Agent), colFg)),
					layout.Rigid(a.speakerMark(vs, p.PlayerID, unit.Dp(10))),
				)
			}),
			layout.Rigid(a.caption(statusText(p.Status), colMuted)),
		)
	}
}

// flowLine is one packed line of flowRows.
func flowLine(items []layout.Widget, gap int) layout.Widget {
	return func(gtx C) D {
		kids := make([]layout.FlexChild, 0, 2*len(items))
		for i, w := range items {
			if i > 0 {
				kids = append(kids, layout.Rigid(func(gtx C) D { return D{Size: image.Pt(gap, 0)} }))
			}
			kids = append(kids, layout.Rigid(w))
		}
		return layout.Flex{}.Layout(gtx, kids...)
	}
}

// lobbyChatStrip is the lobby's chat along the bottom of the screen.
func (a *App) lobbyChatStrip(gtx C, chat []lobby.ChatMessage) D {
	a.lobbyChatSeen = len(chat) // clears the bar's unread mark
	return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12), Bottom: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.header("CHAT")),
			layout.Rigid(func(gtx C) D {
				return a.chatLogBox(gtx, &a.chatList, len(chat), func(i int) (string, colorN) {
					if chat[i].System {
						return chat[i].Text, colMuted
					}
					return fmt.Sprintf("%s: %s", chat[i].Name, chat[i].Text), colFg
				})
			}),
			layout.Rigid(spacer(6)),
			layout.Rigid(func(gtx C) D {
				return a.chatComposer(gtx, &a.chatEd, &a.chatBtn, "Message…")
			}),
		)
	})
}

// lobbyPanel is the lobby's lists on tabs, each tab with its list's count.
func (a *App) lobbyPanel(gtx C, games []lobby.GameListing, abandoned map[string]bool, archives []config.ArchiveRecord, logEntries []config.LogEntry) D {
	history := a.lobbyTab == lobbyTabHistory
	serverLog := a.lobbyTab == lobbyTabLog
	chip := func(i int, mark, title string, n int, active bool) layout.FlexChild {
		return layout.Rigid(a.tutMarked(mark, func(gtx C) D {
			return a.tabChip(gtx, &a.lobbyTabBtns[i], fmt.Sprintf("%s (%d)", title, n), active)
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.End}.Layout(gtx,
				chip(0, tutLobbyTabGames, "GAMES", len(games), !history && !serverLog),
				layout.Rigid(hSpacer(4)),
				chip(1, tutLobbyTabHistory, "GAME HISTORY", len(archives), history),
				layout.Rigid(hSpacer(4)),
				chip(2, tutLobbyTabLog, "SERVER LOG", len(logEntries), serverLog),
			)
		}),
		layout.Flexed(1, func(gtx C) D {
			return widget.Border{Color: colAccent, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
				return background(gtx, colPanel, func(gtx C) D {
					gtx.Constraints.Min = gtx.Constraints.Max
					return layout.UniformInset(unit.Dp(8)).Layout(gtx, func(gtx C) D {
						if history {
							return a.lobbyHistoryTab(gtx, archives)
						}
						if serverLog {
							return a.lobbyLogTab(gtx, logEntries)
						}
						return a.lobbyGamesTab(gtx, games, abandoned)
					})
				})
			})
		}),
	)
}

// lobbyGamesTab is the current games, newest first.
func (a *App) lobbyGamesTab(gtx C, games []lobby.GameListing, abandoned map[string]bool) D {
	if len(games) == 0 {
		return layout.Inset{Top: unit.Dp(4), Left: unit.Dp(6)}.Layout(gtx,
			a.body("No games yet — create one and the others will see it here.", colMuted))
	}
	return material.List(a.th, &a.gameList).Layout(gtx, len(games), func(gtx C, i int) D {
		g := games[i]
		row := func(gtx C) D { return a.gameRow(gtx, g, abandoned[g.GameID]) }
		if i == 0 {
			return row(gtx)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return hrule(gtx, colBorder, 1) }),
			layout.Rigid(row),
		)
	})
}

// lobbyHistoryTab is the finished games: the controls, the teams tally and the
// high-score table.
func (a *App) lobbyHistoryTab(gtx C, archives []config.ArchiveRecord) D {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.historyControls),
		layout.Rigid(spacer(6)),
		layout.Rigid(func(gtx C) D { return a.teamStandingsLine(gtx, archives) }),
		layout.Flexed(1, func(gtx C) D {
			if len(archives) == 0 {
				return layout.Inset{Top: unit.Dp(6), Left: unit.Dp(6)}.Layout(gtx,
					a.body("No finished games yet.", colMuted))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(a.archiveHistoryHeader),
				layout.Rigid(func(gtx C) D { return hrule(gtx, colAccent, 1) }),
				layout.Flexed(1, func(gtx C) D {
					lb := a.getLobby()
					return material.List(a.th, &a.archiveLst).Layout(gtx, len(archives), func(gtx C, i int) D {
						for len(a.archiveBtns) <= i {
							a.archiveBtns = append(a.archiveBtns, widget.Clickable{})
							a.replayBtns = append(a.replayBtns, widget.Clickable{})
						}
						rec, btn := archives[i], &a.archiveBtns[i]
						if btn.Clicked(gtx) && !a.tutorialUp() {
							a.openArchive(rec)
						}
						var replayBtn *widget.Clickable
						if a.hasReplay(lb, rec.GameID) {
							replayBtn = &a.replayBtns[i]
							if replayBtn.Clicked(gtx) && !a.tutorialUp() {
								a.startReplay(rec)
							}
						}
						return a.archiveHistoryRow(gtx, rec, btn, replayBtn, a.isTopRanked(lb, rec.GameID), a.isPinned(rec.GameID))
					})
				}),
			)
		}),
	)
}

// hasReplay and isTopRanked answer for the history on screen, the server's or
// the tour's.
func (a *App) hasReplay(lb *lobby.Lobby, gameID string) bool {
	if a.tutorialUp() {
		return tutorialHasReplay(gameID)
	}
	return lb != nil && lb.HasReplay(gameID)
}

func (a *App) isTopRanked(lb *lobby.Lobby, gameID string) bool {
	if a.tutorialUp() {
		return tutorialTopRanked(gameID)
	}
	return lb != nil && lb.IsTopRanked(gameID)
}

// lobbyLogTab is the server log (config.LogEntry), newest first, game lines
// brighter than connection lines.
func (a *App) lobbyLogTab(gtx C, entries []config.LogEntry) D {
	if len(entries) == 0 {
		return layout.Inset{Top: unit.Dp(6), Left: unit.Dp(6)}.Layout(gtx,
			a.body("Nothing in the server log yet.", colMuted))
	}
	return material.List(a.th, &a.logLst).Layout(gtx, len(entries), func(gtx C, i int) D {
		e := entries[len(entries)-1-i]
		col := colMuted
		switch e.Kind {
		case config.LogKindGameCreated, config.LogKindGameStarted:
			col = colFg
		}
		line := e.Time.Local().Format("Jan _2 15:04:05") + "  " + e.Text()
		return layout.Inset{Top: unit.Dp(2), Bottom: unit.Dp(2)}.Layout(gtx, a.body(line, col))
	})
}

// historyControls is the history's sort order and crew filters: on one line, or
// two, or with the filters stacked, by what fits the panel. It is measured, as
// a desktop panel with both columns up can be narrow too.
func (a *App) historyControls(gtx C) D {
	sortRow := func(order *widget.Enum) layout.Widget {
		return hRow(6, a.radio(order, "score", "By score"), a.radio(order, "date", "By date"))
	}
	filters := func(humans, mixed, agents, pinned *widget.Bool) []layout.Widget {
		return []layout.Widget{
			a.checkBox(humans, "Players only"),
			a.checkBox(mixed, "Agents and players"),
			a.checkBox(agents, "Agents only"),
			a.checkBox(pinned, "Pinned only"),
		}
	}
	// Measure throwaway widgets, so as not to spend the real ones' presses.
	var mSort widget.Enum
	var mHumans, mMixed, mAgents, mPinned widget.Bool
	mFilters := hRow(6, filters(&mHumans, &mMixed, &mAgents, &mPinned)...)
	bothW, filtersW := lineWidth(gtx, hRow(14, sortRow(&mSort), mFilters)), lineWidth(gtx, mFilters)

	order := sortRow(&a.histSortEnum)
	boxes := filters(&a.histHumansCb, &a.histMixedCb, &a.histAgentsOnlyCb, &a.histPinnedCb)
	if bothW <= gtx.Constraints.Max.X {
		return hRow(14, order, hRow(6, boxes...))(gtx)
	}
	kids := []layout.FlexChild{layout.Rigid(order), layout.Rigid(spacer(4))}
	if filtersW <= gtx.Constraints.Max.X {
		kids = append(kids, layout.Rigid(hRow(6, boxes...)))
	} else {
		// A checkbox handed less width than its label wants wraps the label.
		for _, box := range boxes {
			kids = append(kids, layout.Rigid(box))
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
}

// checkBox is a checkbox with its label.
func (a *App) checkBox(b *widget.Bool, label string) layout.Widget {
	return func(gtx C) D {
		cb := material.CheckBox(a.th, b, label)
		cb.Color = colFg
		cb.IconColor = colAccent
		return cb.Layout(gtx)
	}
}

func (a *App) radio(enum *widget.Enum, value, label string) layout.Widget {
	return func(gtx C) D {
		rb := material.RadioButton(a.th, enum, value, label)
		rb.Color = colFg
		return rb.Layout(gtx)
	}
}

// archivesForDisplay filters the history by crew and pins, then sorts it: by
// score, grouped by crew (sortedArchives), or by date.
func (a *App) archivesForDisplay(recs []config.ArchiveRecord, pinned func(gameID string) bool) []config.ArchiveRecord {
	listed := map[int]bool{
		config.AgentClassHumansOnly: a.histHumansCb.Value,
		config.AgentClassMixed:      a.histMixedCb.Value,
		config.AgentClassAgentsOnly: a.histAgentsOnlyCb.Value,
	}
	var kept []config.ArchiveRecord
	for _, r := range recs {
		if listed[r.AgentClass()] && (!a.histPinnedCb.Value || pinned(r.GameID)) {
			kept = append(kept, r)
		}
	}
	if a.histSortEnum.Value == "date" {
		return sortedArchivesByDate(kept)
	}
	return sortedArchives(kept)
}

// teamStandings totals the teams games in recs: wins per team (a draw counts
// for nobody), points per team, and the number of games.
func teamStandings(recs []config.ArchiveRecord) (wins, points []int, games int) {
	// As wide as the widest game: two-team games simply never score in a third
	// column.
	slots := 0
	for _, r := range recs {
		if r.Mode == config.ModeTeams {
			slots = max(slots, r.Teams())
		}
	}
	wins, points = make([]int, slots), make([]int, slots)
	for _, r := range recs {
		if r.Mode != config.ModeTeams {
			continue
		}
		games++
		if r.WinningTeam >= 0 && r.WinningTeam < slots {
			wins[r.WinningTeam]++
		}
		for t := range min(slots, len(r.TeamScores)) {
			points[t] += r.TeamScores[t]
		}
	}
	return wins, points, games
}

// teamStandingsLine is the all-time tally over the listed teams games, the
// leader in gold (points break ties), or nothing without teams games.
func (a *App) teamStandingsLine(gtx C, archives []config.ArchiveRecord) D {
	wins, points, games := teamStandings(archives)
	if games == 0 || len(wins) == 0 {
		return D{}
	}
	lead, tied := 0, false
	for t := 1; t < len(wins); t++ {
		switch {
		case wins[t] > wins[lead] || (wins[t] == wins[lead] && points[t] > points[lead]):
			lead, tied = t, false
		case wins[t] == wins[lead] && points[t] == points[lead]:
			tied = true
		}
	}
	if tied {
		lead = -1 // dead even at the top: no highlight
	}
	seg := func(t int) layout.FlexChild {
		col := colFg
		if t == lead {
			col = colGold
		}
		txt := fmt.Sprintf("TEAM %s %dW · %d PTS", teamName(t), wins[t], points[t])
		return layout.Rigid(a.pixel(unit.Sp(8), txt, col).Layout)
	}
	label := fmt.Sprintf("TEAMS OVERALL (%d GAMES)", games)
	if games == 1 {
		label = "TEAMS OVERALL (1 GAME)"
	}
	oneLine := func(gtx C) D {
		kids := []layout.FlexChild{layout.Rigid(a.pixel(unit.Sp(8), label+"   ", colMuted).Layout)}
		for t := range wins {
			if t > 0 {
				kids = append(kids, layout.Rigid(a.pixel(unit.Sp(8), "  —  ", colMuted).Layout))
			}
			kids = append(kids, seg(t))
		}
		return layout.Flex{Alignment: layout.Baseline}.Layout(gtx, kids...)
	}
	// Each segment at its widest.
	probe := label + "   "
	for t := range wins {
		if t > 0 {
			probe += "  —  "
		}
		probe += " TEAM " + teamName(t) + " 00W · 000000 PTS"
	}
	return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
		// One line where it fits, else a line per team.
		if a.pixelWidth(gtx, unit.Sp(8), probe) <= gtx.Constraints.Max.X {
			return oneLine(gtx)
		}
		kids := []layout.FlexChild{layout.Rigid(a.pixel(unit.Sp(8), label, colMuted).Layout)}
		for t := range wins {
			kids = append(kids, layout.Rigid(func(gtx C) D {
				return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
					return layout.Flex{}.Layout(gtx, seg(t))
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
	})
}

// sortedArchivesByDate sorts recs in place, most recent first. Records from
// before finish timestamps tie, and fall back to the score ranking.
func sortedArchivesByDate(recs []config.ArchiveRecord) []config.ArchiveRecord {
	sort.SliceStable(recs, func(i, j int) bool {
		if !recs[i].FinishedAt.Equal(recs[j].FinishedAt) {
			return recs[i].FinishedAt.After(recs[j].FinishedAt)
		}
		return recs[i].RankBefore(recs[j])
	})
	return recs
}

// sortedArchives sorts recs in place by crew (agents only, mixed, humans only),
// then by RankBefore, the order the replay archiver's top-N cut uses.
func sortedArchives(recs []config.ArchiveRecord) []config.ArchiveRecord {
	sort.SliceStable(recs, func(i, j int) bool {
		if ci, cj := recs[i].AgentClass(), recs[j].AgentClass(); ci != cj {
			return ci < cj
		}
		return recs[i].RankBefore(recs[j])
	})
	return recs
}

// archiveWhen renders a start time and duration: "2026-07-06 14:03 PDT ·
// 4m32s".
func archiveWhen(r config.ArchiveRecord) string {
	if r.StartedAt.IsZero() {
		return ""
	}
	s := r.StartedAt.Local().Format("2006-01-02 15:04 MST")
	if d := r.Duration(); d > 0 {
		s += " · " + d.Round(time.Second).String()
	}
	return s
}

// The history table's column widths (dp). PLAYERS takes the rest.
const (
	histScoreW = 92
	histTimeW  = 96
	histModeW  = 124
	// The same columns in a row folded onto two lines.
	histScoreNarrowW = 76
	histTimeNarrowW  = 84
	// histRowW is the least width for a one-line row: the columns, a readable
	// roster and the actions.
	histRowW = 620
)

// histStacked reports whether the history's rows fold onto two lines, the
// columns over the roster.
func histStacked(gtx C) bool { return gtx.Constraints.Max.X < gtx.Dp(histRowW) }

// fixedCol lays wdg out in a column w dp wide.
func fixedCol(w unit.Dp, dir layout.Direction, wdg layout.Widget) layout.FlexChild {
	return layout.Rigid(func(gtx C) D {
		gtx.Constraints.Max.X = gtx.Dp(w)
		gtx.Constraints.Min.X = gtx.Constraints.Max.X
		return dir.Layout(gtx, wdg)
	})
}

// hrule draws a full-width horizontal rule h thick.
func hrule(gtx C, c colorN, h unit.Dp) D {
	sz := image.Pt(gtx.Constraints.Max.X, gtx.Dp(h))
	fillRect(gtx.Ops, image.Rectangle{Max: sz}, c)
	return D{Size: sz}
}

// archiveHistoryHeader labels the columns of archiveHistoryRow.
func (a *App) archiveHistoryHeader(gtx C) D {
	label := func(txt string) layout.Widget { return a.pixel(unit.Sp(8), txt, colAccent).Layout }
	var kids []layout.FlexChild
	if histStacked(gtx) {
		// The roster is on the row's second line: no PLAYERS column.
		kids = []layout.FlexChild{
			fixedCol(histScoreNarrowW, layout.E, label("SCORE")),
			layout.Rigid(hSpacer(10)),
			fixedCol(histTimeNarrowW, layout.W, label("TIME")),
			layout.Rigid(hSpacer(10)),
			layout.Flexed(1, label("MODE")),
		}
	} else {
		kids = []layout.FlexChild{
			fixedCol(histScoreW, layout.E, label("SCORE")),
			layout.Rigid(hSpacer(10)),
			fixedCol(histTimeW, layout.W, label("TIME")),
			layout.Rigid(hSpacer(10)),
			fixedCol(histModeW, layout.W, label("MODE")),
			layout.Rigid(hSpacer(10)),
			layout.Flexed(1, label("PLAYERS")),
		}
	}
	return layout.Inset{Top: unit.Dp(2), Bottom: unit.Dp(5), Left: unit.Dp(4), Right: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx, kids...)
	})
}

// archiveHistoryRow is one finished game. replayBtn is nil for a game without a
// replay. top marks a game in its bucket's all-time top 10 with a gold bar and
// a tag, pinned a pinned replay with a tag.
func (a *App) archiveHistoryRow(gtx C, rec config.ArchiveRecord, btn, replayBtn *widget.Clickable, top, pinned bool) D {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			content := func(gtx C) D {
				return a.archiveHistoryCells(gtx, rec, btn, replayBtn, top, pinned)
			}
			if !top {
				return content(gtx)
			}
			// Lay the cells out first to learn the bar's height.
			macro := op.Record(gtx.Ops)
			dims := content(gtx)
			call := macro.Stop()
			fillRect(gtx.Ops, image.Rect(0, 0, gtx.Dp(4), dims.Size.Y), colGold)
			call.Add(gtx.Ops)
			return dims
		}),
		layout.Rigid(func(gtx C) D { return hrule(gtx, colBorder, 1) }),
	)
}

// archiveHistoryActions is the row's buttons, marked for the How to play tour
// (tutorialHistoryMark).
func (a *App) archiveHistoryActions(rec config.ArchiveRecord, btn, replayBtn *widget.Clickable) layout.Widget {
	items := []layout.Widget{func(gtx C) D { return a.smallActionButton(gtx, btn, "View board", colAccent) }}
	if replayBtn != nil {
		items = append(items, func(gtx C) D { return a.smallActionButton(gtx, replayBtn, "Replay", colNATSGreen) })
	}
	if mark := tutorialHistoryMark(rec); mark != "" {
		return a.tutMarked(mark, hRow(6, items...))
	}
	return hRow(6, items...)
}

// archiveHistoryCells is the row's columns. Where the panel is too narrow, they
// fold onto two lines: SCORE, TIME and MODE over the roster and the actions.
func (a *App) archiveHistoryCells(gtx C, rec config.ArchiveRecord, btn, replayBtn *widget.Clickable, top, pinned bool) D {
	score, when, mode, players := a.archiveScoreCell(rec, top, pinned), a.archiveTimeCell(rec), a.archiveModeCell(rec), a.archivePlayersCell(rec)
	actions := layout.Rigid(a.archiveHistoryActions(rec, btn, replayBtn))
	stacked := histStacked(gtx)
	return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(4), Right: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
		if !stacked {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				fixedCol(histScoreW, layout.E, score),
				layout.Rigid(hSpacer(10)),
				fixedCol(histTimeW, layout.W, when),
				layout.Rigid(hSpacer(10)),
				fixedCol(histModeW, layout.W, mode),
				layout.Rigid(hSpacer(10)),
				layout.Flexed(1, players),
				layout.Rigid(hSpacer(8)),
				actions,
			)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				return layout.Flex{}.Layout(gtx,
					fixedCol(histScoreNarrowW, layout.E, score),
					layout.Rigid(hSpacer(10)),
					fixedCol(histTimeNarrowW, layout.W, when),
					layout.Rigid(hSpacer(10)),
					layout.Flexed(1, mode),
				)
			}),
			layout.Rigid(spacer(6)),
			layout.Rigid(func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, players),
					layout.Rigid(hSpacer(8)),
					actions,
				)
			}),
		)
	})
}

// archiveScoreCell is the score over the level and the row's tags. A survival
// game shows its time and tier instead.
func (a *App) archiveScoreCell(r config.ArchiveRecord, top, pinned bool) layout.Widget {
	return func(gtx C) D {
		headline, sub := strconv.Itoa(r.HeadlineScore()), fmt.Sprintf("LVL %d", archiveHeadlineLevel(r))
		if r.IsSurvival() {
			headline, sub = formatSurvived(r.Duration()), strings.ToUpper(r.SurvivalTier().String())
		}
		children := []layout.FlexChild{
			layout.Rigid(a.pixel(unit.Sp(13), headline, colGold).Layout),
			layout.Rigid(a.caption(sub, colMuted)),
		}
		tag := func(txt string, col colorN) {
			children = append(children, layout.Rigid(spacer(2)), layout.Rigid(a.pixel(unit.Sp(7), txt, col).Layout))
		}
		if top {
			tag("TOP 10", colGold)
		}
		if pinned {
			tag("PINNED", colNATSGreen)
		}
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.End}.Layout(gtx, children...)
	}
}

// archiveTimeCell is the duration over the start date.
func (a *App) archiveTimeCell(r config.ArchiveRecord) layout.Widget {
	return func(gtx C) D {
		dur := "—"
		if d := r.Duration(); d > 0 {
			dur = d.Round(time.Second).String()
		}
		children := []layout.FlexChild{layout.Rigid(a.body(dur, colAccent))}
		if !r.StartedAt.IsZero() {
			children = append(children, layout.Rigid(a.caption(r.StartedAt.Local().Format("01-02 15:04"), colMuted)))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	}
}

// archiveModeCell is the mode over the team shape or player count, and the
// crew.
func (a *App) archiveModeCell(r config.ArchiveRecord) layout.Widget {
	return func(gtx C) D {
		name, sub := "COOPERATIVE", fmt.Sprintf("%d PLAYERS", len(r.Players))
		if len(r.Players) == 1 {
			sub = "1 PLAYER"
		}
		switch r.Mode {
		case config.ModeCooperative:
			if r.IsSurvival() {
				name = "SURVIVAL · " + strings.ToUpper(r.SurvivalTier().String())
			}
		case config.ModeCompetitive:
			name = "COMPETITIVE"
		case config.ModeTeams:
			name, sub = "TEAMS", teamsShape(r.Teams(), r.TeamSize)
		}
		crew, crewCol := "HUMANS", colNATSGreen
		if r.HasAgents() {
			crew, crewCol = "WITH AGENTS", colOrange
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(8), name, colAccent).Layout),
			layout.Rigid(a.caption(sub, colMuted)),
			layout.Rigid(a.caption(crew, crewCol)),
		)
	}
}

// archivePlayersCell is the roster (archiveRosterLines).
func (a *App) archivePlayersCell(r config.ArchiveRecord) layout.Widget {
	return func(gtx C) D {
		var children []layout.FlexChild
		for _, ln := range archiveRosterLines(r) {
			children = append(children, layout.Rigid(a.markedBody(ln.text, ln.col, false)))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	}
}

func (a *App) caption(txt string, c colorN) layout.Widget {
	return func(gtx C) D {
		l := material.Caption(a.th, txt)
		l.Color = c
		return l.Layout(gtx)
	}
}

// rosterLine is one line of a history row's PLAYERS column.
type rosterLine struct {
	text string
	col  colorN
}

// archiveHeadlineLevel is the level that goes with HeadlineScore: the final
// one, the winning team's (the best in a draw), or the top scorer's.
func archiveHeadlineLevel(r config.ArchiveRecord) int {
	switch r.Mode {
	case config.ModeCooperative:
		return r.FinalLevel
	case config.ModeTeams:
		if r.WinningTeam >= 0 && r.WinningTeam < len(r.TeamLevels) {
			return r.TeamLevels[r.WinningTeam]
		}
		best := 0
		for _, l := range r.TeamLevels {
			best = max(best, l)
		}
		return best
	}
	if len(r.Players) == 0 {
		return 0
	}
	return slices.MaxFunc(r.Players, func(a, b config.PlayerResult) int { return cmp.Compare(a.Score, b.Score) }).Level
}

// archiveRosterLines is a record's roster, the winners first and in gold.
func archiveRosterLines(r config.ArchiveRecord) []rosterLine {
	switch {
	case r.Mode == config.ModeTeams:
		return teamRosterLines(r)
	case r.Mode == config.ModeCooperative && !r.IndividualScoring():
		return coopRosterLines(r)
	default:
		return competitiveRosterLines(r)
	}
}

func competitiveRosterLines(r config.ArchiveRecord) []rosterLine {
	var winners, rest []string
	for _, p := range byScore(r.Players) {
		s := fmt.Sprintf("%s %d (lvl %d)", agentName(p.PlayerID, p.Agent), p.Score, p.Level)
		if p.Winner {
			winners = append(winners, s)
		} else {
			rest = append(rest, s)
		}
	}
	var out []rosterLine
	if len(winners) > 0 {
		out = append(out, rosterLine{winnerMark + strings.Join(winners, " · "), colGold})
	}
	if len(rest) > 0 {
		out = append(out, rosterLine{strings.Join(rest, " · "), colMuted})
	}
	return out
}

// byScore is players, best score first.
func byScore(players []config.PlayerResult) []config.PlayerResult {
	return slices.SortedStableFunc(slices.Values(players), func(a, b config.PlayerResult) int { return cmp.Compare(b.Score, a.Score) })
}

func teamRosterLines(r config.ArchiveRecord) []rosterLine {
	var winner, rest []rosterLine
	for t := range r.Teams() {
		var members []string
		for _, p := range r.Players {
			if p.Team == t {
				members = append(members, agentName(p.PlayerID, p.Agent))
			}
		}
		slices.Sort(members)
		label := fmt.Sprintf("TEAM %s%s — %s", r.TeamName(t), teamStats(r, t), strings.Join(members, ", "))
		if t == r.WinningTeam {
			winner = []rosterLine{{winnerMark + label, colGold}}
		} else {
			rest = append(rest, rosterLine{label, colMuted})
		}
	}
	return append(winner, rest...)
}

// teamStats is a team's " <score> (lvl <n>)"; older records have neither.
func teamStats(r config.ArchiveRecord, t int) string {
	if t >= len(r.TeamScores) {
		return ""
	}
	s := fmt.Sprintf(" %d", r.TeamScores[t])
	if t < len(r.TeamLevels) {
		s += fmt.Sprintf(" (lvl %d)", r.TeamLevels[t])
	}
	return s
}

// teamsShape is "2v2", or "2v2v2" with more teams.
func teamsShape(teams, size int) string {
	return strings.Join(slices.Repeat([]string{strconv.Itoa(size)}, teams), "v")
}

// coopRosterLines is the crew, best share of the score first, or by name for
// records from before own scores were kept.
func coopRosterLines(r config.ArchiveRecord) []rosterLine {
	if !r.OwnScores() {
		members := make([]string, 0, len(r.Players))
		for _, p := range r.Players {
			members = append(members, agentName(p.PlayerID, p.Agent))
		}
		slices.Sort(members)
		return []rosterLine{{strings.Join(members, ", "), colFg}}
	}
	players := slices.Clone(r.Players)
	slices.SortStableFunc(players, func(a, b config.PlayerResult) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.PlayerID, b.PlayerID))
	})
	parts := make([]string, 0, len(players))
	for _, p := range players {
		parts = append(parts, fmt.Sprintf("%s %d", agentName(p.PlayerID, p.Agent), p.Score))
	}
	return []rosterLine{{strings.Join(parts, " · "), colFg}}
}

// archiveLine summarizes a finished game.
func archiveLine(r config.ArchiveRecord) string {
	if when := archiveWhen(r); when != "" {
		return when + " · " + archiveModeLine(r)
	}
	return archiveModeLine(r)
}

// archiveModeLine is archiveLine without the date.
func archiveModeLine(r config.ArchiveRecord) string {
	if r.Mode == config.ModeTeams {
		// No winner mark: this line wraps, and the drawn trophy cannot sit
		// inside wrapping text. The roster lines beside it carry it.
		parts := make([]string, 0, r.Teams())
		for t := range r.Teams() {
			var members []string
			for _, p := range r.Players {
				if p.Team == t {
					members = append(members, p.PlayerID)
				}
			}
			parts = append(parts, fmt.Sprintf("%s%s %s", r.TeamName(t), teamStats(r, t), strings.Join(members, ", ")))
		}
		return "teams · " + strings.Join(parts, " · ")
	}
	coop := r.Mode == config.ModeCooperative
	var parts []string
	for _, p := range byScore(r.Players) {
		part := fmt.Sprintf("%s %d", p.PlayerID, p.Score)
		if !coop {
			part += fmt.Sprintf(" (lvl %d)", p.Level)
		}
		parts = append(parts, part)
	}
	if coop {
		return fmt.Sprintf("co-op · total %d (lvl %d) · %s", r.TotalScore, r.FinalLevel, strings.Join(parts, ", "))
	}
	return "competitive · " + strings.Join(parts, ", ")
}

// lobbyActions is the line of buttons under the bar. It belongs to none of the
// panels, so it stays put whatever is shown or scrolled.
func (a *App) lobbyActions(gtx C) D {
	// Tighter on a phone, to keep the buttons off a third line.
	pad, gap := unit.Dp(12), unit.Dp(12)
	if a.form.compact {
		pad, gap = unit.Dp(8), unit.Dp(8)
	}
	return layout.Inset{Left: pad, Right: pad, Top: unit.Dp(10), Bottom: unit.Dp(6)}.Layout(gtx, func(gtx C) D {
		return buttonLine(gtx, gtx.Dp(gap),
			a.tutMarked(tutLobbyQuit, func(gtx C) D {
				return a.secondaryButton(gtx, &a.quitBtn, "Disconnect")
			}),
			a.tutMarked(tutCreateBtn, func(gtx C) D {
				return a.attractButton(gtx, &a.createBtn, "Create a new game")
			}),
			a.tutMarked(tutHowToPlayBtn, func(gtx C) D {
				return a.helpButton(gtx, &a.tutBtn, "? How to play")
			}),
		)
	})
}

func (a *App) invitedTo(gameID string) bool {
	lb := a.getLobby()
	return lb != nil && lb.InviteTo(gameID) != nil
}

func agentName(name string, agent bool) string {
	if agent {
		return name + " [agent]"
	}
	return name
}

func (a *App) gameRow(gtx C, g lobby.GameListing, abandoned bool) D {
	btns := a.gameButtons(g.GameID)
	lb := a.getLobby()
	me := ""
	if lb != nil {
		me = lb.PlayerID()
	}
	joined := rosterHas(g, me)
	joinable, canJoin := joinGating(g)
	// Only the creator and those invited may join an invite-only game.
	if g.InviteOnly && (lb == nil || (me != g.CreatorID && !a.invitedTo(g.GameID))) {
		canJoin = false
	}
	// A held seat can be rejoined even in a full or running game.
	rejoin := joined && gameAlive(g.Status)
	canSpectate := !rejoin && (g.Status == config.GameStatusInProgress ||
		(joinable && len(g.Players) >= g.PlayerCount))
	// Its creator can invite more players while seats are open.
	canReinvite := g.InviteOnly && lb != nil && me == g.CreatorID &&
		joinable && len(g.Players) < g.PlayerCount
	canShare := canShareGame(g, abandoned)

	teams := g.Mode == config.ModeTeams
	// In an invite-only game, spell each member's state out for the inviter.
	nameOf := func(p lobby.PlayerSummary) string {
		n := agentName(p.Name, p.Agent)
		switch {
		case g.InviteOnly && p.Ready:
			n += " (joined · ready ✓)"
		case g.InviteOnly:
			n += " (joined)"
		case p.Ready:
			n += " ✓"
		}
		return n
	}
	var names []string
	sep := ", "
	if teams {
		// "A: alice, bob · B: carol"
		sep = " · "
		for t := range g.Teams() {
			var team []string
			for _, p := range g.Players {
				if p.Team == t {
					team = append(team, nameOf(p))
				}
			}
			names = append(names, fmt.Sprintf("%s: %s", g.TeamName(t), strings.Join(team, ", ")))
		}
	} else {
		for _, p := range g.Players {
			names = append(names, nameOf(p))
		}
	}
	// The status as this player sees it.
	statusTxt, statusCol := " · "+string(g.Status), colFg
	if joined {
		statusCol = colNATSGreen
		if g.Status == config.GameStatusInProgress {
			statusTxt = " · playing"
		} else if joinable {
			statusTxt = " · joined"
		}
	}
	info := fmt.Sprintf("%s · %s · %d/%d", shortID(g.GameID), gameShape(g), len(g.Players), g.PlayerCount)
	var extra string
	if teams {
		extra += " · " + teamsShape(g.Teams(), g.TeamSize)
	}
	if g.LineGoal > 0 {
		extra += fmt.Sprintf(" · %d lines", g.LineGoal)
	} else if label := g.Survival.Label(); label != "" {
		extra += " · " + label
	}
	if g.Mode != config.ModeCompetitive {
		extra += fmt.Sprintf(" · board %d×%d", g.BoardWidth(), g.BoardHeight()-config.HeadroomRows)
	}
	if g.SplitsPieces() {
		extra += " · split pieces"
	}
	if g.InviteOnly {
		extra += " · invite only"
	} else {
		extra += " · open"
	}
	// Per team in a teams game, per game elsewhere.
	if g.MaxAgents > 0 {
		if teams {
			extra += fmt.Sprintf(" · agents %d, max %d per team", g.AgentCount(), g.MaxAgents)
		} else {
			extra += fmt.Sprintf(" · agents %d/%d", g.AgentCount(), g.MaxAgents)
		}
		if g.AgentsPauseAlone {
			extra += " · agents pause when alone"
		}
	}
	// One tag for the wizard's preset, else each rule that differs from the
	// classic game.
	if g.Rules().IsModern(g.Mode, g.Survival) {
		extra += " · modern"
	} else {
		if g.NextCount > 0 {
			extra += fmt.Sprintf(" · next %d", g.NextCount)
		}
		if g.Hold {
			extra += " · hold"
		}
		if bag := g.Bag.Normalized(); bag != config.BagSingle {
			extra += " · " + bag.Label()
		}
		if g.ShowHeadroom {
			extra += " · hidden rows"
		}
		if g.GarbageHoles > 0 {
			if g.RandomGarbageHoles {
				extra += fmt.Sprintf(" · random holes %d", g.GarbageHoles)
			} else {
				extra += fmt.Sprintf(" · holes %d", g.GarbageHoles)
			}
		}
		if g.GuidelineGarbage {
			extra += " · modern attacks"
		}
	}

	var invites []lobby.Invitation
	if g.InviteOnly && lb != nil && me == g.CreatorID {
		invites = lb.SentInvites(g.GameID)
	}

	// Each part of the info line has its own color and so its own label. They
	// wrap like words, where a Flex would squeeze them.
	infoCol := func(gtx C) D {
		tokens := []layout.Widget{a.body(info, colFg), a.body(statusTxt, statusCol), a.body(extra, colFg)}
		if abandoned {
			tokens = append(tokens, a.body(" · abandoned", colErr))
		}
		// No gap: the tokens carry their own separators.
		var kids []layout.FlexChild
		for _, r := range flowRows(gtx, 0, tokens) {
			kids = append(kids, layout.Rigid(r))
		}
		kids = append(kids,
			layout.Rigid(a.body(strings.Join(names, sep), colMuted)),
			layout.Rigid(func(gtx C) D { return a.inviteStatusRows(gtx, g, invites) }),
		)
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
	}
	// The row's actions on the button set b: the real one, or a throwaway one
	// to measure without spending the real presses.
	actions := func(b *gameRowBtns) layout.Widget {
		var items []layout.Widget
		if canReinvite {
			items = append(items, func(gtx C) D { return a.secondaryButton(gtx, &b.reinvite, "Invite") })
		}
		switch {
		case rejoin:
			items = append(items, func(gtx C) D { return a.primaryButton(gtx, &b.join, "Rejoin") })
		case !canJoin:
		case teams:
			for t := range g.Teams() {
				items = append(items, func(gtx C) D { return a.teamJoinButton(gtx, &b.joinTeam[t], g, t) })
			}
		default:
			items = append(items, func(gtx C) D { return a.primaryButton(gtx, &b.join, "Join") })
		}
		if canSpectate {
			items = append(items, func(gtx C) D { return a.secondaryButton(gtx, &b.spectate, "Spectate") })
		}
		if canShare {
			items = append(items, func(gtx C) D { return a.secondaryButton(gtx, &b.share, "Share") })
		}
		if abandoned {
			items = append(items, func(gtx C) D { return a.dangerButton(gtx, &b.del, "Delete") })
		}
		return func(gtx C) D { return buttonLine(gtx, gtx.Dp(6), items...) }
	}
	return layout.Inset{Top: unit.Dp(5), Bottom: unit.Dp(5), Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx, func(gtx C) D {
		// The confirmation replaces the action buttons, so that a stray click
		// cannot join or delete, and gets a line of its own.
		under := func(w layout.Widget) D {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(infoCol),
				layout.Rigid(spacer(6)),
				layout.Rigid(w),
			)
		}
		if abandoned && a.confirmDeleteID == g.GameID {
			return under(func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(a.body("Are you sure you want to delete this game?", colErr)),
					layout.Rigid(hSpacer(8)),
					layout.Rigid(func(gtx C) D { return a.dangerButton(gtx, &btns.delYes, "Yes, delete") }),
					layout.Rigid(hSpacer(6)),
					layout.Rigid(func(gtx C) D { return a.secondaryButton(gtx, &btns.delNo, "Cancel") }),
				)
			})
		}
		// The buttons go beside the info where both fit, else under it.
		btnW := lineWidth(gtx, actions(new(gameRowBtns)))
		if btnW > 0 && a.bodyWidth(gtx, info)+gtx.Dp(8)+btnW > gtx.Constraints.Max.X {
			return under(actions(btns))
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, infoCol),
			layout.Rigid(actions(btns)),
		)
	})
}

// inviteStatusRows is the creator's list of unanswered and declined
// invitations, with a button to retract or dismiss each. An accepted one is
// deleted, and its player is on the roster.
func (a *App) inviteStatusRows(gtx C, g lobby.GameListing, invites []lobby.Invitation) D {
	if len(invites) == 0 {
		return D{}
	}
	var rows []layout.FlexChild
	for _, inv := range invites {
		btn := clickable(a.uninviteBtns, g.GameID+"|"+inv.InviteeID)
		if btn.Clicked(gtx) {
			go a.uninvite(g.GameID, inv.InviteeID)
		}
		label, col, action := fmt.Sprintf("✉ %s invited — waiting…", inv.InviteeID), colGold, "Uninvite"
		switch {
		case inv.Declined:
			label, col, action = fmt.Sprintf("✕ %s declined the invitation", inv.InviteeID), colErr, "Dismiss"
		case g.Mode == config.ModeTeams:
			label = fmt.Sprintf("✉ %s invited to team %s — waiting…", inv.InviteeID, g.TeamName(inv.Team))
		}
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(a.body(label, col)),
					layout.Rigid(hSpacer(8)),
					layout.Rigid(func(gtx C) D { return a.smallActionButton(gtx, btn, action, col) }),
				)
			})
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

// smallActionButton is a compact bordered button for list rows.
func (a *App) smallActionButton(gtx C, btn *widget.Clickable, label string, col colorN) D {
	b := pixelize(material.Button(a.th, btn, label))
	b.TextSize = unit.Sp(9)
	b.Inset = layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(10), Right: unit.Dp(10)}
	return outlined(gtx, b, col)
}

// teamJoinButton is "Join A (1/2)", or nothing once the team is full.
func (a *App) teamJoinButton(gtx C, btn *widget.Clickable, g lobby.GameListing, team int) D {
	n := g.TeamMemberCount(team)
	if n >= g.TeamSize {
		return D{}
	}
	label := fmt.Sprintf("Join %s (%d/%d)", g.TeamName(team), n, g.TeamSize)
	return a.primaryButton(gtx, btn, label)
}

// teamName is a team's letter, for tallies across games where each game's own
// team names do not carry.
func teamName(team int) string { return config.TeamLetter(team) }

func (a *App) handleChatSubmit(gtx C) {
	send := a.chatBtn.Clicked(gtx)
	if !editorsSubmitted(gtx, &a.chatEd) && !send {
		return
	}
	if text := strings.TrimSpace(a.chatEd.Text()); text != "" {
		a.chatEd.SetText("")
		go a.sendChat(text)
	}
}

func (a *App) gameButtons(id string) *gameRowBtns {
	b, ok := a.gameBtns[id]
	if !ok {
		b = &gameRowBtns{}
		a.gameBtns[id] = b
	}
	return b
}

// pixelize restyles a button: pixel face, square corners.
func pixelize(b material.ButtonStyle) material.ButtonStyle {
	b.CornerRadius = 0
	b.Font.Typeface = pixelTypeface
	b.TextSize = unit.Sp(11)
	return b
}

// primaryButton is a filled-accent action button.
func (a *App) primaryButton(gtx C, btn *widget.Clickable, label string) D {
	return hardShadow(gtx, func(gtx C) D {
		return pixelize(material.Button(a.th, btn, label)).Layout(gtx)
	})
}

const (
	attractPeriod = 3 * time.Second        // between glint sweeps
	attractSweep  = 600 * time.Millisecond // one sweep
)

// attractButton is a primaryButton with a bevel and a periodic glint, for the
// one action a screen is waiting on.
func (a *App) attractButton(gtx C, btn *widget.Clickable, label string) D {
	return a.attractStyled(gtx, pixelize(material.Button(a.th, btn, label)))
}

// bigAttractButton is the login screen's Play, stretched to the width given.
func (a *App) bigAttractButton(gtx C, btn *widget.Clickable, label string) D {
	b := pixelize(material.Button(a.th, btn, label))
	b.TextSize = unit.Sp(16)
	b.Inset = layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(14), Left: unit.Dp(24), Right: unit.Dp(24)}
	return a.attractStyled(gtx, b)
}

func (a *App) attractStyled(gtx C, b material.ButtonStyle) D {
	return hardShadow(gtx, func(gtx C) D {
		dims := b.Layout(gtx)
		w, h := dims.Size.X, dims.Size.Y
		bounds := image.Rect(0, 0, w, h)
		bevel(gtx, w, h)

		// The glint is phase-locked to the wall clock, so all buttons flash
		// together.
		ph := time.Duration(gtx.Now.UnixNano()) % attractPeriod
		if ph < 0 {
			ph += attractPeriod // pre-epoch Now (headless tests)
		}
		if ph < attractSweep {
			t := float64(ph) / float64(attractSweep)
			band := gtx.Dp(16)
			step := max(gtx.Dp(4), 1)
			span := w + h/2 + 2*band
			pos := -band + int(t*float64(span))
			glint := colorN{R: 0xff, G: 0xff, B: 0xff, A: 0x5a}
			for y := 0; y < h; y += step {
				// A stepped 45° slant.
				seg := image.Rect(pos-y/2, y, pos-y/2+band, y+step).Intersect(bounds)
				if !seg.Empty() {
					fillRect(gtx.Ops, seg, glint)
				}
			}
			animate(gtx)
		} else {
			// Wake up when the next sweep is due rather than redraw every
			// frame.
			gtx.Execute(op.InvalidateCmd{At: gtx.Now.Add(attractPeriod - ph)})
		}
		return dims
	})
}

// bevel lights a w×h button face along the top and left and shades it along the
// bottom and right.
func bevel(gtx C, w, h int) {
	bv := gtx.Dp(3)
	hi := colorN{R: 0xff, G: 0xff, B: 0xff, A: 0x48}
	lo := colorN{A: 0x55}
	fillRect(gtx.Ops, image.Rect(0, 0, w-bv, bv), hi)
	fillRect(gtx.Ops, image.Rect(0, 0, bv, h-bv), hi)
	fillRect(gtx.Ops, image.Rect(bv, h-bv, w, h), lo)
	fillRect(gtx.Ops, image.Rect(w-bv, bv, w, h), lo)
}

// helpButton is the lobby's How to play: green and beveled so that a newcomer
// finds it, without the glint.
func (a *App) helpButton(gtx C, btn *widget.Clickable, label string) D {
	return hardShadow(gtx, func(gtx C) D {
		b := pixelize(material.Button(a.th, btn, label))
		b.Background = colNATSGreen
		b.Color = colBg
		dims := b.Layout(gtx)
		bevel(gtx, dims.Size.X, dims.Size.Y)
		return dims
	})
}

// secondaryButton is an outlined, less prominent action button.
func (a *App) secondaryButton(gtx C, btn *widget.Clickable, label string) D {
	return a.outlinedButton(gtx, btn, label, colAccent)
}

// dangerButton is secondaryButton in red, for destructive actions.
func (a *App) dangerButton(gtx C, btn *widget.Clickable, label string) D {
	return a.outlinedButton(gtx, btn, label, colErr)
}

func (a *App) outlinedButton(gtx C, btn *widget.Clickable, label string, col colorN) D {
	return hardShadow(gtx, func(gtx C) D {
		return outlined(gtx, pixelize(material.Button(a.th, btn, label)), col)
	})
}

// outlined lays b out in col on the panel's color, inside a border.
func outlined(gtx C, b material.ButtonStyle, col colorN) D {
	b.Background, b.Color = colPanel, col
	return widget.Border{Color: col, Width: unit.Dp(2)}.Layout(gtx, b.Layout)
}

// pixelLabelFit lays out a one-line pixel label, cut to a trailing "..." where
// it does not fit. Gio's own truncation lands at the start of the line with
// this face. The face is monospace, so the cut is a character count.
func (a *App) pixelLabelFit(gtx C, size unit.Sp, txt string, col colorN) D {
	l := a.pixel(size, txt, col)
	l.MaxLines = 1
	if full := a.pixelWidth(gtx, size, txt); full > gtx.Constraints.Max.X {
		runes := []rune(txt)
		per := float64(full) / float64(max(len(runes), 1))
		keep := max(1, int(float64(gtx.Constraints.Max.X)/per)-len("..."))
		if keep < len(runes) {
			l.Text = string(runes[:keep]) + "..."
		}
	}
	return l.Layout(gtx)
}

// pixelWidth measures txt in the pixel face on one line.
func (a *App) pixelWidth(gtx C, size unit.Sp, txt string) int {
	l := a.pixel(size, txt, colFg)
	l.MaxLines = 1
	return lineWidth(gtx, l.Layout)
}

// bodyWidth measures txt in the body face on one line.
func (a *App) bodyWidth(gtx C, txt string) int { return lineWidth(gtx, a.body(txt, colFg)) }

// measureWidget is the size w wants within the room there is. Nothing is drawn,
// but w must not be a live widget: it would spend its input.
func measureWidget(gtx C, w layout.Widget) image.Point {
	gtx.Constraints.Min = image.Point{}
	defer op.Record(gtx.Ops).Stop()
	return w(gtx).Size
}

// lineWidth is the width w wants with no limit on it.
func lineWidth(gtx C, w layout.Widget) int {
	gtx.Constraints.Max.X = 1 << 20
	return measureWidget(gtx, w).X
}

// hRow puts items on one line, gap apart.
func hRow(gap int, items ...layout.Widget) layout.Widget {
	return func(gtx C) D {
		var kids []layout.FlexChild
		for i, w := range items {
			if i > 0 {
				kids = append(kids, layout.Rigid(hSpacer(gap)))
			}
			kids = append(kids, layout.Rigid(w))
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx, kids...)
	}
}

// editorsSubmitted handles the editors' input and reports whether Enter was
// pressed in one.
func editorsSubmitted(gtx C, eds ...*widget.Editor) bool {
	submitted := false
	for _, ed := range eds {
		for ev, ok := ed.Update(gtx); ok; ev, ok = ed.Update(gtx) {
			if _, enter := ev.(widget.SubmitEvent); enter {
				submitted = true
			}
		}
	}
	return submitted
}

func (a *App) header(txt string) layout.Widget {
	return func(gtx C) D {
		l := a.pixel(unit.Sp(10), txt, colAccent)
		return layout.Inset{Bottom: unit.Dp(5)}.Layout(gtx, l.Layout)
	}
}

func (a *App) body(txt string, c colorN) layout.Widget {
	return func(gtx C) D {
		l := material.Body2(a.th, txt)
		l.Color = c
		return l.Layout(gtx)
	}
}

// winnerMark in a string is where markedText draws the winner's trophy. It is a
// control character, so no player name can contain it. The trophy is drawn
// because no font in reach has U+1F3C6. As a widget it cannot sit inside a
// wrapping paragraph, so archiveModeLine does without.
const winnerMark = "\x00"

// markedBody lays body text out with a trophy for each winnerMark. markedSpan
// is the same held to one line, for spansLine.
func (a *App) markedBody(txt string, col colorN, emph bool) layout.Widget {
	return a.markedText(txt, col, emph, 0)
}

func (a *App) markedSpan(txt string, col colorN, emph bool) layout.Widget {
	return a.markedText(txt, col, emph, 1)
}

// markedText places its pieces by hand on a shared baseline, as a Flex cannot
// align a bitmap to text. Each run gets the width left on the line, so a long
// one wraps under itself, and the result reports the first run's baseline like
// a plain label.
func (a *App) markedText(txt string, col colorN, emph bool, maxLines int) layout.Widget {
	run := func(s string) layout.Widget {
		return func(gtx C) D {
			l := material.Body2(a.th, s)
			l.Color, l.MaxLines = col, maxLines
			if emph {
				l.Font.Weight, l.Font.Style = font.Bold, font.Italic
			}
			return l.Layout(gtx)
		}
	}
	return func(gtx C) D {
		parts := strings.Split(txt, winnerMark)
		if len(parts) == 1 {
			return run(txt)(gtx)
		}
		// Each piece at its own size: a Flexed slot's minimum would stretch the
		// first run to the whole slot.
		avail := gtx.Constraints.Max.X
		gtx.Constraints.Min = image.Point{}
		// The ascent sizes and seats the trophy.
		ascent := 0
		for _, p := range parts {
			if p != "" {
				m := op.Record(gtx.Ops)
				d := run(p)(gtx)
				m.Stop()
				ascent = max(ascent, d.Size.Y-d.Baseline)
			}
		}
		gap := gtx.Dp(3)
		x, bottom, baseline := 0, 0, -1
		place := func(w layout.Widget, trophy bool) {
			cgtx := gtx
			cgtx.Constraints.Max.X = max(0, avail-x)
			m := op.Record(gtx.Ops)
			d := w(cgtx)
			call := m.Stop()
			y := ascent - d.Size.Y // the trophy stands on the baseline
			if !trophy {
				y = ascent - (d.Size.Y - d.Baseline)
				if baseline < 0 {
					baseline = d.Baseline
				}
			}
			func() {
				defer op.Offset(image.Pt(x, y)).Push(gtx.Ops).Pop()
				call.Add(gtx.Ops)
			}()
			x += d.Size.X
			bottom = max(bottom, y+d.Size.Y)
			if trophy {
				x += gap
			}
		}
		for i, p := range parts {
			if i > 0 {
				place(glyphWidget(glyphTrophy, gtx.Metric.PxToDp(ascent), col), true)
			}
			if p != "" {
				place(run(p), false)
			}
		}
		return D{Size: image.Pt(x, bottom), Baseline: max(0, bottom-ascent)}
	}
}

// modalW is a modal's width: want, or what a narrow screen has less a margin.
func modalW(gtx C, want unit.Dp) int {
	return min(gtx.Dp(want), max(gtx.Constraints.Max.X-gtx.Dp(12), gtx.Dp(1)))
}

// modalBox centres w in a modal's frame, at most want wide.
func modalBox(gtx C, want, pad unit.Dp, border colorN, w layout.Widget) D {
	return layout.Center.Layout(gtx, func(gtx C) D {
		gtx.Constraints.Max.X = modalW(gtx, want)
		return framedBox(gtx, pad, border, w)
	})
}

func framedBox(gtx C, pad unit.Dp, border colorN, w layout.Widget) D {
	return hardShadow(gtx, func(gtx C) D {
		return widget.Border{Color: border, Width: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
			return background(gtx, colBg, func(gtx C) D {
				return layout.UniformInset(pad).Layout(gtx, w)
			})
		})
	})
}

// modalOver draws modal over screen, under a scrim that keeps presses off it.
func (a *App) modalOver(gtx C, screen, modal layout.Widget) D {
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(screen),
		layout.Expanded(a.modalScrim),
		layout.Stacked(func(gtx C) D {
			gtx.Constraints.Min = gtx.Constraints.Max
			return modal(gtx)
		}),
	)
}

// modalScrim covers the screen under a modal and takes the presses meant for it.
func (a *App) modalScrim(gtx C) D {
	size := gtx.Constraints.Max
	defer clip.Rect{Max: size}.Push(gtx.Ops).Pop()
	event.Op(gtx.Ops, &a.scrimTag)
	for range drain[event.Event](gtx, pointer.Filter{Target: &a.scrimTag, Kinds: pointer.Press | pointer.Release}) {
	}
	fillRect(gtx.Ops, image.Rectangle{Max: size}, withAlpha(colBg, 0.75))
	return D{Size: size}
}

func bordered(gtx C, w layout.Widget) D {
	return widget.Border{Color: colBorder, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
		return layout.UniformInset(unit.Dp(4)).Layout(gtx, w)
	})
}

func statusText(s lobby.PresenceStatus) string {
	switch s {
	case lobby.StatusInGame:
		return "In Game"
	case lobby.StatusSpectating:
		return "Spectating"
	default:
		return "In Lobby"
	}
}

// shortID is how a game is named on screen: its name, or a generated ID's first
// group.
func shortID(id string) string {
	if config.IsGameName(id) {
		return id
	}
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func sortedGames(m map[string]lobby.GameListing) []lobby.GameListing {
	return slices.SortedFunc(maps.Values(m), func(a, b lobby.GameListing) int { return b.CreatedAt.Compare(a.CreatedAt) })
}

func sortedPlayers(m map[string]lobby.PlayerPresence) []lobby.PlayerPresence {
	return slices.SortedFunc(maps.Values(m), func(a, b lobby.PlayerPresence) int { return cmp.Compare(a.Name, b.Name) })
}

// gameShape names a game's type the way the wizard offers it.
func gameShape(g lobby.GameListing) string {
	switch {
	case g.Mode == config.ModeCooperative && g.IndividualScoring():
		return "competitive · one board"
	case g.Mode == config.ModeCooperative:
		return "co-op"
	default:
		return g.Mode.String()
	}
}

// canShareGame reports whether a game's row offers Share. An open game can be
// shared even when full, as its seats free up when players leave.
func canShareGame(g lobby.GameListing, abandoned bool) bool {
	joinable, _ := joinGating(g)
	return !g.InviteOnly && joinable && !abandoned
}

// joinGating reports whether a game takes joiners, and whether it also has a
// free seat. An open game takes them while it runs too, but not during the
// countdown.
func joinGating(g lobby.GameListing) (joinable, canJoin bool) {
	joinable = g.Status == config.GameStatusCreated || g.Status == config.GameStatusStarting ||
		(g.Dynamic() && g.Status == config.GameStatusInProgress)
	_, _, free := g.FreeSeat(0)
	if g.Mode == config.ModeTeams {
		free = len(g.Players) < g.PlayerCount
	}
	return joinable, joinable && free
}
