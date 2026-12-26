package lobby

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
)

// setupServer starts a server provisioned as Bootstrap leaves one: the
// lobby's consumers never come up on a stream missing at Start.
func setupServer(t *testing.T) (string, jetstream.JetStream, jetstream.KeyValue) {
	t.Helper()
	url, _ := testutil.StartServer(t)
	js := connect(t, url)
	ctx := context.Background()
	for _, ensure := range []func(context.Context, jetstream.JetStream) error{
		natspkg.EnsureChatStream, natspkg.EnsureArchiveStream, natspkg.EnsureReplayStream,
	} {
		if err := ensure(ctx, js); err != nil {
			t.Fatal(err)
		}
	}
	kv, err := natspkg.EnsureLobbyKV(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	return url, js, kv
}

func connect(t *testing.T, url string) jetstream.JetStream {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}

func startLobby(t *testing.T, lb *Lobby) *Lobby {
	t.Helper()
	ctx := context.Background()
	if err := lb.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lb.Stop)
	if err := lb.WaitForInitialLoad(ctx); err != nil {
		t.Fatal(err)
	}
	return lb
}

func setupLobby(t *testing.T) (*Lobby, jetstream.JetStream) {
	t.Helper()
	_, js, kv := setupServer(t)
	return startLobby(t, New(js, kv, "player-1", "Alice")), js
}

// setupLobbies starts one server and n lobbies on it (player-A, player-B, …),
// each on its own connection.
func setupLobbies(t *testing.T, n int) []*Lobby {
	t.Helper()
	url, _, _ := setupServer(t)
	lobbies := make([]*Lobby, n)
	for i := range lobbies {
		js := connect(t, url)
		kv, err := js.KeyValue(context.Background(), config.LobbyKVBucket)
		if err != nil {
			t.Fatal(err)
		}
		name := string(rune('A' + i))
		lobbies[i] = startLobby(t, New(js, kv, "player-"+name, name))
	}
	return lobbies
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitListing polls one lobby's view of a game listing until pred holds.
func waitListing(t *testing.T, lb *Lobby, gameID, what string, pred func(GameListing) bool) GameListing {
	t.Helper()
	var g GameListing
	waitFor(t, "game "+gameID+": "+what, func() bool {
		var ok bool
		g, ok = lb.Games()[gameID]
		return ok && pred(g)
	})
	return g
}

func createGame(t *testing.T, lb *Lobby, spec config.GameSpec) string {
	t.Helper()
	gameID, err := lb.CreateGame(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return gameID
}

func joinGame(t *testing.T, lb *Lobby, gameID string, team int) JoinResult {
	t.Helper()
	res, err := lb.JoinGame(context.Background(), gameID, team)
	if err != nil {
		t.Fatalf("%s joining: %v", lb.name, err)
	}
	return res
}

func fetchMeta(t *testing.T, lb *Lobby, gameID string) config.GameMeta {
	t.Helper()
	meta, _, err := natspkg.FetchGameMeta(context.Background(), lb.js, gameID)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

// finishGame stamps the game's meta finished, as the engine does.
func finishGame(t *testing.T, lb *Lobby, gameID string) {
	t.Helper()
	ctx := context.Background()
	meta, seq, err := natspkg.FetchGameMeta(ctx, lb.js, gameID)
	if err != nil {
		t.Fatal(err)
	}
	meta.Status = config.GameStatusFinished
	data, _ := json.Marshal(meta)
	if err := natspkg.PublishMeta(ctx, lb.js, gameID, data, seq); err != nil {
		t.Fatal(err)
	}
}

// createBoth creates a game and returns both its records: the meta and the
// listing.
func createBoth(t *testing.T, lb *Lobby, spec config.GameSpec) (config.GameMeta, GameListing) {
	t.Helper()
	id := createGame(t, lb, spec)
	g := waitListing(t, lb, id, "the listing", func(GameListing) bool { return true })
	return fetchMeta(t, lb, id), g
}

func TestLobbyCreateGame(t *testing.T) {
	lb, _ := setupLobby(t)
	if _, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2}); g.Status != config.GameStatusCreated {
		t.Errorf("expected status created, got %s", g.Status)
	}
}

type putlessKV struct{ jetstream.KeyValue }

func (putlessKV) Put(context.Context, string, []byte) (uint64, error) {
	return 0, errors.New("put refused")
}

// A game with no listing can be neither seen nor joined, so it was not
// created.
func TestLobbyCreateGameListingFails(t *testing.T) {
	_, js, kv := setupServer(t)
	lb := New(js, putlessKV{kv}, "player-1", "Alice")
	if id, err := lb.CreateGame(context.Background(), config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2}); err == nil {
		t.Fatalf("CreateGame = %q, want the listing's error", id)
	}
}

// Lobby and game chat share one stream; a message's game ID comes from its
// subject.
func TestGameChatScoping(t *testing.T) {
	lb, _ := setupLobby(t)
	ctx := context.Background()

	if err := lb.SendGameChat(ctx, "game-42", "gg", true); err != nil {
		t.Fatal(err)
	}
	if err := lb.SendChat(ctx, "hi lobby"); err != nil {
		t.Fatal(err)
	}
	got := map[string]ChatMessage{}
	waitFor(t, "both messages", func() bool {
		for _, m := range lb.ChatLog() {
			got[m.Text] = m
		}
		return got["gg"].Text != "" && got["hi lobby"].Text != ""
	})
	if m := got["gg"]; m.GameID != "game-42" || !m.Spectator {
		t.Errorf("game message = %+v", m)
	}
	if m := got["hi lobby"]; m.GameID != "" || m.Spectator {
		t.Errorf("lobby message = %+v", m)
	}
}

func TestLobbyPresence(t *testing.T) {
	lb, _ := setupLobby(t)
	waitFor(t, "our own presence", func() bool { return lb.Players()["player-1"].Name == "Alice" })
}

// The piece split reaches both records, and only where a playfield has
// seatmates to split between.
func TestLobbyCreateGameSplitPieces(t *testing.T) {
	lb, _ := setupLobby(t)
	for _, tc := range []struct {
		name string
		spec config.GameSpec
		want bool
	}{
		{"2v2", config.GameSpec{Mode: config.ModeTeams, PlayerCount: 4, TeamCount: 2, TeamSize: 2}, true},
		{"co-op crew", config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2}, true},
		{"team of one", config.GameSpec{Mode: config.ModeTeams, PlayerCount: 2, TeamCount: 2, TeamSize: 1}, false},
		{"solo co-op", config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1}, false},
		{"competitive", config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 3}, false},
	} {
		tc.spec.SplitPieces = true
		meta, g := createBoth(t, lb, tc.spec)
		if meta.SplitPieces != tc.want || meta.SplitsPieces() != tc.want {
			t.Errorf("%s: meta split_pieces = %v (splits: %v), want %v", tc.name, meta.SplitPieces, meta.SplitsPieces(), tc.want)
		}
		if g.SplitPieces != tc.want || g.SplitsPieces() != tc.want {
			t.Errorf("%s: listing split_pieces = %v (splits: %v), want %v", tc.name, g.SplitPieces, g.SplitsPieces(), tc.want)
		}
	}
}

// The garbage-holes rule reaches both records, clamped to
// 0..MaxGarbageHoles; random holes at no holes are stored off.
func TestLobbyCreateGameGarbageHoles(t *testing.T) {
	lb, _ := setupLobby(t)
	for _, tc := range []struct {
		holes      int
		random     bool
		wantHoles  int
		wantRandom bool
	}{
		{2, false, 2, false},
		{3, true, 3, true},
		{0, true, 0, false},
		{-1, false, 0, false},
		{9, false, config.MaxGarbageHoles, false},
	} {
		meta, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, Rules: config.GameRules{GarbageHoles: tc.holes, RandomGarbageHoles: tc.random}})
		if meta.GarbageHoles != tc.wantHoles || meta.RandomGarbageHoles != tc.wantRandom {
			t.Errorf("holes %d random %v: meta has %d, %v", tc.holes, tc.random, meta.GarbageHoles, meta.RandomGarbageHoles)
		}
		if g.GarbageHoles != tc.wantHoles || g.RandomGarbageHoles != tc.wantRandom {
			t.Errorf("holes %d random %v: listing has %d, %v", tc.holes, tc.random, g.GarbageHoles, g.RandomGarbageHoles)
		}
	}
}

func TestLobbyCreateGameGuidelineGarbage(t *testing.T) {
	lb, _ := setupLobby(t)
	for _, on := range []bool{false, true} {
		meta, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeTeams, PlayerCount: 2, TeamCount: 2, TeamSize: 1, Rules: config.GameRules{GuidelineGarbage: on}})
		if meta.GuidelineGarbage != on || g.GuidelineGarbage != on {
			t.Errorf("guideline garbage %v: meta %v, listing %v", on, meta.GuidelineGarbage, g.GuidelineGarbage)
		}
	}
}

// The Modern preset reads back as the preset from either record, clamped for
// a cooperative game, which stores no garbage rules.
func TestLobbyCreateGameHoldAndModernPreset(t *testing.T) {
	lb, _ := setupLobby(t)

	meta, _ := createBoth(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, Rules: config.GameRules{NextCount: 1, Ghost: true}})
	if meta.Hold {
		t.Error("hold should be off unless asked for")
	}
	if meta.Rules().IsModern(config.ModeCompetitive, meta.SurvivalTier()) {
		t.Error("next 1 / no hold is not the Modern preset")
	}

	meta, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeTeams, PlayerCount: 2, TeamCount: 2, TeamSize: 1, Rules: config.ModernRules()})
	if !meta.Hold || meta.NextCount != config.MaxNextCount || meta.NoGhost || meta.GarbageHoles != 1 || meta.RandomGarbageHoles || !meta.GuidelineGarbage {
		t.Errorf("Modern preset meta = %+v", meta.Rules())
	}
	if !meta.Rules().IsModern(config.ModeTeams, meta.SurvivalTier()) {
		t.Error("the preset's meta should read back as the Modern preset")
	}
	if !g.Hold {
		t.Error("hold should be mirrored on the listing")
	}
	if !g.Rules().IsModern(config.ModeTeams, g.Survival) {
		t.Errorf("the preset's listing %+v should read back as the Modern preset", g.Rules())
	}

	meta, _ = createBoth(t, lb, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2, Rules: config.ModernRules()})
	if meta.GarbageHoles != 0 || meta.GuidelineGarbage || !meta.Hold {
		t.Errorf("cooperative Modern meta = %+v, want no garbage rules, hold on", meta.Rules())
	}
	if !meta.Rules().IsModern(config.ModeCooperative, meta.SurvivalTier()) {
		t.Error("a cooperative preset game should still read as the Modern preset")
	}
}

// The bag reaches both records; an unknown kind is stored as the 7-bag, so no
// peer reads a randomizer it cannot deal.
func TestLobbyCreateGameBag(t *testing.T) {
	lb, _ := setupLobby(t)
	for _, tc := range []struct{ bag, want config.Bag }{
		{config.BagDouble, config.BagDouble},
		{config.BagNone, config.BagNone},
		{"triple", config.BagSingle},
	} {
		meta, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, Rules: config.GameRules{NextCount: 1, Ghost: true, Bag: tc.bag}})
		if meta.Bag != tc.want || meta.Rules().Bag != tc.want {
			t.Errorf("bag %q: meta has %q, want %q", tc.bag, meta.Bag, tc.want)
		}
		if g.Bag != tc.want || g.Rules().Bag != tc.want || g.Rules().IsModern(g.Mode, g.Survival) {
			t.Errorf("bag %q: listing has %q (modern: %v), want %q and not the preset", tc.bag, g.Bag, g.Rules().IsModern(g.Mode, g.Survival), tc.want)
		}
	}
}

func TestLobbyCreateGameShowHeadroom(t *testing.T) {
	lb, _ := setupLobby(t)
	for _, show := range []bool{true, false} {
		meta, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 1, Rules: config.GameRules{ShowHeadroom: show}})
		if meta.ShowHeadroom != show || meta.Rules().ShowHeadroom != show {
			t.Errorf("meta show_headroom = %v, want %v", meta.ShowHeadroom, show)
		}
		if g.ShowHeadroom != show || g.Rules().ShowHeadroom != show {
			t.Errorf("listing show_headroom = %v, want %v", g.ShowHeadroom, show)
		}
	}
}

// The shape settings reach both records, and the defaults are left off the
// wire.
func TestLobbyCreateGameSpecRoundTrip(t *testing.T) {
	lb, _ := setupLobby(t)

	meta, g := createBoth(t, lb, config.GameSpec{
		Mode: config.ModeCooperative, PlayerCount: 3, ExtraColumns: 5, ExtraRows: 4, LineGoal: 40,
		Scoring: config.ScoringIndividual, SplitPieces: true, MaxAgents: 1, AgentsPauseAlone: true,
		Rules: config.GameRules{NextCount: 2, Ghost: true, Hold: true},
	})
	if meta.ExtraRows != 4 || meta.LineGoal != 40 || !meta.IndividualScoring() || !meta.SplitsPieces() {
		t.Errorf("meta lost a setting: extra_rows=%d line_goal=%d scoring=%q split=%v", meta.ExtraRows, meta.LineGoal, meta.Scoring, meta.SplitPieces)
	}
	if got, want := meta.BoardHeight(), config.SharedBoardHeight(3, 4); got != want {
		t.Errorf("meta BoardHeight() = %d, want %d", got, want)
	}
	if g.ExtraRows != 4 || g.LineGoal != 40 || !g.IndividualScoring() || !g.SplitsPieces() || g.MaxAgents != 1 || !g.AgentsPauseAlone || !g.Dynamic() {
		t.Errorf("listing lost a setting: %+v", g)
	}
	if got, want := g.BoardHeight(), config.SharedBoardHeight(3, 4); got != want {
		t.Errorf("listing BoardHeight() = %d, want %d", got, want)
	}
	if got, want := g.BoardWidth(), config.SharedBoardWidth(3, 5); got != want {
		t.Errorf("listing BoardWidth() = %d, want %d", got, want)
	}
	if g.Playfields() != 1 || g.SeatsPerPlayfield() != 3 {
		t.Errorf("listing shape = %d playfields × %d seats, want 1 × 3", g.Playfields(), g.SeatsPerPlayfield())
	}

	meta, _ = createBoth(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, ExtraRows: 5, Scoring: config.ScoringIndividual})
	if meta.ExtraRows != 0 || meta.LineGoal != 0 || meta.Scoring != config.ScoringShared || meta.IndividualScoring() {
		t.Errorf("a competitive game recorded shared-board settings: %+v", meta)
	}
	raw, _ := json.Marshal(meta)
	for _, field := range []string{"extra_rows", "line_goal", "scoring", "survival"} {
		if strings.Contains(string(raw), `"`+field+`"`) {
			t.Errorf("the default %s is written out: %s", field, raw)
		}
	}
}

// A survival game drops its line goal and has at least one hole; a board each
// records no rising floor.
func TestLobbyCreateSurvivalGame(t *testing.T) {
	lb, _ := setupLobby(t)
	meta, g := createBoth(t, lb, config.GameSpec{
		Mode: config.ModeCooperative, PlayerCount: 2, Survival: config.SurvivalHard, LineGoal: 40,
		Rules: config.ModernRules(),
	})
	if meta.SurvivalTier() != config.SurvivalHard || meta.LineGoal != 0 || meta.GarbageHoles != 1 || meta.GuidelineGarbage {
		t.Errorf("meta of a survival game: survival=%q line_goal=%d holes=%d attacks=%v", meta.Survival, meta.LineGoal, meta.GarbageHoles, meta.GuidelineGarbage)
	}
	if g.Survival != config.SurvivalHard || g.LineGoal != 0 || g.GarbageHoles != 1 || !g.Rules().IsModern(g.Mode, g.Survival) {
		t.Errorf("listing of a survival game: %+v", g)
	}
	meta, _ = createBoth(t, lb, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, Survival: config.SurvivalEasy})
	if meta.Survival != config.SurvivalNone {
		t.Errorf("a board each recorded a rising floor: %+v", meta)
	}
}

// Repeated seats mean a listing from before the field: read by roster
// position.
func TestNormalizedSeatsLegacy(t *testing.T) {
	legacy := GameListing{Players: []PlayerSummary{{PlayerID: "a"}, {PlayerID: "b"}, {PlayerID: "c"}}}
	for i, p := range legacy.NormalizedSeats() {
		if p.Seat != i {
			t.Errorf("legacy seat %d = %d", i, p.Seat)
		}
	}
	if legacy.Players[1].Seat != 0 {
		t.Error("NormalizedSeats must not mutate the listing")
	}
	seated := GameListing{Players: []PlayerSummary{{PlayerID: "a", Seat: 2}, {PlayerID: "b", Seat: 0}}}
	got := seated.NormalizedSeats()
	if got[0].Seat != 2 || got[1].Seat != 0 {
		t.Errorf("recorded seats rewritten: %+v", got)
	}
	if solo := (GameListing{Players: []PlayerSummary{{PlayerID: "a", Seat: 3}}}).NormalizedSeats(); solo[0].Seat != 3 {
		t.Errorf("a lone recorded seat rewritten: %+v", solo)
	}
}
