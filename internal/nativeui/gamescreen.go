package nativeui

// The game screen, the same one on every device. Everything that costs the
// playfield room (menu, opponents, pad, chat) is a switch on the top bar and
// never a window: no scrim, nothing to dismiss, no panel that swallows the
// keys, so the piece can be played with the menu open. On a phone held portrait
// the pad goes under the playfield and the menu is drawn over it.

import (
	"fmt"
	"image"
	"maps"
	"slices"
	"strings"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/engine"
)

const (
	// The top bar's height in dp: a comfortable touch target.
	gameBarH = 54
	// The menu column's share of the width and its bounds in dp. hudOverPct is
	// its share where it is drawn over the board (hudBeside).
	hudColPct  = 40
	hudColMaxW = 340
	hudColMinW = 240
	hudOverPct = 78
	// The opponents' column: the share of the width its thumbnails may fill,
	// and the bounds of their cells (opponentPlan).
	oppColPct    = 20
	oppColMinW   = 90
	oppCellMinDp = 3
	oppCellMaxDp = 32
)

// gameScreen is the bar, the columns and strips switched on, and the board with
// the room they leave.
func (a *App) gameScreen(gtx C, eng *engine.Engine, view gameView, mode engine.Mode, gmode config.GameMode, showMsgs bool) D {
	started := view.status == string(config.GameStatusInProgress)
	var children []layout.FlexChild
	if mode == engine.ModePlayer && !started && !view.gameOver {
		children = append(children, layout.Rigid(a.tutMarked(tutGameReady, func(gtx C) D { return a.readyBar(gtx, view) })))
	}
	children = append(children, layout.Flexed(1, func(gtx C) D {
		return layout.UniformInset(unit.Dp(4)).Layout(gtx, func(gtx C) D {
			// A board too tall for its slot overflows (its cell has a floor)
			// but must not claim the overflow, or the Flex would push the chat
			// strip off the screen.
			return clampH(gtx, func(gtx C) D {
				opps := a.oppVisible() && a.hasOpponents(eng, mode, gmode)
				// The board and the opponents' column are centered together,
				// and the column's width is taken off the board before it fits
				// itself.
				board := func(gtx C) D {
					if !opps {
						return a.gameBoardArea(gtx, eng, view, mode, gmode)
					}
					oppW, oppCell := a.opponentPlan(gtx, eng, view, mode)
					a.oppCell = oppCell
					return layout.Center.Layout(gtx, func(gtx C) D {
						gtx.Constraints.Min = image.Point{}
						return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx C) D {
								gtx.Constraints.Max.X = max(0, gtx.Constraints.Max.X-oppW)
								return a.gameBoardArea(gtx, eng, view, mode, gmode)
							}),
							layout.Rigid(func(gtx C) D {
								gtx.Constraints.Min.X, gtx.Constraints.Max.X = oppW, oppW
								return a.opponentBoards(gtx, eng, view, oppCell)
							}),
						)
					})
				}
				hudW := a.hudColW(gtx)
				menu := func(gtx C) D {
					gtx.Constraints.Min.X, gtx.Constraints.Max.X = hudW, hudW
					gtx.Constraints.Min.Y = gtx.Constraints.Max.Y
					return a.hudColumn(gtx, eng, view, mode, gmode)
				}
				switch {
				case !a.hudVisible():
					// Whoever is heard is named over the board's bottom-left
					// corner, painted after the board so its layout does not
					// change.
					d := board(gtx)
					macro := op.Record(gtx.Ops)
					sgtx := gtx
					sgtx.Constraints = layout.Constraints{Max: d.Size}
					sd := a.voiceStrip(sgtx, view.voice, gameSpeakerName(view))
					call := macro.Stop()
					if sd.Size != (image.Point{}) {
						defer op.Offset(image.Pt(0, d.Size.Y-sd.Size.Y)).Push(gtx.Ops).Pop()
						call.Add(gtx.Ops)
					}
					return d
				case a.hudBeside(gtx):
					// clampH again: a row as tall as an overflowing board would
					// center the menu on it, half off the slot.
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(menu),
						layout.Flexed(1, func(gtx C) D { return clampH(gtx, board) }),
					)
				default:
					// No room beside the board: the menu is drawn over it, in a
					// pointer area that keeps its presses off the gesture
					// surface.
					return layout.Stack{}.Layout(gtx,
						layout.Expanded(func(gtx C) D {
							// A Stack gives its expanded children a zero
							// minimum; without the full slot the board would
							// jump as the menu opens.
							gtx.Constraints.Min = gtx.Constraints.Max
							return board(gtx)
						}),
						layout.Expanded(func(gtx C) D {
							return layout.W.Layout(gtx, func(gtx C) D {
								return pointerArea(gtx, &a.hudTag, menu)
							})
						}),
					)
				}
			})
		})
	}))
	if a.chatVisible() {
		children = append(children, layout.Rigid(func(gtx C) D {
			return a.gameChatPanel(gtx, eng, view)
		}))
	}
	if showMsgs {
		// A player's panel logs the messages as they come; a spectator's shows
		// the stream's last transactions.
		section := a.natsMsgSection
		if mode == engine.ModeSpectator {
			section = a.natsTxnSection
		}
		children = append(children, layout.Rigid(section))
	}
	body := func(gtx C) D { return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...) }
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D { return a.gameBar(gtx, eng, view, mode, gmode) }),
		layout.Rigid(a.gameActions),
		layout.Flexed(1, body),
	)
}

// gameActions is the button line under the bar. Back to Lobby is here and not
// in the menu, which can be hidden.
func (a *App) gameActions(gtx C) D {
	return layout.Inset{Left: unit.Dp(8), Right: unit.Dp(8), Top: unit.Dp(8), Bottom: unit.Dp(4)}.Layout(gtx, func(gtx C) D {
		return buttonLine(gtx, gtx.Dp(12), a.tutMarked(tutGameBack, func(gtx C) D {
			return a.secondaryButton(gtx, &a.backBtn, "Back to Lobby")
		}))
	})
}

// handleFormClicks drains the bar's switches.
func (a *App) handleFormClicks(gtx C, eng *engine.Engine) {
	if a.screenEng != eng {
		// A new game's chat starts unread and its voice in the team's room. The
		// panel switches carry over.
		a.screenEng, a.chatSeen = eng, 0
		a.voiceChanEnum.Value = voiceChanTeam
	}
	flipped := false
	flip := func(btn *widget.Clickable, shown *bool) {
		for btn.Clicked(gtx) {
			*shown, flipped = !*shown, true
		}
	}
	flip(&a.barHudBtn, &a.hudShown)
	flip(&a.barChatBtn, &a.chatShown)
	flip(&a.barOppBtn, &a.oppShown)
	flip(&a.barPadBtn, &a.padShown)
	if flipped {
		a.persistPanels()
	}
	// In the click's own frame: the browser opens the microphone only on a user
	// gesture.
	for a.barMicBtn.Clicked(gtx) {
		a.toggleMic()
	}
}

// hudColBesideW is the menu column's width beside the board: never past half of
// the room.
func (a *App) hudColBesideW(gtx C) int {
	w := min(gtx.Constraints.Max.X*hudColPct/100, gtx.Dp(hudColMaxW))
	return min(max(w, gtx.Dp(hudColMinW)), gtx.Constraints.Max.X/2)
}

// hudBeside reports whether the menu fits beside the board: what is left must
// hold the move-buffer strip, which is wider than the smallest playfield.
func (a *App) hudBeside(gtx C) bool {
	return gtx.Constraints.Max.X-a.hudColBesideW(gtx) >= a.stripWidth(gtx)
}

// hudColW is the menu column's width as laid out. Over the board it costs
// nothing, so it is wider there.
func (a *App) hudColW(gtx C) int {
	if a.hudBeside(gtx) {
		return a.hudColBesideW(gtx)
	}
	return min(gtx.Constraints.Max.X*hudOverPct/100, gtx.Dp(hudColMaxW))
}

// hudColumn is the menu (gameHUD) as a scrolling column of the slot's height: a
// Flex too short for its rows would draw them over one another.
func (a *App) hudColumn(gtx C, eng *engine.Engine, view gameView, mode engine.Mode, gmode config.GameMode) D {
	return background(gtx, colPanel, func(gtx C) D {
		const pad = 10
		slotY := gtx.Constraints.Max.Y - 2*gtx.Dp(pad)
		d := a.tutMark(gtx, tutHUDColumn, func(gtx C) D {
			return material.List(a.th, &a.hudList).Layout(gtx, 1, func(gtx C, _ int) D {
				return layout.UniformInset(unit.Dp(pad)).Layout(gtx, func(gtx C) D {
					return a.gameHUD(gtx, eng, view, mode, gmode, slotY)
				})
			})
		})
		fillRect(gtx.Ops, image.Rect(d.Size.X-gtx.Dp(2), 0, d.Size.X, d.Size.Y), colBorder)
		return d
	})
}

// gameBar is the top bar: the menu and mic buttons, the score line, and the
// switches.
func (a *App) gameBar(gtx C, eng *engine.Engine, view gameView, mode engine.Mode, gmode config.GameMode) D {
	barH := gtx.Dp(gameBarH)
	spaced := func(w layout.Widget) layout.FlexChild {
		return layout.Rigid(func(gtx C) D { return layout.Inset{Left: unit.Dp(6)}.Layout(gtx, w) })
	}
	kids := []layout.FlexChild{
		layout.Rigid(a.tutMarked(tutGameBarMenu, func(gtx C) D { return a.barButton(gtx, &a.barHudBtn, glyphMenu, a.hudVisible()) })),
		spaced(a.tutMarked(tutGameBarMic, func(gtx C) D { return a.micButton(gtx, view.voice) })),
		layout.Flexed(1, func(gtx C) D {
			return layout.Inset{Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
				return a.barStats(gtx, view, mode, gmode)
			})
		}),
	}
	if a.hasOpponents(eng, mode, gmode) {
		kids = append(kids, spaced(func(gtx C) D { return a.barButton(gtx, &a.barOppBtn, glyphBoards, a.oppVisible()) }))
	}
	if mode == engine.ModePlayer && !view.gameOver {
		kids = append(kids, spaced(a.tutMarked(tutGameBarPad, func(gtx C) D {
			return a.barButton(gtx, &a.barPadBtn, glyphPad, a.padVisible())
		})))
	}
	kids = append(kids, spaced(a.tutMarked(tutGameBarChat, func(gtx C) D {
		d := a.barButton(gtx, &a.barChatBtn, glyphChat, a.chatVisible())
		if !a.chatVisible() && len(a.gameChatLog(eng.GameID())) > a.chatSeen {
			dot := gtx.Dp(7)
			fillRect(gtx.Ops, image.Rect(d.Size.X-dot, 0, d.Size.X, dot), colGold)
		}
		return d
	})))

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

// barButton is a square icon button of the bar, lit up while on.
func (a *App) barButton(gtx C, btn *widget.Clickable, bm []string, on bool) D {
	bg, fg := colPanel, colAccent
	if on {
		bg, fg = colAccent, colBg
	}
	return a.barButtonIcon(gtx, btn, bg, func(gtx C) D {
		return glyphWidget(bm, gtx.Metric.PxToDp(gtx.Constraints.Max.X/2), fg)(gtx)
	})
}

// barButtonIcon is the bar's square button around any icon, whose constraints
// are the button's inside.
func (a *App) barButtonIcon(gtx C, btn *widget.Clickable, bg colorN, icon layout.Widget) D {
	sz := gtx.Dp(gameBarH - 14)
	gtx.Constraints = layout.Exact(image.Pt(sz, sz))
	return widget.Border{Color: colAccent, Width: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
		return btn.Layout(gtx, func(gtx C) D {
			return background(gtx, bg, func(gtx C) D {
				return layout.Center.Layout(gtx, icon)
			})
		})
	})
}

// clampH caps w's reported height at the room it was given.
func clampH(gtx C, w layout.Widget) D {
	d := w(gtx)
	d.Size.Y = min(d.Size.Y, gtx.Constraints.Max.Y)
	return d
}

// hasOpponents reports whether the player has other playfields to watch. A
// spectator already sees every board.
func (a *App) hasOpponents(eng *engine.Engine, mode engine.Mode, gmode config.GameMode) bool {
	if mode == engine.ModeSpectator || (gmode != config.ModeCompetitive && gmode != config.ModeTeams) {
		return false
	}
	return len(eng.OpponentSnapshots()) > 0
}

// opponentPlan is the opponents' column's width and its thumbnails' cell, never
// larger than the playfield's own.
// The playfield's cell depends on the width the column leaves it, so they
// settle in two rounds: the thumbnails are capped at the cell the playfield has
// alone, then refitted if the column shrinks it below that. A narrower column
// only gives width back, so the second answer stands.
func (a *App) opponentPlan(gtx C, eng *engine.Engine, view gameView, mode engine.Mode) (oppW, cell int) {
	opps := eng.OpponentSnapshots()
	if len(opps) == 0 {
		return 0, 0
	}
	first := opps[slices.Min(slices.Collect(maps.Keys(opps)))]
	vis := boardRows(first, eng.ShowHeadroom())
	own := a.ownBoardPlan(gtx, eng, view, mode).cell
	oppW, cell = oppColumnFit(gtx, first.Width, vis, len(opps), own)
	left := gtx
	left.Constraints.Max.X = max(0, gtx.Constraints.Max.X-oppW)
	if beside := a.ownBoardPlan(left, eng, view, mode).cell; beside < cell {
		oppW, cell = oppColumnFit(gtx, first.Width, vis, len(opps), beside)
	}
	return oppW, cell
}

// oppColumnFit fits n stacked boards of width×vis cells into the column's share
// of gtx, the cell capped at maxCell px, and returns the column's width at that
// cell.
func oppColumnFit(gtx C, width, vis, n, maxCell int) (oppW, cell int) {
	share := max(gtx.Constraints.Max.X*oppColPct/100, gtx.Dp(oppColMinW))
	sgtx := gtx
	sgtx.Constraints.Max.X = share
	cell = fitCellPx(sgtx, width, vis*n, 1, gtx.Dp(8), n*gtx.Dp(16), oppCellMinDp, oppCellMaxDp)
	cell = max(min(cell, maxCell), gtx.Dp(oppCellMinDp))
	return width*cell + 2*max(cell/8, 2) + gtx.Dp(8), cell
}

// opponentBoards is the opponents' column: a thumbnail per board, its name and
// speaker mark over it.
func (a *App) opponentBoards(gtx C, eng *engine.Engine, view gameView, cell int) D {
	opps := eng.OpponentSnapshots()
	if len(opps) == 0 {
		return D{}
	}
	ids := slices.Sorted(maps.Keys(opps))
	first := opps[ids[0]]
	headroom := eng.ShowHeadroom()
	teams := eng.GameMode() == config.ModeTeams
	return layout.Center.Layout(gtx, func(gtx C) D {
		var kids []layout.FlexChild
		for i, id := range ids {
			snap, label := opps[id], id
			// In a teams game any opponent heard lights the mark: the label is
			// theirs together.
			speaking, mark := view.voice.Speaking(id)
			if teams {
				label = "OPPONENTS"
				for _, sp := range view.voice.Speakers {
					for _, p := range view.players {
						if p.PlayerID == sp.ID && p.Team != eng.TeamIdx() {
							speaking, mark = sp, true
						}
					}
				}
			}
			if i > 0 {
				kids = append(kids, layout.Rigid(spacer(8)))
			}
			kids = append(kids,
				layout.Rigid(func(gtx C) D {
					gtx.Constraints.Max.X = first.Width*cell + gtx.Dp(4)
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							return a.pixelLabelFit(gtx, unit.Sp(7), label, colMuted)
						}),
						layout.Rigid(func(gtx C) D {
							if !mark {
								return D{}
							}
							return layout.Inset{Left: unit.Dp(4)}.Layout(gtx, glyphWidget(glyphSpeaker, unit.Dp(8), speakerColor(speaking)))
						}),
					)
				}),
				layout.Rigid(spacer(3)),
				layout.Rigid(a.boardWidget(snap, -1, cell, false, nil, gtx.Now, headroom)),
			)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
	})
}

// barStats is the bar's readout: score, level, round trip, and the session
// where there is room.
func (a *App) barStats(gtx C, view gameView, mode engine.Mode, gmode config.GameMode) D {
	line := fmt.Sprintf("%d  LV%d", view.score, view.level)
	switch {
	case gmode == config.ModeTeams:
		var parts []string
		for t, score := range view.teamScores {
			parts = append(parts, fmt.Sprintf("%s %d", view.teamName(t), score))
		}
		line = fmt.Sprintf("%s  LV%d", joinParts(parts), view.level)
	case mode == engine.ModeSpectator && view.perSeat:
		// No score of their own: the ranking, and the level where the crew
		// shares one.
		line = rankingLine(view.players, view.playerScores)
		if gmode == config.ModeCooperative {
			line += fmt.Sprintf("  LV%d", view.level)
		}
	}
	col := colFg
	if view.linkDown > 0 {
		line, col = "LINK LOST "+formatLinkDown(view.linkDown), colOrange
	} else if mode == engine.ModePlayer && view.rtt > 0 {
		line += "  " + formatRTT(view.rtt)
		col = rttColor(view.rtt)
	}
	who, server := a.session()
	return layout.W.Layout(gtx, func(gtx C) D {
		// A label given a tall minimum height would sit at the top of it.
		gtx.Constraints.Min.Y = 0
		if server == "" {
			return a.pixelLabelFit(gtx, unit.Sp(10), line, col)
		}
		return layout.Flex{Alignment: layout.Baseline}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(10), line, col).Layout),
			layout.Flexed(1, func(gtx C) D {
				// Whole or not at all; a bar too narrow for both keeps the
				// server.
				fits := func(s string) bool {
					return a.pixelWidth(gtx, unit.Sp(8), s) <= gtx.Constraints.Max.X
				}
				txt := "  @ " + server
				switch {
				case who != "" && fits("  "+who+" @ "+server):
					txt = "  " + who + " @ " + server
				case !fits(txt):
					return D{}
				}
				return a.pixel(unit.Sp(8), txt, colMuted).Layout(gtx)
			}),
		)
	})
}

// readyBar is the pre-start row: the ready-up button and the tally.
func (a *App) readyBar(gtx C, view gameView) D {
	ready := 0
	for _, p := range view.readyPlayer {
		if p.Ready {
			ready++
		}
	}
	return layout.Inset{Left: unit.Dp(8), Right: unit.Dp(8), Top: unit.Dp(6), Bottom: unit.Dp(2)}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				if view.myReady {
					return a.primaryButton(gtx, &a.readyBtn, "NOT READY ANYMORE")
				}
				return a.attractButton(gtx, &a.readyBtn, "TAP WHEN READY")
			}),
			layout.Rigid(hSpacer(10)),
			layout.Flexed(1, func(gtx C) D {
				gtx.Constraints.Min.Y = 0
				txt := fmt.Sprintf("%d/%d READY", ready, len(view.readyPlayer))
				if view.readyNote != "" {
					txt += " · " + strings.ToUpper(view.readyNote)
				}
				return a.pixelLabelFit(gtx, unit.Sp(10), txt, colMuted)
			}),
		)
	})
}
