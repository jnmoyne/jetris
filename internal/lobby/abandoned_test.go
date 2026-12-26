package lobby

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

// An unstarted invite game is abandoned some time after creation, a started
// one once its stream goes quiet, and one whose stream is gone at once.
func TestAbandonedRules(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	_, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2, InviteOnly: true})
	now := time.Now()
	if lb.isAbandoned(ctx, g, now) {
		t.Error("fresh created game flagged as abandoned")
	}
	if !lb.isAbandoned(ctx, g, now.Add(config.AbandonedUnstartedTimeout+time.Second)) {
		t.Error("created game older than the unstarted timeout not flagged")
	}

	// The meta published at creation is the stream's last activity.
	g.Status = config.GameStatusInProgress
	if lb.isAbandoned(ctx, g, now) {
		t.Error("started game with recent stream activity flagged as abandoned")
	}
	if !lb.isAbandoned(ctx, g, now.Add(config.AbandonedIdleTimeout+time.Second)) {
		t.Error("started game idle past the timeout not flagged")
	}

	if err := natspkg.DeleteGameStream(ctx, js, g.GameID); err != nil {
		t.Fatal(err)
	}
	if !lb.isAbandoned(ctx, g, now) {
		t.Error("started game with deleted stream not flagged")
	}

	data, _ := json.Marshal(g)
	if _, err := lb.kv.Put(ctx, config.LobbyGameKey(g.GameID), data); err != nil {
		t.Fatal(err)
	}
	waitListing(t, lb, g.GameID, "in progress", func(g GameListing) bool { return g.Status == config.GameStatusInProgress })
	lb.checkAbandoned(ctx)
	if !lb.AbandonedGames()[g.GameID] {
		t.Error("checker pass did not flag the abandoned game")
	}
}

// An open game is abandoned only after two weeks without a change to its
// listing or a move on its stream, or at once when that stream is gone.
func TestOpenGameAbandonedAfterTwoWeeks(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	_, g := createBoth(t, lb, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2})
	now := time.Now()
	week, twoWeeks := 7*24*time.Hour, config.AbandonedOpenTimeout+time.Second
	if lb.isAbandoned(ctx, g, now.Add(config.AbandonedUnstartedTimeout+time.Second)) {
		t.Error("open game flagged by the unstarted timeout")
	}
	if lb.isAbandoned(ctx, g, now.Add(week)) {
		t.Error("open game a week old flagged")
	}
	if !lb.isAbandoned(ctx, g, now.Add(twoWeeks)) {
		t.Error("open game untouched for two weeks not flagged")
	}
	lb.mu.Lock()
	lb.touched[g.GameID] = now.Add(week)
	lb.mu.Unlock()
	if lb.isAbandoned(ctx, g, now.Add(twoWeeks)) {
		t.Error("open game whose listing changed a week ago flagged")
	}
	if !lb.isAbandoned(ctx, g, now.Add(week+twoWeeks)) {
		t.Error("open game untouched for two weeks after its last change not flagged")
	}

	g.Status = config.GameStatusInProgress
	if lb.isAbandoned(ctx, g, now.Add(config.AbandonedIdleTimeout+time.Second)) {
		t.Error("started open game flagged by the idle timeout")
	}
	if lb.isAbandoned(ctx, g, now.Add(week)) {
		t.Error("started open game quiet for a week flagged")
	}
	if !lb.isAbandoned(ctx, g, now.Add(week+twoWeeks)) {
		t.Error("started open game quiet for two weeks not flagged")
	}
	if err := natspkg.DeleteGameStream(ctx, js, g.GameID); err != nil {
		t.Fatal(err)
	}
	if !lb.isAbandoned(ctx, g, now) {
		t.Error("started open game with a deleted stream not flagged")
	}
}

// DeleteGame removes the stream, the listing and the game's chat, but not the
// lobby's.
func TestDeleteGame(t *testing.T) {
	lb, js := setupLobby(t)
	ctx := context.Background()

	gameID := createGame(t, lb, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2})
	if err := lb.SendGameChat(ctx, gameID, "anyone there?", false); err != nil {
		t.Fatal(err)
	}
	if err := lb.SendChat(ctx, "lobby chat survives"); err != nil {
		t.Fatal(err)
	}
	if err := lb.DeleteGame(ctx, gameID); err != nil {
		t.Fatal(err)
	}

	if _, err := js.Stream(ctx, config.GameStream(gameID)); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("game stream still exists (err=%v)", err)
	}
	if _, err := lb.kv.Get(ctx, config.LobbyGameKey(gameID)); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("KV listing still exists (err=%v)", err)
	}
	chat, err := js.Stream(ctx, config.ChatStream)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chat.GetLastMsgForSubject(ctx, config.GameChatSubject(gameID)); err == nil {
		t.Error("game chat messages not purged")
	}
	if _, err := chat.GetLastMsgForSubject(ctx, config.LobbyChatSubject); err != nil {
		t.Errorf("lobby chat should have survived the purge: %v", err)
	}

	// A game whose stream is already gone must still be deletable.
	if err := lb.DeleteGame(ctx, gameID); err != nil {
		t.Errorf("re-delete of a torn-down game: %v", err)
	}
}
