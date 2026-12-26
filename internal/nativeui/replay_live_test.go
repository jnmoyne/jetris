package nativeui

// Loads the last archived game's replay, or the one JETRIS_LIVE_GAME names, off a
// real server. Skipped unless JETRIS_LIVE_SERVER is set:
//
//	JETRIS_LIVE_SERVER=nats://127.0.0.1:4333 go test ./internal/nativeui/ -run TestLiveReplay -v
//
// Play a game first; two agents will do:
//
//	agents/golang-mk1/golang-mk1 --server nats://127.0.0.1:4333 --name a --difficulty easy \
//	  --create --mode competitive --players 2 --max-agents 2
//	agents/golang-mk1/golang-mk1 --server nats://127.0.0.1:4333 --name b --difficulty easy --join <id>

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

func TestLiveReplayLoad(t *testing.T) {
	url := os.Getenv("JETRIS_LIVE_SERVER")
	if url == "" {
		t.Skip("set JETRIS_LIVE_SERVER to load a real archived game")
	}
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	st, err := js.Stream(ctx, config.ArchiveStream)
	if err != nil {
		t.Fatal(err)
	}
	var rec config.ArchiveRecord
	if want := os.Getenv("JETRIS_LIVE_GAME"); want != "" {
		lastSeq := st.CachedInfo().State.LastSeq
		ch, cancel, err := natspkg.NewOrderedConsumer(ctx, js, natspkg.OrderedConsumerConfig{
			Stream: config.ArchiveStream, FilterSubject: config.ArchiveSubject,
		})
		if err != nil {
			t.Fatal(err)
		}
		for m := range ch {
			var r config.ArchiveRecord
			if json.Unmarshal(m.Data(), &r) == nil && r.GameID == want {
				rec = r
			}
			if md, err := m.Metadata(); err == nil && md.Sequence.Stream >= lastSeq {
				break
			}
		}
		cancel()
		if rec.GameID == "" {
			t.Fatalf("no archive record for %s", want)
		}
	} else {
		msg, err := st.GetLastMsgForSubject(ctx, config.ArchiveSubject)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(msg.Data, &rec); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Now()
	rv := loadReplay(t, js, rec)
	load, tl := time.Since(start), rv.tl

	t.Logf("%s %s, %d players, %v of play: %d messages loaded in %v — %d cells, %d countdown numbers, %d clears",
		rec.GameID, rec.Mode, rec.PlayerCount, tl.dur.Round(time.Second), rv.loaded, load.Round(time.Millisecond),
		len(tl.cells), len(tl.counts), len(tl.marks))

	// Seeking anywhere, in either direction, must stay far inside a frame.
	worst := time.Duration(0)
	for i := 0; i <= 100; i++ {
		at := time.Duration(float64((i*37)%101) / 100 * float64(tl.dur))
		t0 := time.Now()
		rv.seek(at)
		worst = max(worst, time.Since(t0))
	}
	t.Logf("worst of 101 scrubs across the game: %v", worst.Round(time.Microsecond))
	if worst > 8*time.Millisecond {
		t.Errorf("a scrub took %v — half a frame at 60Hz", worst)
	}

	// The clears it found must be those the archive counted for each player.
	if rec.Mode != config.ModeCompetitive {
		return
	}
	ids := make([]string, 0, len(rec.Players))
	for _, p := range rec.Players {
		ids = append(ids, p.PlayerID)
	}
	sort.Strings(ids)
	lines := map[string]int{}
	for _, m := range tl.marks {
		if m.color >= 0 && m.color < len(ids) {
			lines[ids[m.color]] += m.lines
		}
	}
	for _, p := range rec.Players {
		if got, want := lines[p.PlayerID], p.Lines; got != want {
			t.Errorf("%s: %d lines in the markers, %d on the scoreboard", p.PlayerID, got, want)
		}
	}
}
