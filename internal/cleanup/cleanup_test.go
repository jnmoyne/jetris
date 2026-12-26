package cleanup

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
)

// racedJS lets somebody write just before each of its publishes.
type racedJS struct {
	jetstream.JetStream
	before func()
}

func (r racedJS) Publish(ctx context.Context, subject string, payload []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	r.before()
	return r.JetStream.Publish(ctx, subject, payload, opts...)
}

// A game somebody starts while the cleanup is canceling it is left alone.
func TestCancelGameLosesTheRace(t *testing.T) {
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
	ctx := context.Background()
	kv, err := natspkg.EnsureLobbyKV(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	if err := natspkg.CreateGameStream(ctx, js, "g"); err != nil {
		t.Fatal(err)
	}
	if err := natspkg.PublishMeta(ctx, js, "g", []byte(`{"status":"created"}`), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, config.LobbyGameKey("g"), []byte("{}")); err != nil {
		t.Fatal(err)
	}

	cancelGame(ctx, racedJS{js, func() {
		if err := natspkg.PublishMeta(ctx, js, "g", []byte(`{"status":"starting"}`), 1); err != nil {
			t.Error(err)
		}
	}}, kv, "g")
	meta, _, err := natspkg.FetchGameMeta(ctx, js, "g")
	if err != nil || meta.Status != config.GameStatusStarting {
		t.Errorf("meta = %q, %v, want the game still starting", meta.Status, err)
	}
	if _, err := kv.Get(ctx, config.LobbyGameKey("g")); err != nil {
		t.Errorf("listing: %v", err)
	}

	cancelGame(ctx, js, kv, "g")
	if _, err := js.Stream(ctx, config.GameStream("g")); err == nil {
		t.Error("the stream of a canceled game must go")
	}
	if _, err := kv.Get(ctx, config.LobbyGameKey("g")); err == nil {
		t.Error("the listing of a canceled game must go")
	}
}
