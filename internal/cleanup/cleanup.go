// Package cleanup deals at login with the games a crash or a disconnect left
// behind.
package cleanup

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
)

// creationGracePeriod exempts new games: creating one takes several writes,
// and a game for agents has no player until one finds it.
const creationGracePeriod = time.Minute

// Run performs the cleanup. lb must have loaded its state.
func Run(ctx context.Context, js jetstream.JetStream, kv jetstream.KeyValue, lb *lobby.Lobby) error {
	streamNames, err := natspkg.ListGameStreams(ctx, js)
	if err != nil {
		return err
	}
	games, players := lb.Games(), lb.Players()
	for _, streamName := range streamNames {
		gameID := strings.TrimPrefix(streamName, config.GameStream(""))
		listing, listed := games[gameID]
		if !listed {
			cleanUnlisted(ctx, js, kv, streamName, gameID)
			continue
		}
		if time.Since(listing.CreatedAt) < creationGracePeriod {
			continue
		}
		// The players of an open game come and go, so their absence means
		// nothing until it is abandoned.
		if !listing.InviteOnly && !lb.IsAbandoned(ctx, listing) {
			continue
		}
		deserted := !slices.ContainsFunc(listing.Players, func(p lobby.PlayerSummary) bool {
			_, present := players[p.PlayerID]
			return present
		})
		switch listing.Status {
		case config.GameStatusFinished: // its archiver never got to the end
			archiveGame(ctx, js, kv, gameID)
		case config.GameStatusCreated, config.GameStatusStarting:
			if deserted {
				cancelGame(ctx, js, kv, gameID)
			}
		case config.GameStatusInProgress:
			if deserted {
				finishAbandonedGame(ctx, js, gameID)
			}
		}
	}
	return nil
}

// cleanUnlisted deletes the stream of a game missing from the lobby, or lists
// the game again if it is being played.
func cleanUnlisted(ctx context.Context, js jetstream.JetStream, kv jetstream.KeyValue, streamName, gameID string) {
	meta, _, err := natspkg.FetchGameMeta(ctx, js, gameID)
	if err != nil {
		if s, err := js.Stream(ctx, streamName); err == nil && time.Since(s.CachedInfo().Created) < creationGracePeriod {
			return
		}
		log.Printf("cleanup: deleting orphaned stream %s (no meta)", streamName)
		_ = natspkg.DeleteGameStream(ctx, js, gameID)
		return
	}
	if time.Since(meta.CreatedAt) < creationGracePeriod {
		return
	}
	if meta.Status == config.GameStatusInProgress || meta.Status == config.GameStatusStarting {
		log.Printf("cleanup: skipping stream %s (status %s, no KV entry — re-creating KV entry)", streamName, meta.Status)
		putListing(ctx, kv, lobby.GameListing{
			GameID:      gameID,
			Mode:        meta.Mode,
			Status:      meta.Status,
			PlayerCount: meta.PlayerCount,
			CreatedAt:   meta.CreatedAt,
		})
		return
	}
	log.Printf("cleanup: deleting orphaned stream %s (status %s)", streamName, meta.Status)
	_ = natspkg.DeleteGameStream(ctx, js, gameID)
}

func putListing(ctx context.Context, kv jetstream.KeyValue, g lobby.GameListing) {
	data, _ := json.Marshal(g)
	_, _ = kv.Put(ctx, config.LobbyGameKey(g.GameID), data)
}

// changeMeta rewrites the game's meta, unless somebody else does meanwhile.
func changeMeta(ctx context.Context, js jetstream.JetStream, gameID string, change func(*config.GameMeta)) error {
	meta, metaSeq, err := natspkg.FetchGameMeta(ctx, js, gameID)
	if err != nil {
		return err
	}
	change(&meta)
	data, _ := json.Marshal(meta)
	return natspkg.PublishMeta(ctx, js, gameID, data, metaSeq)
}

func archiveGame(ctx context.Context, js jetstream.JetStream, kv jetstream.KeyValue, gameID string) {
	if changeMeta(ctx, js, gameID, func(m *config.GameMeta) { m.Status = config.GameStatusArchived }) != nil {
		return
	}
	_ = natspkg.SealGameStream(ctx, js, gameID)
	putListing(ctx, kv, lobby.GameListing{GameID: gameID, Status: config.GameStatusArchived})
}

func cancelGame(ctx context.Context, js jetstream.JetStream, kv jetstream.KeyValue, gameID string) {
	if changeMeta(ctx, js, gameID, func(m *config.GameMeta) { m.Status = config.GameStatusCancelled }) != nil {
		return
	}
	_ = natspkg.DeleteGameStream(ctx, js, gameID)
	_ = kv.Delete(ctx, config.LobbyGameKey(gameID))
}

func finishAbandonedGame(ctx context.Context, js jetstream.JetStream, gameID string) {
	_ = changeMeta(ctx, js, gameID, func(m *config.GameMeta) {
		m.Status = config.GameStatusFinished
		m.Abandoned = true
		m.FinishedAt = time.Now()
	})
}
