package nativeui

import (
	"context"
	"strings"
	"testing"

	"jetris/internal/config"
	"jetris/internal/lobby"
	"jetris/internal/testutil"
)

// The label through a real login: against a plain URL, then the embedded
// server. Quit clears it.
func TestConnectAndLoginSetsLabel(t *testing.T) {
	t.Chdir(t.TempDir()) // the embedded server stores its data under the cwd
	url, _ := testutil.StartServer(t)

	a := newTestApp()
	ctx, cancel := context.WithCancel(context.Background())
	a.ctx = ctx
	t.Cleanup(func() {
		a.quit()
		cancel()
		if a.embSrv != nil {
			a.embSrv.Shutdown()
		}
	})

	a.doConnectAndLogin("tester", config.Config{NATSURL: url}, "")
	if a.loginErr != "" || a.screen != screenLobby {
		t.Fatalf("URL login: err %q, screen %v, want the lobby", a.loginErr, a.screen)
	}
	// A plain URL is its own name.
	if a.connName != url || a.connURL != "" {
		t.Fatalf("URL login = name %q url %q, want name %q and no url", a.connName, a.connURL, url)
	}

	a.quit()
	if a.connName != "" || a.connURL != "" {
		t.Fatalf("after quit = name %q url %q, want both cleared", a.connName, a.connURL)
	}

	// Free ports: a Jetris running on this machine holds the defaults.
	a.doConnectAndLogin("tester", config.Config{RunEmbedded: true, EmbeddedHost: "127.0.0.1", EmbeddedPort: freePort(t), EmbeddedWSPort: freePort(t), EmbeddedHTTPPort: freePort(t)}, "")
	if a.loginErr != "" || a.screen != screenLobby {
		t.Fatalf("LAN login: err %q, screen %v, want the lobby", a.loginErr, a.screen)
	}
	if a.connName != config.DefaultEmbeddedName || !strings.HasPrefix(a.connURL, "nats://127.0.0.1:") || !a.usingEmbedded {
		t.Fatalf("LAN login = name %q url %q (embedded %v), want the LAN-mode parts", a.connName, a.connURL, a.usingEmbedded)
	}
}

// The server's name and URL come back apart: the lobby can cut the URL, and the
// game HUD shows the name alone.
func TestConnectionParts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfg       config.Config
		connected string
		favorite  string
		wantName  string
		wantURL   string
	}{
		{
			name:      "a favorite keeps its name, the server reached in the url",
			cfg:       config.Config{NATSURL: "nats://172.105.76.148:4222"},
			connected: "nats://172.105.76.148:4222",
			favorite:  "Jetris (EU central)",
			wantName:  "Jetris (EU central)",
			wantURL:   "nats://172.105.76.148:4222",
		},
		{
			name:      "a context is named by its context",
			cfg:       config.Config{NATSContext: "ngs"},
			connected: "nats://connect.ngs.global:4222",
			wantName:  "context ngs",
			wantURL:   "nats://connect.ngs.global:4222",
		},
		{
			name:      "LAN mode names the embedded server",
			cfg:       config.Config{RunEmbedded: true},
			connected: "nats://192.168.1.23:4222",
			wantName:  config.DefaultEmbeddedName,
			wantURL:   "nats://192.168.1.23:4222",
		},
		{
			name:      "a plain URL is its own name and adds no parentheses",
			cfg:       config.Config{NATSURL: "nats://demo.nats.io:4222"},
			connected: "nats://demo.nats.io:4222",
			wantName:  "nats://demo.nats.io:4222",
		},
		{
			name:      "a clustered URL reports the node connected to",
			cfg:       config.Config{NATSURL: "nats://n1:4222,nats://n2:4222"},
			connected: "nats://n2:4222",
			wantName:  "nats://n2:4222",
		},
		{
			name:     "no connected URL falls back to the configured one",
			cfg:      config.Config{NATSContext: "local", NATSURL: "nats://127.0.0.1:4222"},
			wantName: "context local",
			wantURL:  "nats://127.0.0.1:4222",
		},
		{
			name:     "a context with nothing else known",
			cfg:      config.Config{NATSContext: "local"},
			wantName: "context local",
		},
		{
			name:     "a favorite with no URL known",
			favorite: "Jetris (EU central)",
			wantName: "Jetris (EU central)",
		},
		{
			name:      "LAN mode ignores any browser favorite",
			cfg:       config.Config{RunEmbedded: true, NATSURL: "nats://192.168.1.23:4222"},
			connected: "nats://192.168.1.23:4222",
			favorite:  "demo",
			wantName:  config.DefaultEmbeddedName,
			wantURL:   "nats://192.168.1.23:4222",
		},
		{
			name:      "credentials never reach either part",
			cfg:       config.Config{NATSURL: "nats://alice:s3cret@host:4222"},
			connected: "nats://alice:s3cret@host:4222",
			favorite:  "home",
			wantName:  "home",
			wantURL:   "nats://host:4222",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, u := connectionParts(tc.cfg, tc.connected, tc.favorite)
			if name != tc.wantName || u != tc.wantURL {
				t.Fatalf("connectionParts() = %q, %q, want %q, %q", name, u, tc.wantName, tc.wantURL)
			}
		})
	}
}

// The game HUD's "you are here" line: nothing without a connection, one line
// where name and server fit, else two. Never cut, as half a server name
// identifies nothing.
func TestSessionLine(t *testing.T) {
	a := newTestApp()
	a.lobby = lobby.New(nil, nil, "tester", "tester")

	if d := a.sessionLine(looseCtx(240, 60)); d.Size.Y != 0 {
		t.Fatalf("no connection: line is %v, want nothing", d.Size)
	}

	a.connName, a.connURL = "Jetris EU central", "wss://eu-central.example.com:4223"
	one := a.sessionLine(looseCtx(400, 60))
	if one.Size.Y == 0 {
		t.Fatal("connected: no line at all")
	}
	two := a.sessionLine(looseCtx(90, 60))
	if two.Size.Y <= one.Size.Y {
		t.Fatalf("narrow column: line is %v, want it taller than the one-line %v", two.Size, one.Size)
	}
	// The HUD names the server only, so the URL never changes this line.
	a.connURL = "wss://a-very-long-hostname-that-would-never-fit.example.com:4223"
	if d := a.sessionLine(looseCtx(400, 60)); d.Size != one.Size {
		t.Fatalf("with a long URL the line is %v, want the %v it had without", d.Size, one.Size)
	}
}
