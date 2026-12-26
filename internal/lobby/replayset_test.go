package lobby

import (
	"context"
	"encoding/json"
	"testing"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

// HasReplay follows the copy-complete markers alone — not the archive records
// — and turns off when a later marker's reconciliation finds the replay
// purged.
func TestLobbyReplaySet(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()
	if lb.HasReplay("with-replay") {
		t.Fatal("HasReplay should start false")
	}
	mark := func(id string) {
		t.Helper()
		if _, err := js.Publish(ctx, config.ReplayMarkerSubject(id), []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	waitReplay := func(id string, want bool) {
		t.Helper()
		waitFor(t, "HasReplay("+id+")", func() bool { return lb.HasReplay(id) == want })
	}

	for _, id := range []string{"with-replay", "no-replay"} {
		data, _ := json.Marshal(config.ArchiveRecord{GameID: id, Mode: config.ModeCooperative})
		if _, err := js.Publish(ctx, config.ArchiveSubject, data); err != nil {
			t.Fatal(err)
		}
	}
	mark("with-replay")
	waitReplay("with-replay", true)
	if lb.HasReplay("no-replay") {
		t.Fatal("HasReplay must stay false for a game without a replay")
	}

	if err := natspkg.PurgeReplay(ctx, js, "with-replay"); err != nil {
		t.Fatal(err)
	}
	mark("later") // a marker with no record still counts
	waitReplay("later", true)
	waitReplay("with-replay", false)
}
