package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// A crew's top-out before its line goal is a loss, and ends the game for everyone whichever
// engine publishes the finish.

// startCoopGame starts a cooperative game with a line goal.
func startCoopGame(t *testing.T, seats, goal int, scoring config.Scoring) (jetstream.JetStream, string) {
	t.Helper()
	gameID := "goal-topout-game"
	js := newGame(t, gameID, config.GameMeta{
		Mode: config.ModeCooperative, PlayerCount: seats, ExtraColumns: 4,
		LineGoal: goal, Scoring: scoring, Seed: 42,
	})
	return js, gameID
}

func metaStatus(t *testing.T, js jetstream.JetStream, gameID string) config.GameStatus {
	t.Helper()
	meta, _, err := natspkg.FetchGameMeta(context.Background(), js, gameID)
	if err != nil {
		t.Fatal(err)
	}
	return meta.Status
}

func waitMetaStatus(t *testing.T, js jetstream.JetStream, gameID string, want config.GameStatus, timeout time.Duration) {
	t.Helper()
	waitUntil(t, timeout, func() bool { return metaStatus(t, js, gameID) == want }, "meta status "+string(want))
}

// startPlayer starts a seated engine and waits for its first piece.
func startPlayer(t *testing.T, js jetstream.JetStream, gameID, id string, seat int, roster []Seat) *Engine {
	t.Helper()
	e := start(t, New(js, gameID, id, "", config.ModeCooperative, ModePlayer, seat, 0, 0))
	e.SetRoster(roster)
	waitUntil(t, 5*time.Second, func() bool { return e.Playfield().ActivePieceForPlayer(seat) != nil }, id+"'s first piece")
	return e
}

// The topper, a peer and a spectator all call it lost, with no winner, and the meta is
// finished.
func TestCoopGoalTopOutIsALoss(t *testing.T) {
	js, gameID := startCoopGame(t, 4, 100, config.ScoringShared)
	roster := []Seat{{PlayerID: "p0"}, {PlayerID: "p1", Seat: 1}, {PlayerID: "p2", Seat: 2}, {PlayerID: "p3", Seat: 3}}
	a := startPlayer(t, js, gameID, "p0", 0, roster)
	b := startPlayer(t, js, gameID, "p1", 1, roster)
	s := start(t, New(js, gameID, "watcher", "", config.ModeCooperative, ModeSpectator, 0, 0, 0))
	s.SetRoster(roster)

	a.handleTopOut(context.Background(), false)

	for _, e := range []*Engine{a, b, s} {
		waitUntil(t, 5*time.Second, func() bool { _, _, d := e.Winners(); return d }, e.PlayerID()+" deciding the game")
		w, wt, _ := e.Winners()
		if len(w) != 0 || wt != -1 {
			t.Fatalf("%s: Winners() = %v %d, want nobody: the crew missed its goal", e.PlayerID(), w, wt)
		}
		if e.GoalReached() {
			t.Fatalf("%s: GoalReached() after a top-out at 0 of 100 lines", e.PlayerID())
		}
		if e.initialMode == ModePlayer {
			if won, over := e.GameOutcome(); !over || won {
				t.Fatalf("%s: GameOutcome() = won %v over %v, want a loss", e.PlayerID(), won, over)
			}
		}
	}
	waitMetaStatus(t, js, gameID, config.GameStatusFinished, 5*time.Second)
}

// The topper is gone before finishing the game: a peer finishes it, and archives it.
func TestCoopTopOutPeerFinishesTheGame(t *testing.T) {
	for _, scoring := range []config.Scoring{config.ScoringShared, config.ScoringIndividual} {
		t.Run(string("scoring="+scoring), func(t *testing.T) {
			js, gameID := startCoopGame(t, 2, 0, scoring)
			roster := []Seat{{PlayerID: "p0"}, {PlayerID: "p1", Seat: 1}}
			b := startPlayer(t, js, gameID, "p1", 1, roster)
			var finished atomic.Int32
			b.OnGameFinished = func() { finished.Add(1) }

			ev := GameEvent{Kind: EventGameOver, PlayerID: "p0", Score: 10, TotalScore: 10}
			data, _ := json.Marshal(ev)
			if _, err := js.Publish(context.Background(), config.EventKindSubject(gameID, string(EventGameOver), "p0"), data); err != nil {
				t.Fatal(err)
			}

			waitUntil(t, 5*time.Second, func() bool { _, over := b.GameOutcome(); return over }, "the peer's game over")
			waitMetaStatus(t, js, gameID, config.GameStatusFinished, 5*time.Second)
			waitUntil(t, 5*time.Second, func() bool { return finished.Load() == 1 }, "the peer's archive hook")
		})
	}
}

// flakyJS drops the next N event and meta publishes, and the next N stream lookups.
type flakyJS struct {
	jetstream.JetStream
	dropPublishes atomic.Int32
	dropStreams   atomic.Int32
}

func (f *flakyJS) Publish(ctx context.Context, subject string, payload []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if (strings.Contains(subject, ".events.") || strings.HasSuffix(subject, ".meta")) && f.dropPublishes.Add(-1) >= 0 {
		return nil, errors.New("flaky: publish dropped")
	}
	return f.JetStream.Publish(ctx, subject, payload, opts...)
}

func (f *flakyJS) Stream(ctx context.Context, name string) (jetstream.Stream, error) {
	if f.dropStreams.Add(-1) >= 0 {
		return nil, errors.New("flaky: stream lookup failed")
	}
	return f.JetStream.Stream(ctx, name)
}

func TestCoopTopOutFinishSurvivesTransientErrors(t *testing.T) {
	js, gameID := startCoopGame(t, 2, 100, config.ScoringShared)
	flaky := &flakyJS{JetStream: js}
	roster := []Seat{{PlayerID: "p0"}, {PlayerID: "p1", Seat: 1}}
	a := startPlayer(t, flaky, gameID, "p0", 0, roster)
	flaky.dropPublishes.Store(2)
	flaky.dropStreams.Store(2)

	a.handleTopOut(context.Background(), false)

	stream, err := js.Stream(context.Background(), config.GameStream(gameID))
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		_, err := stream.GetLastMsgForSubject(context.Background(), config.EventKindSubject(gameID, string(EventGameOver), "p0"))
		return err == nil
	}, "the topper's game_over on the stream")
	waitMetaStatus(t, js, gameID, config.GameStatusFinished, 10*time.Second)
}

// A teams player's game_over rides out a blip too: no engine can end the game
// without it.
func TestTeamTopOutSurvivesTransientErrors(t *testing.T) {
	gameID := "team-topout-blip-game"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeTeams, PlayerCount: 2, TeamSize: 1, Seed: 42})
	flaky := &flakyJS{JetStream: js}
	a := start(t, New(flaky, gameID, "p0", "", config.ModeTeams, ModePlayer, 0, 0, 0))
	b := start(t, New(js, gameID, "p1", "", config.ModeTeams, ModePlayer, 1, 1, 0))
	waitUntil(t, 5*time.Second, a.HasActivePiece, "p0's first piece")
	flaky.dropPublishes.Store(1)
	a.handleTopOut(context.Background(), false)
	waitUntil(t, 5*time.Second, func() bool { won, over := b.GameOutcome(); return won && over }, "p1 to win")
}

// blockSpawnDescent stacks the board to the visible top but for the last column, so a piece
// locks where it spawned and leaves the spawn cells taken.
func blockSpawnDescent(t *testing.T, js jetstream.JetStream, gameID string, seats int) {
	t.Helper()
	width := config.SharedBoardWidth(seats, 4)
	cells := make([]game.Cell, width)
	for col := 0; col < width-1; col++ {
		cells[col] = game.Cell{Occupied: true}
	}
	for row := config.VisibleRowStart; row < config.VisibleRowStart+2; row++ {
		publishCoopRowCells(t, js, gameID, row, cells)
	}
}

// A top-out called from the spawn, under e.mu, decides and finishes the game like any other:
// it once deadlocked on the lock.
func TestCoopGoalTopOutAtSpawnFinishesTheGame(t *testing.T) {
	for _, seats := range []int{1, 2} {
		t.Run("seats="+strconv.Itoa(seats), func(t *testing.T) {
			js, gameID := startCoopGame(t, seats, 40, config.ScoringShared)
			blockSpawnDescent(t, js, gameID, seats)
			roster := []Seat{{PlayerID: "p0"}}
			if seats > 1 {
				roster = append(roster, Seat{PlayerID: "p1", Seat: 1})
			}
			a := startPlayer(t, js, gameID, "p0", 0, roster)
			var finished atomic.Int32
			a.OnGameFinished = func() { finished.Add(1) }

			a.HardDrop() // locks at its spawn cells

			waitMetaStatus(t, js, gameID, config.GameStatusFinished, 10*time.Second)
			stream, err := js.Stream(context.Background(), config.GameStream(gameID))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stream.GetLastMsgForSubject(context.Background(), config.EventKindSubject(gameID, string(EventGameOver), "p0")); err != nil {
				t.Fatalf("the topper's game_over is not on the stream: %v", err)
			}
			w, wt, decided := a.Winners()
			if !decided || len(w) != 0 || wt != -1 {
				t.Fatalf("Winners() = %v %d decided %v, want nobody, decided: the crew missed its goal", w, wt, decided)
			}
			if won, over := a.GameOutcome(); !over || won {
				t.Fatalf("GameOutcome() = won %v over %v, want a loss", won, over)
			}
			waitUntil(t, 5*time.Second, func() bool { return finished.Load() == 1 }, "the topper's archive hook")
			// A deadlocked engine never answers.
			if a.Playfield() == nil {
				t.Fatal("Playfield() = nil")
			}
		})
	}
}
