package nats

import (
	"context"
	"encoding/json"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
)

// EnsureLobbyKV creates the lobby KV bucket, or returns the existing one.
// LimitMarkerTTL enables per-key TTLs, for presence alone: listings,
// invitations and pins stay until deleted. It also makes an expiry visible to
// watchers, as a delete marker.
func EnsureLobbyKV(ctx context.Context, js jetstream.JetStream) (jetstream.KeyValue, error) {
	return js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:         config.LobbyKVBucket,
		Storage:        jetstream.FileStorage,
		LimitMarkerTTL: config.PresenceTTL,
	})
}

// lobbyKVSubject is the subject nats.go stores a key of the bucket under.
func lobbyKVSubject(key string) string {
	return "$KV." + config.LobbyKVBucket + "." + key
}

// PutLobbyPresence writes a presence entry that expires config.PresenceTTL
// after its last write. It publishes to the key's subject because the KV
// client's Put cannot set a TTL.
func PutLobbyPresence(ctx context.Context, js jetstream.JetStream, key string, data []byte) error {
	_, err := js.Publish(ctx, lobbyKVSubject(key), data, jetstream.WithMsgTTL(config.PresenceTTL))
	return err
}

// A pinned replay (config.LobbyPinKey) is never purged when better games come
// along (config.ReplayKeepSet).

func PinReplay(ctx context.Context, kv jetstream.KeyValue, gameID, playerName string) error {
	data, _ := json.Marshal(config.ReplayPin{GameID: gameID, PinnedBy: playerName, PinnedAt: time.Now()})
	_, err := kv.Put(ctx, config.LobbyPinKey(gameID), data)
	return err
}

// UnpinReplay is a no-op for a game that is not pinned.
func UnpinReplay(ctx context.Context, kv jetstream.KeyValue, gameID string) error {
	return kv.Delete(ctx, config.LobbyPinKey(gameID))
}

// ListPinnedReplays returns the IDs of the pinned games, from the bucket
// itself so that an archiver does not depend on a client's lobby state.
func ListPinnedReplays(ctx context.Context, kv jetstream.KeyValue) (map[string]bool, error) {
	lister, err := kv.ListKeysFiltered(ctx, config.LobbyPinPrefix+">")
	if err != nil {
		return nil, err
	}
	defer func() { _ = lister.Stop() }()
	pinned := make(map[string]bool)
	for key := range lister.Keys() {
		if id := config.GameIDFromPinKey(key); id != "" {
			pinned[id] = true
		}
	}
	return pinned, nil
}
