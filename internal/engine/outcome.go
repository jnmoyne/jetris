package engine

import (
	"maps"
	"slices"

	"jetris/internal/config"
	"jetris/internal/game"
	"jetris/internal/rng"
)

// The outcome of a game, decided once from the ordered event stream, so every engine
// names the same winners.

// Seat is one roster entry.
type Seat struct {
	PlayerID string
	Seat     int
	Team     int
	TeamSlot int
}

// SetRoster tells the engine who is seated, whenever the lobby's listing changes.
func (e *Engine) SetRoster(seats []Seat) {
	e.mu.Lock()
	e.roster = append([]Seat(nil), seats...)
	if e.splitPieces && e.seatsPerBoard > 1 {
		present := slices.Sorted(slices.Values(e.presentSlotsLocked()))
		if !slices.Equal(present, e.presentSlots) {
			e.redealLocked(present)
		}
	}
	e.mu.Unlock()
	if e.ctx != nil {
		e.evaluateRosterOutcome(e.ctx)
	}
}

// rosterIDsLocked is the seated players or, with no roster, every sender seen and
// ourselves. e.mu held.
func (e *Engine) rosterIDsLocked() []string {
	var ids []string
	for _, s := range e.roster {
		ids = append(ids, s.PlayerID)
	}
	if len(ids) > 0 {
		return ids
	}
	ids = slices.Collect(maps.Keys(e.eventTotals))
	if e.initialMode == ModePlayer && !slices.Contains(ids, e.playerID) {
		ids = append(ids, e.playerID)
	}
	return ids
}

// topScorers names the seated players with the highest score announced on the stream,
// all of them on a tie.
func (e *Engine) topScorers() map[string]bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	winners := map[string]bool{}
	best, found := 0, false
	for _, id := range e.rosterIDsLocked() {
		s := e.eventTotals[id].score
		switch {
		case !found || s > best:
			best, found = s, true
			winners = map[string]bool{id: true}
		case s == best:
			winners[id] = true
		}
	}
	return winners
}

// decideOutcome records the winners and ends the game for this engine; false if it was
// decided already. Finishing the meta is the caller's. locked: the caller holds e.mu.
func (e *Engine) decideOutcome(winners map[string]bool, winTeam int, locked bool) bool {
	e.lockUnless(locked)
	first := !e.outcomeDecided
	if first {
		e.outcomeDecided, e.winners, e.winTeam = true, winners, winTeam
	}
	e.unlockUnless(locked)
	if first {
		e.transitionToSpectator(winners[e.playerID])
		e.emitUpdate(EngineUpdate{Kind: UpdateGameStatus, GameStatus: string(config.GameStatusFinished)})
	}
	return first
}

// Winners returns what decideOutcome recorded: the winning players, the winning team
// (-1: none) and whether there is a decision. A last one standing in a game with no
// roster pushed is not recorded here: see GameOutcome.
func (e *Engine) Winners() (winners map[string]bool, winTeam int, decided bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.outcomeDecided {
		return nil, -1, false
	}
	return maps.Clone(e.winners), e.winTeam, true
}

// IndividualScoring reports a shared board scored per seat.
func (e *Engine) IndividualScoring() bool { return e.individual }

// PlayerLines is every player's cumulative own lines, folded from the events.
func (e *Engine) PlayerLines() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]int, len(e.eventTotals))
	for id, t := range e.eventTotals {
		out[id] = t.lines
	}
	return out
}

// PlayerLevel is the level a line total reaches.
func PlayerLevel(lines int) int { return game.Level(lines) }

// redealLocked deals this playfield's pieces: every type to every seat, or with the
// split on, one ration per slot in present (nil: all), in slot order. The piece index
// is untouched. e.mu held, or the engine not started.
func (e *Engine) redealLocked(present []int) {
	e.presentSlots = nil
	if !e.splitPieces || e.seatsPerBoard <= 1 {
		e.pieceSets = nil
		e.seq.Store(rng.NewBag(e.seed, nil, e.bag))
		return
	}
	slots := slices.Compact(slices.Sorted(slices.Values(present)))
	slots = slices.DeleteFunc(slots, func(s int) bool { return s < 0 || s >= e.seatsPerBoard })
	if len(slots) > 0 {
		e.presentSlots = slots
	} else {
		for i := range e.seatsPerBoard {
			slots = append(slots, i)
		}
	}
	sets := rng.PieceSets(e.seed, len(slots))
	e.pieceSets = make([][]game.PieceType, e.seatsPerBoard)
	for rank, slot := range slots {
		e.pieceSets[slot] = sets[rank]
	}
	mine := e.pieceSetForSlotLocked(e.seatSlot())
	if mine == nil {
		mine = sets[0] // a spectator, which never spawns
	}
	e.seq.Store(rng.NewBag(e.seed, mine, e.bag))
}

// presentSlotsLocked is the seated slots of this playfield. e.mu held.
func (e *Engine) presentSlotsLocked() []int {
	var slots []int
	for _, s := range e.roster {
		if e.gameMode == config.ModeCooperative {
			slots = append(slots, s.Seat)
		} else if s.Team == e.teamIdx {
			slots = append(slots, s.TeamSlot)
		}
	}
	return slots
}
