package nats

import (
	"context"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"jetris/internal/config"
	"jetris/internal/testutil"
)

func TestBootstrapURL(t *testing.T) {
	url, _ := testutil.StartServer(t)
	ctx := context.Background()

	nc, js, kv, err := Bootstrap(ctx, config.Config{NATSURL: url})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)

	if _, err := js.Stream(ctx, config.ChatStream); err != nil {
		t.Fatalf("lobby chat stream missing: %v", err)
	}
	if _, err := js.Stream(ctx, config.ArchiveStream); err != nil {
		t.Fatalf("archive stream missing: %v", err)
	}
	if _, err := kv.Put(ctx, "players.bootstrap-test", []byte("{}")); err != nil {
		t.Fatalf("lobby KV not usable: %v", err)
	}
}

func TestCheckConnection(t *testing.T) {
	url, _ := testutil.StartServer(t)

	res, err := CheckConnection(config.Config{NATSURL: url})
	if err != nil {
		t.Fatal(err)
	}
	if res.ServerURL == "" {
		t.Fatal("expected the connected server URL")
	}
	if res.ServerID == "" {
		t.Fatal("expected the connected server ID")
	}
	if res.RTT <= 0 {
		t.Fatalf("ping = %v, want > 0", res.RTT)
	}
	if res.RTT > 5*time.Second {
		t.Fatalf("ping = %v, want a plausible loopback round trip", res.RTT)
	}
	// No lobby bucket, which is no error.
	if res.Lobby || res.Players != 0 {
		t.Fatalf("fresh server lobby = (%v, %d players), want (no lobby, 0)", res.Lobby, res.Players)
	}

	// Game and invite keys do not count as players.
	ctx := context.Background()
	nc, _, kv, err := Bootstrap(ctx, config.Config{NATSURL: url})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	res, err = CheckConnection(config.Config{NATSURL: url})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Lobby || res.Players != 0 {
		t.Fatalf("empty lobby = (%v, %d players), want (lobby, 0)", res.Lobby, res.Players)
	}
	for _, key := range []string{"players.alice", "players.hal", "games.g1", "invites.bob.g1"} {
		if _, err := kv.Put(ctx, key, []byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := kv.Put(ctx, "players.bot", []byte(`{"agent":true}`)); err != nil {
		t.Fatal(err)
	}
	res, err = CheckConnection(config.Config{NATSURL: url})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Lobby || res.Players != 2 || res.Agents != 1 {
		t.Fatalf("lobby with two humans and an agent = (%v, %d players, %d agents)", res.Lobby, res.Players, res.Agents)
	}

	if _, err := CheckConnection(config.Config{NATSURL: "nats://127.0.0.1:1"}); err == nil {
		t.Fatal("expected error checking an unroutable URL")
	}
}

// Without its server the message cannot come back.
func TestCoreNATSPing(t *testing.T) {
	srv, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer srv.Shutdown()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("server not ready")
	}

	nc, err := nats.Connect(srv.ClientURL(), nats.RetryOnFailedConnect(false), nats.MaxReconnects(0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)

	rtt, err := CoreNATSPing(nc, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if rtt <= 0 || rtt > 5*time.Second {
		t.Fatalf("ping = %v, want a plausible loopback round trip", rtt)
	}

	srv.Shutdown()
	if _, err := CoreNATSPing(nc, 500*time.Millisecond); err == nil {
		t.Fatal("expected a ping error once the server is gone")
	}
}

func TestBootstrapBadURL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	nc, _, _, err := Bootstrap(ctx, config.Config{NATSURL: "nats://127.0.0.1:1"})
	if err == nil {
		nc.Close()
		t.Fatal("expected error connecting to an unroutable URL")
	}
	if nc != nil {
		t.Fatal("Bootstrap returned a connection together with an error")
	}
}
