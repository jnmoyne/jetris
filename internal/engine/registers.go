package engine

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"jetris/internal/config"
)

// GarbageRegister is a board's count of garbage rows owed since the start. Attackers
// add to it under CAS; the board's players apply Total - TxnRegister.Applied.
type GarbageRegister struct {
	Total  int `json:"total"`
	By     int `json:"by"`               // playerIdx of the last attacker, or of the raise's winner
	Raises int `json:"raises,omitempty"` // survival games: raises so far, which the next one's rows are drawn from
}

// TxnRegister is the first message of every gated transform, whose CAS makes it apply
// once. Coming first, it tells a victim that the piece about to vanish was pushed out,
// not locked.
type TxnRegister struct {
	Applied int    `json:"applied"`
	Op      string `json:"op"`
	Topped  []int  `json:"topped,omitempty"`
	Full    bool   `json:"full,omitempty"`
	By      int    `json:"by"` // playerIdx of the applier
}

const (
	txnOpShrink = "shrink"
	txnOpClear  = "clear"
	txnOpVacate = "vacate"
)

// opponentLedger caches an opposing board's garbage register for the attacker's
// CAS add.
type opponentLedger struct {
	reg GarbageRegister
	seq uint64
}

// handleGarbageRegisterEcho folds a garbage register: the own board's (boardKey "")
// into the owed mirror, an opponent's into the attack cache.
func (e *Engine) handleGarbageRegisterEcho(boardKey string, payload []byte, seq uint64) {
	var reg GarbageRegister
	if err := json.Unmarshal(payload, &reg); err != nil {
		return
	}
	if boardKey != "" {
		e.cacheOpponentGarbage(boardKey, reg, seq)
		return
	}
	e.mu.Lock()
	if seq > e.garbageOwedSeq {
		e.garbageOwed = reg.Total
		e.garbageOwedBy = reg.By
		e.garbageOwedSeq = seq
		e.survivalRaises = reg.Raises
	}
	deficit := e.garbageOwed - e.txnApplied
	e.mu.Unlock()
	if deficit > 0 {
		signal(e.applyGarbage)
	}
	if e.survival != config.SurvivalNone {
		signal(e.survivalKick) // the raise clock starts over
	}
}

func (e *Engine) cacheOpponentGarbage(boardKey string, reg GarbageRegister, seq uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if seq > e.opponentGarbage[boardKey].seq {
		e.opponentGarbage[boardKey] = opponentLedger{reg: reg, seq: seq}
	}
}

// handleTxnRegisterEcho folds the own board's txn register, and learns from it that a
// peer's raise put this player out: Topped, the vacates follow in the batch; Full,
// the board is lost and no vacate may come. The applier wrote the register through
// already, so its own echo is a no-op. open is the batch whose cells follow, "" if
// none do (transformOpenLocked).
func (e *Engine) handleTxnRegisterEcho(ctx context.Context, payload []byte, seq uint64, open string) {
	var txn TxnRegister
	if err := json.Unmarshal(payload, &txn); err != nil {
		return
	}
	boardLost := false
	e.mu.Lock()
	if seq > e.txnSeq {
		e.txnApplied = txn.Applied
		e.txnSeq = seq
		e.transformOpen, e.transformOpenAt = open, time.Now()
		if e.getMode() == ModePlayer {
			if txn.Full {
				boardLost = true
				e.hadActivePiece = false // no lock-in off a dead board
			}
			if slices.Contains(txn.Topped, e.playerIdx) {
				e.toppedByShrink = true
			}
		}
	}
	deficit := e.garbageOwed - e.txnApplied
	e.mu.Unlock()
	if boardLost {
		e.handleTopOut(ctx, false)
	} else if deficit > 0 {
		signal(e.applyGarbage)
	}
}

// captureRegisterSnapshot folds a register out of a board snapshot, like its echo.
func (e *Engine) captureRegisterSnapshot(ctx context.Context, boardKey, subject string, payload []byte, seq uint64) {
	if config.IsGarbageSubject(subject) {
		e.handleGarbageRegisterEcho(boardKey, payload, seq)
	} else if boardKey == "" && config.IsTxnSubject(subject) {
		e.handleTxnRegisterEcho(ctx, payload, seq, "") // a snapshot holds its transforms whole
	}
}
