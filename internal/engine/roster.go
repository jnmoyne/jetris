package engine

import (
	"context"
	"slices"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// An open game's roster changes while it runs. A piece left behind is vacated by the
// other engines (vacateIdlePeers), and a game across several playfields ends when only
// one still has players (alivePlayfieldsLocked).

// peerCell is the last write of another seat's active cell and when it arrived. Kept
// per cell: a seat can have cells at two anchors, its piece and a stray copy.
type peerCell struct {
	seq uint64
	at  time.Time
}

// notePeerCell restarts a peer cell's idle clock when it is written, and forgets a
// position without one. e.mu held.
func (e *Engine) notePeerCell(pos game.CellPos, c game.Cell, seq uint64, now time.Time) {
	if !e.sharedBoard() {
		return
	}
	if !c.Active || c.PlayerIdx == e.playerIdx {
		delete(e.peerCells, pos)
		return
	}
	if cur, ok := e.peerCells[pos]; ok && cur.seq == seq {
		return
	}
	e.peerCells[pos] = peerCell{seq: seq, at: now}
}

// seatPresentLocked reports whether the seat is held; true with no roster. e.mu held.
func (e *Engine) seatPresentLocked(seat int) bool {
	return e.roster == nil || slices.ContainsFunc(e.roster, func(s Seat) bool { return s.Seat == seat })
}

// vacateIdlePeers vacates the other seats' pieces, one batch each, that nothing has
// written for idleVacateAfter or whose seat is free. A live piece is written far more
// often than that. Runs on the housekeeping tick.
func (e *Engine) vacateIdlePeers(ctx context.Context) {
	if !e.sharedBoard() || e.solo() || e.getMode() != ModePlayer {
		return
	}
	now := time.Now()
	type group struct {
		seat   int
		cells  map[game.CellPos]game.Cell
		newest time.Time
	}
	e.mu.Lock()
	for pos := range e.peerCells {
		if c := e.playfield.Rows[pos.Row].Cells[pos.Col]; !c.Active || c.PlayerIdx == e.playerIdx {
			delete(e.peerCells, pos)
		}
	}
	groups := map[game.Cell]*group{}
	for r, row := range e.playfield.Rows {
		for col, c := range row.Cells {
			if !c.Active || c.PlayerIdx == e.playerIdx {
				continue
			}
			pos := game.CellPos{Row: r, Col: col}
			pc, ok := e.peerCells[pos]
			if !ok {
				// written through ahead of its echo
				pc = peerCell{seq: e.playfield.CellLastSeq(r, col), at: now}
				e.peerCells[pos] = pc
			}
			key := pieceKey(c)
			g := groups[key]
			if g == nil {
				g = &group{seat: c.PlayerIdx, cells: map[game.CellPos]game.Cell{}}
				groups[key] = g
			}
			g.cells[pos] = game.Cell{}
			if pc.at.After(g.newest) {
				g.newest = pc.at
			}
		}
	}
	var stale []*group
	for _, g := range groups {
		if !e.seatPresentLocked(g.seat) || now.Sub(g.newest) >= e.idleVacateAfter {
			stale = append(stale, g)
		}
	}
	e.mu.Unlock()
	for _, g := range stale {
		e.vacateCells(ctx, g.cells, false)
	}
}

// vacateOwnTeamPiece removes this seat's piece from a team board, through the gate: a
// raise projected from a stale snapshot would bring it back. locked: the caller holds
// e.mu.
func (e *Engine) vacateOwnTeamPiece(ctx context.Context, locked bool) {
	e.publishGatedTransform(ctx, txnOpVacate, locked, func(pf *game.Playfield, _ GarbageRegister, txn TxnRegister) ([]game.Row, TxnRegister, bool) {
		if pf.ActivePieceForPlayer(e.playerIdx) == nil {
			return nil, TxnRegister{}, false // already gone
		}
		pf = pf.Clone()
		pf.ClearActiveCellsForPlayer(e.playerIdx)
		return pf.Rows, TxnRegister{Applied: txn.Applied}, true
	})
}

// vacateCells empties cells of other seats' pieces: through the gate on a team board,
// else as one batch at their last-seen sequences, so a cell written since fails it.
// Reports whether it committed. locked: the caller holds e.mu.
func (e *Engine) vacateCells(ctx context.Context, cells map[game.CellPos]game.Cell, locked bool) bool {
	if e.gameMode != config.ModeTeams {
		return e.publishProjectedCells(ctx, cells, nil, nil, nil, locked)
	}
	return e.publishGatedTransform(ctx, txnOpVacate, locked, func(pf *game.Playfield, _ GarbageRegister, txn TxnRegister) ([]game.Row, TxnRegister, bool) {
		clone := pf.Clone()
		found := false
		for pos := range cells {
			if c := &clone.Rows[pos.Row].Cells[pos.Col]; c.Active && c.PlayerIdx != e.playerIdx {
				*c = game.Cell{}
				found = true
			}
		}
		if !found {
			return nil, TxnRegister{}, false // already gone
		}
		return clone.Rows, TxnRegister{Applied: txn.Applied}, true
	})
}

// VacateOwnPiece takes this player's piece off a shared board as they leave the game.
// Call it before the seat is freed.
func (e *Engine) VacateOwnPiece(ctx context.Context) {
	if e.getMode() != ModePlayer {
		return
	}
	e.setMode(ModeGameOver)
	cells := map[game.CellPos]game.Cell{}
	e.mu.Lock()
	e.hadActivePiece = false
	for r, row := range e.playfield.Rows {
		for c, cell := range row.Cells {
			if cell.Active && cell.PlayerIdx == e.playerIdx {
				cells[game.CellPos{Row: r, Col: c}] = game.Cell{}
			}
		}
	}
	e.mu.Unlock()
	switch {
	case len(cells) == 0 || !e.sharedBoard() || e.solo():
	case e.gameMode == config.ModeTeams:
		e.vacateOwnTeamPiece(ctx, false)
	default:
		e.publishMergeRetry(ctx, cells, nil, nil, false, nil)
	}
}

// alivePlayfieldsLocked counts the playfields with a player still in the game, and
// names the last one (-1: none). Without a roster every seat counts as held. e.mu held.
func (e *Engine) alivePlayfieldsLocked() (alive, last int) {
	last = -1
	switch e.gameMode {
	case config.ModeCooperative:
		if e.roster == nil || len(e.roster) > 0 {
			return 1, 0
		}
		return 0, -1
	case config.ModeTeams:
		for t, players := range e.playersLeftLocked() {
			if players > 0 {
				alive, last = alive+1, t
			}
		}
		return alive, last
	default:
		if e.roster == nil {
			alive = e.playerCount - len(e.eliminatedPlayers)
			if alive == 1 && !e.eliminatedPlayers[e.playerID] {
				last = e.playerIdx
			}
			return max(alive, 0), last
		}
		for _, s := range e.roster {
			if !e.eliminatedPlayers[s.PlayerID] {
				alive, last = alive+1, s.Seat
			}
		}
		return alive, last
	}
}

// playersLeftLocked counts each team's players still in the game. Teams only; e.mu held.
func (e *Engine) playersLeftLocked() []int {
	left := make([]int, e.TeamCount())
	if e.roster == nil {
		for t := range left {
			left[t] = e.teamSize
		}
		for pid := range e.eliminatedPlayers {
			if t := e.eliminatedTeam[pid]; t >= 0 && t < len(left) {
				left[t]--
			}
		}
		return left
	}
	for _, s := range e.roster {
		if s.Team >= 0 && s.Team < len(left) && !e.eliminatedPlayers[s.PlayerID] {
			left[s.Team]++
		}
	}
	return left
}

// evaluateRosterOutcome decides a competitive or teams game once at most one board has
// a player standing; none is a draw. Runs after every roster push and elimination.
func (e *Engine) evaluateRosterOutcome(ctx context.Context) {
	if e.gameMode == config.ModeCooperative || !e.gameStarted.Load() {
		return
	}
	e.mu.Lock()
	if e.outcomeDecided || e.roster == nil {
		e.mu.Unlock()
		return
	}
	alive, last := e.alivePlayfieldsLocked()
	if e.teamOutcomeDone {
		// The events have named the winner, who may have topped out since.
		alive, last = 1, e.winTeam
	}
	if alive > 1 {
		e.mu.Unlock()
		return
	}
	winners, winTeam := map[string]bool{}, -1
	if e.gameMode == config.ModeTeams {
		winTeam = last
	}
	for _, s := range e.roster {
		if e.gameMode == config.ModeTeams && s.Team == last || e.gameMode == config.ModeCompetitive && s.Seat == last {
			winners[s.PlayerID] = true
		}
	}
	e.mu.Unlock()
	if e.decideOutcome(winners, winTeam, false) {
		e.finishGame(ctx)
	}
}
