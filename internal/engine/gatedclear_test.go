package engine

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// setupCompetitiveEngine starts the only engine of a two-seat competitive game.
func setupCompetitiveEngine(t *testing.T, gameID string) (*Engine, jetstream.JetStream) {
	t.Helper()
	// Seed 5: a horizontal I first, at columns 3-6.
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, Seed: 5})
	e := New(js, gameID, "p1", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	return e, js
}

func publishCompetitiveCell(t *testing.T, js jetstream.JetStream, gameID, playerID string, row, col int, cell game.Cell) {
	t.Helper()
	data, err := cell.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := natspkg.PublishCellsAtomicallyNoCAS(context.Background(), js, []natspkg.CellUpdate{{
		Subject: config.CompetitiveCellSubject(gameID, playerID, row, col),
		Payload: data,
	}}); err != nil {
		t.Fatal(err)
	}
}

// fetchCompetitiveCell reads a cell's last message, an empty cell if there is none.
func fetchCompetitiveCell(t *testing.T, js jetstream.JetStream, gameID, playerID string, row, col int) game.Cell {
	t.Helper()
	msgs, err := natspkg.FetchPlayfieldState(context.Background(), js, gameID,
		[]string{config.CompetitiveCellSubject(gameID, playerID, row, col)})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 {
		return game.Cell{}
	}
	c, err := game.UnmarshalCell(msgs[0].Payload)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The rows above a cleared line shift down, the headroom's included.
func TestCompetitiveClearCollapsesHeadroom(t *testing.T) {
	e, js := setupCompetitiveEngine(t, "gated-clear-headroom")

	// Clear of the spawn columns 3-6.
	marker := game.Cell{Occupied: true, PieceType: game.PieceJ, PlayerIdx: 0}
	publishCompetitiveCell(t, js, "gated-clear-headroom", "p1", 3, 0, marker)
	publishCompetitiveCell(t, js, "gated-clear-headroom", "p1", 2, 1, marker)

	bottom := config.TotalRows - 1
	for c := 0; c < config.StandardWidth; c++ {
		if c >= 3 && c <= 6 {
			continue
		}
		publishCompetitiveCell(t, js, "gated-clear-headroom", "p1", bottom, c,
			game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0})
	}

	start(t, e)
	waitUntil(t, 3*time.Second, func() bool {
		return e.Playfield().ActivePieceForPlayer(0) != nil
	}, "first piece to spawn")

	e.HardDrop()
	waitUntil(t, 3*time.Second, func() bool {
		return e.Score() > 0 && len(game.CompletedRows(e.Playfield())) == 0
	}, "the line clear to register")

	// On the stream, and on the replica below.
	if c := fetchCompetitiveCell(t, js, "gated-clear-headroom", "p1", 4, 0); !c.Occupied || c.PieceType != game.PieceJ {
		t.Errorf("row-3 marker did not drop to row 4: %+v", c)
	}
	if c := fetchCompetitiveCell(t, js, "gated-clear-headroom", "p1", 3, 0); c.Occupied {
		t.Errorf("row 3 col 0 still occupied after the collapse (duplicated cell): %+v", c)
	}
	if c := fetchCompetitiveCell(t, js, "gated-clear-headroom", "p1", 3, 1); !c.Occupied || c.PieceType != game.PieceJ {
		t.Errorf("row-2 marker did not drop to row 3: %+v", c)
	}
	pf := e.Playfield()
	if !pf.Rows[4].Cells[0].Occupied || pf.Rows[3].Cells[0].Occupied {
		t.Errorf("replica headroom mismatch: row4c0=%+v row3c0=%+v", pf.Rows[4].Cells[0], pf.Rows[3].Cells[0])
	}
}

// A clear whose gate is taken between its projection and its publish is rejected whole, and
// lands once when computed again.
func TestGatedClearRejectsStaleGateAndRecomputes(t *testing.T) {
	e, js := setupCompetitiveEngine(t, "gated-clear-race")

	// After one collapse the marker sits on the bottom row; a second would destroy it.
	marker := game.Cell{Occupied: true, PieceType: game.PieceJ, PlayerIdx: 0}
	bottom := config.TotalRows - 1
	publishCompetitiveCell(t, js, "gated-clear-race", "p1", bottom-1, 0, marker)
	for c := 0; c < config.StandardWidth; c++ {
		if c >= 3 && c <= 6 {
			continue
		}
		publishCompetitiveCell(t, js, "gated-clear-race", "p1", bottom, c,
			game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0})
	}

	// On the first attempt, another transform takes the gate.
	var fired atomic.Int32
	e.testHookBeforeGatedCommit = func(op string) {
		if op != txnOpClear || !fired.CompareAndSwap(0, 1) {
			return
		}
		data, _ := json.Marshal(TxnRegister{Applied: 0, Op: "test-competitor", By: 9})
		if _, err := js.Publish(context.Background(), config.CompetitiveTxnSubject("gated-clear-race", "p1"), data); err != nil {
			t.Errorf("competing txn bump: %v", err)
		}
	}

	start(t, e)
	waitUntil(t, 3*time.Second, func() bool {
		return e.Playfield().ActivePieceForPlayer(0) != nil
	}, "first piece to spawn")

	// A single, and two points per cell of the hard drop.
	spawned := *e.Playfield().ActivePieceForPlayer(0)
	fell := game.HardDropDestination(spawned, e.Playfield()).Row - spawned.Row
	wantScore := game.Clear{Lines: 1}.Points(1) + game.DropPoints(0, fell)

	e.HardDrop()
	waitUntil(t, 3*time.Second, func() bool {
		return e.Score() > 0 && len(game.CompletedRows(e.Playfield())) == 0
	}, "the line clear to land after the gate rejection")

	if fired.Load() != 1 {
		t.Fatal("test hook never fired")
	}

	if c := fetchCompetitiveCell(t, js, "gated-clear-race", "p1", bottom, 0); !c.Occupied || c.PieceType != game.PieceJ {
		t.Errorf("marker did not land on the bottom row after one collapse: %+v", c)
	}
	if c := fetchCompetitiveCell(t, js, "gated-clear-race", "p1", bottom-1, 0); c.Occupied {
		t.Errorf("marker duplicated at its old row (collapse applied from stale state): %+v", c)
	}
	if got := e.Score(); got != wantScore {
		t.Errorf("score = %d, want exactly %d (one single plus the drop, scored once)", got, wantScore)
	}

}
