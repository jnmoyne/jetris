package lobby

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"jetris/internal/config"
)

func countLog(entries []config.LogEntry, kind, name string) int {
	n := 0
	for _, e := range entries {
		if e.Kind == kind && e.Name == name {
			n++
		}
	}
	return n
}

// waitLog polls until the lobby has read an entry of this kind about name.
func waitLog(t *testing.T, lb *Lobby, kind, name string) []config.LogEntry {
	t.Helper()
	var got []config.LogEntry
	waitFor(t, "the log's "+kind+" of "+name, func() bool {
		got = lb.LogEntries()
		return countLog(got, kind, name) > 0
	})
	return got
}

// Every lobby reads back, in order, the journal of connections, games created
// and started, and departures.
func TestServerLogJournal(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	waitLog(t, lb, config.LogKindConnected, "Alice")
	bob := startLobby(t, New(js, lb.kv, "player-2", "Bob"))
	waitLog(t, lb, config.LogKindConnected, "Bob")

	gameID := createGame(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2})
	got := waitLog(t, bob, config.LogKindGameCreated, "Alice")
	created := got[len(got)-1]
	if created.GameID != gameID || created.Mode != config.ModeCompetitive || created.PlayerCount != 2 {
		t.Fatalf("created entry = %+v", created)
	}
	if created.Text() != "Alice created a 2-player competitive game" {
		t.Fatalf("created text = %q", created.Text())
	}

	lb.StartGame(ctx, gameID)
	got = waitLog(t, bob, config.LogKindGameStarted, "Alice")
	started := got[len(got)-1]
	if started.GameID != gameID || started.Text() != "Alice started a 2-player competitive game" {
		t.Fatalf("started entry = %+v", started)
	}

	// Leave and the heartbeat's shutdown both delete presence; the departure
	// is journaled once.
	bob.Leave(ctx)
	bob.Stop()
	time.Sleep(300 * time.Millisecond)
	got = waitLog(t, lb, config.LogKindDisconnected, "Bob")
	if n := countLog(got, config.LogKindDisconnected, "Bob"); n != 1 {
		t.Fatalf("Bob's departure journaled %d times: %v", n, got)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq <= got[i-1].Seq {
			t.Fatalf("entries out of order: %v", got)
		}
	}
}

// A presence key the server expires is journaled once between all the lobbies
// that saw it go.
func TestServerLogExpiredDeparture(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()
	carol := startLobby(t, New(js, lb.kv, "player-3", "Carol"))

	ghost, _ := json.Marshal(PlayerPresence{PlayerID: "player-9", Name: "Ghost", LastSeen: time.Now()})
	if _, err := lb.kv.Put(ctx, config.LobbyPlayerKey("player-9"), ghost); err != nil {
		t.Fatal(err)
	}
	waitSystemLines(t, lb, 3) // Alice, Carol, Ghost joined
	// The server's expiry marker is a purge.
	if err := lb.kv.Purge(ctx, config.LobbyPlayerKey("player-9")); err != nil {
		t.Fatal(err)
	}
	if got := waitSystemLines(t, lb, 4); got[3] != "Ghost left the lobby" {
		t.Fatalf("departure notice = %q", got[3])
	}
	time.Sleep(500 * time.Millisecond) // both lobbies' journal writes land
	entries := waitLog(t, carol, config.LogKindDisconnected, "Ghost")
	if n := countLog(entries, config.LogKindDisconnected, "Ghost"); n != 1 {
		t.Fatalf("expiry journaled %d times by two lobbies: %v", n, entries)
	}
}

// A presence key an earlier session left under our name is cleared at start:
// the others see that session leave and this one arrive.
func TestPresenceGhostCleared(t *testing.T) {
	lb, js := setupLobby(t)
	ghost, _ := json.Marshal(PlayerPresence{PlayerID: "player-2", Name: "Bob", LastSeen: time.Now()})
	if _, err := lb.kv.Put(context.Background(), config.LobbyPlayerKey("player-2"), ghost); err != nil {
		t.Fatal(err)
	}
	waitSystemLines(t, lb, 2)

	bob := startLobby(t, New(js, lb.kv, "player-2", "Bob"))
	got := waitSystemLines(t, lb, 4)
	if got[2] != "Bob left the lobby" || got[3] != "Bob joined the lobby" {
		t.Fatalf("notices = %v", got)
	}
	if got := waitSystemLines(t, bob, 1); got[0] != "You joined the lobby as Bob" || len(got) != 1 {
		t.Fatalf("Bob's notices = %v", got)
	}
}

func TestAgentsUnannounced(t *testing.T) {
	lb, js := setupLobby(t)
	waitSystemLines(t, lb, 1)
	bot := New(js, lb.kv, "golang-mk1-1", "golang-mk1-1")
	bot.SetAgent(true)
	startLobby(t, bot)
	waitFor(t, "the agent's presence", func() bool { return lb.Players()["golang-mk1-1"].Agent })
	bot.Leave(context.Background())
	time.Sleep(500 * time.Millisecond)
	if got := systemLines(lb); len(got) != 1 {
		t.Fatalf("the agent was announced: %v", got)
	}
	for _, e := range lb.LogEntries() {
		if e.Agent {
			t.Fatalf("the agent was journaled: %+v", e)
		}
	}
}
