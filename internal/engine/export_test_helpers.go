package engine

import "context"

// Setters for other packages' tests, of what an engine otherwise takes from its game.

func (e *Engine) SetIndividualScoringForTest(on bool) { e.individual = on }

func (e *Engine) DecideOutcomeForTest(winners map[string]bool, winTeam int) {
	e.decideOutcome(winners, winTeam, false)
}

func (e *Engine) SetLineGoalForTest(goal int) { e.lineGoal = goal }

func (e *Engine) HandleGameEventForTest(ev GameEvent) { e.handleGameEvent(e.ctxForTest(), ev) }

func (e *Engine) ctxForTest() context.Context {
	if e.ctx != nil {
		return e.ctx
	}
	return context.Background()
}

func (e *Engine) SetOwnTotalsForTest(score, lines int) {
	e.ownScore.Store(int64(score))
	e.ownClearLines.Store(int64(lines))
}
