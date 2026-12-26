package lobby

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/nats-io/nats.go"

	"jetris/internal/config"
)

// SetReady is idempotent, unlike ToggleReady.
func TestSetReady(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2})
	joinGame(t, a, gameID, 0)
	joinGame(t, b, gameID, 0)

	if _, err := a.ToggleReady(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	ready := func(g GameListing) bool {
		p, _ := g.SeatOf(a.PlayerID())
		return p.Ready
	}
	waitListing(t, b, gameID, "A ready", ready)

	for range 2 {
		if err := a.SetReady(ctx, gameID, false); err != nil {
			t.Fatal(err)
		}
	}
	waitListing(t, b, gameID, "A not ready", func(g GameListing) bool { return !ready(g) })
}

// A player who went back to the lobby keeps their roster seat: joining again
// returns the same position.
func TestRejoinKeepsSeat(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2})
	first := joinGame(t, b, gameID, 0)
	if err := b.LeaveGame(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	if again := joinGame(t, b, gameID, 0); again != first {
		t.Fatalf("rejoin position = %+v, want the original %+v", again, first)
	}
	g, _, err := b.fetchListing(ctx, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Players) != 1 || g.Players[0].PlayerID != b.PlayerID() {
		t.Fatalf("roster after the rejoin = %+v, want b alone", g.Players)
	}
}

// A rejoin returns the player's seat, not their place in a roster that has
// since shrunk: b would otherwise play as player 0 beside c in that seat.
func TestRejoinAfterDepartureKeepsSeat(t *testing.T) {
	lbs := setupLobbies(t, 3)
	a, b, c := lbs[0], lbs[1], lbs[2]
	ctx := context.Background()

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2})
	joinGame(t, a, gameID, 0)
	joinGame(t, b, gameID, 0)
	if err := a.UnjoinGame(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	if err := b.LeaveGame(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	if res := joinGame(t, b, gameID, 0); res.PlayerIdx != 1 {
		t.Fatalf("b rejoined as player %d, want its seat 1", res.PlayerIdx)
	}
	if res := joinGame(t, c, gameID, 0); res.PlayerIdx != 0 {
		t.Fatalf("c joined as player %d, want the freed seat 0", res.PlayerIdx)
	}
}

// Lobby actions publish core NATS events other peers can follow.
func TestLobbyEventsPublished(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()

	var mu sync.Mutex
	seen := map[string]LobbyEvent{}
	sub, err := a.GetJS().Conn().Subscribe(config.LobbyEventsFilter, func(msg *nats.Msg) {
		var ev LobbyEvent
		if json.Unmarshal(msg.Data, &ev) != nil {
			return
		}
		mu.Lock()
		seen[ev.Kind] = ev
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: true})
	sendInvite(t, a, b, gameID, 0)
	waitInvites(t, b, 1)
	if err := b.DeclineInvite(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	if err := a.Uninvite(ctx, b.PlayerID(), gameID); err != nil {
		t.Fatal(err)
	}
	joinGame(t, a, gameID, 0)
	if err := a.UnjoinGame(ctx, gameID); err != nil {
		t.Fatal(err)
	}

	for _, kind := range []string{EventGameCreated, EventInviteSent, EventInviteDeclined,
		EventInviteRetracted, EventGameJoined, EventGameLeft} {
		waitFor(t, "event "+kind, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return seen[kind].Kind != ""
		})
	}

	mu.Lock()
	defer mu.Unlock()
	if ev := seen[EventInviteSent]; ev.GameID != gameID || ev.PlayerID != a.PlayerID() || ev.TargetID != b.PlayerID() {
		t.Fatalf("invite.sent event = %+v", ev)
	}
	if ev := seen[EventGameJoined]; ev.GameID != gameID || ev.PlayerID != a.PlayerID() {
		t.Fatalf("game.joined event = %+v", ev)
	}
	if ev := seen[EventInviteDeclined]; ev.PlayerID != b.PlayerID() {
		t.Fatalf("invite.declined event = %+v", ev)
	}
}
