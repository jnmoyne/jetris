package nativeui

import (
	"context"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
)

// pumpEngine folds the engine's updates into the App and asks for a frame on
// each (the layout reads the boards off the engine itself). It runs until ctx
// ends: Stop does not close Updates.
func (a *App) pumpEngine(ctx context.Context, e *engine.Engine) {
	for {
		select {
		case <-ctx.Done():
			return
		case u := <-e.Updates:
			// Before a.mu, which getLobby takes too.
			fireworks := u.Kind == engine.UpdateGameOver && a.earnsFireworks(e, u.Won)
			a.mu.Lock()
			switch u.Kind {
			case engine.UpdateScore:
				a.score = u.Score
			case engine.UpdateLevel:
				a.level = u.Level
			case engine.UpdateAward:
				a.award = awardBanner{clear: u.Clear, points: u.Score, player: u.PlayerID, own: u.PlayerID == e.PlayerID(), at: time.Now()}
			case engine.UpdateTeamStats:
				a.teamScores = u.TeamScores
				a.teamLevels = u.TeamLevels
			case engine.UpdateGameStatus:
				a.gameStatus = u.GameStatus
			case engine.UpdateCountdown:
				if u.Countdown != a.countdown {
					a.countdownAt = time.Now() // each new number pops in
				}
				a.countdown = u.Countdown
			case engine.UpdateGameOver:
				a.gameOver = true
				a.won = u.Won
				if fireworks {
					a.fireworks = newFireworksShow(time.Now())
				}
			case engine.UpdateCASFlash:
				now := time.Now()
				a.casFlashes.Add(1)
				if e.Mode() == engine.ModeSpectator {
					board := u.FlashPlayerIdx
					if e.GameMode() == config.ModeTeams {
						board = u.Team
					}
					m := a.specFlash[board]
					if m == nil {
						m = make(map[[2]int]time.Time)
						a.specFlash[board] = m
					}
					for _, rc := range u.FlashCells {
						m[[2]int{rc[0], rc[1]}] = now
					}
				} else {
					// Our own write was rejected: the piece recoils to where it
					// stood (casKickAt, casKickFrom) and an outline blinks where
					// the step wanted it. With no target (a lost spawn, lock or
					// gravity step), the piece's own cells flash instead.
					a.casKickAt = now
					a.casKickFrom = [2]float64{}
					if len(u.FlashTargetCells) > 0 {
						stood, wanted := map[[2]int]bool{}, map[[2]int]bool{}
						for _, rc := range u.FlashCells {
							stood[[2]int{rc[0], rc[1]}] = true
						}
						for _, rc := range u.FlashTargetCells {
							wanted[[2]int{rc[0], rc[1]}] = true
							a.casWant[[2]int{rc[0], rc[1]}] = now
						}
						a.casKickFrom = cellsDisplacement(wanted, stood)
					} else {
						for _, rc := range u.FlashCells {
							a.flash[[2]int{rc[0], rc[1]}] = now
						}
					}
				}
			case engine.UpdateRowsCleared:
				// Our clear or a teammate's, at the rows' pre-collapse
				// positions. A spectator's boards get no such strobe.
				if e.Mode() == engine.ModePlayer {
					now := time.Now()
					for _, r := range u.ChangedRows {
						a.rowStrobes[r] = rowStrobe{start: now, col: colStrobe}
					}
				}
			case engine.UpdateRTT:
				a.rtt = u.RTT
			}
			a.mu.Unlock()
			a.invalidate()
		}
	}
}

// earnsFireworks reports whether a finished game is one to celebrate on this
// screen: a win where the boards or the seats play against each other, a new
// record in a cooperative game (its best time in a survival one). A line goal
// missed celebrates nothing.
func (a *App) earnsFireworks(e *engine.Engine, won bool) bool {
	mode := e.GameMode()
	if won && (mode == config.ModeCompetitive || mode == config.ModeTeams || e.IndividualScoring()) {
		return true
	}
	lb := a.getLobby()
	if mode != config.ModeCooperative || lb == nil {
		return false
	}
	if e.Survival() != config.SurvivalNone {
		return survivalTimeIsRecord(lb.Archives(), e.Survived(), e.Survival(), e.PlayerCount(), e.GameID())
	}
	return !e.IndividualScoring() && (e.LineGoal() == 0 || won) &&
		coopScoreIsRecord(lb.Archives(), e.Score(), e.PlayerCount(), e.GameID())
}

// coopScoreIsRecord reports whether score beats every archived co-op game of
// the same seat count. The game's own record, by gameID, may be in the list
// already and does not count. A zero score is never a record.
func coopScoreIsRecord(recs []config.ArchiveRecord, score, playerCount int, gameID string) bool {
	best := 0
	for _, rec := range recs {
		if rec.Mode == config.ModeCooperative && rec.PlayerCount == playerCount && rec.GameID != gameID {
			best = max(best, rec.TotalScore)
		}
	}
	return score > best
}

// survivalTimeIsRecord is coopScoreIsRecord for the time of a survival game,
// among those of its tier and seat count.
func survivalTimeIsRecord(recs []config.ArchiveRecord, survived time.Duration, tier config.Survival, playerCount int, gameID string) bool {
	if tier.Normalized() == config.SurvivalNone {
		return false
	}
	var best time.Duration
	for _, rec := range recs {
		if rec.Mode == config.ModeCooperative && rec.SurvivalTier() == tier.Normalized() && rec.PlayerCount == playerCount && rec.GameID != gameID {
			best = max(best, rec.Duration())
		}
	}
	return survived > best
}

// pumpLobby asks for frames on the lobby's updates (the layout reads the lists
// off the lobby), keeping the chat log and the current game's roster.
func (a *App) pumpLobby(ctx context.Context, lb *lobby.Lobby) {
	for {
		select {
		case <-ctx.Done():
			return
		case u := <-lb.Updates:
			switch u.Kind {
			case lobby.LobbyUpdateChat:
				// The whole log: Updates is lossy, so one may stand for several
				// messages.
				chat := lb.ChatLog()
				a.mu.Lock()
				a.chatLog = chat
				a.mu.Unlock()
			case lobby.LobbyUpdateGames:
				games := lb.Games()
				a.mu.Lock()
				if a.eng != nil {
					if g, ok := games[a.eng.GameID()]; ok {
						seats := g.NormalizedSeats()
						a.gamePlayers = seats
						a.readyPlayers = seats
						a.readyNote = g.ReadyBlocker()
						a.eng.SetRoster(engineSeats(seats))
					}
				}
				a.mu.Unlock()
			}
			a.invalidate()
		}
	}
}
