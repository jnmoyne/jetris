package engine

import (
	"context"

	"jetris/internal/config"
)

// The line goal: the game ends when a playfield has cleared that many lines. It is
// checked when the event crossing it is consumed, not at the lock, so every engine
// sees the same playfield get there first.

// playfieldLinesLocked is the lines cleared on the playfield of ev's sender, seats
// since left included. e.mu held.
func (e *Engine) playfieldLinesLocked(ev GameEvent) int {
	if e.gameMode == config.ModeCompetitive {
		return e.eventTotals[ev.PlayerID].lines
	}
	n := 0
	for _, t := range e.eventTotals {
		if e.gameMode == config.ModeCooperative || t.team == ev.Team {
			n += t.lines
		}
	}
	return n
}

// checkLineGoal decides the game when ev's playfield has reached the goal: the crew,
// its top scorer, the team, or the player wins.
func (e *Engine) checkLineGoal(ctx context.Context, ev GameEvent) {
	if e.lineGoal <= 0 {
		return
	}
	e.mu.Lock()
	if e.outcomeDecided || e.playfieldLinesLocked(ev) < e.lineGoal {
		e.mu.Unlock()
		return
	}
	e.goalReached = true
	winners, winTeam := map[string]bool{}, -1
	switch e.gameMode {
	case config.ModeCooperative:
		for _, id := range e.rosterIDsLocked() {
			winners[id] = true
		}
	case config.ModeTeams:
		winTeam = ev.Team
		for _, s := range e.roster {
			if s.Team == winTeam {
				winners[s.PlayerID] = true
			}
		}
		if len(e.roster) == 0 {
			// no roster pushed: the team's senders, and ourselves
			for id, t := range e.eventTotals {
				if t.team == winTeam {
					winners[id] = true
				}
			}
			if e.initialMode == ModePlayer && e.teamIdx == winTeam {
				winners[e.playerID] = true
			}
		}
	default:
		winners[ev.PlayerID] = true
	}
	e.mu.Unlock()
	if e.individual {
		winners = e.topScorers()
	}
	if e.decideOutcome(winners, winTeam, false) {
		e.finishGame(ctx)
	}
}

func (e *Engine) GoalReached() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.goalReached
}

// GoalProgress is this playfield's lines and the goal (0: none).
func (e *Engine) GoalProgress() (lines, goal int) {
	switch e.gameMode {
	case config.ModeCooperative:
		return int(e.totalLines.Load()), e.lineGoal
	case config.ModeTeams:
		return e.TeamGoalProgress(e.teamIdx)
	default:
		return int(e.ownClearLines.Load()), e.lineGoal
	}
}

// TeamGoalProgress is a team's lines and the goal.
func (e *Engine) TeamGoalProgress(team int) (lines, goal int) {
	if team >= 0 && team < config.MaxTeamCount {
		lines = int(e.teamLines[team].Load())
	}
	return lines, e.lineGoal
}
