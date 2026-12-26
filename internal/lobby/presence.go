package lobby

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

type PresenceStatus int

const (
	StatusInLobby PresenceStatus = iota
	StatusInGame
	StatusSpectating
)

// PlayerPresence is the KV value of a player's presence.
type PlayerPresence struct {
	PlayerID string         `json:"player_id"`
	Name     string         `json:"name"`
	Status   PresenceStatus `json:"status"`
	GameID   string         `json:"game_id,omitempty"`
	Agent    bool           `json:"agent,omitempty"`
	LastSeen time.Time      `json:"last_seen"`
}

func (l *Lobby) runHeartbeat(ctx context.Context) {
	ticker := time.NewTicker(config.PresenceHeartbeat)
	defer ticker.Stop()

	for {
		l.publishPresence(ctx)
		select {
		case <-ctx.Done():
			// Best effort for a stop without Leave; the TTL covers the rest.
			delCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = l.removePresence(delCtx)
			return
		case <-ticker.C:
		}
	}
}

// Leave removes this player's presence at once rather than at its TTL. Call it
// before closing the connection.
func (l *Lobby) Leave(ctx context.Context) {
	if l.kv == nil {
		return
	}
	if err := l.removePresence(ctx); err != nil {
		log.Printf("delete presence on leave: %v", err)
	}
}

// removePresence journals the departure, once, and deletes the presence key.
// presenceMu keeps a publish in flight from landing after the delete.
func (l *Lobby) removePresence(ctx context.Context) error {
	l.presenceMu.Lock()
	defer l.presenceMu.Unlock()
	if !l.departed {
		l.departed = true
		l.journal(ctx, l.selfEntry(config.LogKindDisconnected), "")
	}
	return l.kv.Delete(ctx, config.LobbyPlayerKey(l.playerID))
}

// IsNameInUse reports whether a player of that name is present, ignoring case
// and surrounding spaces. Presence expires by TTL, so existing is being alive.
func IsNameInUse(ctx context.Context, kv jetstream.KeyValue, name string) (bool, error) {
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return false, nil
	}
	keys, err := kv.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return false, nil
		}
		return false, err
	}
	for _, key := range keys {
		if !strings.HasPrefix(key, "players.") {
			continue
		}
		entry, err := kv.Get(ctx, key)
		if err != nil {
			continue
		}
		var p PlayerPresence
		if err := json.Unmarshal(entry.Value(), &p); err != nil {
			continue
		}
		if strings.ToLower(strings.TrimSpace(p.Name)) == target {
			return true, nil
		}
	}
	return false, nil
}

func (l *Lobby) publishPresence(ctx context.Context) {
	// Held from the state read through the publish, so a heartbeat cannot
	// land a status it read before a join after the join's own.
	l.presenceMu.Lock()
	defer l.presenceMu.Unlock()

	l.mu.RLock()
	presence := PlayerPresence{
		PlayerID: l.playerID,
		Name:     l.name,
		Status:   l.status,
		GameID:   l.currentGameID,
		Agent:    l.isAgent,
		LastSeen: time.Now(),
	}
	l.mu.RUnlock()

	data, err := json.Marshal(presence)
	if err != nil {
		log.Printf("marshal presence: %v", err)
		return
	}
	// With a per-key TTL: the entry expires if the heartbeats stop.
	if err := natspkg.PutLobbyPresence(ctx, l.js, config.LobbyPlayerKey(l.playerID), data); err != nil {
		log.Printf("publish presence: %v", err)
	}
}
