package engine

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// The rising floor on the real clocks: the Easy tier's first raise is 2.5 s after the start.

// startSurvivalGame starts a cooperative survival game; prefill, if any, writes to the board before
// any engine starts.
func startSurvivalGame(t *testing.T, seats int, tier config.Survival, prefill func(js jetstream.JetStream, gameID string)) (jetstream.JetStream, string) {
	t.Helper()
	gameID := "survival-game"
	js := newGame(t, gameID, config.GameMeta{
		Mode: config.ModeCooperative, PlayerCount: seats, ExtraColumns: 4,
		Survival: tier, GarbageHoles: 1, Seed: 5,
	})
	if prefill != nil {
		prefill(js, gameID)
	}
	return js, gameID
}

func publishCoopCell(t *testing.T, js jetstream.JetStream, gameID string, row, col int, cell game.Cell) {
	t.Helper()
	data, err := cell.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := natspkg.PublishCellsAtomicallyNoCAS(context.Background(), js, []natspkg.CellUpdate{{
		Subject: config.CoopCellSubject(gameID, row, col),
		Payload: data,
	}}); err != nil {
		t.Fatal(err)
	}
}

// adversarialRow reports a raised row: adversarial but for the holes, which are empty.
func adversarialRow(row game.Row, holes []int) bool {
	hole := map[int]bool{}
	for _, c := range holes {
		hole[c] = true
	}
	for c, cell := range row.Cells {
		if hole[c] {
			if cell.Occupied {
				return false
			}
		} else if !cell.Occupied || !cell.Adversarial {
			return false
		}
	}
	return true
}

// Both clocks fire and one raise lands; every engine applies it once, with the seeded holes.
func TestSurvivalTwoSeatRaises(t *testing.T) {
	js, gameID := startSurvivalGame(t, 2, config.SurvivalEasy, nil)
	roster := []Seat{{PlayerID: "p0"}, {PlayerID: "p1", Seat: 1}}
	t0 := time.Now()
	a := startPlayer(t, js, gameID, "p0", 0, roster)
	b := startPlayer(t, js, gameID, "p1", 1, roster)
	if !a.survivalRegisters() || a.Survival() != config.SurvivalEasy {
		t.Fatal("a two-seat survival game should raise through the registers")
	}

	subject := config.CoopGarbageSubject(gameID)
	raises := func() int { reg, _ := fetchGarbageRegister(t, js, gameID, subject); return reg.Raises }
	waitUntil(t, 5*time.Second, func() bool { return raises() >= 1 }, "the first raise")
	if since := time.Since(t0); since < 2300*time.Millisecond {
		t.Errorf("the first raise landed %v after the start, before the Easy floor's 2.5 s", since)
	}
	time.Sleep(300 * time.Millisecond)
	if got := raises(); got != 1 {
		t.Fatalf("%d raises after one tick: both clocks landed theirs", got)
	}
	waitUntil(t, 5*time.Second, func() bool { return raises() >= 2 }, "the second raise")
	if since := time.Since(t0); since < 4700*time.Millisecond {
		t.Errorf("the second raise landed %v after the start, want ~5 s", since)
	}
	reg, _ := fetchGarbageRegister(t, js, gameID, subject)
	if reg.Raises != 2 || reg.Total != 2 {
		t.Errorf("register = %+v, want 2 raises of one row", reg)
	}

	waitUntil(t, 5*time.Second, func() bool {
		return fetchTxnRegister(t, js, gameID, config.CoopTxnSubject(gameID)).Applied == 2 &&
			a.SurvivalRaises() == 2 && b.SurvivalRaises() == 2
	}, "both rows applied")
	holes := game.SurvivalHoles(14, 1, 0, 2, false, 5)
	for name, e := range map[string]*Engine{"p0": a, "p1": b} {
		waitUntil(t, 3*time.Second, func() bool {
			pf := e.Playfield()
			return adversarialRow(pf.Rows[pf.Height-2], holes[0]) && adversarialRow(pf.Rows[pf.Height-1], holes[1])
		}, name+"'s raised rows")
		pf := e.Playfield()
		if pf.AdversarialRowCount() != 2 {
			t.Errorf("%s: %d adversarial rows, want 2", name, pf.AdversarialRowCount())
		}
		if pf.ActivePieceForPlayer(e.playerIdx) == nil {
			t.Errorf("%s lost their piece to the raise", name)
		}
	}
	if a.Survived() < 4*time.Second || b.Survived() < 4*time.Second {
		t.Errorf("survived %v / %v, want the game's age", a.Survived(), b.Survived())
	}
}

// A raise past the top ends the game for the whole crew: the applier at once, the peer off the txn
// echo.
func TestSurvivalRaiseTopsOutCrew(t *testing.T) {
	js, gameID := startSurvivalGame(t, 2, config.SurvivalEasy, func(js jetstream.JetStream, gameID string) {
		publishCoopCell(t, js, gameID, 0, 0, game.Cell{Occupied: true, PieceType: game.PieceL})
	})
	roster := []Seat{{PlayerID: "p0"}, {PlayerID: "p1", Seat: 1}}
	a := startPlayer(t, js, gameID, "p0", 0, roster)
	b := startPlayer(t, js, gameID, "p1", 1, roster)
	waitUntil(t, 6*time.Second, func() bool {
		_, overA := a.GameOutcome()
		_, overB := b.GameOutcome()
		return overA && overB
	}, "the crew's game over")
	if won, _ := a.GameOutcome(); won {
		t.Error("a floor that won crowned the crew")
	}
	waitMetaStatus(t, js, gameID, config.GameStatusFinished, 5*time.Second)
	if a.Survived() <= 0 || a.Survived() > 10*time.Second {
		t.Errorf("survived %v", a.Survived())
	}
	end := a.Survived()
	time.Sleep(200 * time.Millisecond)
	if a.Survived() != end {
		t.Error("the clock kept running after the game ended")
	}
}

// A survival crew's clear takes the gate, or it would race the raise.
func TestSurvivalCoopClearIsGated(t *testing.T) {
	// The Hard floor first rises at 5 s: time for the drop and its clear.
	js, gameID := startSurvivalGame(t, 2, config.SurvivalHard, func(js jetstream.JetStream, gameID string) {
		// Seed 5: a horizontal I over columns 3-6.
		for c := 0; c < 14; c++ {
			if c >= 3 && c <= 6 {
				continue
			}
			publishCoopCell(t, js, gameID, 23, c, game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1})
		}
	})
	roster := []Seat{{PlayerID: "p0"}, {PlayerID: "p1", Seat: 1}}
	a := startPlayer(t, js, gameID, "p0", 0, roster)
	a.HardDrop()
	waitUntil(t, 5*time.Second, func() bool {
		return fetchTxnRegister(t, js, gameID, config.CoopTxnSubject(gameID)).Op == txnOpClear
	}, "the gated clear")
	waitUntil(t, 3*time.Second, func() bool { return a.OwnLines() == 1 }, "the line to count")
	pf := a.Playfield()
	for c, cell := range pf.Rows[23].Cells {
		if cell.Occupied {
			t.Errorf("bottom row col %d still occupied after the clear: %+v", c, cell)
		}
	}
}

// A crew of one raises on its local board, with the same seeded holes.
func TestSurvivalSoloRaise(t *testing.T) {
	js, gameID := startSurvivalGame(t, 1, config.SurvivalEasy, nil)
	e := startPlayer(t, js, gameID, "p0", 0, []Seat{{PlayerID: "p0"}})
	if !e.solo() || e.survivalRegisters() {
		t.Fatal("a one-seat survival game should raise on the journal")
	}
	waitUntil(t, 5*time.Second, func() bool { return e.SurvivalRaises() >= 1 }, "the first raise")
	holes := game.SurvivalHoles(10, 1, 0, 1, false, 5)
	waitUntil(t, 3*time.Second, func() bool {
		pf := e.Playfield()
		return adversarialRow(pf.Rows[pf.Height-1], holes[0])
	}, "the raised row")
	streamConverges(t, e, js, gameID)
	if e.Survived() < 2*time.Second {
		t.Errorf("survived %v", e.Survived())
	}
	if reg, _ := fetchGarbageRegister(t, js, gameID, config.CoopGarbageSubject(gameID)); reg.Raises != 0 {
		t.Errorf("a solo game wrote the register: %+v", reg)
	}
}

func TestSurvivalSoloRaiseTopsOut(t *testing.T) {
	js, gameID := startSurvivalGame(t, 1, config.SurvivalEasy, func(js jetstream.JetStream, gameID string) {
		publishCoopCell(t, js, gameID, 0, 0, game.Cell{Occupied: true, PieceType: game.PieceL})
	})
	e := startPlayer(t, js, gameID, "p0", 0, []Seat{{PlayerID: "p0"}})
	waitUntil(t, 6*time.Second, func() bool { _, over := e.GameOutcome(); return over }, "the top-out")
	waitMetaStatus(t, js, gameID, config.GameStatusFinished, 5*time.Second)
	if e.SurvivalRaises() != 1 {
		t.Errorf("%d raises, want the fatal one", e.SurvivalRaises())
	}
}

// A spectator counts the raises and never makes one.
func TestSurvivalSpectatorFollows(t *testing.T) {
	js, gameID := startSurvivalGame(t, 2, config.SurvivalEasy, nil)
	roster := []Seat{{PlayerID: "p0"}, {PlayerID: "p1", Seat: 1}}
	s := start(t, New(js, gameID, "watcher", "", config.ModeCooperative, ModeSpectator, 0, 0, 0))
	s.SetRoster(roster)
	a := startPlayer(t, js, gameID, "p0", 0, roster)
	waitUntil(t, 5*time.Second, func() bool { return s.SurvivalRaises() >= 1 }, "the spectator to see the raise")
	reg, _ := fetchGarbageRegister(t, js, gameID, config.CoopGarbageSubject(gameID))
	if reg.By != a.playerIdx {
		t.Errorf("the raise was %+v, want p0's", reg)
	}
	if s.Survived() <= 0 {
		t.Error("the spectator's clock never started")
	}
}
