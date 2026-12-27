package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// Attacks are recorded in the victim board's garbage register, a cumulative total of
// rows owed, advanced under CAS: simultaneous attacks add up, and a victim that was
// away catches up from the latest value.

const ledgerBumpMaxAttempts = 20

// bumpVictimLedgers adds an attack of lines rows: to every surviving opponent in
// competitive, to one opposing team in teams.
func (e *Engine) bumpVictimLedgers(ctx context.Context, lines int) {
	if lines <= 0 {
		return
	}
	switch e.gameMode {
	case config.ModeCompetitive:
		e.mu.Lock()
		victims := make([]string, 0, len(e.opponentPlayfields))
		for oppID := range e.opponentPlayfields {
			if !e.eliminatedPlayers[oppID] {
				victims = append(victims, oppID)
			}
		}
		e.mu.Unlock()
		for _, oppID := range victims {
			go e.bumpLedger(ctx, oppID, config.CompetitiveGarbageSubject(e.gameID, oppID), lines)
		}
	case config.ModeTeams:
		opposing := e.nextGarbageTarget()
		go e.bumpLedger(ctx, TeamBoardKey(opposing), config.TeamGarbageSubject(e.gameID, opposing), lines)
	}
}

// nextGarbageTarget picks the opposing team an attack hits. Those still standing
// take turns, so a team sends and receives what it would in a duel however many
// teams play.
func (e *Engine) nextGarbageTarget() (t int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	left := e.playersLeftLocked()
	n := len(left)
	for range n - 1 {
		// attackRotor counts the other n-1 teams.
		t = (e.teamIdx + 1 + e.attackRotor%(n-1)) % n
		e.attackRotor++
		if left[t] > 0 {
			break
		}
	}
	return t
}

// bumpLedger CAS-adds lines to a victim's garbage register, from the cached value
// first and from the stream after a lost race.
func (e *Engine) bumpLedger(ctx context.Context, cacheKey, subject string, lines int) {
	e.mu.Lock()
	cached := e.opponentGarbage[cacheKey]
	e.mu.Unlock()
	total, seq := cached.reg.Total, cached.seq

	for attempt := range ledgerBumpMaxAttempts {
		if attempt > 0 {
			// The offset keeps simultaneous attackers out of lockstep.
			select {
			case <-time.After(min(time.Duration(attempt+e.playerIdx)*time.Millisecond, 10*time.Millisecond)):
			case <-ctx.Done():
				return
			}
			msgs, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, []string{subject})
			if err != nil {
				log.Printf("garbage ledger %s: refresh: %v", subject, err)
				return
			}
			total, seq = 0, 0
			if len(msgs) > 0 {
				var reg GarbageRegister
				if json.Unmarshal(msgs[0].Payload, &reg) == nil {
					total = reg.Total
				}
				seq = msgs[0].Seq
			}
		}

		reg := GarbageRegister{Total: total + lines, By: e.playerIdx}
		payload, _ := json.Marshal(reg)
		commitSeq, err := natspkg.PublishMoveAtomically(ctx, e.js, []natspkg.CellUpdate{{
			Subject:       subject,
			Payload:       payload,
			ExpectLastSeq: seq,
		}})
		if err == nil {
			e.cacheOpponentGarbage(cacheKey, reg, commitSeq)
			return
		}
		if !errors.Is(err, natspkg.ErrCASFailure) && !errors.Is(err, natspkg.ErrBatchTransient) {
			log.Printf("garbage ledger %s: publish: %v", subject, err)
			return
		}
	}
	log.Printf("garbage ledger %s: gave up after %d attempts", subject, ledgerBumpMaxAttempts)
}

// publishSurvivalRaise raises a shared board's floor: one CAS write to its garbage
// register. Every engine's clock fires at about the same time and one write lands. A
// lost one is not retried: the winner's echo re-arms every clock. owed, seq and
// raises are the register as the clock saw it, or a peer's raise folded since would
// be added to instead of lost to. Runs off runInput: it touches no cell.
func (e *Engine) publishSurvivalRaise(ctx context.Context, owed int, seq uint64, raises int) {
	rows := game.SurvivalRaiseRows(e.survival, e.seed, raises+1)
	if rows <= 0 {
		return
	}
	payload, _ := json.Marshal(GarbageRegister{Total: owed + rows, Raises: raises + 1, By: e.playerIdx})
	subject := e.garbageSubject()
	_, err := natspkg.PublishMoveAtomically(ctx, e.js, []natspkg.CellUpdate{{
		Subject:       subject,
		Payload:       payload,
		ExpectLastSeq: seq,
	}})
	// A lost race re-arms the clock through the winner's echo or the housekeeping
	// backstop.
	if err != nil && !errors.Is(err, natspkg.ErrCASFailure) && !errors.Is(err, natspkg.ErrBatchTransient) {
		log.Printf("survival raise %s: publish: %v", subject, err)
	}
}

// applyOwedGarbage applies the rows owed and not yet applied as one gated transform.
// Runs on runInput, so it never races the player's own moves. The gate and the
// cumulative registers make it exactly once.
func (e *Engine) applyOwedGarbage(ctx context.Context) {
	e.settlePipeline(ctx)
	var topped []int
	var full bool
	committed := e.publishGatedTransform(ctx, txnOpShrink, false, func(pf *game.Playfield, owed GarbageRegister, txn TxnRegister) ([]game.Row, TxnRegister, bool) {
		deficit := owed.Total - txn.Applied
		if deficit <= 0 {
			return nil, TxnRegister{}, false
		}
		// A recompute draws new holes. A rising floor's follow the seed and the rows
		// applied so far, so every draw is the same.
		holes := e.garbageRaiseHoles(pf.Width, e.garbageHoles, deficit, e.randomGarbageHoles)
		if e.survival != config.SurvivalNone {
			holes = game.SurvivalHoles(pf.Width, e.garbageHoles, txn.Applied, deficit, e.randomGarbageHoles, e.seed)
		}
		rows, t, f := pf.ProjectShrinkCascade(deficit, owed.By, holes)
		topped, full = t, f
		if f || slices.Contains(t, e.playerIdx) {
			// Before the publish, or its echoes would read as a lock-in. If the gate
			// rejects the batch, the next echo of the piece sets it again.
			e.mu.Lock()
			e.hadActivePiece = false
			e.mu.Unlock()
		}
		return rows, TxnRegister{Applied: owed.Total, Topped: t, Full: f}, true
	})
	if !committed {
		return
	}

	e.emitFullBoardRerender()

	// A teammate pushed out learns it from the txn echo; ours is a no-op after the
	// write-through.
	if full || slices.Contains(topped, e.playerIdx) {
		e.handleTopOut(ctx, false)
	}
}
