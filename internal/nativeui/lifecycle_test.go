package nativeui

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go"

	"jetris/internal/config"
	"jetris/internal/testutil"
	"jetris/internal/voice"
)

// lobbyApp is an App in the lobby of a server of its own, with the ID of a game
// of one it created there. Its NATS messages panel is open.
func lobbyApp(t *testing.T) (a *App, gameID string) {
	t.Helper()
	url, _ := testutil.StartServer(t)
	cfg := config.Config{NATSURL: url}
	a = linkApp(t, cfg)
	a.voiceDevice = func() voice.Device { return &voice.FakeDevice{} }
	a.msgShow = true
	a.doConnectAndLogin("alice", cfg, "")
	if a.getLobby() == nil {
		t.Fatalf("no lobby: %s", a.loginErr)
	}
	gameID = a.createGame(config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1})
	waitFor(t, "the game's listing", func() bool { _, ok := a.getLobby().Games()[gameID]; return ok })
	return a, gameID
}

// countdownsSeen publishes a countdown message to the game and reports how many
// times running engines put it in the messages panel.
func countdownsSeen(t *testing.T, a *App, gameID string) int {
	t.Helper()
	subject := config.CountdownSubject(gameID)
	if _, err := a.js.Publish(t.Context(), subject, []byte(`{"seconds":5}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, m := range a.msgLog {
		if m.subject == subject {
			n++
		}
	}
	return n
}

// A second click on Join replaces the first one's engine, not adds to it.
func TestJoinTwiceRunsOneEngine(t *testing.T) {
	a, id := lobbyApp(t)
	for range 2 {
		if err := a.joinGame(id, 0); err != nil {
			t.Fatal(err)
		}
	}
	if n := countdownsSeen(t, a, id); n != 1 {
		t.Errorf("a message reached %d engines, want 1", n)
	}
}

// Back to Lobby while the speakers open, before the engine has started, leaves no
// engine running.
func TestBackBeforeTheEngineStarts(t *testing.T) {
	a, id := lobbyApp(t)
	dev := &holdDevice{live: new(atomic.Int32), opened: make(chan struct{}), hold: make(chan struct{})}
	a.voiceDevice = func() voice.Device { return dev }
	done := make(chan error)
	go func() { done <- a.joinGame(id, 0) }()
	<-dev.opened
	a.returnToLobby()
	close(dev.hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := countdownsSeen(t, a, id); n != 0 {
		t.Errorf("a message reached %d engines, want none", n)
	}
}

// The countdown's goroutine survives the player disconnecting under it.
func TestCountdownOutlivesTheConnection(t *testing.T) {
	a, id := lobbyApp(t)
	lb, nc := a.getLobby(), a.nc
	a.quit()
	waitFor(t, "the connection to close", nc.IsClosed)
	synctest.Test(t, func(*testing.T) { runCountdown(lb, id) })
}

// The old connection's drain ending after the next login does not mark the new
// connection's link lost.
func TestLateDrainLeavesTheNewLinkAlone(t *testing.T) {
	url, _ := testutil.StartServer(t)
	a := newTestApp()
	connect := func() *nats.Conn {
		nc, err := nats.Connect(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		a.nc = nc
		a.watchLink(nc)
		return nc
	}
	old := connect()
	handling, release := make(chan struct{}), make(chan struct{})
	if _, err := old.Subscribe("held", func(*nats.Msg) { close(handling); <-release }); err != nil {
		t.Fatal(err)
	}
	if err := old.Publish("held", nil); err != nil {
		t.Fatal(err)
	}
	<-handling
	a.disconnect() // cannot finish draining until the handler returns

	connect()
	close(release)
	waitFor(t, "the old connection to close", old.IsClosed)
	time.Sleep(100 * time.Millisecond) // the handlers run after that
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.linkDownAt.IsZero() {
		t.Errorf("the new link shows as lost: %s", a.linkErr)
	}
}

// Check embedded server and Play pressed at once both get the one server.
func TestLANServersStartedTwiceAtOnce(t *testing.T) {
	t.Chdir(t.TempDir()) // the server stores its data under the working directory
	a := newTestApp()
	lanCleanup(t, a)
	cfg := lanConfig(t)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if res := a.checkConn(cfg); !res.ok {
				t.Errorf("check failed: %s", res.msg)
			}
		})
	}
	wg.Wait()
}

// In an invite game nobody's ready state changes during the countdown, unless the
// client running it is gone; an open game goes on taking ready players.
func TestReadyDuringTheCountdown(t *testing.T) {
	a, _ := lobbyApp(t)
	for _, tc := range []struct {
		name       string
		inviteOnly bool
		lastNumber time.Duration // ago
		want       bool
	}{
		{"invite game", true, 0, false},
		{"invite game, countdown abandoned", true, time.Minute, true},
		{"open game", false, 0, true},
	} {
		id := a.createGame(config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: tc.inviteOnly})
		waitFor(t, "the game's listing", func() bool { _, ok := a.getLobby().Games()[id]; return ok })
		if err := a.joinGame(id, 0); err != nil {
			t.Fatal(err)
		}
		a.mu.Lock()
		a.countdown, a.countdownAt = 3, time.Now().Add(-tc.lastNumber)
		a.mu.Unlock()
		a.toggleReady()
		a.mu.Lock()
		if a.myReady != tc.want {
			t.Errorf("%s: ready %v after the click, want %v", tc.name, a.myReady, tc.want)
		}
		a.mu.Unlock()
	}
}
