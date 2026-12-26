package lobby

import (
	"context"
	"errors"
	"testing"

	"jetris/internal/config"
)

// A finished open game's listing still says in_progress; the meta is what
// refuses the join.
func TestJoinRefusesFinishedOpenGame(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()
	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 4, LineGoal: 100})
	joinGame(t, a, gameID, 0)
	a.StartGame(ctx, gameID)
	waitListing(t, b, gameID, "the start", func(g GameListing) bool { return g.Status == config.GameStatusInProgress })
	finishGame(t, a, gameID)

	if _, err := b.JoinGame(ctx, gameID, 0); !errors.Is(err, ErrGameOver) {
		t.Fatalf("joining a finished open game: err = %v, want ErrGameOver", err)
	}
	if g := b.Games()[gameID]; len(g.Players) != 1 {
		t.Fatalf("the finished game's roster grew to %d", len(g.Players))
	}
}
