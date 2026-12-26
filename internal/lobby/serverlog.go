package lobby

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

// logCap bounds the server log entries kept, and replayed at start.
const logCap = 500

// LogEntries returns a snapshot of the server log's tail, oldest first.
func (l *Lobby) LogEntries() []config.LogEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.logEntries)
}

// journal appends an entry to the server log, best effort. msgID, if given,
// deduplicates it. Of an agent's entries only a game's start is kept.
func (l *Lobby) journal(ctx context.Context, e config.LogEntry, msgID string) {
	if e.Agent && e.Kind != config.LogKindGameStarted {
		return
	}
	e.Time = time.Now()
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	var opts []jetstream.PublishOpt
	if msgID != "" {
		opts = append(opts, jetstream.WithMsgID(msgID))
	}
	if _, err := l.js.Publish(ctx, config.LogSubject(e.Kind), data, opts...); err != nil {
		log.Printf("server log %s: %v", e.Kind, err)
	}
}

// selfEntry is a log entry about this player.
func (l *Lobby) selfEntry(kind string) config.LogEntry {
	return config.LogEntry{Kind: kind, PlayerID: l.playerID, Name: l.name, Agent: l.isAgent}
}

// runLogConsumer follows the server log from logCap entries before its end.
// It creates the stream if need be.
func (l *Lobby) runLogConsumer(ctx context.Context) {
	if err := natspkg.EnsureLogStream(ctx, l.js); err != nil {
		log.Printf("server log stream: %v", err)
		return
	}
	var startSeq uint64
	if s, err := l.js.Stream(ctx, config.LogStream); err == nil {
		if last := s.CachedInfo().State.LastSeq; last > logCap {
			startSeq = last - logCap + 1
		}
	}
	l.consume(ctx, "server log", natspkg.OrderedConsumerConfig{
		Stream:        config.LogStream,
		FilterSubject: config.LogSubjectFilter,
		StartSeq:      startSeq,
	}, func(msg jetstream.Msg) {
		var e config.LogEntry
		if err := json.Unmarshal(msg.Data(), &e); err != nil {
			return
		}
		if md, err := msg.Metadata(); err == nil {
			e.Seq = md.Sequence.Stream
		}
		l.mu.Lock()
		l.logEntries = appendCapped(l.logEntries, e, logCap)
		l.mu.Unlock()
		l.emitUpdate(LobbyUpdateLog)
	})
}

// runConnWatch tells the chat when the connection drops and returns. A return
// also republishes presence, which may have expired meanwhile, and is
// journaled.
func (l *Lobby) runConnWatch(ctx context.Context) {
	conn := l.js.Conn()
	if conn == nil {
		return
	}
	ch := conn.StatusChanged(nats.CONNECTED, nats.RECONNECTING, nats.DISCONNECTED, nats.CLOSED)
	lost := false
	for {
		select {
		case <-ctx.Done():
			return
		case st, ok := <-ch:
			if !ok {
				return
			}
			switch st {
			case nats.RECONNECTING, nats.DISCONNECTED:
				if lost {
					continue
				}
				lost = true
				l.systemChat("Connection to the lobby lost — reconnecting…")
			case nats.CONNECTED:
				if !lost {
					continue // the initial connection
				}
				lost = false
				l.systemChat("You are back in the lobby as " + l.name)
				pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				l.publishPresence(pctx)
				l.journal(pctx, l.selfEntry(config.LogKindReconnected), "")
				cancel()
			case nats.CLOSED:
				return
			}
		}
	}
}
