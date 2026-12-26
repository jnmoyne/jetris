package archive

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
)

// The record goes out right away, with the rival's results drained from their
// game over; the replay follows, and the stream and listing outlive the
// finish by streamDeleteGrace.
func TestArchiveAndCleanupRecordFirstThenGrace(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	kv, err := natspkg.EnsureLobbyKV(ctx, js)
	if err != nil {
		t.Fatal(err)
	}

	const gameID = "archive-flow"
	if err := natspkg.CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	meta, _ := json.Marshal(config.GameMeta{GameID: gameID, Mode: config.ModeCompetitive, PlayerCount: 2,
		Status: config.GameStatusFinished, StartedAt: now.Add(-time.Minute), FinishedAt: now})
	if _, err := js.Publish(ctx, config.MetaSubject(gameID), meta); err != nil {
		t.Fatal(err)
	}
	ev, _ := json.Marshal(engine.GameEvent{Kind: engine.EventGameOver, PlayerID: "rival", Score: 321, Level: 3, PieceCount: 42, TotalScore: 321, TotalLines: 21})
	if _, err := js.Publish(ctx, config.EventKindSubject(gameID, string(engine.EventGameOver), "rival"), ev); err != nil {
		t.Fatal(err)
	}
	cell := []byte(`{"o":true,"t":1}`)
	if _, err := js.Publish(ctx, config.CompetitiveCellSubject(gameID, "rival", config.VisibleRowStart+5, 1), cell); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, config.LobbyGameKey(gameID), []byte(`{"game_id":"archive-flow"}`)); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(js, gameID, "me", "rival", config.ModeCompetitive, engine.ModePlayer, 0, 0, 0)

	recordAt := make(chan time.Time, 1)
	var record config.ArchiveRecord
	sub, err := js.Conn().Subscribe(config.ArchiveSubject, func(m *nats.Msg) {
		_ = json.Unmarshal(m.Data, &record)
		select {
		case recordAt <- time.Now():
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		ArchiveAndCleanup(ctx, js, kv, eng, nil, []lobby.PlayerSummary{{PlayerID: "me"}, {PlayerID: "rival"}})
		close(done)
	}()

	var at time.Time
	select {
	case at = <-recordAt:
	case <-time.After(4 * time.Second):
		t.Fatal("no archive record within 4s of the finish")
	}
	if d := at.Sub(start); d > 2*time.Second {
		t.Errorf("record took %v — it must not wait for the grace period", d)
	}
	// The verdict is not checked: this engine never started, so it saw
	// nothing.
	scores := map[string]config.PlayerResult{}
	for _, p := range record.Players {
		scores[p.PlayerID] = p
	}
	if r := scores["rival"]; r.Score != 321 || r.Level != 3 || r.PieceCount != 42 {
		t.Errorf("rival result = %+v, want the drained game_over (321/3/42)", r)
	}
	if _, ok := scores["me"]; !ok {
		t.Error("the archiver itself must be in the record")
	}
	// The rival played until their game over, the archiver until the
	// finish.
	if record.Version != config.ArchiveRecordVersion || !record.HasStats() {
		t.Errorf("record version = %d, want %d with stats", record.Version, config.ArchiveRecordVersion)
	}
	for _, id := range []string{"rival", "me"} {
		st := scores[id].Stats
		if st == nil {
			t.Errorf("%s carries no stats", id)
			continue
		}
		if played := st.Played(); played < 55*time.Second || played > 70*time.Second {
			t.Errorf("%s played %v, want about the minute the game ran", id, played)
		}
		if st.Singles != 0 || st.Quads != 0 || st.Attack != 0 {
			t.Errorf("%s tally = %+v, want no clears (none were folded)", id, st)
		}
	}
	if len(record.Boards) != 2 {
		t.Errorf("record has %d boards, want 2 (one per competitive player)", len(record.Boards))
	}
	// The board height is recorded; settings the meta never had are not.
	if record.BoardRows != config.StandardHeight || record.BoardHeight() != config.StandardHeight {
		t.Errorf("record board_rows = %d, want %d", record.BoardRows, config.StandardHeight)
	}
	if record.ExtraRows != 0 || record.LineGoal != 0 || record.Scoring != config.ScoringShared {
		t.Errorf("record carries settings the meta never had: %+v", record)
	}
	if _, err := js.Stream(ctx, config.GameStream(gameID)); err != nil {
		t.Errorf("game stream already gone when the record was published: %v", err)
	}
	if _, err := kv.Get(ctx, config.LobbyGameKey(gameID)); err != nil {
		t.Errorf("lobby listing already gone when the record was published: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for !hasReplay(t, js, gameID) {
		if time.Now().After(deadline) {
			t.Fatal("replay marker never appeared")
		}
		time.Sleep(50 * time.Millisecond)
	}

	select {
	case <-done:
	case <-time.After(streamDeleteGrace + 5*time.Second):
		t.Fatal("ArchiveAndCleanup never returned")
	}
	if d := time.Since(start); d < streamDeleteGrace {
		t.Errorf("cleanup finished after %v, before the %v grace", d, streamDeleteGrace)
	}
	if _, err := js.Stream(ctx, config.GameStream(gameID)); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("game stream should be deleted after the grace, got %v", err)
	}
	if _, err := kv.Get(ctx, config.LobbyGameKey(gameID)); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("lobby listing should be deleted after the grace, got %v", err)
	}
}

// A board scored per seat archives a winner and each seat's own totals, and
// no shared total.
func TestArchiveIndividualWinner(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	kv, err := natspkg.EnsureLobbyKV(ctx, js)
	if err != nil {
		t.Fatal(err)
	}

	const gameID = "archive-individual"
	if err := natspkg.CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	meta := config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2, Scoring: config.ScoringIndividual, Rules: config.GameRules{Ghost: true}}.
		Normalized().Meta(gameID, "me", 7, now.Add(-time.Minute))
	meta.Status, meta.StartedAt = config.GameStatusInProgress, now.Add(-time.Minute)
	metaData, _ := json.Marshal(meta)
	if _, err := js.Publish(ctx, config.MetaSubject(gameID), metaData); err != nil {
		t.Fatal(err)
	}
	clear, _ := json.Marshal(engine.GameEvent{Kind: engine.EventLineClear, PlayerID: "rival", Score: 500, LinesCleared: 2, TotalScore: 500, TotalLines: 2})
	if _, err := js.Publish(ctx, config.EventKindSubject(gameID, string(engine.EventLineClear), "rival"), clear); err != nil {
		t.Fatal(err)
	}
	over, _ := json.Marshal(engine.GameEvent{Kind: engine.EventGameOver, PlayerID: "rival", Score: 500, Level: 0, PieceCount: 9, TotalScore: 500, TotalLines: 2})
	if _, err := js.Publish(ctx, config.EventKindSubject(gameID, string(engine.EventGameOver), "rival"), over); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, config.LobbyGameKey(gameID), []byte(`{"game_id":"archive-individual"}`)); err != nil {
		t.Fatal(err)
	}

	// This engine sees the rival's events and decides the game from them.
	eng := engine.New(js, gameID, "me", "", config.ModeCooperative, engine.ModePlayer, 0, 0, 0)
	if err := eng.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, decided := eng.Winners(); decided {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the engine never decided the game from the rival's game over")
		}
		time.Sleep(20 * time.Millisecond)
	}

	var record config.ArchiveRecord
	got := make(chan struct{}, 1)
	sub, err := js.Conn().Subscribe(config.ArchiveSubject, func(m *nats.Msg) {
		_ = json.Unmarshal(m.Data, &record)
		select {
		case got <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	meta.Status, meta.FinishedAt = config.GameStatusFinished, now
	metaData, _ = json.Marshal(meta)
	if _, err := js.Publish(ctx, config.MetaSubject(gameID), metaData); err != nil {
		t.Fatal(err)
	}
	go ArchiveAndCleanup(ctx, js, kv, eng, nil, []lobby.PlayerSummary{{PlayerID: "me"}, {PlayerID: "rival"}})
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no archive record within 5s")
	}

	if record.Scoring != config.ScoringIndividual || !record.IndividualScoring() || record.TotalScore != 0 {
		t.Errorf("record scoring = %q, total %d; want individual and no shared total", record.Scoring, record.TotalScore)
	}
	results := map[string]config.PlayerResult{}
	for _, p := range record.Players {
		results[p.PlayerID] = p
	}
	if r := results["rival"]; !r.Winner || r.Score != 500 || r.Lines != 2 {
		t.Errorf("rival = %+v, want the winner with 500 points and 2 lines", r)
	}
	if r := results["me"]; r.Winner || r.Score != 0 {
		t.Errorf("me = %+v, want beaten at 0", r)
	}
	if record.HeadlineScore() != 500 {
		t.Errorf("headline = %d, want the best seat's 500", record.HeadlineScore())
	}
}
