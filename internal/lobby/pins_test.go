package lobby

import (
	"context"
	"encoding/json"
	"testing"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

// A pin is a KV entry, so every lobby sees it, and its removal.
func TestLobbyPins(t *testing.T) {
	_, js, kv := setupServer(t)
	ctx := context.Background()
	// Set before either lobby starts: part of the initial load.
	if err := natspkg.PinReplay(ctx, kv, "old-pin", "carol"); err != nil {
		t.Fatal(err)
	}
	alice := startLobby(t, New(js, kv, "alice", "Alice"))
	bob := startLobby(t, New(js, kv, "bob", "Bob"))
	waitPinned := func(id string, want bool) {
		t.Helper()
		for _, lb := range []*Lobby{alice, bob} {
			waitFor(t, lb.name+"'s pin on "+id, func() bool { return lb.IsPinned(id) == want })
		}
	}
	waitPinned("old-pin", true)
	if alice.IsPinned("never") {
		t.Fatal("an unpinned game reads pinned")
	}

	if err := alice.PinReplay(ctx, "game-1"); err != nil {
		t.Fatal(err)
	}
	waitPinned("game-1", true)
	entry, err := kv.Get(ctx, config.LobbyPinKey("game-1"))
	if err != nil {
		t.Fatal(err)
	}
	var pin config.ReplayPin
	if err := json.Unmarshal(entry.Value(), &pin); err != nil || pin.PinnedBy != "Alice" || pin.GameID != "game-1" || pin.PinnedAt.IsZero() {
		t.Fatalf("pin record = %+v (%v), want Alice's, timestamped", pin, err)
	}

	if err := bob.UnpinReplay(ctx, "game-1"); err != nil {
		t.Fatal(err)
	}
	waitPinned("game-1", false)
	// What the archivers read.
	if pins, err := natspkg.ListPinnedReplays(ctx, kv); err != nil || len(pins) != 1 || !pins["old-pin"] {
		t.Fatalf("KV pin set = %v (err %v), want just old-pin", pins, err)
	}
}
