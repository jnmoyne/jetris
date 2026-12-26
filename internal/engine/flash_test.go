package engine

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"jetris/internal/config"
)

// A player's flash goes over core NATS to the spectators, and not into the game stream.
func TestFlashReachesSpectator(t *testing.T) {
	gameID := "flash-test-game"
	ctx := context.Background()
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCompetitive, PlayerCount: 2, Seed: 42})

	spec := start(t, New(js, gameID, "watcher", "", config.ModeCompetitive, ModeSpectator, 0, 0, 0))
	time.Sleep(200 * time.Millisecond) // let the subscription establish

	got := make(chan EngineUpdate, 16)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case u := <-spec.Updates:
				if u.Kind == UpdateCASFlash {
					got <- u
				}
			}
		}
	}()

	fm := FlashMessage{PlayerIdx: 1, Cells: [][2]int{{5, 3}, {5, 4}}}
	fd, _ := json.Marshal(fm)
	if err := js.Conn().Publish(config.FlashSubject(gameID, "rival"), fd); err != nil {
		t.Fatal(err)
	}

	select {
	case u := <-got:
		if u.FlashPlayerIdx != 1 || len(u.FlashCells) != 2 {
			t.Fatalf("spectator flash = idx %d, %d cells; want idx 1, 2 cells", u.FlashPlayerIdx, len(u.FlashCells))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("spectator never received the broadcast flash")
	}

	if s, err := js.Stream(ctx, config.GameStream(gameID)); err == nil {
		if _, err := s.GetLastMsgForSubject(ctx, config.FlashSubject(gameID, "rival")); err == nil {
			t.Fatal("flash was persisted in the game stream — must be core NATS only")
		}
	}
}

func TestPlayerIgnoresOthersFlash(t *testing.T) {
	e, js, gameID := setupEngine(t)
	start(t, e)
	time.Sleep(200 * time.Millisecond)

	got := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case u := <-e.Updates:
				if u.Kind == UpdateCASFlash && u.FlashPlayerIdx == 9 {
					got <- struct{}{}
				}
			}
		}
	}()

	fm := FlashMessage{PlayerIdx: 9, Cells: [][2]int{{1, 1}}}
	fd, _ := json.Marshal(fm)
	_ = js.Conn().Publish(config.FlashSubject(gameID, "someone"), fd)

	select {
	case <-got:
		t.Fatal("player received another player's flash (should only see its own)")
	case <-time.After(700 * time.Millisecond):
	}
}
