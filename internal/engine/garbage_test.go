package engine

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// setupCompetitiveGame starts n competitive engines ("p1".."pn") in one running game, each
// following every other board. Seed 5: everyone's first piece is a horizontal I at
// columns 3-6.
func setupCompetitiveGame(t *testing.T, gameID string, n int) (jetstream.JetStream, []*Engine) {
	t.Helper()
	return setupCompetitiveGameWith(t, gameID, n, nil, nil)
}

// setupCompetitiveGameWith also takes a tweak of the meta, and one of each engine before it
// starts.
func setupCompetitiveGameWith(t *testing.T, gameID string, n int, metaTweak func(*config.GameMeta), engineTweak func(i int, e *Engine)) (jetstream.JetStream, []*Engine) {
	t.Helper()
	meta := config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: n, Seed: 5}
	if metaTweak != nil {
		metaTweak(&meta)
	}
	js := newGame(t, gameID, meta)

	ids := make([]string, n)
	for i := range ids {
		ids[i] = "p" + string(rune('1'+i))
	}
	engines := make([]*Engine, n)
	for i, id := range ids {
		firstOpp := ids[(i+1)%n]
		e := New(js, gameID, id, firstOpp, config.ModeCompetitive, ModePlayer, i, 0, 0)
		if engineTweak != nil {
			engineTweak(i, e)
		}
		start(t, e)
		// The other opponents, which the roster consumer finds in a real game.
		for j, opp := range ids {
			if j != i && opp != firstOpp {
				e.startOpponentConsumer(e.ctx, opp)
			}
		}
		engines[i] = e
	}
	waitUntil(t, 5*time.Second, func() bool {
		for i, e := range engines {
			if e.Playfield().ActivePieceForPlayer(i) == nil {
				return false
			}
		}
		return true
	}, "all first pieces to spawn")
	return js, engines
}

// prefillBottomForI fills the bottom row but for the first I's columns.
func prefillBottomForI(t *testing.T, js jetstream.JetStream, gameID, playerID string, bottom int) {
	t.Helper()
	for c := 0; c < config.StandardWidth; c++ {
		if c >= 3 && c <= 6 {
			continue
		}
		publishCompetitiveCell(t, js, gameID, playerID, bottom, c,
			game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0})
	}
}

// scoredClear reports whether e has scored a clear of lines rows: a hard drop alone scores
// too.
func scoredClear(e *Engine, lines int) bool {
	return e.Score() >= game.Clear{Lines: lines}.Points(1)
}

func fetchGarbageRegister(t *testing.T, js jetstream.JetStream, gameID, subject string) (GarbageRegister, uint64) {
	t.Helper()
	msgs, err := natspkg.FetchPlayfieldState(context.Background(), js, gameID, []string{subject})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 {
		return GarbageRegister{}, 0
	}
	var reg GarbageRegister
	if err := json.Unmarshal(msgs[0].Payload, &reg); err != nil {
		t.Fatal(err)
	}
	return reg, msgs[0].Seq
}

func fetchTxnRegister(t *testing.T, js jetstream.JetStream, gameID, subject string) TxnRegister {
	t.Helper()
	msgs, err := natspkg.FetchPlayfieldState(context.Background(), js, gameID, []string{subject})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 {
		return TxnRegister{}
	}
	var txn TxnRegister
	if err := json.Unmarshal(msgs[0].Payload, &txn); err != nil {
		t.Fatal(err)
	}
	return txn
}

// An attack, end to end: the clear adds to b's register, b applies it once.
func TestCompetitiveRaiseLedgerFlow(t *testing.T) {
	gameID := "garbage-ledger-flow"
	js, engines := setupCompetitiveGame(t, gameID, 2)
	a, b := engines[0], engines[1]
	bottom := config.TotalRows - 1

	prefillBottomForI(t, js, gameID, "p1", bottom)
	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().Rows[bottom].Cells[0].Occupied
	}, "pre-fill to apply on a's replica")

	a.HardDrop()
	waitUntil(t, 3*time.Second, func() bool { return scoredClear(a, 1) }, "a's clear to score")

	waitUntil(t, 3*time.Second, func() bool {
		return b.Playfield().AdversarialRowCount() == 1
	}, "b's board to gain one garbage row")

	// Time for a second application to show.
	time.Sleep(500 * time.Millisecond)
	if got := b.Playfield().AdversarialRowCount(); got != 1 {
		t.Fatalf("b has %d adversarial rows, want exactly 1", got)
	}
	if got := a.Playfield().AdversarialRowCount(); got != 0 {
		t.Fatalf("attacker's own board has %d adversarial rows, want 0", got)
	}

	reg, _ := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p2"))
	if reg.Total != 1 || reg.By != 0 {
		t.Fatalf("b's garbage register = %+v, want total 1 by 0", reg)
	}
	txn := fetchTxnRegister(t, js, gameID, config.CompetitiveTxnSubject(gameID, "p2"))
	if txn.Applied != 1 || txn.Op != "shrink" {
		t.Fatalf("b's txn register = %+v, want applied 1 op shrink", txn)
	}
	if b.Playfield().ActivePieceForPlayer(1) == nil {
		t.Fatal("b lost its active piece during the raise")
	}
}

// A double owes the victim two rows, not one per lock.
func TestMultiLineClearSendsAllGarbage(t *testing.T) {
	gameID := "garbage-multiline"
	js, engines := setupCompetitiveGame(t, gameID, 2)
	a, b := engines[0], engines[1]
	bottom := config.TotalRows - 1

	// Column 5 is where the I stands after one clockwise turn.
	for _, r := range []int{bottom - 1, bottom} {
		for c := 0; c < config.StandardWidth; c++ {
			if c == 5 {
				continue
			}
			publishCompetitiveCell(t, js, gameID, "p1", r, c,
				game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0})
		}
	}
	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().Rows[bottom].Cells[0].Occupied &&
			a.Playfield().Rows[bottom-1].Cells[0].Occupied
	}, "two-row pre-fill to apply on a's replica")

	a.RotateCW()
	waitUntil(t, 3*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Orientation == 1
	}, "a's I to rotate vertical")

	a.HardDrop()
	waitUntil(t, 3*time.Second, func() bool { return scoredClear(a, 2) }, "a's double clear to score")

	// Only the I's two other cells are left.
	pf := a.Playfield()
	for _, r := range []int{bottom - 1, bottom} {
		for c := 0; c < config.StandardWidth; c++ {
			cell := pf.Rows[r].Cells[c]
			if c == 5 {
				if !cell.Occupied || cell.PieceType != game.PieceI {
					t.Fatalf("row %d col 5 should hold the I remnant, got %+v", r, cell)
				}
			} else if cell.Occupied {
				t.Fatalf("row %d col %d still occupied after the double clear: %+v", r, c, cell)
			}
		}
	}

	waitUntil(t, 5*time.Second, func() bool {
		return b.Playfield().AdversarialRowCount() == 2
	}, "b's board to gain both garbage rows")
	time.Sleep(500 * time.Millisecond)
	if got := b.Playfield().AdversarialRowCount(); got != 2 {
		t.Fatalf("b has %d adversarial rows, want exactly 2", got)
	}
	reg, _ := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p2"))
	if reg.Total != 2 || reg.By != 0 {
		t.Fatalf("b's garbage register = %+v, want total 2 by 0", reg)
	}
	txn := fetchTxnRegister(t, js, gameID, config.CompetitiveTxnSubject(gameID, "p2"))
	if txn.Applied != 2 || txn.Op != "shrink" {
		t.Fatalf("b's txn register = %+v, want applied 2 op shrink", txn)
	}
}

// Two attacks at once add up in every victim's register.
func TestCompetitiveSimultaneousAttacksSum(t *testing.T) {
	gameID := "garbage-simultaneous"
	js, engines := setupCompetitiveGame(t, gameID, 3)
	a, b, c := engines[0], engines[1], engines[2]
	bottom := config.TotalRows - 1

	prefillBottomForI(t, js, gameID, "p1", bottom)
	prefillBottomForI(t, js, gameID, "p2", bottom)
	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().Rows[bottom].Cells[0].Occupied &&
			b.Playfield().Rows[bottom].Cells[0].Occupied
	}, "pre-fills to apply")

	a.HardDrop()
	b.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return scoredClear(a, 1) && scoredClear(b, 1) }, "both clears to score")

	waitUntil(t, 5*time.Second, func() bool {
		reg, _ := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p3"))
		return reg.Total == 2
	}, "c's register to reach the attack sum")
	waitUntil(t, 5*time.Second, func() bool {
		return c.Playfield().AdversarialRowCount() == 2
	}, "c's board to gain both garbage rows")

	waitUntil(t, 5*time.Second, func() bool {
		return a.Playfield().AdversarialRowCount() == 1 &&
			b.Playfield().AdversarialRowCount() == 1
	}, "attackers to receive each other's row")

	time.Sleep(500 * time.Millisecond)
	if got := c.Playfield().AdversarialRowCount(); got != 2 {
		t.Fatalf("c has %d adversarial rows, want exactly 2 (lost or doubled attack)", got)
	}
	txn := fetchTxnRegister(t, js, gameID, config.CompetitiveTxnSubject(gameID, "p3"))
	if txn.Applied != 2 {
		t.Fatalf("c's txn applied = %d, want 2", txn.Applied)
	}
}

// A raise that squeezes the falling piece off the top eliminates the victim; the piece never
// merges into the garbage.
func TestShrinkCascadeTopsOutSqueezedPlayer(t *testing.T) {
	gameID := "garbage-topout"
	js, engines := setupCompetitiveGame(t, gameID, 2)
	victim := engines[1]
	height := config.TotalRows

	// Rows that cannot complete, nor take the I.
	for r := 4; r < height; r++ {
		for col := 1; col < config.StandardWidth; col++ {
			publishCompetitiveCell(t, js, gameID, "p2", r, col,
				game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1})
		}
	}
	waitUntil(t, 3*time.Second, func() bool {
		return victim.Playfield().Rows[4].Cells[1].Occupied
	}, "victim wall to apply")

	// The stack rises to the top.
	payload, _ := json.Marshal(GarbageRegister{Total: 4, By: 0})
	if _, err := js.Publish(context.Background(), config.CompetitiveGarbageSubject(gameID, "p2"), payload); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 5*time.Second, func() bool { return victim.Mode() == ModeGameOver }, "victim to top out from the raise")

	pf := victim.Playfield()
	if p := pf.ActivePieceForPlayer(1); p != nil {
		t.Fatalf("squeezed piece should be gone, found anchor row %d", p.Row)
	}
	for r := height - 4; r < height; r++ {
		for col := 0; col < config.StandardWidth; col++ {
			if !pf.Rows[r].Cells[col].Adversarial {
				t.Fatalf("row %d col %d should be garbage after the raise", r, col)
			}
		}
	}
	txn := fetchTxnRegister(t, js, gameID, config.CompetitiveTxnSubject(gameID, "p2"))
	if txn.Applied != 4 || len(txn.Topped) != 1 || txn.Topped[0] != 1 {
		t.Fatalf("victim txn = %+v, want applied 4 topped [1]", txn)
	}
}

// Rows owed before the engine started are applied from the snapshot.
func TestLateJoinAppliesOwedGarbage(t *testing.T) {
	gameID := "garbage-latejoin"
	ctx := context.Background()
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, Seed: 5})

	payload, _ := json.Marshal(GarbageRegister{Total: 2, By: 1})
	if _, err := js.Publish(ctx, config.CompetitiveGarbageSubject(gameID, "p1"), payload); err != nil {
		t.Fatal(err)
	}

	e := start(t, New(js, gameID, "p1", "", config.ModeCompetitive, ModePlayer, 0, 0, 0))

	waitUntil(t, 5*time.Second, func() bool {
		return e.Playfield().AdversarialRowCount() == 2
	}, "the owed rows to apply from the snapshot reconcile")
	txn := fetchTxnRegister(t, js, gameID, config.CompetitiveTxnSubject(gameID, "p1"))
	if txn.Applied != 2 {
		t.Fatalf("txn applied = %d, want 2", txn.Applied)
	}
}

// Only the victim's own runInput applies garbage: a spectator writes nothing, even with a
// register in its namespace.
func TestSpectatorNeverAppliesGarbage(t *testing.T) {
	gameID := "garbage-spectator"
	js, _ := setupCompetitiveGame(t, gameID, 2)

	start(t, New(js, gameID, "watcher", "p1", config.ModeCompetitive, ModeSpectator, 0, 0, 0))

	payload, _ := json.Marshal(GarbageRegister{Total: 3, By: 0})
	if _, err := js.Publish(context.Background(), config.CompetitiveGarbageSubject(gameID, "watcher"), payload); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)

	subjects := []string{
		config.CompetitiveTxnSubject(gameID, "watcher"),
		config.CompetitiveCellSubject(gameID, "watcher", config.TotalRows-1, 0),
	}
	msgs, err := natspkg.FetchPlayfieldState(context.Background(), js, gameID, subjects)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("spectator wrote %d board messages (first: %s)", len(msgs), msgs[0].Subject)
	}
}

// A garbage row whose holes the victim fills clears like any other: it scores, and attacks
// back.
func TestGarbageHolesClearLikeAnyLine(t *testing.T) {
	gameID := "garbage-holes"
	// The holes under the first I.
	js, engines := setupCompetitiveGameWith(t, gameID, 2,
		func(m *config.GameMeta) { m.GarbageHoles = 4 },
		func(i int, e *Engine) {
			if i == 1 {
				e.garbageRaiseHoles = func(width, holes, rows int, random bool) [][]int {
					if width != config.StandardWidth || holes != 4 || rows != 1 || random {
						t.Errorf("hole draw for width %d holes %d rows %d random %v, want %d, 4, 1, false", width, holes, rows, random, config.StandardWidth)
					}
					return [][]int{{3, 4, 5, 6}}
				}
			}
		})
	attacker, victim := engines[0], engines[1]
	bottom := config.TotalRows - 1
	if attacker.GarbageHoles() != 4 || victim.GarbageHoles() != 4 || victim.RandomGarbageHoles() {
		t.Fatalf("engines read garbage holes %d/%d random %v from the meta, want 4/4 false", attacker.GarbageHoles(), victim.GarbageHoles(), victim.RandomGarbageHoles())
	}

	payload, _ := json.Marshal(GarbageRegister{Total: 1, By: 0})
	if _, err := js.Publish(context.Background(), config.CompetitiveGarbageSubject(gameID, "p2"), payload); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		return victim.Playfield().AdversarialRowCount() == 1
	}, "victim's board to gain the garbage row")

	pf := victim.Playfield()
	for col := 0; col < config.StandardWidth; col++ {
		c := pf.Rows[bottom].Cells[col]
		hole := col >= 3 && col <= 6
		if hole && (c.Occupied || c.Adversarial) {
			t.Fatalf("col %d should be a hole, got %+v", col, c)
		}
		if !hole && !(c.Occupied && c.Adversarial && c.PlayerIdx == 0) {
			t.Fatalf("col %d should be the attacker's garbage, got %+v", col, c)
		}
	}
	if pf.ActivePieceForPlayer(1) == nil {
		t.Fatal("victim lost its falling piece during the raise")
	}

	victim.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return scoredClear(victim, 1) }, "victim's clear of the garbage row to score")
	waitUntil(t, 5*time.Second, func() bool {
		return victim.Playfield().AdversarialRowCount() == 0
	}, "the cleared garbage row to leave the victim's board")
	for col := 0; col < config.StandardWidth; col++ {
		if c := victim.Playfield().Rows[bottom].Cells[col]; c.Occupied || c.Adversarial {
			t.Fatalf("bottom row col %d should be empty after the clear, got %+v", col, c)
		}
	}
	waitUntil(t, 5*time.Second, func() bool {
		return attacker.Playfield().AdversarialRowCount() == 1
	}, "the attacker to receive the victim's counter-attack")
	reg, _ := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p1"))
	if reg.Total != 1 || reg.By != 1 {
		t.Fatalf("attacker's garbage register = %+v, want total 1 by 1", reg)
	}
	// The attacker's row has the live draw's four holes.
	holes, garbage := 0, 0
	for _, c := range attacker.Playfield().Rows[bottom].Cells {
		switch {
		case c.Adversarial && c.Occupied:
			garbage++
		case c == game.Cell{}:
			holes++
		}
	}
	if holes != 4 || garbage != 6 {
		t.Fatalf("attacker's garbage row has %d holes and %d garbage cells, want 4 and 6", holes, garbage)
	}
}

// The Guideline table sends 0/1/2/4 rows for 1/2/3/4 lines.
func TestGuidelineGarbageSingleSendsNothing(t *testing.T) {
	gameID := "guideline-single"
	js, engines := setupCompetitiveGameWith(t, gameID, 2,
		func(m *config.GameMeta) { m.GuidelineGarbage = true }, nil)
	a, b := engines[0], engines[1]
	bottom := config.TotalRows - 1
	if !a.GuidelineGarbage() || !b.GuidelineGarbage() {
		t.Fatal("engines should read guideline garbage from the meta")
	}

	prefillBottomForI(t, js, gameID, "p1", bottom)
	// A spare cell above, or it is a perfect clear.
	publishCompetitiveCell(t, js, gameID, "p1", bottom-1, 0,
		game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0})
	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().Rows[bottom].Cells[0].Occupied && a.Playfield().Rows[bottom-1].Cells[0].Occupied
	}, "pre-fill to apply on a's replica")

	a.HardDrop()
	waitUntil(t, 3*time.Second, func() bool { return scoredClear(a, 1) }, "a's single to score")

	// Time for a wrong attack to land.
	time.Sleep(700 * time.Millisecond)
	if got := b.Playfield().AdversarialRowCount(); got != 0 {
		t.Fatalf("b has %d adversarial rows after a single, want 0", got)
	}
	reg, seq := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p2"))
	if reg.Total != 0 || seq != 0 {
		t.Fatalf("b's garbage register = %+v at seq %d, want never written", reg, seq)
	}
}

// A perfect clear sends ten rows, and scores 800 on top of the single.
func TestGuidelineGarbagePerfectClearSendsTen(t *testing.T) {
	gameID := "guideline-perfect"
	js, engines := setupCompetitiveGameWith(t, gameID, 2,
		func(m *config.GameMeta) { m.GuidelineGarbage = true }, nil)
	a, b := engines[0], engines[1]
	bottom := config.TotalRows - 1

	prefillBottomForI(t, js, gameID, "p1", bottom)
	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().Rows[bottom].Cells[0].Occupied
	}, "pre-fill to apply on a's replica")

	spawned := *a.Playfield().ActivePieceForPlayer(0)
	fell := game.HardDropDestination(spawned, a.Playfield()).Row - spawned.Row
	a.HardDrop()
	perfect := game.Clear{Lines: 1, Perfect: true}.Points(1) // 900
	waitUntil(t, 3*time.Second, func() bool { return a.Score() >= perfect }, "a's perfect clear to score")
	if got, want := a.Score(), perfect+game.DropPoints(0, fell); got < want-2 || got > want {
		t.Fatalf("score = %d, want %d (single 100 + perfect clear 800 + the drop, less a gravity tick)", got, want)
	}

	waitUntil(t, 5*time.Second, func() bool { return b.Playfield().AdversarialRowCount() == 10 }, "b's board to gain the perfect clear's ten rows")
	time.Sleep(300 * time.Millisecond)
	if got := b.Playfield().AdversarialRowCount(); got != 10 {
		t.Fatalf("b has %d adversarial rows, want exactly 10", got)
	}
	reg, _ := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p2"))
	if reg.Total != 10 || reg.By != 0 {
		t.Fatalf("b's garbage register = %+v, want total 10 by 0", reg)
	}
}

func TestGuidelineGarbageDoubleSendsOne(t *testing.T) {
	gameID := "guideline-double"
	js, engines := setupCompetitiveGameWith(t, gameID, 2,
		func(m *config.GameMeta) { m.GuidelineGarbage = true }, nil)
	a, b := engines[0], engines[1]
	bottom := config.TotalRows - 1

	// Column 5 is the I's, once turned.
	for _, r := range []int{bottom - 1, bottom} {
		for c := 0; c < config.StandardWidth; c++ {
			if c == 5 {
				continue
			}
			publishCompetitiveCell(t, js, gameID, "p1", r, c,
				game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0})
		}
	}
	waitUntil(t, 3*time.Second, func() bool {
		return a.Playfield().Rows[bottom].Cells[0].Occupied &&
			a.Playfield().Rows[bottom-1].Cells[0].Occupied
	}, "two-row pre-fill to apply on a's replica")
	a.RotateCW()
	waitUntil(t, 3*time.Second, func() bool {
		p := a.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Orientation == 1
	}, "a's I to rotate vertical")
	a.HardDrop()
	waitUntil(t, 3*time.Second, func() bool { return scoredClear(a, 2) }, "a's double to score")

	waitUntil(t, 5*time.Second, func() bool {
		return b.Playfield().AdversarialRowCount() == 1
	}, "b's board to gain the one row a double owes")
	time.Sleep(500 * time.Millisecond)
	if got := b.Playfield().AdversarialRowCount(); got != 1 {
		t.Fatalf("b has %d adversarial rows, want exactly 1", got)
	}
	reg, _ := fetchGarbageRegister(t, js, gameID, config.CompetitiveGarbageSubject(gameID, "p2"))
	if reg.Total != 1 || reg.By != 0 {
		t.Fatalf("b's garbage register = %+v, want total 1 by 0", reg)
	}
}

// deadConnJS answers board snapshots with a closed connection while dead is set.
type deadConnJS struct {
	jetstream.JetStream
	dead *nats.Conn
}

func (d *deadConnJS) Conn() *nats.Conn {
	if d.dead != nil {
		return d.dead
	}
	return d.JetStream.Conn()
}

// An opponent's board whose snapshot could not be had is followed from the start of
// the stream, not left blank for the game.
func TestOpponentBoardFollowedWithoutItsSnapshot(t *testing.T) {
	ctx := t.Context()
	gameID := "no-snapshot-game"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, Seed: 5})
	cell := game.Cell{Occupied: true, PieceType: game.PieceT, PlayerIdx: 1}
	data, _ := cell.Marshal()
	if _, err := js.Publish(ctx, config.CompetitiveCellSubject(gameID, "rival", 20, 3), data); err != nil {
		t.Fatal(err)
	}
	dead, err := nats.Connect(js.Conn().ConnectedUrl())
	if err != nil {
		t.Fatal(err)
	}
	dead.Close()

	d := &deadConnJS{JetStream: js, dead: dead}
	e := New(d, gameID, "me", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	e.startOpponentConsumer(ctx, "rival")
	waitUntil(t, 5*time.Second, func() bool {
		return e.OpponentSnapshots()["rival"].Rows[20].Cells[3] == cell
	}, "the rival's cell on their board")
}
