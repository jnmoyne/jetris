package nativeui

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"jetris/internal/config"
	"jetris/internal/testutil"
)

// Every handle makes a dealt name that is valid.
func TestPlayerNamesValid(t *testing.T) {
	seen := map[string]bool{}
	for _, n := range playerNames {
		if seen[n] {
			t.Errorf("%q listed twice", n)
		}
		seen[n] = true
		for _, prefix := range []string{anonymousPrefix, watcherPrefix} {
			if err := config.ValidatePlayerName(prefix + n + "99"); err != nil {
				t.Errorf("%q: %v", prefix+n, err)
			}
		}
	}
}

// web/join.html carries a copy of the list, which must not drift.
func TestPlayerNamesMatchJoinPage(t *testing.T) {
	page, err := os.ReadFile("../../web/join.html")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)const HANDLES = \[(.*?)\];`).FindSubmatch(page)
	if m == nil {
		t.Fatal("web/join.html: no HANDLES list")
	}
	var got []string
	for _, q := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(m[1], -1) {
		got = append(got, string(q[1]))
	}
	if strings.Join(got, ",") != strings.Join(playerNames, ",") {
		t.Errorf("web/join.html HANDLES = %v\nwant playerNames = %v", got, playerNames)
	}
}

// A dealt name is the prefix, a listed handle and two digits.
func TestDealName(t *testing.T) {
	re := regexp.MustCompile(`^Watcher_([A-Za-z0-9_]+?)([0-9][0-9])$`)
	for i := 0; i < 200; i++ {
		got := dealName(watcherPrefix)
		m := re.FindStringSubmatch(got)
		if m == nil {
			t.Fatalf("dealName(Watcher_) = %q, want Watcher_<handle><two digits>", got)
		}
		if !slices.Contains(playerNames, m[1]) {
			t.Fatalf("dealName(Watcher_) = %q, handle %q is not in the list", got, m[1])
		}
	}
}

// Play with a blank name deals one, shows it in the field and joins under it. A
// name given up front is kept.
func TestBlankNameDealsRandomOne(t *testing.T) {
	url, _ := testutil.StartServer(t)
	a := linkApp(t, config.Config{NATSURL: url})
	if got := a.loginEd.Text(); got != "" {
		t.Fatalf("name field starts as %q, want blank", got)
	}
	a.submitLogin()
	dealt := a.loginEd.Text()
	if err := config.ValidatePlayerName(dealt); err != nil {
		t.Fatalf("dealt name %q: %v (loginErr %q)", dealt, err, a.loginErr)
	}
	waitFor(t, "the lobby", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.screen == screenLobby || a.loginErr != ""
	})
	if a.loginErr != "" || a.screen != screenLobby {
		t.Fatalf("login with a dealt name: err %q, screen %v, want the lobby", a.loginErr, a.screen)
	}
	lb := a.getLobby()
	if lb == nil {
		t.Fatal("no lobby joined")
	}
	if got := lb.PlayerName(); got != dealt {
		t.Fatalf("lobby name = %q, want the dealt %q", got, dealt)
	}

	a = NewWithPicker(config.Config{PlayerName: "alice"}, nil, "", nil)
	if got := a.loginEd.Text(); got != "alice" {
		t.Fatalf("login field = %q, want the given name", got)
	}
}

// A replay link without a name deals a Watcher_ name and goes on to the replay.
// A name on the link is used as given.
func TestReplayLinkDealsWatcherName(t *testing.T) {
	a := NewWithPicker(config.Config{ReplayGameID: "game-1"}, nil, "", nil)
	got := a.loginEd.Text()
	if !strings.HasPrefix(got, watcherPrefix) {
		t.Fatalf("name field = %q, want a dealt Watcher_ name", got)
	}
	if err := config.ValidatePlayerName(got); err != nil {
		t.Fatalf("dealt name %q: %v", got, err)
	}
	if !a.autoLogin {
		t.Fatal("auto-login not armed by a replay link")
	}
	if a.linkedReplay != "game-1" {
		t.Fatalf("linked replay = %q, want the link's game", a.linkedReplay)
	}
	a = NewWithPicker(config.Config{ReplayGameID: "game-1", PlayerName: "alice"}, nil, "", nil)
	if got := a.loginEd.Text(); got != "alice" || !a.autoLogin {
		t.Fatalf("with a name on the link: field %q, auto-login %v; want alice, armed", got, a.autoLogin)
	}
}
