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

// TestTeamVacateSurvivesGateContention pins the persistence of the teams
// elimination vacate. A topped-out player's piece is removed by a gated
// transform; on a busy board that gate keeps losing to teammate moves and
// other transforms. The old 6-attempt bound gave up, stranding the dead
// piece's active cells as a ghost obstacle that every later falling piece
// hovered on forever (the "frozen piece" bug) — nobody ever locks against
// another player's active cells, and nothing else vacates a dead player's
// piece. The vacate must instead ride out sustained contention.
func TestTeamVacateSurvivesGateContention(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p1 := engines[1]
	ctx := context.Background()

	// Sanity: p1 holds a live piece on the shared team-0 board.
	if p1.Playfield().ActivePieceForPlayer(1) == nil {
		t.Fatal("p1 has no active piece to vacate")
	}

	// Bump the txn register out from under the vacate on its first 8 commit
	// attempts — beyond the old 6-attempt bound that stranded the piece.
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

	// Eliminate p1 (a live-piece team top-out runs the gated vacate).
	p1.handleTeamTopOut(ctx, false)

	if got := losses.Load(); got <= 8 {
		t.Fatalf("vacate stopped after %d commit attempts — gave up inside the contention window", got)
	}

	// Server-side truth: no active cell owned by p1 may remain anywhere on the
	// shared team-0 board.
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

// An eliminated player's vacate is not a lock-in. handleTeamTopOut cleared
// hadActivePiece before the vacate so the zero-active edge it causes would
// not read as one — but the own-board consumer sets it again on every echo
// that finds the piece still there, and on a team's board echoes never stop:
// one teammate's step inside the vacate's round trip (any round trip, a
// retry or not) and the vacate's echo fired handleLockIn — a next piece
// spawned for a player who was out, left on the board for the team to play
// around. An eliminated engine runs no lock-in off its own echoes.
func TestTeamVacateIsNoLockIn(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p1 := engines[1]
	ctx := context.Background()
	if p1.Playfield().ActivePieceForPlayer(1) == nil {
		t.Fatal("p1 has no active piece to vacate")
	}
	pf := p1.Playfield()
	corner := game.CellPos{Row: pf.Height - 1, Col: 0}

	// The vacate loses its gate once, and inside that round trip the board
	// moves: a write nowhere near the piece, echoed to p1 before the vacate
	// is made again.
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

	// Its echo, and whatever it sets off, has time to land; then no cell of
	// p1's may be active on the stream — not the dead piece, not a new one.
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
