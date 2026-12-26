package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
)

func setupJS(t *testing.T) jetstream.JetStream {
	t.Helper()
	url, _ := testutil.StartServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if err := natspkg.EnsureArchiveStream(context.Background(), js); err != nil {
		t.Fatal(err)
	}
	return js
}

// publishGameStream creates a finished game's stream: a meta and two cells
// written cellGap apart.
func publishGameStream(t *testing.T, js jetstream.JetStream, gameID string, cellGap time.Duration) {
	t.Helper()
	ctx := context.Background()
	if err := natspkg.CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(config.GameMeta{GameID: gameID, Status: config.GameStatusFinished})
	if _, err := js.Publish(ctx, config.MetaSubject(gameID), meta); err != nil {
		t.Fatal(err)
	}
	cell := []byte(`{"o":true,"t":1}`)
	if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, 5, 1), cell); err != nil {
		t.Fatal(err)
	}
	time.Sleep(cellGap)
	if _, err := js.Publish(ctx, config.CoopCellSubject(gameID, 5, 2), cell); err != nil {
		t.Fatal(err)
	}
}

func testRecord(gameID string, mode config.GameMode, score int, agent bool) config.ArchiveRecord {
	now := time.Now()
	r := config.ArchiveRecord{
		GameID:      gameID,
		Mode:        mode,
		PlayerCount: 1,
		StartedAt:   now.Add(-time.Minute),
		FinishedAt:  now,
		WinningTeam: -1,
		Players:     []config.PlayerResult{{PlayerID: "p", Score: score, Agent: agent}},
	}
	if mode == config.ModeCooperative {
		r.TotalScore = score
	}
	return r
}

// archiveTestGame plays the archiver: the replay, the record, the deletion.
func archiveTestGame(t *testing.T, js jetstream.JetStream, kv jetstream.KeyValue, rec config.ArchiveRecord) {
	t.Helper()
	ctx := context.Background()
	publishGameStream(t, js, rec.GameID, 0)
	maybeArchiveReplay(ctx, js, kv, rec)
	data, _ := json.Marshal(rec)
	if _, err := js.Publish(ctx, config.ArchiveSubject, data); err != nil {
		t.Fatal(err)
	}
	if err := natspkg.DeleteGameStream(ctx, js, rec.GameID); err != nil {
		t.Fatal(err)
	}
}

func hasReplay(t *testing.T, js jetstream.JetStream, gameID string) bool {
	t.Helper()
	s, err := js.Stream(context.Background(), config.ReplayStream)
	if err == nil {
		_, _, err = natspkg.GetReplayMarkerOn(context.Background(), s, gameID)
	}
	if err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) && !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// Exactly the keep set has a replay: the top of every bucket and the most
// recent games.
func TestReplayKeepSetAndDisplacement(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	const topN, recentN = config.ReplayTopN, config.ReplayRecentN
	coop := func(i int) string { return fmt.Sprintf("coop-%02d", i) }

	// Scores rise with the finish order, so the first topN games end up
	// neither in the top nor recent.
	total := topN + recentN
	for i := 1; i <= total; i++ {
		rec := testRecord(coop(i), config.ModeCooperative, i*100, false)
		archiveTestGame(t, js, nil, rec)
		if !hasReplay(t, js, rec.GameID) {
			t.Fatalf("game %s should have a replay (it is the most recent)", rec.GameID)
		}
	}
	if hasReplay(t, js, coop(1)) || hasReplay(t, js, coop(topN)) {
		t.Fatal("games out of both the top N and the recent set must lose their replay")
	}
	if !hasReplay(t, js, coop(topN+1)) {
		t.Fatal("the oldest recent-only game must still have its replay")
	}
	if !hasReplay(t, js, coop(total)) {
		t.Fatal("the bucket's #1 must have its replay")
	}

	// Below the top, so kept for being recent, which ages another game
	// out.
	archiveTestGame(t, js, nil, testRecord("coop-low", config.ModeCooperative, 50, false))
	if !hasReplay(t, js, "coop-low") {
		t.Fatal("a low score must still get a replay while it is recent")
	}
	if hasReplay(t, js, coop(topN+1)) {
		t.Fatal("the game aged out of the recent set should have lost its replay")
	}
	if !hasReplay(t, js, coop(topN+2)) || !hasReplay(t, js, coop(total-topN+1)) {
		t.Fatal("games still recent or still top must keep their replays")
	}

	// Another bucket ages every coop game out of the recent ones: the top
	// survives. Its own games tie, so that its newest are its top.
	comp := func(i int) string { return fmt.Sprintf("comp-%02d", i) }
	for i := 1; i <= recentN; i++ {
		archiveTestGame(t, js, nil, testRecord(comp(i), config.ModeCompetitive, 10, false))
	}
	if hasReplay(t, js, "coop-low") || hasReplay(t, js, coop(total-topN)) {
		t.Fatal("coop games outside the top N must lose their replay once no longer recent")
	}
	if !hasReplay(t, js, coop(total-topN+1)) || !hasReplay(t, js, coop(total)) {
		t.Fatal("the coop top N must survive beyond the recent set")
	}
	if !hasReplay(t, js, comp(1)) || !hasReplay(t, js, comp(recentN)) {
		t.Fatal("every competitive game is still recent")
	}

	// A third bucket (with agents) ages the competitive games out.
	agent := func(i int) string { return fmt.Sprintf("agent-%02d", i) }
	for i := 1; i <= recentN; i++ {
		archiveTestGame(t, js, nil, testRecord(agent(i), config.ModeCooperative, 10, true))
	}
	if hasReplay(t, js, comp(1)) || hasReplay(t, js, comp(recentN-topN)) {
		t.Fatal("competitive games outside their top N must lose their replay once no longer recent")
	}
	if !hasReplay(t, js, comp(recentN-topN+1)) || !hasReplay(t, js, comp(recentN)) {
		t.Fatal("the competitive bucket's top N (its newest, on the tie-break) must survive")
	}
	if !hasReplay(t, js, agent(1)) || !hasReplay(t, js, coop(total)) {
		t.Fatal("agent games are recent; the coop top N is still top")
	}

	ids, err := natspkg.ListReplayGameIDs(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	if want := topN + topN + recentN; len(ids) != want {
		t.Fatalf("listed %d replays, want %d: %v", len(ids), want, ids)
	}
}

// A copy keeps the payloads and, in config.ReplayTsHeader, the timestamps,
// under subjects of its own; a purge removes all of it.
func TestReplayCopyPreservesContentAndTiming(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	const gameID = "timing-game"
	const gap = 500 * time.Millisecond

	publishGameStream(t, js, gameID, gap)
	origin, err := js.Stream(ctx, config.GameStream(gameID))
	if err != nil {
		t.Fatal(err)
	}
	originMsgs := origin.CachedInfo().State.Msgs

	rec := testRecord(gameID, config.ModeCooperative, 42, false)
	maybeArchiveReplay(ctx, js, nil, rec)
	if err := natspkg.DeleteGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}

	ch, cancel, err := natspkg.NewOrderedConsumer(ctx, js, natspkg.OrderedConsumerConfig{
		Stream:        config.ReplayStream,
		FilterSubject: config.ReplayFilter(gameID),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	var copies []jetstream.Msg
	var stamps []time.Time
	sawMarker := false
	for !sawMarker {
		select {
		case msg := <-ch:
			if msg.Subject() == config.ReplayMarkerSubject(gameID) {
				sawMarker = true
				continue
			}
			copies = append(copies, msg)
			ns, err := strconv.ParseInt(msg.Headers().Get(config.ReplayTsHeader), 10, 64)
			if err != nil {
				t.Fatalf("copy %s has no %s header: %v", msg.Subject(), config.ReplayTsHeader, err)
			}
			stamps = append(stamps, time.Unix(0, ns))
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out draining the replay (got %d msgs, marker %v)", len(copies), sawMarker)
		}
	}
	if uint64(len(copies)) != originMsgs {
		t.Errorf("replay holds %d copies, origin had %d msgs", len(copies), originMsgs)
	}
	if n := len(stamps); n >= 2 {
		if d := stamps[n-1].Sub(stamps[n-2]); d < gap-100*time.Millisecond {
			t.Errorf("preserved timestamps %v apart, want ≈%v", d, gap)
		}
	}
	wantLast := config.ReplayCopySubject(gameID, config.CoopCellSubject(gameID, 5, 2))
	if got := copies[len(copies)-1].Subject(); got != wantLast {
		t.Errorf("last copy subject = %s, want %s", got, wantLast)
	}

	if err := natspkg.PurgeReplay(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}
	if hasReplay(t, js, gameID) {
		t.Fatal("purging the game's prefix should remove its marker")
	}
	if ids, err := natspkg.ListReplayGameIDs(ctx, js); err != nil || len(ids) != 0 {
		t.Fatalf("after purge, listing = %v (err %v), want empty", ids, err)
	}
}

// A pinned replay is never purged; once unpinned, the next archive does it.
func TestPinnedReplaySurvivesDisplacement(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	kv, err := natspkg.EnsureLobbyKV(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	const topN, recentN = config.ReplayTopN, config.ReplayRecentN
	coop := func(i int) string { return fmt.Sprintf("coop-%02d", i) }

	archive := func(rec config.ArchiveRecord) {
		t.Helper()
		archiveTestGame(t, js, kv, rec)
	}
	archive(testRecord("pinned", config.ModeCooperative, 1, false))
	archive(testRecord("unpinned", config.ModeCooperative, 1, false))
	if err := natspkg.PinReplay(ctx, kv, "pinned", "alice"); err != nil {
		t.Fatal(err)
	}
	if pins, err := natspkg.ListPinnedReplays(ctx, kv); err != nil || !pins["pinned"] || len(pins) != 1 {
		t.Fatalf("pinned set = %v (err %v), want just the pinned game", pins, err)
	}

	// Enough games to push both out of the recent ones and the top.
	for i := 1; i <= topN+recentN; i++ {
		archive(testRecord(coop(i), config.ModeCooperative, i*100, false))
	}
	if !hasReplay(t, js, "pinned") {
		t.Fatal("a pinned replay must survive displacement")
	}
	if hasReplay(t, js, "unpinned") {
		t.Fatal("the unpinned game, out of both sets, must lose its replay")
	}

	if err := natspkg.UnpinReplay(ctx, kv, "pinned"); err != nil {
		t.Fatal(err)
	}
	if err := natspkg.UnpinReplay(ctx, kv, "pinned"); err != nil {
		t.Fatalf("unpinning twice must be a no-op, got %v", err)
	}
	if pins, err := natspkg.ListPinnedReplays(ctx, kv); err != nil || len(pins) != 0 {
		t.Fatalf("pinned set after unpin = %v (err %v), want empty", pins, err)
	}
	archive(testRecord("one-more", config.ModeCooperative, 5, false))
	if hasReplay(t, js, "pinned") {
		t.Fatal("once unpinned, an aged-out replay must be purged by the next archive")
	}
	if !hasReplay(t, js, coop(topN+recentN)) {
		t.Fatal("the bucket's #1 must have its replay")
	}
}
