package engine

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// The vacate of an eliminated player's piece must outlast a busy gate: given up, it leaves a ghost
// nobody can lock against or remove.
func TestTeamVacateSurvivesGateContention(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p1 := engines[1]
	ctx := context.Background()

	if p1.Playfield().ActivePieceForPlayer(1) == nil {
		t.Fatal("p1 has no active piece to vacate")
	}

	// Another transform takes the gate on the first 8 attempts.
	var losses atomic.Int32
	p1.testHookBeforeGatedCommit = func(op string) {
		if op != txnOpVacate || losses.Add(1) > 8 {
			return
		}
		data, _ := json.Marshal(TxnRegister{Applied: 0, Op: "test-competitor", By: 9})
		if _, err := js.Publish(context.Background(), config.TeamTxnSubject(gameID, 0), data); err != nil {
			t.Errorf("competing txn bump: %v", err)
		}
	}

	p1.handleTeamTopOut(ctx, false)

	if got := losses.Load(); got <= 8 {
		t.Fatalf("vacate stopped after %d commit attempts — gave up inside the contention window", got)
	}

	waitUntil(t, 5*time.Second, func() bool {
		pf := p1.Playfield()
		var subjects []string
		for r := 0; r < pf.Height; r++ {
			for c := 0; c < pf.Width; c++ {
				subjects = append(subjects, config.TeamCellSubject(gameID, 0, r, c))
			}
		}
		msgs, err := natspkg.FetchPlayfieldState(context.Background(), js, gameID, subjects)
		if err != nil {
			return false
		}
		for _, m := range msgs {
			cell, err := game.UnmarshalCell(m.Payload)
			if err != nil {
				continue
			}
			if cell.Active && cell.PlayerIdx == 1 {
				return false
			}
		}
		return true
	}, "the dead piece's cells to be vacated from the stream")
}

// An eliminated player's vacate is no lock-in: a teammate's echo inside its round trip sets
// hadActivePiece again, and the next piece must not spawn for a player who is out.
func TestTeamVacateIsNoLockIn(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p1 := engines[1]
	ctx := context.Background()
	if p1.Playfield().ActivePieceForPlayer(1) == nil {
		t.Fatal("p1 has no active piece to vacate")
	}
	pf := p1.Playfield()
	corner := game.CellPos{Row: pf.Height - 1, Col: 0}

	// The vacate loses its gate once, and the board moves, away from the piece, before it is made again.
	var calls atomic.Int32
	p1.testHookBeforeGatedCommit = func(op string) {
		if op != txnOpVacate || calls.Add(1) > 1 {
			return
		}
		data, _ := json.Marshal(TxnRegister{Applied: 0, Op: "test-competitor", By: 9})
		if _, err := js.Publish(context.Background(), config.TeamTxnSubject(gameID, 0), data); err != nil {
			t.Errorf("competing txn bump: %v", err)
		}
		if _, err := js.Publish(context.Background(), config.TeamCellSubject(gameID, 0, corner.Row, corner.Col), []byte("{}")); err != nil {
			t.Errorf("a write on the board: %v", err)
		}
		waitUntil(t, 5*time.Second, func() bool {
			p1.mu.Lock()
			defer p1.mu.Unlock()
			return p1.playfield.CellLastSeq(corner.Row, corner.Col) > 0
		}, "p1 to see the board move")
	}

	p1.handleTeamTopOut(ctx, false)
	if calls.Load() < 2 {
		t.Fatalf("the vacate was made %d time(s), want it made again after the lost gate", calls.Load())
	}

	// Time for the echo and whatever it sets off.
	time.Sleep(500 * time.Millisecond)
	var subjects []string
	for r := 0; r < pf.Height; r++ {
		for c := 0; c < pf.Width; c++ {
			subjects = append(subjects, config.TeamCellSubject(gameID, 0, r, c))
		}
	}
	msgs, err := natspkg.FetchPlayfieldState(context.Background(), js, gameID, subjects)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if cell, err := game.UnmarshalCell(m.Payload); err == nil && cell.Active && cell.PlayerIdx == 1 {
			t.Fatalf("an active cell of the eliminated player's at (%d,%d): a piece spawned off the vacate's echo", m.Row, m.Col)
		}
	}
}
