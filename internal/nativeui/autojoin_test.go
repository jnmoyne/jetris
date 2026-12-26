package nativeui

// A connection that brings a player name (a join link, --name) presses Play
// itself: once, and with every error still shown on the login screen.

import (
	"context"
	"strings"
	"testing"

	"jetris/internal/config"
	"jetris/internal/prefs"
	"jetris/internal/testutil"
)

// linkApp is an App built the way main.go builds it, but without favorites,
// which would probe the real Jetris servers.
func linkApp(t *testing.T, cfg config.Config) *App {
	t.Helper()
	a := NewWithPicker(cfg, nil, "", nil)
	a.th = newUITheme()
	ctx, cancel := context.WithCancel(context.Background())
	a.ctx = ctx
	t.Cleanup(func() {
		a.quit()
		cancel()
	})
	return a
}

// A link naming a server and a player reaches the lobby from one login frame,
// under the server name the link gave.
func TestAutoLoginFromLink(t *testing.T) {
	url, _ := testutil.StartServer(t)
	a := linkApp(t, config.Config{NATSURL: url, ServerLabel: "LAN party", PlayerName: "alice"})

	if got := a.loginEd.Text(); got != "alice" {
		t.Fatalf("name field = %q, want the link's name filled in", got)
	}
	renderOnce(t, a)
	waitFor(t, "the lobby", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.screen == screenLobby || a.loginErr != ""
	})
	if a.loginErr != "" || a.screen != screenLobby {
		t.Fatalf("auto-join: err %q, screen %v, want the lobby", a.loginErr, a.screen)
	}
	if a.connName != "LAN party" || a.connURL != url {
		t.Fatalf("connection line = %q (%q), want the link's name and its URL", a.connName, a.connURL)
	}
	if lb := a.getLobby(); lb == nil {
		t.Fatal("no lobby joined")
	}
}

func TestNoAutoLoginWithoutAName(t *testing.T) {
	url, _ := testutil.StartServer(t)
	a := linkApp(t, config.Config{NATSURL: url, ServerLabel: "LAN party"})
	if a.autoLogin {
		t.Fatal("auto-login armed with no player name")
	}
	renderOnce(t, a)
	renderOnce(t, a)
	if a.screen != screenLogin || a.loggingIn {
		t.Fatalf("screen %v (logging in %v), want to be left on the login screen", a.screen, a.loggingIn)
	}
}

// Quitting the lobby returns to the login screen, whose frames must not rejoin.
func TestAutoLoginIsOneShot(t *testing.T) {
	url, _ := testutil.StartServer(t)
	a := linkApp(t, config.Config{NATSURL: url, PlayerName: "alice"})
	renderOnce(t, a)
	waitFor(t, "the lobby", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.screen == screenLobby || a.loginErr != ""
	})
	if a.screen != screenLobby {
		t.Fatalf("auto-join: err %q, screen %v, want the lobby", a.loginErr, a.screen)
	}

	a.quit()
	if a.screen != screenLogin {
		t.Fatalf("after quit: screen %v, want the login screen", a.screen)
	}
	for range 3 {
		renderOnce(t, a)
	}
	if a.screen != screenLogin || a.loggingIn {
		t.Fatalf("screen %v (logging in %v), want to stay on the login screen", a.screen, a.loggingIn)
	}
	// The name is still in the field, so playing again is one click.
	if got := a.loginEd.Text(); got != "alice" {
		t.Fatalf("name field = %q, want it still filled in", got)
	}
}

// A name the server cannot accept is reported, and stays in the field to fix.
func TestAutoLoginSurfacesBadName(t *testing.T) {
	url, _ := testutil.StartServer(t)
	a := linkApp(t, config.Config{NATSURL: url, PlayerName: "bad name"})
	renderOnce(t, a)
	if a.screen != screenLogin || a.loggingIn {
		t.Fatalf("screen %v (logging in %v), want to be held on the login screen", a.screen, a.loggingIn)
	}
	if !strings.Contains(a.loginErr, "cannot contain") {
		t.Fatalf("loginErr = %q, want the name validation error", a.loginErr)
	}
}

// A URL this build cannot dial is never selected, so the auto-submit finds
// nothing selected: the error must name the URL and the reason.
func TestAutoLoginUndialableURLExplainsItself(t *testing.T) {
	origDialable := dialable
	dialable = func(url string) bool { return strings.HasPrefix(url, "ws") } // play the browser
	t.Cleanup(func() { dialable = origDialable })

	a := linkApp(t, config.Config{NATSURL: "nats://192.168.1.20:4222", PlayerName: "alice"})
	renderOnce(t, a)
	if a.screen != screenLogin {
		t.Fatalf("screen %v, want to be held on the login screen", a.screen)
	}
	if !strings.Contains(a.loginErr, "192.168.1.20") || !strings.Contains(a.loginErr, undialableErr) {
		t.Fatalf("loginErr = %q, want the URL and why it cannot be dialed", a.loginErr)
	}
}

// A link's server row is labelled with the name the link gave, or with where it
// came from.
func TestLinkNamedServerRow(t *testing.T) {
	const url = "wss://lan.example:443"
	for _, tc := range []struct {
		label     string
		wantLabel string
		wantNamed bool
	}{
		{"", "--server", false},
		{"LAN party", "LAN party", true},
	} {
		a := NewWithPicker(config.Config{NATSURL: url, ServerLabel: tc.label}, nil, "", nil)
		e, ok := a.connEntry(urlKey(url))
		if !ok {
			t.Fatalf("label %q: the link's server is not in the browser", tc.label)
		}
		if e.label != tc.wantLabel || e.named != tc.wantNamed || e.detail != url {
			t.Errorf("label %q: row = %q (named %v, detail %q), want %q (named %v, detail %q)",
				tc.label, e.label, e.named, e.detail, tc.wantLabel, tc.wantNamed, url)
		}
		// The SELECTED line says the same.
		wantCaption := [2]string{url, "from --server"}
		if tc.wantNamed {
			wantCaption = [2]string{tc.label, url}
		}
		if l, d := selectionCaption(e); l != wantCaption[0] || d != wantCaption[1] {
			t.Errorf("label %q: SELECTED line = %q · %q, want %q · %q", tc.label, l, d, wantCaption[0], wantCaption[1])
		}
	}

	// A favorite is named too.
	a := NewWithPicker(config.Config{}, nil, "", []prefs.Favorite{{Label: "home lab", URL: url}})
	if e, ok := a.connEntry(urlKey(url)); !ok || !e.named || e.label != "home lab" {
		t.Errorf("favorite row = %+v (found %v), want a named 'home lab' row", e, ok)
	}
}
