package lobby

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"jetris/internal/config"
)

// fetchPresence reads the player's own presence entry straight from the KV
// (zero when missing).
func fetchPresence(t *testing.T, lb *Lobby) PlayerPresence {
	t.Helper()
	var p PlayerPresence
	if entry, err := lb.kv.Get(context.Background(), config.LobbyPlayerKey(lb.playerID)); err == nil {
		if err := json.Unmarshal(entry.Value(), &p); err != nil {
			t.Fatalf("unmarshal presence: %v", err)
		}
	}
	return p
}

func waitPresenceStatus(t *testing.T, lb *Lobby, want PresenceStatus) PlayerPresence {
	t.Helper()
	var p PlayerPresence
	waitFor(t, "the presence status", func() bool {
		p = fetchPresence(t, lb)
		return p.PlayerID != "" && p.Status == want
	})
	return p
}

func joinedLobby(t *testing.T) (*Lobby, string) {
	t.Helper()
	lb, _ := setupLobby(t)
	gameID := createGame(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2})
	joinGame(t, lb, gameID, 0)
	waitPresenceStatus(t, lb, StatusInGame)
	return lb, gameID
}

// Another client's archiver deletes the listing without touching our
// presence, which must not stay "in game".
func TestPresenceHealsWhenGameDeleted(t *testing.T) {
	lb, gameID := joinedLobby(t)
	if err := lb.kv.Delete(context.Background(), config.LobbyGameKey(gameID)); err != nil {
		t.Fatal(err)
	}
	if p := waitPresenceStatus(t, lb, StatusInLobby); p.GameID != "" {
		t.Errorf("expected empty game ID after heal, got %q", p.GameID)
	}
}

// The startup cleanup overwrites the listing with a final status instead.
func TestPresenceHealsWhenGameStampedDead(t *testing.T) {
	lb, gameID := joinedLobby(t)
	data, _ := json.Marshal(GameListing{GameID: gameID, Status: config.GameStatusArchived})
	if _, err := lb.kv.Put(context.Background(), config.LobbyGameKey(gameID), data); err != nil {
		t.Fatal(err)
	}
	waitPresenceStatus(t, lb, StatusInLobby)
}

func TestPresenceUntouchedWhenOtherGameDies(t *testing.T) {
	lb, gameID := joinedLobby(t)
	otherID := createGame(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2})
	if err := lb.kv.Delete(context.Background(), config.LobbyGameKey(otherID)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // the watcher delivers the delete
	if p := fetchPresence(t, lb); p.Status != StatusInGame || p.GameID != gameID {
		t.Errorf("presence disturbed by unrelated game death: %+v", p)
	}
}
