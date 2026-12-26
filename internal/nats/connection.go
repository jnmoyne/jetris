package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/natscontext"

	"jetris/internal/config"
)

// dialTimeout keeps a black-holed address from hanging the login screen.
const dialTimeout = 5 * time.Second

// linkOptions tune nats.go for a game over a flaky link, where every move
// waits behind a stalled publish: notice a dead socket within seconds, and
// reconnect quickly and forever.
func linkOptions() []nats.Option {
	return []nats.Option{
		nats.ReconnectWait(500 * time.Millisecond),
		nats.ReconnectJitter(100*time.Millisecond, 500*time.Millisecond),
		nats.MaxReconnects(-1),
		nats.PingInterval(5 * time.Second),
		nats.MaxPingsOutstanding(3),
	}
}

// Connect connects by a named NATS context, or the selected one if the name
// is empty. opts win over the app's own.
func Connect(contextName string, opts ...nats.Option) (*nats.Conn, jetstream.JetStream, error) {
	nc, settings, err := natscontext.Connect(contextName, append(linkOptions(), opts...)...)
	if err != nil {
		return nil, nil, err
	}
	return withJetStream(nc, settings.JSDomain)
}

// ConnectURL connects to a URL, with a user and password unless the user is
// empty. opts win over the app's own.
func ConnectURL(url, user, password string, opts ...nats.Option) (*nats.Conn, jetstream.JetStream, error) {
	opts = append(linkOptions(), opts...)
	if user != "" {
		opts = append(opts, nats.UserInfo(user, password))
	}
	url, transport := transportOptions(url)
	nc, err := nats.Connect(url, append(opts, transport...)...)
	if err != nil {
		return nil, nil, err
	}
	return withJetStream(nc, "")
}

// withJetStream closes nc if it fails.
func withJetStream(nc *nats.Conn, domain string) (*nats.Conn, jetstream.JetStream, error) {
	var js jetstream.JetStream
	var err error
	if domain != "" {
		js, err = jetstream.NewWithDomain(nc, domain)
	} else {
		js, err = jetstream.New(nc)
	}
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	return nc, js, nil
}

// dial connects per cfg: NATSURL wins over NATSContext, for which
// contextOpts are.
func dial(cfg config.Config, contextOpts ...nats.Option) (*nats.Conn, jetstream.JetStream, error) {
	if cfg.NATSURL != "" {
		return ConnectURL(cfg.NATSURL, cfg.NATSUser, cfg.NATSPassword, nats.Timeout(dialTimeout))
	}
	return Connect(cfg.NATSContext, contextOpts...)
}

// Bootstrap connects per cfg and provisions the shared streams and the lobby
// KV bucket. On an error the connection is closed.
func Bootstrap(ctx context.Context, cfg config.Config) (*nats.Conn, jetstream.JetStream, jetstream.KeyValue, error) {
	nc, js, err := dial(cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	kv, err := provision(ctx, js)
	if err != nil {
		nc.Close()
		return nil, nil, nil, err
	}
	return nc, js, kv, nil
}

func provision(ctx context.Context, js jetstream.JetStream) (jetstream.KeyValue, error) {
	for _, s := range []struct {
		name   string
		ensure func(context.Context, jetstream.JetStream) error
	}{
		{"lobby chat", EnsureChatStream},
		{"archive", EnsureArchiveStream},
		{"replay", EnsureReplayStream},
		{"server log", EnsureLogStream},
	} {
		if err := s.ensure(ctx, js); err != nil {
			return nil, fmt.Errorf("ensure %s stream: %w", s.name, err)
		}
	}
	kv, err := EnsureLobbyKV(ctx, js)
	if err != nil {
		return nil, fmt.Errorf("ensure lobby KV: %w", err)
	}
	return kv, nil
}

// CheckResult is what CheckConnection found.
type CheckResult struct {
	ServerURL string // the server reached, of the several a URL or context may name
	ServerID  string // tells an embedded server from a stranger on the same port
	RTT       time.Duration
	Players   int  // humans in the lobby
	Agents    int  // agents in it
	Lobby     bool // false = nobody has ever played there
}

// CheckConnection sizes up a server for the login screen's server browser. It
// provisions nothing.
func CheckConnection(cfg config.Config) (CheckResult, error) {
	nc, js, err := dial(cfg, nats.Timeout(dialTimeout))
	if err != nil {
		return CheckResult{}, err
	}
	defer nc.Close()
	rtt, err := CoreNATSPing(nc, dialTimeout)
	if err != nil {
		return CheckResult{}, err
	}
	res := CheckResult{ServerURL: nc.ConnectedUrl(), ServerID: nc.ConnectedServerId(), RTT: rtt}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	res.Players, res.Agents, res.Lobby, err = LobbyPlayerCounts(ctx, js)
	if err != nil {
		return res, fmt.Errorf("lobby: %w", err)
	}
	return res, nil
}

// LobbyPlayerCounts counts the players present in the server's lobby, in one
// round trip. found is false, without an error, where nobody has ever played.
func LobbyPlayerCounts(ctx context.Context, js jetstream.JetStream) (players, agents int, found bool, err error) {
	kv, err := js.KeyValue(ctx, config.LobbyKVBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	w, err := kv.WatchAll(ctx, jetstream.IgnoreDeletes())
	if err != nil {
		return 0, 0, true, err
	}
	defer func() { _ = w.Stop() }()
	for {
		select {
		case <-ctx.Done():
			return players, agents, true, ctx.Err()
		case entry, ok := <-w.Updates():
			if !ok || entry == nil { // nil marks the end of the current values
				return players, agents, true, nil
			}
			if !strings.HasPrefix(entry.Key(), config.LobbyPlayerKey("")) {
				continue
			}
			var p struct {
				Agent bool `json:"agent"`
			}
			if json.Unmarshal(entry.Value(), &p) == nil && p.Agent {
				agents++
			} else {
				players++
			}
		}
	}
}

// CoreNATSPing times a message published to an inbox and delivered back, the
// path a move takes, where (*nats.Conn).RTT times a protocol PING.
func CoreNATSPing(nc *nats.Conn, timeout time.Duration) (time.Duration, error) {
	inbox := nats.NewInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		return 0, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	// Get the SUB out of the way before starting the clock.
	if err := nc.FlushTimeout(timeout); err != nil {
		return 0, err
	}
	start := time.Now()
	if err := nc.Publish(inbox, nil); err != nil {
		return 0, err
	}
	if _, err := sub.NextMsg(timeout); err != nil {
		return 0, fmt.Errorf("core NATS ping: %w", err)
	}
	return time.Since(start), nil
}
