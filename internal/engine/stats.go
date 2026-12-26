package engine

import (
	"maps"
	"time"

	"jetris/internal/config"
)

// Every seat's stats are folded from the line_clear events (foldTotals), which drops
// replays, so each lock counts once.

// TallyEvent folds one event into a seat's stats. attacks: the mode sends garbage, by
// the guideline table or one row per line.
func TallyEvent(st *config.PlayerStats, ev GameEvent, attacks, guideline bool) {
	st.Pieces = max(st.Pieces, int(ev.PieceCount))
	if ev.Kind != EventLineClear {
		return
	}
	clear := awardFromEvent(ev)
	switch {
	case clear.Lines >= 4:
		st.Quads++
	case clear.Lines == 3:
		st.Triples++
	case clear.Lines == 2:
		st.Doubles++
	case clear.Lines == 1:
		st.Singles++
	}
	switch ev.TSpin {
	case 1: // game.TSpinMini
		st.MiniTSpins++
	case 2, 3: // game.TSpinFull, game.TSpin180
		st.TSpins++
	}
	if clear.BackToBack && clear.Difficult() {
		st.BackToBacks++
	}
	if clear.Lines > 0 {
		st.MaxCombo = max(st.MaxCombo, clear.Combo)
		if clear.Perfect {
			st.PerfectClears++
		}
		if attacks {
			st.Attack += clear.AttackRows(guideline)
		}
	}
}

// tallyLocked tallies an event that is news. e.mu held.
func (e *Engine) tallyLocked(ev GameEvent) {
	st := e.eventStats[ev.PlayerID]
	TallyEvent(&st, ev, e.gameMode != config.ModeCooperative, e.guidelineGarbage)
	e.eventStats[ev.PlayerID] = st
}

// PlayerStats is every player's stats, folded from the events.
func (e *Engine) PlayerStats() map[string]config.PlayerStats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.eventStats)
}

// OwnStats is this player's stats, with the pieces drawn and time played filled in.
func (e *Engine) OwnStats() config.PlayerStats {
	e.mu.Lock()
	st := e.eventStats[e.playerID]
	e.mu.Unlock()
	st.Pieces = max(st.Pieces, int(e.pieceIdx.Load()))
	st.PlayedMs = e.Played().Milliseconds()
	return st
}

// Played is how long this player has been in the game.
func (e *Engine) Played() time.Duration { return e.Survived() }
