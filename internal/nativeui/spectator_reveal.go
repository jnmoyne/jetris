package nativeui

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
)

// A live game's ending, as the replay's (replay_winner.go): on a spectator's
// screen the winner show with a result box and everyone's stats beside the
// boards, on a winning player's own the show over their board. A beaten player's
// screen reveals nothing.

// liveOutcome is a decided live game. Undecided, and on a beaten player's screen,
// it is zero but for winTeam -1.
type liveOutcome struct {
	decided  bool
	winners  map[string]bool // by player ID (co-op: the whole crew)
	winTeam  int             // -1 unless teams, and on a draw
	scores   map[string]int  // by player ID, as this engine folded them
	banner   string          // see liveBanner
	verdict  string          // see liveVerdict
	at       time.Time       // when this screen first saw the decision: the show's clock
	rank, of int             // see rankLiveGame
}

func (oc liveOutcome) wins(id string) bool { return oc.decided && oc.winners[id] }

func (oc liveOutcome) fx() winnerFX { return newWinnerFX(oc.at, oc.rank, oc.of, oc.banner) }

// spectatorVerdict resolves a game from the eliminations and, for co-op, the
// shared game over: it is decided once at most one player, or one team, is still
// in. Nobody left is a draw.
func spectatorVerdict(gmode config.GameMode, players []lobby.PlayerSummary, eliminated func(string) bool, gameOver bool, teamCount int) (decided bool, winners map[string]bool, winTeam int) {
	winners, winTeam = map[string]bool{}, -1
	switch gmode {
	case config.ModeTeams:
		n := config.NormalizeTeamCount(teamCount)
		seated, standing, last := map[int]bool{}, map[int]bool{}, -1
		for _, p := range players {
			if p.Team < 0 || p.Team >= n {
				continue
			}
			seated[p.Team] = true
			if !eliminated(p.PlayerID) {
				standing[p.Team], last = true, p.Team
			}
		}
		if len(seated) > 1 && len(standing) <= 1 {
			decided, winTeam = true, last
		}
		for _, p := range players {
			if winTeam >= 0 && p.Team == winTeam {
				winners[p.PlayerID] = true
			}
		}
	case config.ModeCooperative:
		decided = gameOver
		for _, p := range players {
			if decided {
				winners[p.PlayerID] = true
			}
		}
	default:
		var in []string
		for _, p := range players {
			if !eliminated(p.PlayerID) {
				in = append(in, p.PlayerID)
			}
		}
		decided = len(players) > 1 && len(in) <= 1
		if decided && len(in) == 1 {
			winners[in[0]] = true
		}
	}
	return decided, winners, winTeam
}

// playerVerdict resolves a game on a player's own screen from their engine's
// verdict. The whole winning team wins, topped out or not, and a co-op crew
// always does: the run's rank is the prize.
func playerVerdict(gmode config.GameMode, view gameView, me string, myTeam int) (decided bool, winners map[string]bool, winTeam int) {
	winners, winTeam = map[string]bool{}, -1
	if !view.gameOver || !view.won && gmode != config.ModeCooperative {
		return false, winners, winTeam
	}
	switch gmode {
	case config.ModeCooperative:
		for _, p := range view.players {
			winners[p.PlayerID] = true
		}
	case config.ModeTeams:
		winTeam = myTeam
		for _, p := range view.players {
			if p.Team == myTeam {
				winners[p.PlayerID] = true
			}
		}
	default:
		winners[me] = true
	}
	return true, winners, winTeam
}

// liveVerdict is the result box's verdict line. individual is a shared board
// scored per seat, which has winners as a competitive game does.
func liveVerdict(gmode config.GameMode, individual bool, teamNames []string, players []lobby.PlayerSummary, winners map[string]bool, winTeam int, score int) string {
	switch gmode {
	case config.ModeTeams:
		if winTeam >= 0 {
			return "TEAM " + config.TeamName(teamNames, winTeam) + " WINS!"
		}
		return "DRAW"
	case config.ModeCooperative:
		if !individual {
			return fmt.Sprintf("FINAL SCORE %d", score)
		}
	}
	var names []string
	for _, p := range players {
		if winners[p.PlayerID] {
			names = append(names, p.Name)
		}
	}
	return winnersVerdict(names)
}

// liveBanner is the word over the winning board.
func liveBanner(gmode config.GameMode, individual bool) string {
	switch {
	case gmode == config.ModeTeams:
		return "WINNERS"
	case gmode == config.ModeCooperative && !individual:
		return "GAME OVER"
	}
	return "WINNER"
}

// resolveOutcome is the frame's outcome for the game screen. UI goroutine.
func (a *App) resolveOutcome(eng *engine.Engine, view gameView, gmode config.GameMode, now time.Time) liveOutcome {
	// The initial mode, as the current one moves on to game over.
	spectator := eng.InitialMode() == engine.ModeSpectator
	winners, winTeam, decided := eng.Winners()
	switch {
	case decided: // by the ordered event stream, the same for every engine
		decided = spectator || view.gameOver && view.won
	case spectator:
		decided, winners, winTeam = spectatorVerdict(gmode, view.players, eng.IsEliminated, view.gameOver, eng.TeamCount())
	default:
		decided, winners, winTeam = playerVerdict(gmode, view, eng.PlayerID(), eng.TeamIdx())
	}
	if !decided {
		return liveOutcome{winTeam: -1}
	}
	individual := eng.IndividualScoring()
	oc := liveOutcome{
		decided: true, winners: winners, winTeam: winTeam, scores: eng.PlayerScores(),
		banner: liveBanner(gmode, individual), verdict: liveVerdict(gmode, individual, eng.TeamNames(), view.players, winners, winTeam, view.score),
	}
	a.mu.Lock()
	if a.decidedAt.IsZero() {
		a.decidedAt = now
	}
	oc.at = a.decidedAt
	rank, of, final := a.liveRank, a.liveOf, a.liveRankFinal
	a.mu.Unlock()
	if !final {
		rank, of, final = a.rankLiveGame(eng, view, oc, gmode, now, rank, of)
		a.mu.Lock()
		a.liveRank, a.liveOf, a.liveRankFinal = rank, of, final
		a.mu.Unlock()
	}
	oc.rank, oc.of = rank, of
	return oc
}

// rankLiveGame is the game's standing in its replay bucket (config.ReplayRank)
// and whether that is final, which takes the lobby's archive record of it; until
// that comes, moments after the end, liveRecord stands in. rank and of are the
// values so far (0 = none yet).
func (a *App) rankLiveGame(eng *engine.Engine, view gameView, oc liveOutcome, gmode config.GameMode, now time.Time, rank, of int) (int, int, bool) {
	lb := a.getLobby()
	if lb == nil {
		return 1, 1, true
	}
	if rec, ok := lb.ArchiveFor(eng.GameID()); ok {
		rank, of = config.ReplayRank(lb.Archives(), rec)
		return rank, of, true
	}
	if rank == 0 {
		rank, of = config.ReplayRank(lb.Archives(), liveRecord(eng, view, oc, gmode, now))
	}
	return rank, of, false
}

// liveRecord is the archive record this engine can make of a just-decided game,
// with the numbers the archiver will publish except the duration, which it knows
// only for a survival game: enough to rank it.
func liveRecord(eng *engine.Engine, view gameView, oc liveOutcome, gmode config.GameMode, now time.Time) config.ArchiveRecord {
	rec := config.ArchiveRecord{
		Version: config.ArchiveRecordVersion,
		GameID:  eng.GameID(), Mode: gmode, PlayerCount: eng.PlayerCount(),
		TeamCount: eng.TeamCount(), TeamSize: eng.TeamSize(), TeamNames: eng.TeamNames(),
		ExtraColumns: eng.ExtraColumns(), ExtraRows: eng.ExtraRows(), LineGoal: eng.LineGoal(),
		WinningTeam: oc.winTeam, FinishedAt: now,
	}
	if eng.IndividualScoring() {
		rec.Scoring = config.ScoringIndividual
	}
	if tier := eng.Survival(); tier != config.SurvivalNone {
		rec.Survival = tier
		rec.StartedAt = now.Add(-eng.Survived())
	}
	for _, p := range view.players {
		rec.Players = append(rec.Players, config.PlayerResult{
			PlayerID: p.PlayerID, Score: oc.scores[p.PlayerID], Team: p.Team, Agent: p.Agent, Winner: oc.winners[p.PlayerID],
		})
	}
	switch gmode {
	case config.ModeCooperative:
		if !eng.IndividualScoring() {
			rec.TotalScore = view.score
		}
	case config.ModeTeams:
		rec.TeamScores = slices.Clone(view.teamScores)
		rec.TeamLevels = slices.Clone(view.teamLevels)
	}
	return rec
}

// spectatorResults is the game's record with every player's stats: the archived
// one once the lobby has it, until then one made of what this engine folded,
// without the time each played.
func (a *App) spectatorResults(eng *engine.Engine, view gameView, oc liveOutcome, gmode config.GameMode, now time.Time) config.ArchiveRecord {
	if lb := a.getLobby(); lb != nil {
		if rec, ok := lb.ArchiveFor(eng.GameID()); ok {
			return rec
		}
	}
	if oc.scores == nil {
		oc.scores = eng.PlayerScores()
	}
	rec := liveRecord(eng, view, oc, gmode, now)
	lines, tallies := eng.PlayerLines(), eng.PlayerStats()
	for i := range rec.Players {
		p := &rec.Players[i]
		st := tallies[p.PlayerID]
		st.PlayedMs = 0
		p.Lines = lines[p.PlayerID]
		p.Level = engine.PlayerLevel(p.Lines)
		p.PieceCount = uint64(st.Pieces)
		p.Stats = &st
	}
	return rec
}

// spectatorEnding is a decided game's column: the result box over everyone's stats.
func (a *App) spectatorEnding(gtx C, eng *engine.Engine, view gameView, gmode config.GameMode, box layout.Widget) D {
	rec := a.spectatorResults(eng, view, view.outcome, gmode, gtx.Now)
	return material.List(a.th, &a.specEndList).Layout(gtx, 1, func(gtx C, _ int) D {
		return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(box),
				layout.Rigid(spacer(14)),
				layout.Rigid(func(gtx C) D { return a.rosterPanel(gtx, rec, rec.Players, nil) }),
			)
		})
	})
}

// spectatorEndingBeside lays the ending beside the boards, or on a compact screen
// under them in at most half the height.
func (a *App) spectatorEndingBeside(gtx C, boards, ending layout.Widget) D {
	if a.form.compact {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, boards),
			layout.Rigid(func(gtx C) D {
				gtx.Constraints.Max.Y /= 2
				return ending(gtx)
			}),
		)
	}
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Flexed(1, boards),
		layout.Rigid(ending),
	)
}

// spectatorResultBox announces a decided game to a spectator: the verdict, the
// final scores with the winners' first, and the buttons.
func (a *App) spectatorResultBox(gtx C, view gameView, oc liveOutcome, gmode config.GameMode) D {
	verdict := a.pixelEmph(unit.Sp(12), oc.verdict, colGold)
	if oc.verdict == "DRAW" {
		verdict = a.pixel(unit.Sp(12), "DRAW", colMuted).Layout
	}
	var score string
	if gmode == config.ModeTeams {
		score = teamScoreLine(view, -1) // no team of their own
	} else {
		players := slices.Clone(view.players)
		sort.SliceStable(players, func(i, j int) bool {
			if wi, wj := oc.winners[players[i].PlayerID], oc.winners[players[j].PlayerID]; wi != wj {
				return wi
			}
			return oc.scores[players[i].PlayerID] > oc.scores[players[j].PlayerID]
		})
		parts := make([]string, 0, len(players))
		for _, p := range players {
			parts = append(parts, fmt.Sprintf("%s %d", agentName(p.Name, p.Agent), oc.scores[p.PlayerID]))
		}
		score = joinParts(parts)
	}
	return hardShadow(gtx, func(gtx C) D {
		return widget.Border{Color: colAccent, Width: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
			return background(gtx, colBg, func(gtx C) D {
				return layout.UniformInset(unit.Dp(24)).Layout(gtx, func(gtx C) D {
					return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(a.pixel(unit.Sp(18), "GAME OVER", colFg).Layout),
						layout.Rigid(spacer(10)),
						layout.Rigid(verdict),
						layout.Rigid(spacer(8)),
						layout.Rigid(func(gtx C) D {
							l := material.Body1(a.th, score)
							l.Color = colGold
							return l.Layout(gtx)
						}),
						layout.Rigid(spacer(14)),
						layout.Rigid(func(gtx C) D { return a.gameOverActions(gtx, view) }),
					)
				})
			})
		})
	})
}

// boardLabel is a board's or a legend line's name in its color, or in a winner's
// bold italic gold.
func (a *App) boardLabel(name string, col colorN, won bool) layout.Widget {
	if won {
		col = colGold
	}
	return a.markedBody(name, col, won)
}

func joinParts(parts []string) string { return strings.Join(parts, " · ") }
