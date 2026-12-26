package lobby

import (
	"context"
	"testing"
	"time"
)

// systemLines is the chat log's system notices.
func systemLines(lb *Lobby) []string {
	var out []string
	for _, m := range lb.ChatLog() {
		if m.System {
			out = append(out, m.Text)
		}
	}
	return out
}

// waitSystemLines polls until the chat log holds n system notices.
func waitSystemLines(t *testing.T, lb *Lobby, n int) []string {
	t.Helper()
	var got []string
	waitFor(t, "the system chat lines", func() bool {
		got = systemLines(lb)
		return len(got) >= n
	})
	return got
}

// The chat tells of our own arrival and of others' comings and goings — not of
// heartbeats, nor of who was already here.
func TestPresenceChatNotices(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	got := waitSystemLines(t, lb, 1)
	if got[0] != "You joined the lobby as Alice" {
		t.Fatalf("own connection notice = %q", got[0])
	}
	lb.publishPresence(ctx)
	time.Sleep(200 * time.Millisecond)
	if got := systemLines(lb); len(got) != 1 {
		t.Fatalf("own heartbeat produced a notice: %v", got)
	}

	bob := startLobby(t, New(js, lb.kv, "player-2", "Bob"))
	got = waitSystemLines(t, lb, 2)
	if got[1] != "Bob joined the lobby" {
		t.Fatalf("arrival notice = %q", got[1])
	}
	bob.publishPresence(ctx)
	time.Sleep(200 * time.Millisecond)
	if got := systemLines(lb); len(got) != 2 {
		t.Fatalf("heartbeat produced a notice: %v", got)
	}

	bob.Leave(ctx)
	got = waitSystemLines(t, lb, 3)
	if got[2] != "Bob left the lobby" {
		t.Fatalf("departure notice = %q", got[2])
	}
	if got := systemLines(bob); len(got) != 1 || got[0] != "You joined the lobby as Bob" {
		t.Fatalf("Bob's notices = %v", got)
	}
}
