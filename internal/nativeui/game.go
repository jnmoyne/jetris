package nativeui

import (
	"fmt"
	"image"
	"maps"
	"slices"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/lobby"
	"jetris/internal/render"
	"jetris/internal/voice"
)

// gameView is the frame's snapshot of the fields the pump goroutines write,
// taken under a.mu.
type gameView struct {
	score, level int
	award        awardBanner // the last scored clear on this board

	teamNames            []string // teams: read through teamName
	teamScores           []int    // teams, by index: read through teamScore (empty before the first stats update)
	teamLevels           []int    // teams, by index: read through teamLevel
	rtt                  time.Duration
	linkDown             time.Duration // how long the NATS link has been down (0 = up)
	status               string
	countdown            int
	countdownAt          time.Time
	gameOver, won        bool
	finished             bool   // over for everyone: its replay can be pinned and shared
	pinned               bool   // whether that replay is pinned
	gameOverNote         string // a refused pin
	myReady              bool
	readyNote            string // what the start still waits for
	players, readyPlayer []lobby.PlayerSummary
	flash                map[[2]int]time.Time
	casWant              map[[2]int]time.Time         // own board: where a rejected step wanted the piece
	casKickAt            time.Time                    // own board: CAS-recoil epoch (zero = idle)
	casKickFrom          [2]float64                   // own board: where the snap-back starts, in cells from the piece
	specFlash            map[int]map[[2]int]time.Time // spectator: flashes by board (playerIdx or team)
	flashActive          bool
	rowStrobes           map[int]rowStrobe         // own board: clears and landed garbage
	specRowStrobes       map[int]map[int]rowStrobe // spectator: strobes by board
	shakeStart           time.Time                 // own board: garbage-shake epoch (zero = idle)
	fireworks            *fireworksShow            // nil unless this player/team won
	outcome              liveOutcome               // the decided game's reveal: a spectator's or a winner's
	// By player ID, the local player's live.
	playerScores, playerLines map[string]int
	me                        string // empty for a spectator
	perSeat                   bool   // scored per seat, so the scoreboard is a ranking
	// Which of the two holds the keys while they drive the piece.
	boardFocused, chatFocused bool
	voice                     voice.Snapshot
}

func (v gameView) teamName(t int) string { return config.TeamName(v.teamNames, t) }

// teamScore and teamLevel answer 0 before the first stats update and for an
// index out of range.
func (v gameView) teamScore(team int) int {
	if team < 0 || team >= len(v.teamScores) {
		return 0
	}
	return v.teamScores[team]
}

func (v gameView) teamLevel(team int) int {
	if team < 0 || team >= len(v.teamLevels) {
		return 0
	}
	return v.teamLevels[team]
}

// pruned drops m's expired entries and returns a copy of what is left, for
// the frame to read outside a.mu.
func pruned[K comparable, V any](m map[K]V, expired func(K, V) bool) map[K]V {
	maps.DeleteFunc(m, expired)
	return maps.Clone(m)
}

// prunedBoards is pruned over a map per board, dropping the empty ones.
func prunedBoards[K comparable, V any](boards map[int]map[K]V, expired func(K, V) bool) map[int]map[K]V {
	out := make(map[int]map[K]V, len(boards))
	for board, m := range boards {
		if left := pruned(m, expired); len(left) > 0 {
			out[board] = left
		} else {
			delete(boards, board)
		}
	}
	return out
}

func (a *App) snapshotGame(now time.Time) gameView {
	flashOver := func(_ [2]int, at time.Time) bool { return now.Sub(at) >= flashDur }
	strobeOver := func(_ int, s rowStrobe) bool { return now.Sub(s.start) >= rowStrobeDur }
	a.mu.Lock()
	defer a.mu.Unlock()
	var teamNames []string
	if a.eng != nil {
		teamNames = a.eng.TeamNames()
	}
	flash, casWant := pruned(a.flash, flashOver), pruned(a.casWant, flashOver)
	specFlash := prunedBoards(a.specFlash, flashOver)
	return gameView{
		score:     a.score,
		level:     a.level,
		award:     a.award,
		teamNames: teamNames,

		teamScores:     a.teamScores,
		teamLevels:     a.teamLevels,
		rtt:            a.rtt,
		linkDown:       linkDownFor(a.linkDownAt, now),
		status:         a.gameStatus,
		countdown:      a.countdown,
		countdownAt:    a.countdownAt,
		gameOver:       a.gameOver,
		gameOverNote:   a.gameOverNote,
		finished:       a.gameStatus == string(config.GameStatusFinished) || a.gameStatus == string(config.GameStatusArchived),
		won:            a.won,
		myReady:        a.myReady,
		readyNote:      a.readyNote,
		players:        slices.Clone(a.gamePlayers),
		readyPlayer:    slices.Clone(a.readyPlayers),
		flash:          flash,
		casWant:        casWant,
		casKickAt:      a.casKickAt,
		casKickFrom:    a.casKickFrom,
		specFlash:      specFlash,
		flashActive:    len(flash) > 0 || len(casWant) > 0 || len(specFlash) > 0,
		rowStrobes:     pruned(a.rowStrobes, strobeOver),
		specRowStrobes: prunedBoards(a.specRowStrobes, strobeOver),
		shakeStart:     a.shakeStart,
		fireworks:      a.fireworks,
	}
}

func (a *App) layoutGame(gtx C) D {
	return a.layoutGameEngine(gtx, a.getEngine())
}

// layoutGameEngine is the game screen over eng: the live game's, or the tour's,
// whose input is held off while the tour is up.
func (a *App) layoutGameEngine(gtx C, eng *engine.Engine) D {
	if eng == nil {
		return D{}
	}
	mode := eng.Mode()
	gmode := eng.GameMode()
	live := !a.tutorialUp()

	view := a.snapshotGame(gtx.Now)
	view.playerScores, view.playerLines, view.me = frameScores(eng)
	view.perSeat = perSeatScored(gmode, eng.IndividualScoring())
	if view.finished && live {
		view.pinned = a.replayPinned(eng.GameID()) // outside a.mu
	}
	view.outcome = a.resolveOutcome(eng, view, gmode, gtx.Now)
	view.voice = a.voiceFrame(a.voiceChannel())
	started := view.status == string(config.GameStatusInProgress)
	// playing: the keys drive the piece. Only then do the board and the chat
	// compete for them; otherwise the chat editor is their only consumer.
	seated := mode == engine.ModePlayer && started && live
	playing := seated && !view.gameOver
	a.handleGameFocus(gtx, eng, playing) // must come first in the frame
	// The Send button counts as the chat: a press leaves it focused for one
	// frame.
	view.chatFocused = playing && (gtx.Source.Focused(&a.gameChatEd) || gtx.Source.Focused(&a.gameChatBtn))
	view.boardFocused = playing && !view.chatFocused
	// Before every handler that can hard-drop, so drops are judged against the
	// board as this frame finds it.
	a.observeDropGuard(gtx, eng, seated)
	if seated {
		a.handleKeys(gtx, eng)
	}
	// On the keyboard's gate, not the chat's: a pad cannot type. Called every
	// frame so presses made before the start are dropped.
	a.handleGamepad(gtx, eng, seated)
	// Before the pad and the gestures, which measure the layout it changes.
	a.handleFormClicks(gtx, eng)
	// Only the leave modal takes the game away; the bar's columns never stop
	// play.
	reachable := playing && !a.confirmLeave
	a.handlePadClicks(gtx, eng, reachable)
	a.handlePadShift(gtx, eng, reachable)
	a.handleAutoShift(gtx, eng, seated)
	a.handleGestures(gtx, eng, reachable)

	if a.readyBtn.Clicked(gtx) && live {
		go a.toggleReady()
	}
	// The share modal scrims the screen, so Back is not answered under it.
	shareUp := live && a.handleGameOverActions(gtx, eng.GameID())
	if a.backBtn.Clicked(gtx) && live && !shareUp {
		// Only leaving a running game asks first: the seat is kept, but the
		// board plays on.
		if playing {
			a.confirmLeave = true
			a.leaveFreesSeat = a.currentGameOpen()
		} else {
			go a.leaveCurrentGame()
		}
	}
	if a.leaveYesBtn.Clicked(gtx) && live {
		a.confirmLeave = false
		go a.leaveCurrentGame()
	}
	if a.leaveNoBtn.Clicked(gtx) {
		a.confirmLeave = false
	}
	if live {
		a.handleGameChatSubmit(gtx, eng)
	}
	fireworks := view.fireworks.active(gtx.Now)
	if view.flashActive || len(view.rowStrobes) > 0 || len(view.specRowStrobes) > 0 ||
		gtx.Now.Sub(view.shakeStart) < shakeDur ||
		countdownVisible(view, mode) && gtx.Now.Sub(view.countdownAt) < countdownAnimDur ||
		view.award.visible(gtx.Now) || fireworks || view.outcome.decided {
		animate(gtx)
	}
	voiceRepaints(gtx, view.voice, a.hudVisible())

	// The consumer-side message tap reads msgShow off its own goroutines.
	showMsgs := a.showMsgs.Value
	a.mu.Lock()
	a.msgShow = showMsgs
	a.mu.Unlock()
	if mode == engine.ModePlayer {
		eng.SetPublishMode(publishModeOf(a.labAsync()))
		eng.SetInflightLimit(labInflight)
	}

	root := func(gtx C) D { return a.gameScreen(gtx, eng, view, mode, gmode, showMsgs) }
	base := root
	if fireworks {
		// Pure paint ops: clicks and typing still reach the widgets underneath.
		base = func(gtx C) D {
			return layout.Stack{}.Layout(gtx,
				layout.Stacked(root),
				layout.Expanded(func(gtx C) D { return fireworksOverlay(gtx, view.fireworks) }),
			)
		}
	}
	screen := base
	if shareUp {
		screen = func(gtx C) D { return a.shareModalOver(gtx, base) }
	}
	if a.confirmLeave {
		screen = func(gtx C) D { return a.modalOver(gtx, base, a.confirmLeaveOverlay) }
	}
	// The whole screen is the board's key and pointer target: any press the
	// chat does not claim hands it the keys.
	return pointerArea(gtx, &a.boardTag, screen)
}

func (a *App) confirmLeaveOverlay(gtx C) D {
	return modalBox(gtx, 420, 22, colErr, func(gtx C) D {
		after := "you can rejoin it from the lobby."
		if a.leaveFreesSeat {
			after = "your piece is taken off the board and your seat is free for anyone; you can join again from the lobby."
		}
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(13), "LEAVE GAME?", colErr).Layout),
			layout.Rigid(spacer(10)),
			layout.Rigid(a.body("Are you sure you want to leave? The game keeps going —", colFg)),
			layout.Rigid(a.body(after, colFg)),
			layout.Rigid(spacer(16)),
			layout.Rigid(hRow(10,
				func(gtx C) D { return a.dangerButton(gtx, &a.leaveYesBtn, "Yes, leave") },
				func(gtx C) D { return a.secondaryButton(gtx, &a.leaveNoBtn, "No, keep playing") },
			)),
		)
	})
}

// handleGameChatSubmit sends the chat line on Send or Enter.
func (a *App) handleGameChatSubmit(gtx C, eng *engine.Engine) {
	send := a.gameChatBtn.Clicked(gtx)
	if !editorsSubmitted(gtx, &a.gameChatEd) && !send {
		return
	}
	if text := strings.TrimSpace(a.gameChatEd.Text()); text != "" {
		a.gameChatEd.SetText("")
		go a.sendGameChat(eng, text)
	}
}

// gameChatPanel is the chat strip under the board: this game's messages with
// the lobby's folded in. A line typed here goes to the game, or to the lobby
// when it starts with "@lobby". The ring and the hint say who holds the keys
// (handleGameFocus).
func (a *App) gameChatPanel(gtx C, eng *engine.Engine, view gameView) D {
	msgs := a.gameChatLog(eng.GameID())
	a.chatSeen = len(msgs) // clears the bar's unread dot

	hint := "Message… (start with @lobby to message the lobby)"
	focusHint := "Message… (Esc, Tab or click the board to play again; @lobby messages the lobby)"
	boardHint := "Click here to chat — the keys are driving your piece; Tab to switch focus"
	if a.form.compact {
		hint, focusHint, boardHint = "Message…", "Message… (@lobby for the lobby)", "Tap to chat"
	}
	ring := colorN{} // transparent unless the chat holds the keys
	switch {
	case view.chatFocused:
		hint = focusHint
		ring = colFocus
	case view.boardFocused:
		hint = boardHint
	}

	log := func(gtx C) D {
		return a.chatLogBox(gtx, &a.gameChatList, len(msgs), func(i int) (string, colorN) {
			return chatLine(msgs[i])
		})
	}
	composer := func(gtx C) D {
		return a.chatComposer(gtx, &a.gameChatEd, &a.gameChatBtn, hint)
	}

	return a.tutMark(gtx, tutGameChat, func(gtx C) D {
		return pointerArea(gtx, &a.chatTag, func(gtx C) D {
			return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12), Bottom: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(a.header("CHAT")),
					layout.Rigid(func(gtx C) D {
						return focusRing(gtx, ring, func(gtx C) D {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(log),
								layout.Rigid(spacer(6)),
								layout.Rigid(composer),
							)
						})
					}),
				)
			})
		})
	})
}

// chatLogBox is the scrolling conversation of both chat strips: the strip's
// full width, and at least 96 dp tall or 12% of the room given.
func (a *App) chatLogBox(gtx C, lst *widget.List, n int, line func(i int) (string, colorN)) D {
	gtx.Constraints.Min.X = gtx.Constraints.Max.X
	return bordered(gtx, func(gtx C) D {
		gtx.Constraints.Max.Y = min(gtx.Constraints.Max.Y, max(gtx.Dp(96), gtx.Constraints.Max.Y*12/100))
		return material.List(a.th, lst).Layout(gtx, n, func(gtx C, i int) D {
			txt, col := line(i)
			return layout.Inset{Top: unit.Dp(2), Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx, a.body(txt, col))
		})
	})
}

// chatComposer is the editor and Send under the log, in both strips.
func (a *App) chatComposer(gtx C, ed *widget.Editor, send *widget.Clickable, hint string) D {
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Flexed(1, func(gtx C) D { return a.editorBox(gtx, ed, hint) }),
		layout.Rigid(hSpacer(6)),
		layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, send, "Send") }),
	)
}

// gameChatLog is what the game's chat panel shows (inGameChat).
func (a *App) gameChatLog(gameID string) []lobby.ChatMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	msgs := make([]lobby.ChatMessage, 0, len(a.chatLog))
	for _, m := range a.chatLog {
		if inGameChat(m, gameID) {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

// inGameChat admits the game's own messages and the lobby's (GameID ""), but
// not the lobby's join/leave notices.
func inGameChat(m lobby.ChatMessage, gameID string) bool {
	return !m.System && (m.GameID == gameID || m.GameID == "")
}

// focusRing frames w with a 3 dp ring in col. The padding is always there, so
// the layout does not depend on who holds the keys.
func focusRing(gtx C, col colorN, w layout.Widget) D {
	return widget.Border{Color: col, Width: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
		return layout.UniformInset(unit.Dp(6)).Layout(gtx, w)
	})
}

func chatLine(m lobby.ChatMessage) (string, colorN) {
	name := m.Name
	if m.Spectator {
		name += " (spec)"
	}
	if m.GameID == "" {
		return fmt.Sprintf("@lobby %s: %s", name, m.Text), colLobby
	}
	return fmt.Sprintf("%s: %s", name, m.Text), colFg
}

// session is the player's name and the server's, either "" when unknown.
func (a *App) session() (name, server string) {
	if lb := a.getLobby(); lb != nil {
		name = lb.PlayerName()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return name, a.connName
}

// sessionLine names the player and the server this session is on.
func (a *App) sessionLine(gtx C) D {
	name, server := a.session()
	if server == "" {
		return D{}
	}
	const size = unit.Sp(8)
	return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx C) D {
		// The name goes over the server where one line does not fit: half a
		// server name says nothing.
		if name == "" {
			return a.pixelLabelFit(gtx, size, "@ "+server, colMuted)
		}
		if line := name + " @ " + server; a.pixelWidth(gtx, size, line) <= gtx.Constraints.Max.X {
			return a.pixelLabelFit(gtx, size, line, colMuted)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return a.pixelLabelFit(gtx, size, name, colMuted) }),
			layout.Rigid(func(gtx C) D { return a.pixelLabelFit(gtx, size, "@ "+server, colMuted) }),
		)
	})
}

// gameHUD is the menu column's content, at its own height (hudColumn scrolls
// it); slotY is the height the column shows at once.
func (a *App) gameHUD(gtx C, eng *engine.Engine, view gameView, mode engine.Mode, gmode config.GameMode, slotY int) D {
	started := view.status == string(config.GameStatusInProgress)
	modeLabel := "Cooperative"
	switch gmode {
	case config.ModeCompetitive:
		modeLabel = "Competitive"
	case config.ModeTeams:
		modeLabel = "Teams"
		if mode != engine.ModeSpectator {
			modeLabel += " · TEAM " + eng.TeamName(eng.TeamIdx())
		}
	}
	if mode == engine.ModeSpectator {
		modeLabel = "Spectating · " + modeLabel
	}

	children := []layout.FlexChild{
		layout.Rigid(func(gtx C) D {
			return a.pixelLabelFit(gtx, unit.Sp(11), modeLabel, colAccent)
		}),
		layout.Rigid(a.sessionLine),
		layout.Rigid(spacer(10)),
		layout.Rigid(a.tutMarked(tutHUDStats, func(gtx C) D { return a.legend(gtx, eng, view, gmode) })),
		layout.Rigid(spacer(14)),
	}
	stat := func(w layout.Widget) {
		children = append(children, layout.Rigid(a.tutMarked(tutHUDStats, w)))
	}

	if gmode == config.ModeTeams {
		// Spectators have no own team to highlight, and read each team's level
		// inline.
		for t := range eng.TeamCount() {
			valCol := colFg
			if mode != engine.ModeSpectator && t == eng.TeamIdx() {
				valCol = colAccent
			}
			val := fmt.Sprintf("%d", view.teamScore(t))
			if mode == engine.ModeSpectator {
				val = fmt.Sprintf("%d · lvl %d", view.teamScore(t), view.teamLevel(t))
			}
			stat(a.hudStatColored("TEAM "+eng.TeamName(t), val, valCol))
		}
	} else if !(mode == engine.ModeSpectator && view.perSeat) {
		// No score of their own: the legend ranks every seat's.
		stat(a.hudStat("SCORE", view.score))
	}
	if !(mode == engine.ModeSpectator && (gmode == config.ModeTeams || gmode == config.ModeCompetitive)) {
		// Those spectators read each board's level inline.
		stat(a.hudStat("LEVEL", view.level))
	}
	if tier := eng.Survival(); tier != config.SurvivalNone {
		stat(a.hudStatColored("SURVIVAL", strings.ToUpper(tier.String()), colOrange))
		children = append(children, layout.Rigid(func(gtx C) D {
			if started && !view.gameOver {
				animate(gtx)
			}
			return a.hudStatColored("SURVIVED", formatSurvived(eng.Survived()), colGold)(gtx)
		}))
	}
	if lines, goal := eng.GoalProgress(); goal > 0 {
		// A teams spectator has no playfield: every team's count against the
		// goal.
		if gmode == config.ModeTeams && mode == engine.ModeSpectator {
			var parts []string
			for t := range eng.TeamCount() {
				lines, _ := eng.TeamGoalProgress(t)
				parts = append(parts, fmt.Sprintf("%s %d", eng.TeamName(t), lines))
			}
			stat(a.hudStatText("LINES", joinParts(parts)+fmt.Sprintf(" / %d", goal)))
		} else {
			stat(a.hudStatText("LINES", fmt.Sprintf("%d / %d", lines, goal)))
		}
	}

	if mode == engine.ModePlayer {
		stat(a.hudStatColored("Batch RTT", formatRTT(view.rtt), rttColor(view.rtt)))
	}
	if view.linkDown > 0 {
		// Every move is waiting on the NATS link.
		children = append(children, layout.Rigid(func(gtx C) D {
			animate(gtx)
			return a.hudStatColored("LINK", "LOST "+formatLinkDown(view.linkDown), colOrange)(gtx)
		}))
	}

	if mode == engine.ModePlayer && !started && !view.gameOver {
		children = append(children,
			layout.Rigid(spacer(14)),
			layout.Rigid(func(gtx C) D { return a.readyList(gtx, view) }),
		)
	}

	children = append(children,
		layout.Rigid(spacer(14)),
		layout.Rigid(func(gtx C) D { return a.voiceSection(gtx, view.voice, a.voiceRoomName(eng, view.voice)) }),
	)
	if mode == engine.ModePlayer {
		children = append(children,
			layout.Rigid(spacer(12)),
			layout.Rigid(a.tutMarked(tutHUDLab, a.labToggles)),
			layout.Rigid(spacer(12)),
			layout.Rigid(a.handlingKnobs),
		)
		for _, s := range a.controlsSections(eng.HoldEnabled(), false) {
			children = append(children,
				layout.Rigid(spacer(16)),
				layout.Rigid(a.tutMarked(tutControls, func(gtx C) D {
					// A key label given the column's width as its minimum would
					// report it, and controlsHint aligns the moves past the
					// widest key.
					gtx.Constraints.Min = image.Point{}
					return a.controlsHint(gtx, s)
				})),
			)
		}
	}
	children = append(children,
		layout.Rigid(spacer(16)),
		layout.Rigid(a.tutMarked(tutHUDMsgs, func(gtx C) D {
			cb := material.CheckBox(a.th, &a.showMsgs, "Show NATS messages")
			cb.Color = colFg
			cb.IconColor = colAccent
			return cb.Layout(gtx)
		})),
	)

	// The NATS tag goes at the column's foot, or under the last part once the
	// parts run past slotY.
	gtx.Constraints.Min.Y = 0
	macro := op.Record(gtx.Ops)
	topD := layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	topCall := macro.Stop()
	macro = op.Record(gtx.Ops)
	tagD := layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(a.natsTag(22, 10)),
		layout.Flexed(1, func(gtx C) D {
			// The version plate, whose usual corner is the bar's here.
			update, _ := a.update()
			col := colMuted
			if update != "" {
				col = colGold
			}
			return layout.E.Layout(gtx, func(gtx C) D {
				gtx.Constraints.Min.Y = 0
				return a.pixelLabelFit(gtx, unit.Sp(8), versionLabel(update), col)
			})
		}),
	)
	tagCall := macro.Stop()
	tagY := max(topD.Size.Y+gtx.Dp(20), slotY-tagD.Size.Y)
	topCall.Add(gtx.Ops)
	defer op.Offset(image.Pt(0, tagY)).Push(gtx.Ops).Pop()
	tagCall.Add(gtx.Ops)
	return D{Size: image.Pt(gtx.Constraints.Max.X, tagY+tagD.Size.Y)}
}

type controlsSection struct {
	header string
	note   string
	rows   []controlsRow
}

// controlsRow is one mapping. btn opens the key bindings dialog from the
// lobby's KEYS rows; nil elsewhere.
type controlsRow struct {
	key, move string
	btn       *widget.Clickable
}

// controlsSections is the legend's content, for the game's menu and the
// lobby's. A touch player reads the gestures first. hold adds the hold key and
// gesture, which only a game with that rule can promise; editable turns the
// KEYS rows into buttons that open the key bindings dialog.
func (a *App) controlsSections(hold, editable bool) []controlsSection {
	// A row per move of the player's scheme, then Tab.
	var keys []controlsRow
	for i, line := range keyLines {
		if i == keyHoldLine && !hold {
			continue
		}
		row := controlsRow{key: a.keys.lineKeys(i), move: line.move}
		if editable {
			row.btn = &a.keysLineBtns[i]
		}
		keys = append(keys, row)
	}
	keys = append(keys, controlsRow{key: "TAB", move: "chat / board"})
	touch := []controlsRow{{key: "swipe ← →", move: "move"}, {key: "tap ◀", move: "rotate CCW"}, {key: "tap ▶", move: "rotate CW"}, {key: "2-finger tap", move: "rotate 180"}, {key: "drag ↓", move: "soft drop"}, {key: "flick ↓", move: "hard drop"}}
	if hold {
		touch = append(touch, controlsRow{key: "swipe ↑", move: "hold"})
	}
	sections := []controlsSection{{header: "KEYS", rows: keys}, {header: "TOUCH", rows: touch}}
	if editable {
		sections[0].note = "(click a line to change its keys)"
	}
	if a.touchUI {
		sections[0], sections[1] = sections[1], sections[0]
	}
	// Only once a controller has been seen.
	if a.gamepadSeen {
		sections = append(sections, controlsSection{header: "GAMEPAD", rows: gamepadRows(hold)})
	}
	return sections
}

// controlsHint draws one section of the legend, the moves lined up past the
// widest key. A row with a button is pressable across the whole width.
func (a *App) controlsHint(gtx C, sec controlsSection) D {
	const size = unit.Sp(8)
	keyW := 0
	for _, r := range sec.rows {
		macro := op.Record(gtx.Ops)
		keyW = max(keyW, a.pixel(size, r.key, colFg).Layout(gtx).Size.X)
		macro.Stop()
	}
	keyW += gtx.Sp(size) // a glyph of air before the move
	kids := []layout.FlexChild{
		layout.Rigid(a.pixel(unit.Sp(9), sec.header, colAccent).Layout),
		layout.Rigid(spacer(2)),
	}
	if sec.note != "" {
		kids = append(kids, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
				return a.pixelLabelFit(gtx, unit.Sp(8), sec.note, colMuted)
			})
		}))
	}
	for _, r := range sec.rows {
		row := func(gtx C) D {
			return layout.Inset{Top: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						gtx.Constraints.Min.X = keyW
						return a.pixel(size, r.key, colFg).Layout(gtx)
					}),
					layout.Rigid(a.pixel(size, r.move, colMuted).Layout),
				)
			})
		}
		if r.btn != nil {
			plain := row
			row = func(gtx C) D {
				return material.Clickable(gtx, r.btn, func(gtx C) D {
					d := plain(gtx)
					d.Size.X = max(d.Size.X, gtx.Constraints.Max.X)
					return d
				})
			}
		}
		kids = append(kids, layout.Rigid(row))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
}

func (a *App) legend(gtx C, eng *engine.Engine, view gameView, gmode config.GameMode) D {
	var children []layout.FlexChild

	oc := view.outcome
	// A board scored per seat ranks the players by score. A shared one lists
	// each member's contribution, muted, in roster order. A competitive
	// spectator, who has no LEVEL stat, reads each level here.
	spectator := eng.InitialMode() == engine.ModeSpectator
	var ranked map[string]int // set: the rows rank by it
	if view.perSeat {
		ranked = view.playerScores
	}
	playerRow := func(i int, p lobby.PlayerSummary) layout.FlexChild {
		return layout.Rigid(func(gtx C) D {
			elim := (gmode == config.ModeCompetitive || gmode == config.ModeTeams) && eng.IsEliminated(p.PlayerID)
			name := agentName(p.Name, p.Agent)
			contribution := ""
			if view.perSeat {
				name = fmt.Sprintf("%s  %d", name, view.playerScores[p.PlayerID])
				if spectator && gmode == config.ModeCompetitive {
					name += fmt.Sprintf(" · lvl %d", engine.PlayerLevel(view.playerLines[p.PlayerID]))
				}
			} else {
				contribution = fmt.Sprintf("%d", view.playerScores[p.PlayerID])
			}
			textCol, won := colFg, false
			switch {
			case oc.wins(p.PlayerID):
				name, textCol, won = winnerMark+name, colGold, true
			case oc.decided:
				textCol = render.PlayerColorRGBA(i)
			case elim:
				name += " (out)"
				textCol = colMuted
			case view.perSeat && p.PlayerID == view.me:
				textCol = colAccent
			}
			ration := eng.PieceSetForSlot(playfieldSlot(gmode, p))
			return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx C) D { return swatch(gtx, render.PlayerColorRGBA(i), 12) }),
							layout.Rigid(hSpacer(6)),
							layout.Rigid(a.boardLabel(name, textCol, won)),
							layout.Rigid(func(gtx C) D {
								if contribution == "" {
									return D{}
								}
								return layout.Inset{Left: unit.Dp(8)}.Layout(gtx, a.body(contribution, colMuted))
							}),
							layout.Rigid(a.speakerMark(view.voice, p.PlayerID, unit.Dp(12))),
						)
					}),
					layout.Rigid(func(gtx C) D {
						if len(ration) == 0 {
							return D{}
						}
						return layout.Inset{Left: unit.Dp(18), Top: unit.Dp(1)}.Layout(gtx, func(gtx C) D {
							return a.rationRow(gtx, ration)
						})
					}),
				)
			})
		})
	}

	if gmode == config.ModeTeams {
		// Swatch colors stay keyed by the GLOBAL roster index, matching
		// Cell.PlayerIdx on boards.
		teams := eng.TeamCount()
		for t := range teams {
			hdr := a.header("TEAM " + eng.TeamName(t))
			if oc.decided && oc.winTeam == t {
				hdr = func(gtx C) D {
					return layout.Inset{Bottom: unit.Dp(5)}.Layout(gtx, a.pixelEmph(unit.Sp(10), "TEAM "+eng.TeamName(t), colGold))
				}
			}
			children = append(children, layout.Rigid(hdr))
			for i, p := range view.players {
				if p.Team == t {
					children = append(children, playerRow(i, p))
				}
			}
			if t < teams-1 {
				children = append(children, layout.Rigid(spacer(6)))
			}
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	}

	children = append(children, layout.Rigid(a.header("PLAYERS")))
	for _, r := range legendOrder(view.players, ranked) {
		children = append(children, playerRow(r.idx, r.p))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
}

// playfieldSlot is the key of a player's piece ration (Engine.PieceSetForSlot).
func playfieldSlot(gmode config.GameMode, p lobby.PlayerSummary) int {
	if gmode == config.ModeTeams {
		return p.TeamSlot
	}
	return p.Seat
}

// engineSeats converts the roster for engine.SetRoster.
func engineSeats(players []lobby.PlayerSummary) []engine.Seat {
	seats := make([]engine.Seat, 0, len(players))
	for _, p := range players {
		seats = append(seats, engine.Seat{PlayerID: p.PlayerID, Seat: p.Seat, Team: p.Team, TeamSlot: p.TeamSlot})
	}
	return seats
}

// legendRow is a player and their roster index, which keys the swatch color.
type legendRow struct {
	idx int
	p   lobby.PlayerSummary
}

// legendOrder is the roster order or, when scores is set, best score first,
// ties in roster order.
func legendOrder(players []lobby.PlayerSummary, scores map[string]int) []legendRow {
	rows := make([]legendRow, 0, len(players))
	for i, p := range players {
		rows = append(rows, legendRow{i, p})
	}
	if scores != nil {
		slices.SortStableFunc(rows, func(a, b legendRow) int { return scores[b.p.PlayerID] - scores[a.p.PlayerID] })
	}
	return rows
}

// rankingLine is every seat's score, best first: "alice 1200 · bob 940".
func rankingLine(players []lobby.PlayerSummary, scores map[string]int) string {
	parts := make([]string, 0, len(players))
	for _, r := range legendOrder(players, scores) {
		parts = append(parts, fmt.Sprintf("%s %d", agentName(r.p.Name, r.p.Agent), scores[r.p.PlayerID]))
	}
	return joinParts(parts)
}

// perSeatScored reports whether each seat has its own score, so that the
// scoreboard is a ranking rather than one shared total.
func perSeatScored(gmode config.GameMode, individual bool) bool {
	return gmode == config.ModeCompetitive || (gmode == config.ModeCooperative && individual)
}

// frameScores is every seat's score and line count as the engine folded them
// from line_clear events. The local player's are read live: the folded ones lag
// by the echo's round trip. me is empty for a spectator. Call it without a.mu.
func frameScores(eng *engine.Engine) (scores, lines map[string]int, me string) {
	scores, lines = eng.PlayerScores(), eng.PlayerLines()
	if eng.InitialMode() == engine.ModeSpectator {
		return scores, lines, ""
	}
	me = eng.PlayerID()
	scores[me], lines[me] = eng.OwnScore(), eng.OwnLines()
	return scores, lines, me
}

// rationRow writes a seat's piece ration as letters in the pieces' colors.
func (a *App) rationRow(gtx C, set []game.PieceType) D {
	kids := make([]layout.FlexChild, 0, len(set)*2)
	for i, pt := range set {
		if i > 0 {
			kids = append(kids, layout.Rigid(hSpacer(3)))
		}
		kids = append(kids, layout.Rigid(a.pixel(unit.Sp(9), pt.String(), render.PieceLetterRGBA(pt)).Layout))
	}
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx, kids...)
}

// readyList is the pre-start roll call in the menu column.
func (a *App) readyList(gtx C, view gameView) D {
	var rows []layout.FlexChild
	for _, p := range view.readyPlayer {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, a.body(agentName(p.Name, p.Agent), colFg)),
					layout.Rigid(a.speakerMark(view.voice, p.PlayerID, unit.Dp(10))),
					layout.Rigid(hSpacer(8)),
					layout.Rigid(a.readyBadge(p.Ready)),
				)
			})
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

func (a *App) readyBadge(ready bool) layout.Widget {
	txt, col := "NOT READY", colErr
	if ready {
		txt, col = "READY", colGo
	}
	return func(gtx C) D {
		return background(gtx, col, func(gtx C) D {
			return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3), Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, a.pixel(unit.Sp(8), txt, colBg).Layout)
		})
	}
}

// ownBoardPlan fits the playfield in the slot gtx measures, leaving room for
// the wells, the move-buffer strip and the pad (fitBoardAndPad).
func (a *App) ownBoardPlan(gtx C, eng *engine.Engine, view gameView, mode engine.Mode) padPlan {
	snap := eng.Snapshot()
	player := mode == engine.ModePlayer
	showPad := player && !view.gameOver && a.padVisible()
	hold := eng.HoldEnabled()
	wells := sideWells{hold: player && hold, next: player && len(eng.NextPieces()) > 0}
	return a.fitBoardAndPad(gtx, snap.Width, boardRows(snap, eng.ShowHeadroom()), wells, player, showPad, hold)
}

func (a *App) gameBoardArea(gtx C, eng *engine.Engine, view gameView, mode engine.Mode, gmode config.GameMode) D {
	if mode == engine.ModeSpectator && (gmode == config.ModeCompetitive || gmode == config.ModeTeams) {
		inner := func(gtx C) D { return a.spectatorBoards(gtx, eng, view) }
		if gmode == config.ModeTeams {
			inner = func(gtx C) D { return a.spectatorTeamBoards(gtx, eng, view) }
		}
		// Centered here so that the boards do not jump to the top left, under
		// the slot's tight constraints, when the countdown's Stack goes away.
		content := func(gtx C) D { return layout.Center.Layout(gtx, inner) }
		if view.outcome.decided {
			// Beside the boards, never over them: the final playfields stay
			// visible.
			return a.spectatorEndingBeside(gtx, content, func(gtx C) D {
				return a.spectatorEnding(gtx, eng, view, gmode, func(gtx C) D {
					return a.spectatorResultBox(gtx, view, view.outcome, gmode)
				})
			})
		}
		if countdownVisible(view, mode) {
			return layout.Stack{Alignment: layout.Center}.Layout(gtx,
				layout.Expanded(content),
				layout.Stacked(func(gtx C) D { return a.countdownOverlay(gtx, view.countdown, view.countdownAt) }),
			)
		}
		return content(gtx)
	}

	player := mode == engine.ModePlayer
	started := view.status == string(config.GameStatusInProgress)
	playing := player && started && !view.gameOver
	// With the LAB switch on sync a player sees the consumer's echo; async, and
	// everyone else, the acked replica, a delivery ahead.
	snap := eng.Snapshot()
	if player && !a.labAsync() {
		snap = eng.EchoSnapshot()
	}
	localIdx := eng.PlayerIdx()
	if mode == engine.ModeSpectator {
		localIdx = -1
	}
	if player && (gmode == config.ModeCompetitive || gmode == config.ModeTeams || eng.Survival() != config.SurvivalNone) {
		a.detectGarbage(gtx, snap)
	}
	// Async draws the piece where it is headed and outlines where the acks have
	// it.
	var intent, acked map[[2]int]bool
	if playing && a.labAsync() {
		snap, intent, acked = optimisticBoard(eng, snap, localIdx)
	}
	// Derived from the snapshot being drawn, so the ghost follows the piece.
	var ghost map[[2]int]game.PieceType
	if playing && eng.ShowGhost() {
		ghost = ghostCells(snap, localIdx, gmode)
	}
	// Read off the snapshot being drawn, so the recoil follows the piece.
	var kick map[[2]int]bool
	if player {
		kick = a.trackRecoil(gtx, snap, localIdx, view.casKickAt)
	}
	// Read off the live queue, so the well's room is only reserved once the
	// engine's sequence is up.
	nextPieces := eng.NextPieces()
	showNext := player && len(nextPieces) > 0
	hold := player && eng.HoldEnabled()
	board := func(gtx C) D {
		showPad := player && !view.gameOver && a.padVisible()
		plan := a.ownBoardPlan(gtx, eng, view, mode)
		cell := plan.cell
		boardOnly := func(gtx C) D {
			fx := &boardFX{
				flash: view.flash, want: view.casWant, kick: kick, kickAt: view.casKickAt, kickFrom: view.casKickFrom,
				rows: view.rowStrobes, ghost: ghost, intent: intent, acked: acked,
			}
			if view.boardFocused {
				fx.frame = colFocus // the keys drive the piece
			}
			bw := a.boardWidget(snap, localIdx, cell, true, fx, gtx.Now, eng.ShowHeadroom())
			if view.outcome.decided {
				// Painted last over the fireworks, so the crown floats above
				// them, but never above a modal.
				crown := a.crownBoard
				if view.fireworks.active(gtx.Now) && !a.confirmLeave && !a.shareOpen {
					crown = a.crownBoardOnTop
				}
				bw = crown(view.outcome.fx(), gtx.Now)(bw, cell)
			}
			if dx := boardShakeOffset(cell, gtx.Now.Sub(view.shakeStart)); dx != 0 {
				// A pure paint offset: the layout does not move.
				inner := bw
				bw = func(gtx C) D {
					defer op.Offset(image.Pt(dx, 0)).Push(gtx.Ops).Pop()
					return inner(gtx)
				}
			}
			if !playfieldOverlayVisible(view, mode, gtx.Now) {
				return bw(gtx)
			}
			// Centered on the playfield, as an Expanded child of its size: a
			// "GO!" wider than a narrow board must not widen the board's slot.
			return layout.Stack{Alignment: layout.Center}.Layout(gtx,
				layout.Stacked(bw),
				layout.Expanded(func(gtx C) D {
					sz := gtx.Constraints.Min
					gtx.Constraints.Min = image.Point{}
					m := op.Record(gtx.Ops)
					d := a.playfieldOverlay(gtx, view, mode)
					call := m.Stop()
					defer op.Offset(image.Pt((sz.X-d.Size.X)/2, (sz.Y-d.Size.Y)/2)).Push(gtx.Ops).Pop()
					call.Add(gtx.Ops)
					return D{Size: sz}
				}),
			)
		}
		holdBox := a.tutMarked(tutGameHold, func(gtx C) D {
			held, has := eng.HeldPiece()
			return a.holdWell(gtx, held, has, eng.HoldUsed(), a.wellCell(cell))
		})
		nextBox := a.tutMarked(tutGameNext, func(gtx C) D { return a.nextWell(gtx, nextPieces, a.wellCell(cell)) })
		strip := a.tutMarked(tutGameStrip, func(gtx C) D {
			return a.bufferedMovesStrip(gtx, eng.BufferedBatches(), eng.BatchesTaken())
		})
		// The slot's full size: layout.Center stretches the column to it, and
		// the gesture surface claims the room left over.
		slot := gtx.Constraints.Min
		return layout.Center.Layout(gtx, func(gtx C) D {
			// HOLD left of the playfield and NEXT right, both centered on its
			// height, with a flanking pad outside them; the strip under the
			// playfield, below anything in the sides that it would overlap; a
			// pad that does not flank under the strip. evenSides keeps the
			// playfield in the middle, so toggling the pad does not move it.
			// flankGeom models this layout for the fit. Everything is recorded
			// first, since the positions follow from the sizes.
			rec := func(show bool, w layout.Widget) (D, op.CallOp) {
				if !show {
					return D{}, op.CallOp{}
				}
				m := op.Record(gtx.Ops)
				d := w(gtx)
				return d, m.Stop()
			}
			flank := showPad && plan.beside
			boardD, boardCall := rec(true, a.tutMarked(tutGameBoard, boardOnly))
			holdD, holdCall := rec(hold, holdBox)
			nextD, nextCall := rec(showNext, nextBox)
			dpadD, dpadCall := rec(flank, func(gtx C) D { return a.dpad(gtx, plan.padSizer, started) })
			faceD, faceCall := rec(flank, func(gtx C) D { return a.faceButtons(gtx, plan.padSizer, started, hold) })
			padD, padCall := rec(showPad && !flank, func(gtx C) D { return a.controlPad(gtx, plan.padSizer, started, hold) })
			stripD, stripCall := rec(player, strip)
			// Placed by its height with every tile two rows tall: an I is a row
			// shorter, and the well would move at every spawn.
			tall, _ := rec(showNext, func(gtx C) D {
				return a.nextWell(gtx, slices.Repeat([]game.PieceType{game.PieceT}, len(nextPieces)), a.wellCell(cell))
			})
			nextH := tall.Size.Y
			gaps := newFlankGaps(gtx)
			leftW, rightW := gaps.side(dpadD.Size.X, holdD.Size.X), gaps.side(faceD.Size.X, nextD.Size.X)
			// What hangs under the playfield may spill past either side.
			spill := max(0, (max(stripD.Size.X, padD.Size.X)-boardD.Size.X+1)/2)
			boardX, right := evenSides(max(leftW, spill), max(rightW, spill), boardD.Size.X, gtx.Constraints.Max.X)
			width := boardX + boardD.Size.X + right
			dpadX, faceX := boardX-leftW, boardX+boardD.Size.X+rightW-faceD.Size.X
			// On the compact screen the pads take the slot's far edges, where
			// the hands are, and the playfield stays dead center.
			if flank && a.form.compact {
				room := slot.X - gtx.Dp(4)
				room -= (room - boardD.Size.X) & 1 // the same margin either side, to the pixel
				if bx := (room - boardD.Size.X) / 2; room > width && bx >= max(leftW, rightW, spill) {
					boardX, width = bx, room
					dpadX, faceX = 0, room-faceD.Size.X
				}
			}
			holdX, nextX := boardX-gaps.well-holdD.Size.X, boardX+boardD.Size.X+gaps.well
			low := a.padsAtBottom()
			holdY, nextY := midTop(boardD.Size.Y, holdD.Size.Y), midTop(boardD.Size.Y, nextH)
			dpadY, faceY := padTop(boardD.Size.Y, dpadD.Size.Y, low), padTop(boardD.Size.Y, faceD.Size.Y, low)
			stripX := boardX + boardD.Size.X/2 - stripD.Size.X/2
			stripBase, bottom := boardD.Size.Y, boardD.Size.Y
			for _, p := range []struct{ x, y, w, h int }{
				{dpadX, dpadY, dpadD.Size.X, dpadD.Size.Y},
				{holdX, holdY, holdD.Size.X, holdD.Size.Y},
				{nextX, nextY, nextD.Size.X, nextH},
				{faceX, faceY, faceD.Size.X, faceD.Size.Y},
			} {
				if p.w == 0 {
					continue
				}
				bottom = max(bottom, p.y+p.h)
				if stripX < p.x+p.w && p.x < stripX+stripD.Size.X {
					stripBase = max(stripBase, p.y+p.h)
				}
			}
			stripY := stripBase + gtx.Dp(10)
			if player {
				bottom = max(bottom, stripY+stripD.Size.Y)
			}
			padX, padY := boardX+boardD.Size.X/2-padD.Size.X/2, bottom+gtx.Dp(10)
			if padD.Size.Y > 0 {
				bottom = padY + padD.Size.Y
			}
			size := image.Pt(width, bottom)
			place := func(x, y int, c op.CallOp) {
				defer op.Offset(image.Pt(x, y)).Push(gtx.Ops).Pop()
				c.Add(gtx.Ops)
			}
			// The gesture surface goes first, so the pad and the HOLD box,
			// drawn over it, keep their own presses. It spans the whole slot,
			// but symmetrically around the playfield: a tap rotates by the half
			// it lands in.
			bx0, bx1 := boardX, boardX+boardD.Size.X
			lo, hi := 0, size.X
			if slack := (slot.X - size.X) / 2; slack > 0 {
				lo, hi = -slack, hi+slack
			}
			ext := max(0, min(bx0-lo, hi-bx1)-gtx.Dp(1))
			fieldBot := size.Y
			if padD.Size.Y > 0 {
				fieldBot = padY // never over the pad under the board
			}
			a.gestureSurface(gtx, image.Rect(bx0-ext, 0, bx1+ext, max(fieldBot, boardD.Size.Y)), cell)
			place(holdX, holdY, holdCall)
			place(dpadX, dpadY, dpadCall)
			place(boardX, 0, boardCall)
			place(nextX, nextY, nextCall)
			place(faceX, faceY, faceCall)
			place(stripX, stripY, stripCall)
			place(padX, padY, padCall)
			return D{Size: size}
		})
	}
	if !view.gameOver {
		return board(gtx)
	}
	// Next to the board, never over it: the final playfield stays visible.
	box := func(gtx C) D { return a.gameOverBox(gtx, eng, gmode, view) }
	if mode == engine.ModeSpectator || eng.InitialMode() == engine.ModeSpectator {
		return a.spectatorEndingBeside(gtx, board, func(gtx C) D {
			return a.spectatorEnding(gtx, eng, view, gmode, box)
		})
	}
	beside := layout.Flex{Alignment: layout.Middle}
	if a.form.compact {
		beside.Axis = layout.Vertical
	}
	return beside.Layout(gtx,
		layout.Flexed(1, board),
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, box)
		}),
	)
}

// countdownVisible tests "not started yet" rather than "not in progress": at
// game end the last countdown value is still 0, and a GO! would come back over
// the final boards.
func countdownVisible(view gameView, mode engine.Mode) bool {
	return view.countdown >= 0 && preStartStatus(view.status) && !view.gameOver && mode != engine.ModeGameOver
}

// preStartStatus reports whether a recorded status precedes the start.
func preStartStatus(status string) bool {
	return status == "" ||
		status == string(config.GameStatusCreated) ||
		status == string(config.GameStatusStarting)
}

// countdownOverlay draws the countdown number n (0 = GO!), popping in from at.
func (a *App) countdownOverlay(gtx C, n int, at time.Time) D {
	txt := fmt.Sprintf("%d", n)
	col := colGold
	if n == 0 {
		txt = "GO!"
		col = colGo
	}
	t := clampF(float64(gtx.Now.Sub(at))/float64(countdownAnimDur), 0, 1)
	scale := 0.4 + 0.6*easeOutBack(t)
	alpha := clampF(t/0.3, 0, 1)

	// About 1/8 of the window's short side.
	base := countdownBaseSp
	if m, pps := min(gtx.Constraints.Max.X, gtx.Constraints.Max.Y), gtx.Metric.PxPerSp; m > 0 && pps > 0 {
		base = clampF(float64(m)/8/float64(pps), 56, 180)
	}
	return a.pixel(unit.Sp(float32(base*scale)), txt, withAlpha(col, alpha)).Layout(gtx)
}

func (a *App) spectatorBoards(gtx C, eng *engine.Engine, view gameView) D {
	opps := eng.OpponentSnapshots()
	// Side by side with 16 dp gaps; below the minimum cell the strip scrolls.
	dims := eng.Snapshot()
	headroom := eng.ShowHeadroom()
	n := max(len(view.players), 1)
	cell := fitCellPx(gtx, dims.Width, boardRows(dims, headroom), n, n*gtx.Dp(16), gtx.Dp(30), 8, boardCellMaxDp)
	a.specCell = cell

	oc := view.outcome
	var items []layout.Widget
	for i, p := range view.players {
		snap, ok := opps[p.PlayerID]
		out := eng.IsEliminated(p.PlayerID)
		items = append(items, func(gtx C) D {
			return layout.Inset{Right: unit.Dp(16)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(a.boardLabel(p.Name, render.PlayerColorRGBA(i), oc.wins(p.PlayerID))),
							layout.Rigid(func(gtx C) D {
								return layout.Inset{Left: unit.Dp(8)}.Layout(gtx, a.body(fmt.Sprintf("%d", view.playerScores[p.PlayerID]), colMuted))
							}),
							layout.Rigid(a.speakerMark(view.voice, p.PlayerID, unit.Dp(10))),
						)
					}),
					layout.Rigid(spacer(4)),
					layout.Rigid(func(gtx C) D {
						if !ok {
							return a.body("Loading…", colMuted)(gtx)
						}
						a.detectGarbageOn(gtx, i, snap)
						board := a.boardWidget(snap, i, cell, true, &boardFX{flash: view.specFlash[i], rows: view.specRowStrobes[i]}, gtx.Now, headroom)
						switch {
						case oc.wins(p.PlayerID):
							return a.crownBoard(oc.fx(), gtx.Now)(board, cell)(gtx)
						case oc.decided:
							return a.knockoutBoard(board, cell)(gtx)
						case out:
							return a.boardOverlay(board, "OUT", colErr)(gtx)
						}
						return board(gtx)
					}),
				)
			})
		})
	}
	return a.scrollableBoards(gtx, &a.specBoardsList, items)
}

// boardOverlay centers a label chip over a board.
func (a *App) boardOverlay(board layout.Widget, txt string, col colorN) layout.Widget {
	return func(gtx C) D {
		return layout.Stack{Alignment: layout.Center}.Layout(gtx,
			layout.Stacked(board),
			layout.Stacked(func(gtx C) D {
				return background(gtx, withAlpha(colBg, 0.85), func(gtx C) D {
					return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, a.pixel(unit.Sp(12), txt, col).Layout)
				})
			}),
		)
	}
}

// scrollableBoards lays the boards in a row, centered while they fit and
// scrolling once they do not. Each item carries its own trailing gap.
func (a *App) scrollableBoards(gtx C, list *widget.List, items []layout.Widget) D {
	kids := make([]layout.FlexChild, len(items))
	for i, it := range items {
		kids[i] = layout.Rigid(it)
	}
	// A board's width does not depend on its constraints, so an unbounded
	// layout measures the strip.
	m := gtx
	m.Constraints.Min = image.Point{}
	m.Constraints.Max.X = 1 << 20
	rec := op.Record(gtx.Ops)
	strip := layout.Flex{}.Layout(m, kids...)
	rec.Stop() // measured only: the ops are discarded

	if strip.Size.X <= gtx.Constraints.Max.X {
		return layout.Center.Layout(gtx, func(gtx C) D {
			return layout.Flex{}.Layout(gtx, kids...)
		})
	}
	return material.List(a.th, list).Layout(gtx, len(items), func(gtx C, i int) D {
		return items[i](gtx)
	})
}

// spectatorTeamBoards lays every team's board side by side, each in its team's
// color with its members under the label. The spectator's engine holds team 0
// as its own board and the others as opponents (Engine.Start).
func (a *App) spectatorTeamBoards(gtx C, eng *engine.Engine, view gameView) D {
	dims := eng.Snapshot()
	headroom := eng.ShowHeadroom()
	teams := eng.TeamCount()
	// The members wrap to the board's width, so the room they take depends on
	// the cell and the cell on that room: fitted for no members first, and
	// again while they need more.
	rosters := make([][]layout.Widget, teams)
	gap := gtx.Dp(12)
	for t := range teams {
		for _, m := range teamMembers(view.players, view.playerScores, eng.IsEliminated, t) {
			rosters[t] = append(rosters[t], a.body(m.text, m.col))
		}
	}
	// rosterH is the tallest roster at a given cell.
	rosterH := func(cell int) int {
		h := 0
		for _, members := range rosters {
			rec := op.Record(gtx.Ops)
			h = max(h, rosterLines(gtx, members, cell*dims.Width, gap).Size.Y)
			rec.Stop()
		}
		return h
	}
	fit := func(roster int) int {
		return fitCellPx(gtx, dims.Width, boardRows(dims, headroom), teams, teams*gtx.Dp(16), gtx.Dp(26)+roster, 10, boardCellMaxDp)
	}
	cell := fit(0)
	reserved := 0
	for range 3 {
		need := rosterH(cell)
		if need <= reserved {
			break
		}
		reserved = need
		cell = fit(reserved)
	}
	a.specCell = cell
	opps := eng.OpponentSnapshots()
	oc := view.outcome

	var items []layout.Widget
	for t := range teams {
		snap, ok := dims, true
		if t != eng.TeamIdx() {
			snap, ok = opps[engine.TeamBoardKey(t)]
		}
		items = append(items, func(gtx C) D {
			return layout.Inset{Right: unit.Dp(16)}.Layout(gtx, func(gtx C) D {
				teamCol := render.PlayerColorRGBA(t)
				won := oc.decided && oc.winTeam == t
				return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(a.boardLabel("TEAM "+eng.TeamName(t), teamCol, won)),
							layout.Rigid(func(gtx C) D {
								return layout.Inset{Left: unit.Dp(8)}.Layout(gtx, a.body(fmt.Sprintf("%d", view.teamScore(t)), colMuted))
							}),
						)
					}),
					layout.Rigid(func(gtx C) D {
						return rosterLines(gtx, rosters[t], cell*dims.Width, gap)
					}),
					layout.Rigid(spacer(4)),
					layout.Rigid(func(gtx C) D {
						if !ok {
							return a.body("Loading…", colMuted)(gtx)
						}
						a.detectGarbageOn(gtx, t, snap)
						board := a.boardWidget(snap, -1, cell, true, &boardFX{flash: view.specFlash[t], rows: view.specRowStrobes[t], tint: teamCol}, gtx.Now, headroom)
						switch {
						case won:
							return a.crownBoard(oc.fx(), gtx.Now)(board, cell)(gtx)
						case oc.decided:
							return a.knockoutBoard(board, cell)(gtx)
						}
						return board(gtx)
					}),
				)
			})
		})
	}
	return a.scrollableBoards(gtx, &a.specTeamBoardsList, items)
}

// teamMember is one name of the roster over a spectator's team board.
type teamMember struct {
	text string
	col  colorN
}

// teamMembers lists team t's players with their points, in their pieces'
// colors, by slot, which is left to right as they spawn. A member who topped
// out is muted and marked out.
func teamMembers(players []lobby.PlayerSummary, scores map[string]int, eliminated func(string) bool, t int) []teamMember {
	var rows []legendRow
	for i, p := range players {
		if p.Team == t {
			rows = append(rows, legendRow{i, p})
		}
	}
	slices.SortStableFunc(rows, func(a, b legendRow) int { return a.p.TeamSlot - b.p.TeamSlot })
	out := make([]teamMember, 0, len(rows))
	for _, r := range rows {
		m := teamMember{fmt.Sprintf("%s %d", agentName(r.p.Name, r.p.Agent), scores[r.p.PlayerID]), render.PlayerColorRGBA(r.idx)}
		if eliminated != nil && eliminated(r.p.PlayerID) {
			m.text, m.col = m.text+" (out)", colMuted
		}
		out = append(out, m)
	}
	return out
}

// rosterLines lays the members out centered, wrapped to the board's width.
func rosterLines(gtx C, members []layout.Widget, boardW, gap int) D {
	gtx.Constraints.Min = image.Point{}
	gtx.Constraints.Max.X = boardW
	rows := flowRows(gtx, gap, members)
	kids := make([]layout.FlexChild, len(rows))
	for i, r := range rows {
		kids[i] = layout.Rigid(r)
	}
	return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx, kids...)
}

// teamScoreLine is every team's score and level on one line, team first leading
// (if in range), then in index order.
func teamScoreLine(view gameView, first int) string {
	var parts []string
	for t := range view.teamScores {
		part := fmt.Sprintf("TEAM %s %d (lvl %d)", view.teamName(t), view.teamScore(t), view.teamLevel(t))
		if t == first {
			parts = slices.Insert(parts, 0, part)
		} else {
			parts = append(parts, part)
		}
	}
	return joinParts(parts)
}

// gameOverBox is the panel beside the board once the player is out or the game
// is over.
func (a *App) gameOverBox(gtx C, eng *engine.Engine, gmode config.GameMode, view gameView) D {
	// Out while the team plays on: an interim message until the game finishes.
	teamPlaysOn := gmode == config.ModeTeams && view.status == string(config.GameStatusInProgress) && !view.won
	title := "GAME OVER"
	if teamPlaysOn {
		title = "YOU'RE OUT"
	} else if eng.GoalReached() {
		title = "GOAL REACHED"
	}
	return framedBox(gtx, 24, colAccent, func(gtx C) D {
		var children []layout.FlexChild
		add := func(gap int, w layout.Widget) {
			children = append(children, layout.Rigid(spacer(gap)), layout.Rigid(w))
		}
		add(0, a.pixel(unit.Sp(18), title, colFg).Layout)
		individual := eng.IndividualScoring()
		if msg, c := gameOverVerdict(gmode, individual, view.won, eng.LineGoal(), eng.GoalReached(), teamPlaysOn); msg != "" {
			add(10, a.pixel(unit.Sp(12), msg, c).Layout)
		}
		if tier := eng.Survival(); tier != config.SurvivalNone {
			add(10, a.pixel(unit.Sp(12), "SURVIVED "+formatSurvived(eng.Survived())+" · "+strings.ToUpper(tier.String()), colGold).Layout)
		}
		// While the team plays on these are the live totals.
		var scoreLine, ranking string
		switch {
		case perSeatScored(gmode, individual):
			scoreLine = fmt.Sprintf("Your score: %d (level %d)", view.score, view.level)
			ranking = rankingLine(view.players, view.playerScores)
		case gmode == config.ModeCooperative:
			scoreLine = fmt.Sprintf("Score: %d (level %d)", view.score, view.level)
		case eng.TeamIdx() >= 0:
			scoreLine = teamScoreLine(view, eng.TeamIdx())
		}
		if scoreLine != "" {
			l := material.Body1(a.th, scoreLine)
			l.Color = colGold
			add(8, l.Layout)
		}
		if ranking != "" {
			add(4, a.body(ranking, colMuted))
		}
		// A spectator's box has no play to tally.
		if eng.InitialMode() == engine.ModePlayer {
			colW := statColW
			if a.form.compact {
				colW = 150
			}
			add(14, a.pixel(unit.Sp(9), "YOUR STATS", colMuted).Layout)
			add(2, a.statGrid(playerStatLines(ownResult(eng), gmode, false, false), colW))
		}
		add(14, func(gtx C) D { return a.gameOverActions(gtx, view) })
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx, children...)
	})
}

// gameOverVerdict is the box's win or loss line, empty when a crew reached its
// goal or had none: the title and the score say it all then.
func gameOverVerdict(gmode config.GameMode, individual, won bool, goal int, goalReached, playsOn bool) (string, colorN) {
	switch {
	case playsOn:
		return "Your team plays on", colMuted
	case gmode == config.ModeTeams:
		if won {
			return "YOUR TEAM WON!", colAccent
		}
		return "YOUR TEAM LOST", colErr
	case gmode == config.ModeCompetitive, individual:
		if won {
			return "YOU WON!", colAccent
		}
		return "YOU LOST", colErr
	case gmode == config.ModeCooperative && goal > 0 && !goalReached && !won:
		return "GOAL MISSED · YOU LOST", colErr
	}
	return "", colFg
}

func (a *App) hudStat(label string, val int) layout.Widget {
	return a.hudStatText(label, fmt.Sprintf("%d", val))
}

func (a *App) hudStatText(label, val string) layout.Widget {
	return a.hudStatColored(label, val, colFg)
}

func (a *App) hudStatColored(label, val string, valCol colorN) layout.Widget {
	return func(gtx C) D {
		return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
				layout.Rigid(a.pixel(unit.Sp(9), label+"  ", colMuted).Layout),
				layout.Rigid(a.pixel(unit.Sp(13), val, valCol).Layout),
			)
		})
	}
}

// nextWell is the piece preview beside the playfield: a small framed well with
// one tile per revealed piece, in play order, at the given cell size.
func (a *App) nextWell(gtx C, pieces []game.PieceType, cell int) D {
	if len(pieces) == 0 {
		return D{}
	}
	tiles := make([]layout.Widget, len(pieces))
	for i, pt := range pieces {
		tiles[i] = func(gtx C) D {
			return D{Size: image.Pt(previewCols*cell, drawMiniPiece(gtx.Ops, 0, cell, pt))}
		}
	}
	return a.sideWell(gtx, "NEXT", cell, tiles...)
}

// sideWell stacks tiles under a label in a small well framed like the board.
func (a *App) sideWell(gtx C, label string, cell int, tiles ...layout.Widget) D {
	fw, gap := max(cell/8, 2), max(cell/3, 6)
	kids := []layout.FlexChild{layout.Rigid(a.pixel(gtx.Metric.PxToSp(cell*11/20), label, colMuted).Layout)}
	for i, tile := range tiles {
		top := gap
		if i == 0 {
			top = gap * 3 / 4
		}
		kids = append(kids, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: gtx.Metric.PxToDp(top)}.Layout(gtx, tile)
		}))
	}
	return background(gtx, colBorder, func(gtx C) D {
		macro := op.Record(gtx.Ops)
		dims := layout.UniformInset(gtx.Metric.PxToDp(fw+gap)).Layout(gtx, func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx, kids...)
		})
		call := macro.Stop()
		fillRect(gtx.Ops, image.Rect(fw, fw, dims.Size.X-fw, dims.Size.Y-fw), colPanel)
		call.Add(gtx.Ops)
		return dims
	})
}

// holdWell is the HOLD box, the NEXT well's pair: empty until the first hold,
// dimmed while the hold is spent for the piece in play. Tapping it holds.
func (a *App) holdWell(gtx C, held game.PieceType, has, used bool, cell int) D {
	tile := func(gtx C) D {
		slot := image.Pt(previewCols*cell, 2*cell)
		if has {
			// Center the piece's rows (1 for the I, else 2) in the fixed slot.
			rows := 1
			for _, rc := range (game.Piece{Type: held}).Cells() {
				rows = max(rows, rc[0]+1)
			}
			drawMiniPiece(gtx.Ops, (slot.Y-rows*cell)/2, cell, held)
			if used {
				fillRect(gtx.Ops, image.Rectangle{Max: slot}, colorN{R: colPanel.R, G: colPanel.G, B: colPanel.B, A: 0xa0})
			}
		}
		return D{Size: slot}
	}
	return a.holdBoxBtn.Layout(gtx, func(gtx C) D { return a.sideWell(gtx, "HOLD", cell, tile) })
}

// previewCols is wide enough for every piece's spawn orientation.
const previewCols = 4

// drawMiniPiece draws a piece in its spawn orientation at (0,y0), centered in
// previewCols cells, and returns its height in px.
func drawMiniPiece(ops *op.Ops, y0, cellPx int, pt game.PieceType) int {
	cells := game.Piece{Type: pt}.Cells()
	minR, maxR, minC, maxC := cells[0][0], cells[0][0], cells[0][1], cells[0][1]
	for _, rc := range cells[1:] {
		minR = min(minR, rc[0])
		maxR = max(maxR, rc[0])
		minC = min(minC, rc[1])
		maxC = max(maxC, rc[1])
	}
	shift := (previewCols-(maxC-minC+1))/2 - minC // whole cells only
	ap := render.CellStyle(game.Cell{Occupied: true, PieceType: pt}, -1, false)
	for _, rc := range cells {
		drawCell(ops, (rc[1]+shift)*cellPx, y0+(rc[0]-minR)*cellPx, cellPx, ap.Fill, ap.Outline, ap.OutlineW, ap.Panels)
	}
	return (maxR - minR + 1) * cellPx
}

// formatRTT shows a decimal under 10 ms, and a dash before the first
// measurement.
func formatRTT(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	ms := float64(d) / float64(time.Millisecond)
	if ms < 10 {
		return fmt.Sprintf("%.1f ms", ms)
	}
	return fmt.Sprintf("%.0f ms", ms)
}

// rttColor is normal up to 75 ms, blends from yellow to orange up to 150, then
// turns red.
func rttColor(d time.Duration) colorN {
	ms := float64(d) / float64(time.Millisecond)
	switch {
	case d <= 0 || ms <= 75:
		return colFg
	case ms >= 150:
		return colErr
	default:
		return lerpColor(colWarn, colOrange, (ms-75)/75)
	}
}

func lerpColor(a, b colorN, t float64) colorN {
	lerp := func(x, y uint8) uint8 {
		return uint8(float64(x) + (float64(y)-float64(x))*t)
	}
	return colorN{R: lerp(a.R, b.R), G: lerp(a.G, b.G), B: lerp(a.B, b.B), A: lerp(a.A, b.A)}
}

// swatch draws a size×size dp square.
func swatch(gtx C, c colorN, size int) D {
	sz := gtx.Dp(unit.Dp(size))
	fillRect(gtx.Ops, image.Rect(0, 0, sz, sz), c)
	return D{Size: image.Pt(sz, sz)}
}

func background(gtx C, bg colorN, w layout.Widget) D {
	macro := op.Record(gtx.Ops)
	dims := w(gtx)
	call := macro.Stop()
	fillRect(gtx.Ops, image.Rectangle{Max: dims.Size}, bg)
	call.Add(gtx.Ops)
	return dims
}
