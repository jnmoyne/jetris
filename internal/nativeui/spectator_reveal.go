package nativeui

import (
	"fmt"
	"sort"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
)

// A spectator's screen gets the replay's ending live. The moment the game is
// decided — the last player standing, a team fully out, the cooperative crew
// topped out — the winning board(s) wear the winner show (replay_winner.go:
// the frame pulse, the rising WINNER / WINNERS / GAME OVER banner under the
// rank-graded trophy and its prize piece), the beaten boards read OUT behind
// a wash, the winners' names go gold in bold italic on the boards and in the
// legend while the beaten keep their board colors, and a result box beside
// the boards sets the verdict in bold italic. The show's clock is the frame
// the decision first landed on this screen (App.decidedAt); its rank is the
// game's standing in its replay bucket (config.ReplayRank) — provisional
// from the totals the spectator's engine folded, then final the moment the
// lobby receives the archive record. A winning player's own screen wears
// the crown too: the show floats over their board, on top of the victory
// fireworks (crownBoardOnTop), beside their game-over box, and their legend
// reveals the winners the same way; a beaten player's screen stays as it
// was — the reveal is the spectators' (and the replay's) to watch.

// liveOutcome is a decided live game as a spectator's — or a winning
// player's — screen sees it; the zero value (winTeam -1) while the game is
// undecided, and on a beaten player's screen.
type liveOutcome struct {
	decided  bool
	winners  map[string]bool // player IDs on the winning side (co-op: the whole crew)
	winTeam  int             // teams: the winning team; -1 otherwise, and on a draw
	scores   map[string]int  // each player's line-clear score as the spectator's engine folded it
	banner   string          // WINNER / WINNERS / GAME OVER
	verdict  string          // TEAM A WINS! / ALICE WINS! / DRAW / FINAL SCORE n
	at       time.Time       // when the decision first landed on this screen: the show's clock
	rank, of int             // the game's standing in its replay bucket
}

// wins reports whether a player is on the decided game's winning side.
func (oc liveOutcome) wins(id string) bool { return oc.decided && oc.winners[id] }

// fx is the crown the outcome's winning boards wear.
func (oc liveOutcome) fx() winnerFX { return newWinnerFX(oc.at, oc.rank, oc.of, oc.banner) }

// spectatorVerdict resolves a live game's outcome from what a spectator's
// engine knows — the roster, the eliminations it folded from the game_over
// events, and (co-op) the shared game over: whether the game is decided,
// the winning side's player IDs, and the winning team (-1 unless teams, or
// on a draw). Competitive is decided once all but one player are out — the
// survivor wins; all out at once is a draw. Teams is decided once all but one
// team is fully out — that last team wins; the last of them falling together
// is a draw. Co-op ends for everyone at the first top-out, and the crew
// shares the board.
func spectatorVerdict(gmode config.GameMode, players []lobby.PlayerSummary, eliminated func(string) bool, gameOver bool, teamCount int) (decided bool, winners map[string]bool, winTeam int) {
	winners, winTeam = map[string]bool{}, -1
	switch gmode {
	case config.ModeTeams:
		n := config.NormalizeTeamCount(teamCount)
		members, alive := make([]int, n), make([]int, n)
		for _, p := range players {
			if p.Team < 0 || p.Team >= n {
				continue
			}
			members[p.Team]++
			if !eliminated(p.PlayerID) {
				alive[p.Team]++
			}
		}
		// Teams that ever had a member, and of those the ones still standing.
		seated, standing, last := 0, 0, -1
		for t := 0; t < n; t++ {
			if members[t] == 0 {
				continue
			}
			seated++
			if alive[t] > 0 {
				standing, last = standing+1, t
			}
		}
		if seated > 1 && standing <= 1 {
			decided = true
			winTeam = last // -1 when they all fell together: a draw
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
		elim := 0
		for _, p := range players {
			if eliminated(p.PlayerID) {
				elim++
			}
		}
		decided = len(players) > 1 && elim >= len(players)-1
		for _, p := range players {
			if decided && !eliminated(p.PlayerID) {
				winners[p.PlayerID] = true
			}
		}
	}
	return decided, winners, winTeam
}

// playerVerdict resolves a live game's outcome on a player's own screen,
// from their engine's verdict (view.won, UpdateGameOver): a competitive win
// is the last player standing — the winner alone; a teams win is the other
// team fully out — the whole team wins, including members topped out
// earlier (the engine re-emits the win to them); the cooperative crew shares
// one board and the shared game over ends the run for all of them, so the
// crew is crowned the way it is on a spectator's screen — the run's rank is
// the prize. A beaten player's screen resolves nothing.
func playerVerdict(gmode config.GameMode, view gameView, me string, myTeam int) (decided bool, winners map[string]bool, winTeam int) {
	winners, winTeam = map[string]bool{}, -1
	switch gmode {
	case config.ModeCooperative:
		decided = view.gameOver
		for _, p := range view.players {
			if decided {
				winners[p.PlayerID] = true
			}
		}
	case config.ModeTeams:
		decided = view.gameOver && view.won
		if decided {
			winTeam = myTeam
			for _, p := range view.players {
				if p.Team == myTeam {
					winners[p.PlayerID] = true
				}
			}
		}
	default:
		decided = view.gameOver && view.won
		if decided {
			winners[me] = true
		}
	}
	return decided, winners, winTeam
}

// liveVerdict is the result box's verdict line for a decided game. A shared
// board scored per seat (individual) names its top scorer(s) like a
// competitive game does; the crew's shared run names its final score.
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

// liveBanner is the word the winning board floats: the crew's shared run
// simply ends, every other game has a winner.
func liveBanner(gmode config.GameMode, individual bool) string {
	switch gmode {
	case config.ModeTeams:
		return "WINNERS"
	case config.ModeCooperative:
		if !individual {
			return "GAME OVER"
		}
	}
	return "WINNER"
}

// resolveOutcome is the frame's outcome for the game screen: the zero value
// while the game is undecided and on a beaten player's screen; otherwise the
// decision — a spectator's from the eliminations their engine folded
// (spectatorVerdict), a player's from their engine's own verdict
// (playerVerdict); the engine's initial mode tells the two apart, its current
// one having moved on to game over on a finished player's screen (and on a
// co-op spectator's) — stamped with the moment it first landed here (the
// show's clock) and ranked (rankLiveGame). UI goroutine.
func (a *App) resolveOutcome(eng *engine.Engine, view gameView, gmode config.GameMode, now time.Time) liveOutcome {
	none := liveOutcome{winTeam: -1}
	var decided bool
	var winners map[string]bool
	var winTeam int
	spectator := eng.InitialMode() == engine.ModeSpectator
	if w, wt, ok := eng.Winners(); ok && (spectator || (view.gameOver && view.won)) {
		// The engine's own verdict (outcome.go) — the one every engine
		// reached from the ordered event stream — settles it: on a
		// spectator's screen, and on a winning player's. A beaten player's
		// screen still resolves nothing (the reveal is not theirs).
		decided, winners, winTeam = true, w, wt
	} else if ok {
		// Decided, and this player did not win: no reveal — a board scored
		// per seat is a competitive game here, not the crew's shared run.
		return none
	} else if spectator {
		decided, winners, winTeam = spectatorVerdict(gmode, view.players, eng.IsEliminated, view.gameOver, eng.TeamCount())
	} else {
		decided, winners, winTeam = playerVerdict(gmode, view, eng.PlayerID(), eng.TeamIdx())
	}
	if !decided {
		return none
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

// rankLiveGame places a decided game in its replay bucket (config.ReplayRank,
// the order behind the history's TOP 10 mark): against its archive record
// once the lobby has it (final — the archiver publishes the record moments
// after the game ends), until then against a provisional record built from
// what the spectator's engine folded (liveRecord), computed once and kept
// (rank, of are the values kept so far; 0 = none yet). Without a lobby the
// game simply stands alone.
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

// liveRecord is the provisional archive record of a just-decided game, as
// the spectator's engine can reconstruct it: the roster with each player's
// line-clear score, team and agent seat (the bucket and the winners), the
// team totals or the shared total — the same headline numbers the archiver
// will publish, so the provisional rank normally IS the final one. The
// game's duration is unknown here (zero), which only matters as a tie-break
// between equal headline scores.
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
		// A survival game's rank IS its duration: the time the engine kept,
		// laid out as a start against the finish.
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
		rec.TeamScores = append([]int(nil), view.teamScores...)
		rec.TeamLevels = append([]int(nil), view.teamLevels...)
	}
	return rec
}

// spectatorResults is every player's result for a spectator's ending — the
// stats the roster beside the result box lists (rosterPanel), as the
// replay's ending and the history's View board list them: the archive
// record's once the lobby has it (the archiver's account, the time each
// seat played included), until then a provisional one off the spectator's
// own engine (liveRecord), with each seat's lines, level, piece count and
// tally as it folded them from the seats' events — no time played yet,
// which only the record knows.
func (a *App) spectatorResults(eng *engine.Engine, view gameView, oc liveOutcome, gmode config.GameMode, now time.Time) (config.ArchiveRecord, []config.PlayerResult) {
	if lb := a.getLobby(); lb != nil {
		if rec, ok := lb.ArchiveFor(eng.GameID()); ok {
			return rec, rec.Players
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
	return rec, rec.Players
}

// spectatorEnding is a spectator's column beside (or under) the boards once
// the game is decided: the result box on top — the verdict and the buttons —
// and every player's stats under it (spectatorResults, in the replay
// ending's roster), the column scrolling as one where it runs taller than
// the room it has.
func (a *App) spectatorEnding(gtx C, eng *engine.Engine, view gameView, gmode config.GameMode, box layout.Widget) D {
	rec, players := a.spectatorResults(eng, view, view.outcome, gmode, gtx.Now)
	return material.List(a.th, &a.specEndList).Layout(gtx, 1, func(gtx C, _ int) D {
		return layout.Inset{Left: unit.Dp(12), Right: unit.Dp(12)}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(box),
				layout.Rigid(spacer(14)),
				layout.Rigid(func(gtx C) D { return a.rosterPanel(gtx, rec, players, nil) }),
			)
		})
	})
}

// spectatorEndingBeside lays the spectator's ending column (spectatorEnding)
// beside the boards, or under them on the compact screen — where it takes
// at most half the height, the boards keeping the rest and the column
// scrolling.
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

// spectatorResultBox announces a decided competitive or teams game to a
// spectator beside the boards (never over them — the final playfields stay
// fully visible): GAME OVER, the verdict in bold italic gold (a draw plainly),
// the final scores — both teams', or every player's, winners first — and the
// buttons (gameOverActions: Pin, Share and Back to Lobby).
func (a *App) spectatorResultBox(gtx C, view gameView, oc liveOutcome, gmode config.GameMode) D {
	verdict := a.pixelEmph(unit.Sp(12), oc.verdict, colGold)
	if oc.verdict == "DRAW" {
		verdict = a.pixel(unit.Sp(12), "DRAW", colMuted).Layout
	}
	var score string
	if gmode == config.ModeTeams {
		// A spectator has no team of their own, so the line simply runs in
		// team order.
		score = teamScoreLine(view, -1)
	} else {
		players := append([]lobby.PlayerSummary(nil), view.players...)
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

// boardLabel is a board's (or a legend line's) name in its color — gold in
// bold italic once it has won, with the trophy drawn where the name carries
// the winner's mark (markedBody).
func (a *App) boardLabel(name string, col colorN, won bool) layout.Widget {
	if won {
		col = colGold
	}
	return a.markedBody(name, col, won)
}

// joinParts joins score parts with the history's middle-dot separator.
func joinParts(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += " · "
		}
		out += p
	}
	return out
}
