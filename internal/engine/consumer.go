package engine

import (
	"context"
	"encoding/json"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// runConsumer applies every cell filterSubject delivers to pf, the own board or,
// with opponentID set, another's.
func (e *Engine) runConsumer(ctx context.Context, pf *game.Playfield, filterSubject, opponentID string, startSeq uint64) {
	e.consume(ctx, filterSubject, startSeq, func(msg jetstream.Msg) { e.handleBoardMsg(ctx, pf, opponentID, msg) })
}

func (e *Engine) handleBoardMsg(ctx context.Context, pf *game.Playfield, opponentID string, msg jetstream.Msg) {
	own := opponentID == ""
	subject := msg.Subject()
	var seq uint64
	if md, err := msg.Metadata(); err == nil {
		seq = md.Sequence.Stream
	}
	batchID, batchEnd := msg.Headers().Get(batchIDHeader), msg.Headers().Get(batchCommitHeader) != ""

	// Before the register branch: a gated transform's first message, the one the
	// measurement waits for, is a register.
	if own {
		e.noteRTTEcho(seq)
	}
	switch {
	case config.IsGarbageSubject(subject):
		e.handleGarbageRegisterEcho(opponentID, msg.Data(), seq)
		return
	case config.IsTxnSubject(subject):
		if own {
			if batchEnd {
				batchID = "" // a register alone in its batch
			}
			e.handleTxnRegisterEcho(ctx, msg.Data(), seq, batchID)
		}
		return
	}

	row, col := natspkg.ParseCellFromSubject(subject)
	cell, err := game.UnmarshalCell(msg.Data())
	if row < 0 || err != nil {
		return
	}
	e.mu.Lock()
	pf.Apply(row, col, cell, seq)
	if !own {
		e.mu.Unlock()
		e.emitUpdate(EngineUpdate{Kind: UpdateOpponentField, ChangedRows: []int{row}, OpponentID: opponentID})
		return
	}
	if batchEnd && batchID == e.transformOpen {
		e.transformOpen = "" // the transform is on the replica whole
	}
	e.echoField.Apply(row, col, cell, seq)
	e.notePeerCell(game.CellPos{Row: row, Col: col}, cell, seq, time.Now())
	// A solo game is played on the local board: the echo only keeps the replicas,
	// and the lock-in fired when the lock was journaled.
	if e.solo() {
		e.mu.Unlock()
	} else {
		e.checkLockInLocked(ctx)
		e.mu.Unlock()
		signal(e.cellUpdated)
	}
	e.emitUpdate(EngineUpdate{Kind: UpdatePlayfield, ChangedRows: []int{row}})
}

// checkLockInLocked runs after every echo on a board with company: had a piece,
// now none, is a lock-in. Never for an engine that is out: an eliminated player is
// still ModePlayer until its vacate is made, and an echo in between sets
// hadActivePiece again. e.mu held.
func (e *Engine) checkLockInLocked(ctx context.Context) {
	hasPiece := e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
	if e.hadActivePiece && !hasPiece && e.getMode() == ModePlayer && !e.eliminatedPlayers[e.playerID] {
		if e.toppedByShrink {
			// A peer's shrink pushed the piece off the top.
			e.toppedByShrink = false
			e.handleTopOut(ctx, true)
		} else {
			e.handleLockIn(ctx)
			hasPiece = e.playfield.ActivePieceForPlayer(e.playerIdx) != nil // the next one is written through
		}
	}
	e.hadActivePiece = hasPiece
	// This message may be the blocker moving away. Waiting for the housekeeping
	// tick would starve the seat behind fast pieces.
	if e.spawnPending && !hasPiece && e.getMode() == ModePlayer && e.gameStarted.Load() {
		e.spawnPiece(ctx, true)
		e.hadActivePiece = e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
	}
}

func (e *Engine) handleLockIn(ctx context.Context) {
	// A lock this engine did not publish has a zero award. The Guideline scores a
	// clear at the level before it.
	award := e.lockAward
	e.lockAward = lockAward{}
	// e.mu is released around every round trip below, or a far server would stall the
	// UI and the input loop. spawning keeps the watchdog off meanwhile. The caller
	// holds the lock again on return (the deferred Lock runs before the flag clears)
	// and must read the board again.
	e.lockInFlight = false
	e.spawning = true
	defer func() { e.spawning = false }()
	level := game.Level(int(e.totalLines.Load()))

	// Lines, score, event and attack follow the rows the committed collapse cleared,
	// which a lost race may have changed; not committed, the rows stay full for the
	// next lock-in to find. Teams, competitive and a crew with a rising floor take
	// the gate; a plain crew has none.
	var clearedRows []int // before the collapse
	var after []game.Row  // the board after it, for the perfect clear
	if len(game.CompletedRows(e.playfield)) > 0 {
		collapse := func(pf *game.Playfield) ([]game.Row, bool) {
			clearedRows = game.CompletedRows(pf)
			if len(clearedRows) == 0 {
				return nil, false
			}
			after = pf.ProjectClearRows(clearedRows, e.sharedBoard())
			return after, true
		}
		var committed bool
		e.mu.Unlock()
		if e.gameMode == config.ModeCooperative && !e.survivalRegisters() {
			committed = e.publishCoopTransform(ctx, collapse)
		} else {
			committed = e.publishGatedTransform(ctx, txnOpClear, false, func(pf *game.Playfield, _ GarbageRegister, txn TxnRegister) ([]game.Row, TxnRegister, bool) {
				rows, ok := collapse(pf)
				return rows, TxnRegister{Applied: txn.Applied}, ok
			})
		}
		e.mu.Lock()
		if !committed {
			clearedRows = nil
		}
	}
	clearedLines := len(clearedRows)

	clear, points := e.accountLock(clearedLines, award, after, level)

	if clearedLines > 0 {
		e.totalLines.Add(int64(clearedLines))
		e.ownClearLines.Add(int64(clearedLines))
	}
	if points > 0 {
		e.score.Add(int64(points))
		e.ownScore.Add(int64(points))
	}
	e.refreshLevel()

	if clearedLines > 0 {
		e.emitFullBoardRerender()
		e.emitUpdate(EngineUpdate{Kind: UpdateRowsCleared, ChangedRows: clearedRows})
	}
	if points > 0 {
		e.emitUpdate(EngineUpdate{Kind: UpdateScore, Score: int(e.score.Load())})
	}
	if e.gameMode == config.ModeTeams && (clearedLines > 0 || points > 0) {
		// Everyone else folds it off the event.
		e.teamScores[e.teamIdx].Add(int64(points))
		e.teamLines[e.teamIdx].Add(int64(clearedLines))
		e.emitTeamStats()
	}
	// Drop points alone are not announced on the banner.
	if clearedLines > 0 || clear.Spin != game.TSpinNone {
		e.emitUpdate(EngineUpdate{Kind: UpdateAward, PlayerID: e.playerID, Clear: clear, Score: points})
	}

	// Off the lock to the end: spawnPiece takes it itself.
	e.mu.Unlock()
	defer e.mu.Lock()

	// Every lock that scored is announced, lines or not, with the sender's
	// cumulative totals: receivers fold deltas.
	if clearedLines > 0 || points > 0 {
		ev := GameEvent{
			Kind:         EventLineClear,
			PlayerID:     e.playerID,
			Team:         e.teamIdx,
			Score:        points,
			LinesCleared: clearedLines,
			ClearedRows:  clearedRows,
			TSpin:        int(clear.Spin),
			BackToBack:   clear.BackToBack,
			Combo:        clear.Combo,
			Perfect:      clear.Perfect,
			TotalScore:   int(e.ownScore.Load()),
			TotalLines:   int(e.ownClearLines.Load()),
			PieceCount:   e.pieceIdx.Load() + 1, // this piece included
		}
		data, _ := json.Marshal(ev)
		e.publishEvent(config.EventKindSubject(e.gameID, string(EventLineClear), e.playerID), data)
	}

	// On a goroutine: the attack must not delay the spawn.
	if clearedLines > 0 && (e.gameMode == config.ModeTeams || e.gameMode == config.ModeCompetitive) {
		go e.bumpVictimLedgers(ctx, clear.AttackRows(e.guidelineGarbage))
	}

	e.emitUpdate(EngineUpdate{Kind: UpdatePieceLocked})

	e.pieceIdx.Add(1)
	go e.publishPieceIdxUpdate(e.pieceIdx.Load())

	if e.getMode() == ModePlayer {
		e.spawnPiece(ctx, false)
	}
}

func (e *Engine) runCountdownConsumer(ctx context.Context) {
	e.consume(ctx, config.CountdownSubject(e.gameID), 0, func(msg jetstream.Msg) {
		var cd struct {
			Seconds int `json:"seconds"`
		}
		// In a running game this is history.
		if json.Unmarshal(msg.Data(), &cd) == nil && !e.gameStarted.Load() {
			e.emitUpdate(EngineUpdate{Kind: UpdateCountdown, Countdown: cd.Seconds})
		}
	})
}

func (e *Engine) runMetaConsumer(ctx context.Context) {
	e.consume(ctx, config.MetaSubject(e.gameID), 0, func(msg jetstream.Msg) {
		var meta config.GameMeta
		if json.Unmarshal(msg.Data(), &meta) != nil {
			return
		}
		if meta.Status == config.GameStatusInProgress {
			e.noteGameStarted(meta)
		}
		if meta.Status == config.GameStatusFinished || meta.Status == config.GameStatusArchived {
			// A spectator's clock stops here.
			if !meta.FinishedAt.IsZero() {
				e.survivalEnd.CompareAndSwap(0, meta.FinishedAt.UnixNano())
			}
			if e.getMode() == ModePlayer {
				// A peer decided the game before our events consumer got there. The
				// events still to come may turn this into a win.
				e.transitionToSpectator(false)
			}
		}
		// Spectators need the status too, to leave the countdown.
		e.emitUpdate(EngineUpdate{Kind: UpdateGameStatus, GameStatus: string(meta.Status)})
		if meta.Status == config.GameStatusInProgress && e.getMode() == ModePlayer {
			e.mu.Lock()
			// hadActivePiece still set means a lock is written through and its echo is
			// on its way: spawning now would hide the lock-in, and the clear with it.
			if e.playfield.ActivePieceForPlayer(e.playerIdx) == nil && !e.hadActivePiece {
				e.spawnPiece(ctx, true)
			}
			e.mu.Unlock()
		}
	})
}

func (e *Engine) runEventsConsumer(ctx context.Context) {
	e.consume(ctx, config.EventsSubjectFilter(e.gameID), 0, func(msg jetstream.Msg) {
		// The first event past the join ends the replay.
		if md, err := msg.Metadata(); err == nil && md.Sequence.Stream > e.joinSeq {
			e.eventReplay.Store(false)
		}
		var ev GameEvent
		if json.Unmarshal(msg.Data(), &ev) == nil {
			e.handleGameEvent(ctx, ev)
		}
	})
}

// showClear shows a lock made by another player of this board: the rows, and the
// banner for a clear or a T-spin.
func (e *Engine) showClear(ev GameEvent) {
	if e.gameMode == config.ModeCompetitive || e.gameMode == config.ModeTeams && ev.Team != e.teamIdx {
		return
	}
	if ev.LinesCleared > 0 {
		// The board's own row updates may have been dropped, so repaint it all.
		e.emitFullBoardRerender()
	}
	if e.eventReplay.Load() {
		return // from before we joined: not news
	}
	if ev.LinesCleared > 0 && len(ev.ClearedRows) > 0 {
		e.emitUpdate(EngineUpdate{Kind: UpdateRowsCleared, ChangedRows: ev.ClearedRows})
	}
	if ev.LinesCleared > 0 || ev.TSpin != 0 {
		e.emitUpdate(EngineUpdate{Kind: UpdateAward, PlayerID: ev.PlayerID, Clear: awardFromEvent(ev), Score: ev.Score})
	}
}

// restoreOwnTotals takes this player's totals from their last line_clear, for a
// rejoin: the others fold deltas against them, and would drop a clear announced
// below them. The replay of our own events then only fills our scoreboard row and
// tally. Runs in Start, before anything else touches the totals.
func (e *Engine) restoreOwnTotals(payload []byte) {
	var ev GameEvent
	if err := json.Unmarshal(payload, &ev); err != nil || ev.PlayerID != e.playerID {
		return
	}
	e.ownScore.Store(int64(ev.TotalScore))
	e.ownClearLines.Store(int64(ev.TotalLines))
	e.score.Add(int64(ev.TotalScore))
	e.totalLines.Add(int64(ev.TotalLines))
	e.refreshLevel()
	if ev.TotalScore > 0 {
		e.emitUpdate(EngineUpdate{Kind: UpdateScore, Score: int(e.score.Load())})
	}
	if e.gameMode == config.ModeTeams {
		e.teamScores[e.teamIdx].Add(int64(ev.TotalScore))
		e.teamLines[e.teamIdx].Add(int64(ev.TotalLines))
		e.emitTeamStats()
	}
}

// foldTotals folds a sender's cumulative totals as the delta from the last seen,
// so a replay counts nothing twice and a missed event is made up by the next. Our
// own echo moves only the per-player scoreboard. Reports whether the event was
// another player's and not stale.
func (e *Engine) foldTotals(ev GameEvent) bool {
	e.mu.Lock()
	seen := e.eventTotals[ev.PlayerID]
	deltaScore := ev.TotalScore - seen.score
	deltaLines := ev.TotalLines - seen.lines
	if deltaScore < 0 || deltaLines < 0 {
		e.mu.Unlock()
		return false // already folded
	}
	e.eventTotals[ev.PlayerID] = struct{ score, lines, team int }{ev.TotalScore, ev.TotalLines, ev.Team}
	// A line_clear that moves nothing is a replay. A game_over only adds the piece
	// count.
	if ev.Kind != EventLineClear || deltaScore > 0 || deltaLines > 0 {
		e.tallyLocked(ev)
	}
	e.mu.Unlock()
	if deltaScore > 0 || deltaLines > 0 {
		e.emitUpdate(EngineUpdate{Kind: UpdatePlayerScores})
	}
	if ev.PlayerID == e.playerID {
		return false
	}
	own := e.gameMode == config.ModeCooperative
	if e.gameMode == config.ModeTeams && ev.Team >= 0 && ev.Team < e.TeamCount() {
		e.teamScores[ev.Team].Add(int64(deltaScore))
		e.teamLines[ev.Team].Add(int64(deltaLines))
		if deltaScore > 0 || deltaLines > 0 {
			e.emitTeamStats()
		}
		own = ev.Team == e.teamIdx
	}
	if own {
		// Seats scored on their own share the crew's lines and level, not its points.
		if !e.individual {
			e.score.Add(int64(deltaScore))
		}
		e.totalLines.Add(int64(deltaLines))
		e.refreshLevel()
		if deltaScore > 0 && !e.individual {
			e.emitUpdate(EngineUpdate{Kind: UpdateScore, Score: int(e.score.Load())})
		}
	}
	return true
}

func (e *Engine) handleGameEvent(ctx context.Context, ev GameEvent) {
	switch ev.Kind {
	case EventLineClear:
		if e.foldTotals(ev) {
			e.showClear(ev)
		}
		e.checkLineGoal(ctx, ev) // whatever the fold says: our own echo can carry the crossing
	case EventGameOver:
		e.foldTotals(ev) // it carries the last locks' points
		switch {
		case e.gameMode == config.ModeTeams:
			e.handleTeamGameOverEvent(ctx, ev)
		case e.gameMode == config.ModeCompetitive:
			e.handleCompetitiveGameOverEvent(ctx, ev)
		case e.individual:
			// The totals up to this event, the topper's own echo included, rank the
			// seats the same way on every engine.
			e.decideOutcome(e.topScorers(), -1, false)
			if ev.PlayerID != e.playerID {
				e.finishGame(ctx)
			}
		case ev.PlayerID != e.playerID:
			// One top-out ends the crew's game. With a goal, nobody wins.
			if e.lineGoal > 0 {
				e.decideOutcome(nil, -1, false)
			} else {
				e.transitionToSpectator(false)
			}
			e.finishGame(ctx)
		}
	}
}

// handleCompetitiveGameOverEvent records an elimination: the last player standing
// wins.
func (e *Engine) handleCompetitiveGameOverEvent(ctx context.Context, ev GameEvent) {
	e.mu.Lock()
	e.eliminatedPlayers[ev.PlayerID] = true
	eliminated := len(e.eliminatedPlayers)
	rostered := e.roster != nil
	e.mu.Unlock()
	e.emitUpdate(EngineUpdate{Kind: UpdatePlayerEliminated, EliminatedPlayerID: ev.PlayerID})

	switch {
	case rostered:
		e.evaluateRosterOutcome(ctx) // an open game counts the seats held
	case ev.PlayerID != e.playerID && eliminated >= e.playerCount-1 && e.getMode() == ModePlayer:
		e.transitionToSpectator(true)
		e.finishGame(ctx)
	case eliminated >= e.playerCount:
		e.finishGame(ctx) // a draw: nobody was left standing to do it
	}
}

// handleTeamGameOverEvent records an elimination and decides the game, once: a
// team is out when all its members are, and the last one standing wins. The
// events are one ordered stream, so every engine decides the same.
func (e *Engine) handleTeamGameOverEvent(ctx context.Context, ev GameEvent) {
	e.mu.Lock()
	e.eliminatedPlayers[ev.PlayerID] = true
	e.eliminatedTeam[ev.PlayerID] = ev.Team
	alive, winTeam := e.alivePlayfieldsLocked()
	decide := alive <= 1 && !e.teamOutcomeDone && !e.outcomeDecided
	if decide {
		e.teamOutcomeDone, e.winTeam = true, winTeam
	}
	e.mu.Unlock()

	if ev.PlayerID != e.playerID {
		e.emitUpdate(EngineUpdate{Kind: UpdatePlayerEliminated, EliminatedPlayerID: ev.PlayerID, Team: ev.Team})
	}
	if !decide {
		return
	}
	// An eliminated player's screen waits for this.
	e.emitUpdate(EngineUpdate{Kind: UpdateGameStatus, GameStatus: string(config.GameStatusFinished)})

	switch {
	case winTeam < 0: // a draw: any player finishes the game
		e.finishGame(ctx)
	case winTeam == e.teamIdx && e.initialMode == ModePlayer: // eliminated members win too
		e.transitionToSpectator(true)
		e.finishGame(ctx)
	}
}
