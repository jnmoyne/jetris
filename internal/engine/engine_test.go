package engine

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
)

// newGame puts an in-progress game on a private server and returns a client of it.
func newGame(t *testing.T, gameID string, meta config.GameMeta) jetstream.JetStream {
	t.Helper()
	url, _ := testutil.StartServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if err := natspkg.CreateGameStream(context.Background(), js, gameID); err != nil {
		t.Fatal(err)
	}
	meta.GameID, meta.Status = gameID, config.GameStatusInProgress
	meta.CreatedAt, meta.StartedAt = time.Now(), time.Now()
	data, _ := json.Marshal(meta)
	if err := natspkg.PublishMeta(context.Background(), js, gameID, data, 0); err != nil {
		t.Fatal(err)
	}
	return js
}

// start starts e, and stops it when the test ends.
func start(t *testing.T, e *Engine) *Engine {
	t.Helper()
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Stop)
	return e
}

// setupEngine is a one-seat cooperative game's engine, not started: the only writer to its
// stream (solo.go).
func setupEngine(t *testing.T) (*Engine, jetstream.JetStream, string) {
	t.Helper()
	return setupEngineSeats(t, 1)
}

// setupEngineSeats is setupEngine for a game of more seats, which plays by the shared
// board's CAS; the others never show up.
func setupEngineSeats(t *testing.T, seats int) (*Engine, jetstream.JetStream, string) {
	t.Helper()
	gameID := "test-engine-game"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: seats, Seed: 42})

	e := New(js, gameID, "player-1", "", config.ModeCooperative, ModePlayer, 0, 0, 0)
	return e, js, gameID
}

func TestEngineStart(t *testing.T) {
	e, _, _ := setupEngine(t)
	start(t, e)
	waitUntil(t, 3*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(0) != nil }, "the first piece")
	select {
	case <-e.Updates:
	case <-time.After(3 * time.Second):
		t.Fatal("no update for the first piece")
	}
}

func TestEngineMoveLeft(t *testing.T) {
	e, _, _ := setupEngine(t)
	start(t, e)
	waitUntil(t, 3*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(0) != nil }, "the first piece")
	col := e.Playfield().ActivePieceForPlayer(0).Col

	e.MoveLeft()
	waitUntil(t, 3*time.Second, func() bool {
		p := e.Playfield().ActivePieceForPlayer(0)
		return p != nil && p.Col == col-1
	}, "the piece a column left")
}

func TestEngineHardDrop(t *testing.T) {
	e, _, _ := setupEngine(t)
	start(t, e)
	waitUntil(t, 3*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(0) != nil }, "the first piece")

	e.HardDrop()
	waitUntil(t, 3*time.Second, func() bool {
		pf := e.Playfield()
		return slices.ContainsFunc(pf.Rows[pf.Height-1].Cells, func(c game.Cell) bool { return c.Occupied && !c.Active })
	}, "the piece locked on the floor")
}

// A crewmate's clear repaints the whole board, as row updates can be dropped, besides
// adding to the score.
func TestCoopLineClearRerendersOtherPlayer(t *testing.T) {
	e, _, _ := setupEngine(t)
	start(t, e)
	time.Sleep(200 * time.Millisecond)

	for len(e.Updates) > 0 {
		<-e.Updates
	}

	e.handleGameEvent(context.Background(), GameEvent{
		Kind:         EventLineClear,
		PlayerID:     "other-player",
		Score:        4,
		LinesCleared: 1,
		TotalScore:   4,
		TotalLines:   1,
	})

	wantRows := e.playfield.Height - e.VisibleRowStart()
	gotFullRerender := false
	gotScore := false
	timeout := time.After(time.Second)
	for !(gotFullRerender && gotScore) {
		select {
		case u := <-e.Updates:
			switch u.Kind {
			case UpdateLineClear:
				if len(u.ChangedRows) == wantRows &&
					u.ChangedRows[0] == e.VisibleRowStart() &&
					u.ChangedRows[len(u.ChangedRows)-1] == e.playfield.Height-1 {
					gotFullRerender = true
				}
			case UpdateScore:
				if u.Score == 4 {
					gotScore = true
				}
			}
		case <-timeout:
			t.Fatalf("missing updates after other player's line clear: fullRerender=%v score=%v", gotFullRerender, gotScore)
		}
	}
}
