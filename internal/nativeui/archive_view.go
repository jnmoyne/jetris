package nativeui

import (
	"fmt"
	"slices"
	"sort"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/game"
	"jetris/internal/render"
)

// openArchive shows a finished game's record: its last playfield, players and chat.
func (a *App) openArchive(rec config.ArchiveRecord) {
	a.mu.Lock()
	a.archiveSel = &rec
	a.screen = screenArchive
	a.mu.Unlock()
	a.invalidate()
}

func (a *App) closeArchive() {
	a.mu.Lock()
	a.archiveSel = nil
	a.screen = screenLobby
	a.mu.Unlock()
	a.invalidate()
}

const (
	// The viewer's columns, in dp.
	archiveRosterW    = 230
	archiveChatW      = 320
	archiveBoardsMinW = 260 // the least board area worth standing between them
)

// archiveColumnsFit reports whether the roster, boards and chat fit side by side.
func archiveColumnsFit(gtx C) bool {
	return gtx.Constraints.Max.X-gtx.Dp(archiveRosterW)-gtx.Dp(archiveChatW) >= gtx.Dp(archiveBoardsMinW)
}

func (a *App) layoutArchive(gtx C) D {
	a.mu.Lock()
	rec := a.archiveSel
	a.mu.Unlock()
	if rec == nil || a.archiveBackBtn.Clicked(gtx) {
		a.closeArchive()
		return D{}
	}

	return layout.UniformInset(unit.Dp(20)).Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.brandBanner("")),
			layout.Rigid(spacer(8)),
			layout.Rigid(a.header("FINAL PLAYFIELD")),
			layout.Rigid(spacer(4)),
			layout.Rigid(a.body(archiveLine(*rec), colMuted)),
			layout.Rigid(spacer(18)),
			layout.Flexed(1, func(gtx C) D {
				boards := func(gtx C) D {
					return layout.Center.Layout(gtx, func(gtx C) D {
						return a.archiveBoards(gtx, rec.Boards)
					})
				}
				if !archiveColumnsFit(gtx) { // stacked, scrolling as one
					return material.List(a.th, &a.archiveColLst).Layout(gtx, 1, func(gtx C, _ int) D {
						return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(boards),
							layout.Rigid(spacer(16)),
							layout.Rigid(func(gtx C) D { return a.rosterPanel(gtx, *rec, rec.Players, nil) }),
							layout.Rigid(spacer(16)),
							layout.Rigid(func(gtx C) D {
								gtx.Constraints.Max.Y = gtx.Dp(220)
								gtx.Constraints.Min.Y = gtx.Dp(220)
								return a.archiveChatPanel(gtx, rec.Chat)
							}),
						)
					})
				}
				return layout.Flex{}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						return layout.Inset{Right: unit.Dp(16)}.Layout(gtx, func(gtx C) D {
							return a.rosterPanel(gtx, *rec, rec.Players, &a.archiveRosterList)
						})
					}),
					layout.Flexed(1, boards),
					layout.Rigid(func(gtx C) D {
						gtx.Constraints.Max.X = gtx.Dp(archiveChatW)
						gtx.Constraints.Min.X = gtx.Dp(archiveChatW)
						return a.archiveChatPanel(gtx, rec.Chat)
					}),
				)
			}),
			layout.Rigid(spacer(14)),
			layout.Rigid(func(gtx C) D {
				return a.secondaryButton(gtx, &a.archiveBackBtn, "Back to Lobby")
			}),
		)
	})
}

func (a *App) archiveBoards(gtx C, boards []config.BoardPicture) D {
	if len(boards) == 0 {
		return a.body("No playfield snapshot was saved for this game.", colMuted)(gtx)
	}
	entries := make([]labeledBoard, len(boards))
	for i, p := range boards {
		entries[i] = labeledBoard{label: p.Label, idx: p.Idx, snap: boardSnapshotFromPicture(p)}
	}
	return a.boardsStrip(gtx, &a.archiveBoardsList, entries)
}

// The height boardsStrip keeps over the boards for their labels (with the space
// under them) and for the lines under those.
const (
	boardStripLabelDp = unit.Dp(26)
	boardStripSubDp   = unit.Dp(20)
)

// labeledBoard is one board of a boardsStrip. A replay's ending decorates it with
// labelCol, emph and wrap.
type labeledBoard struct {
	label    string // "" for a shared board
	sub      string // the line under it: the score at the playhead ("" = none)
	idx      int    // the label's and the board's color; -1 for none
	snap     engine.BoardSnapshot
	labelCol colorN // replaces idx's color when A != 0
	emph     bool   // bold italic label
	headroom bool   // draw the snapshot's hidden rows too
	wrap     func(board layout.Widget, cellPx int) layout.Widget
}

// boardsStrip lays boards side by side at the largest cell they all fit at, the
// tall ones of an old game's record included, scrolling sideways if they are too
// wide even at the smallest.
func (a *App) boardsStrip(gtx C, list *widget.List, boards []labeledBoard) D {
	cols, rows, labeled, subbed := 0, 0, false, false
	for _, b := range boards {
		cols = max(cols, b.snap.Width)
		rows = max(rows, boardRows(b.snap, b.headroom))
		labeled = labeled || b.label != ""
		subbed = subbed || b.sub != ""
	}
	reservedY := 0
	if labeled {
		reservedY += gtx.Dp(boardStripLabelDp)
	}
	if subbed {
		reservedY += gtx.Dp(boardStripSubDp)
	}
	cell := fitCellPx(gtx, cols, rows, len(boards), len(boards)*gtx.Dp(16), reservedY, 6, boardCellMaxDp)

	var items []layout.Widget
	for _, b := range boards {
		items = append(items, func(gtx C) D {
			return layout.Inset{Right: unit.Dp(16)}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						if b.label == "" {
							return D{}
						}
						l := material.Body2(a.th, b.label)
						l.Color = colMuted
						if b.idx >= 0 {
							l.Color = render.PlayerColorRGBA(b.idx)
						}
						if b.labelCol.A != 0 {
							l.Color = b.labelCol
						}
						if b.emph {
							l.Font.Weight, l.Font.Style = font.Bold, font.Italic
						}
						return l.Layout(gtx)
					}),
					layout.Rigid(func(gtx C) D {
						if b.sub == "" {
							return D{}
						}
						l := material.Body2(a.th, b.sub)
						l.Color = colMuted
						return l.Layout(gtx)
					}),
					layout.Rigid(spacer(4)),
					layout.Rigid(func(gtx C) D {
						board := a.boardWidget(b.snap, b.idx, cell, true, nil, gtx.Now, b.headroom)
						if b.wrap != nil {
							board = b.wrap(board, cell)
						}
						return board(gtx)
					}),
				)
			})
		})
	}
	return a.scrollableBoards(gtx, list, items)
}

// rosterPanel lists the players with their stats under each name, winners in gold
// with a trophy. Colors match the boards': by sorted player ID, or by team; a
// shared board has none. With a list the panel scrolls in the room it is given,
// without one it takes its full height.
func (a *App) rosterPanel(gtx C, rec config.ArchiveRecord, players []config.PlayerResult, list *widget.List) D {
	gtx.Constraints.Min.X = gtx.Dp(archiveRosterW)
	gtx.Constraints.Max.X = gtx.Dp(archiveRosterW)
	var children []layout.FlexChild
	switch rec.Mode {
	case config.ModeTeams:
		children = a.rosterTeams(rec, players)
	case config.ModeCooperative:
		children = a.rosterCoop(rec, players)
	default:
		children = a.rosterCompetitive(rec, players)
	}
	return bordered(gtx, func(gtx C) D {
		column := func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
		}
		if list == nil {
			return column(gtx)
		}
		return material.List(a.th, list).Layout(gtx, 1, func(gtx C, _ int) D { return column(gtx) })
	})
}

func (a *App) rosterEntry(rec config.ArchiveRecord, p config.PlayerResult, col colorN, winner bool) layout.FlexChild {
	name := agentName(p.PlayerID, p.Agent)
	lines := playerStatLines(p, rec.Mode, rec.OwnScores(), true)
	return layout.Rigid(func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			a.archivePlayerRow(name, col, winner),
			layout.Rigid(func(gtx C) D {
				return layout.Inset{Left: unit.Dp(20), Bottom: unit.Dp(6)}.Layout(gtx, a.statRows(lines, statColW))
			}),
		)
	})
}

// archivePlayerRow is a roster entry's name line.
func (a *App) archivePlayerRow(name string, col colorN, winner bool) layout.FlexChild {
	return layout.Rigid(func(gtx C) D {
		textCol := colFg
		if winner {
			textCol = colGold
			name = winnerMark + name
		}
		return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					return layout.Inset{Top: unit.Dp(2)}.Layout(gtx, func(gtx C) D { return swatch(gtx, col, 12) })
				}),
				layout.Rigid(hSpacer(8)),
				layout.Flexed(1, a.markedBody(name, textCol, false)),
			)
		})
	})
}

func (a *App) rosterCompetitive(rec config.ArchiveRecord, players []config.PlayerResult) []layout.FlexChild {
	players = slices.Clone(players)
	sort.Slice(players, func(i, j int) bool { return players[i].PlayerID < players[j].PlayerID })
	children := []layout.FlexChild{layout.Rigid(a.header("PLAYERS"))}
	for i, p := range players {
		children = append(children, a.rosterEntry(rec, p, render.PlayerColorRGBA(i), p.Winner))
	}
	return children
}

// rosterCoop lists the best first, where the record kept each player's own score.
func (a *App) rosterCoop(rec config.ArchiveRecord, players []config.PlayerResult) []layout.FlexChild {
	players = slices.Clone(players)
	own := rec.OwnScores()
	sort.SliceStable(players, func(i, j int) bool {
		if own && players[i].Score != players[j].Score {
			return players[i].Score > players[j].Score
		}
		return players[i].PlayerID < players[j].PlayerID
	})
	children := []layout.FlexChild{layout.Rigid(a.header("PLAYERS"))}
	for _, p := range players {
		children = append(children, a.rosterEntry(rec, p, colMuted, p.Winner))
	}
	return children
}

func (a *App) rosterTeams(rec config.ArchiveRecord, players []config.PlayerResult) []layout.FlexChild {
	var children []layout.FlexChild
	for t := range rec.Teams() {
		teamCol := render.PlayerColorRGBA(t)
		won := rec.WinningTeam == t
		hdrCol := teamCol
		if won {
			hdrCol = colGold
		}
		if t > 0 {
			children = append(children, layout.Rigid(spacer(10)))
		}
		children = append(children, layout.Rigid(func(gtx C) D {
			return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, a.pixel(unit.Sp(9), "TEAM "+rec.TeamName(t), hdrCol).Layout)
		}))
		var members []config.PlayerResult
		for _, p := range players {
			if p.Team == t {
				members = append(members, p)
			}
		}
		sort.Slice(members, func(i, j int) bool { return members[i].PlayerID < members[j].PlayerID })
		for _, p := range members {
			children = append(children, a.rosterEntry(rec, p, teamCol, won))
		}
	}
	return children
}

// archiveChatPanel is the chat the record kept: the stream's copy is purged.
func (a *App) archiveChatPanel(gtx C, chat []config.ChatLine) D {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.header("GAME CHAT")),
		layout.Flexed(1, func(gtx C) D {
			return bordered(gtx, func(gtx C) D {
				if len(chat) == 0 {
					gtx.Constraints.Min = gtx.Constraints.Max
					return layout.Center.Layout(gtx, a.body("No chat was recorded for this game.", colMuted))
				}
				return material.List(a.th, &a.archiveChatList).Layout(gtx, len(chat), func(gtx C, i int) D {
					return layout.Inset{Top: unit.Dp(2), Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx,
						a.body(archiveChatLine(chat[i]), colFg))
				})
			})
		}),
	)
}

// archiveChatLine is one message: local time (if it has one), sender, text.
func archiveChatLine(m config.ChatLine) string {
	name := m.Name
	if m.Spectator {
		name += " (spec)"
	}
	if m.Timestamp.IsZero() {
		return fmt.Sprintf("%s: %s", name, m.Text)
	}
	return fmt.Sprintf("%s %s: %s", m.Timestamp.Local().Format("15:04"), name, m.Text)
}

// boardSnapshotFromPicture rebuilds a board from a record's picture, which has the
// non-empty cells of the visible rows only.
func boardSnapshotFromPicture(p config.BoardPicture) engine.BoardSnapshot {
	rows := make([]game.Row, p.Height)
	for r := range rows {
		rows[r].Cells = make([]game.Cell, p.Width)
	}
	for _, bc := range p.Cells {
		if bc.Row < 0 || bc.Row >= p.Height || bc.Col < 0 || bc.Col >= p.Width {
			continue
		}
		if cell, err := game.UnmarshalCell(bc.Data); err == nil {
			rows[bc.Row].Cells[bc.Col] = cell
		}
	}
	return engine.BoardSnapshot{Width: p.Width, Height: p.Height, Rows: rows}
}
