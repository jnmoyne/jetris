package nats

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/jetstreamext"

	"jetris/internal/config"
)

// CreateGameStream creates a game's stream, failing with
// jetstream.ErrStreamNameAlreadyInUse if one of that name has another config:
// a game named by its creator can collide with another. It does not claim the
// name, as it succeeds for an identical config; publishing the first meta
// does.
func CreateGameStream(ctx context.Context, js jetstream.JetStream, gameID string) error {
	_, err := js.CreateStream(ctx, gameStreamConfig(gameID))
	return err
}

func gameStreamConfig(gameID string) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:               config.GameStream(gameID),
		Subjects:           []string{config.GameSubjectFilter(gameID)},
		AllowAtomicPublish: true,
		// For GetLastMsgForSubject. Fresh with a single replica; with
		// more, a follower lagging behind would cost CAS retries.
		AllowDirect: true,
		// The full history is kept, so that a lagging viewer never
		// misses a cell's vacate and a late spectator can replay the
		// game. It lasts until the game is archived.
		Storage:   jetstream.MemoryStorage,
		Retention: jetstream.LimitsPolicy,
	}
}

// EnsureChatStream creates the stream of the lobby's chat and every game's.
func EnsureChatStream(ctx context.Context, js jetstream.JetStream) error {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:     config.ChatStream,
		Subjects: []string{config.ChatSubjectFilter},
		MaxAge:   config.ChatMaxAge,
		Storage:  jetstream.FileStorage,
	})
	return err
}

func EnsureArchiveStream(ctx context.Context, js jetstream.JetStream) error {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:     config.ArchiveStream,
		Subjects: []string{config.ArchiveSubject},
		Storage:  jetstream.FileStorage,
	})
	return err
}

func SealGameStream(ctx context.Context, js jetstream.JetStream, gameID string) error {
	s, err := js.Stream(ctx, config.GameStream(gameID))
	if err != nil {
		return err
	}
	cfg := s.CachedInfo().Config
	cfg.Sealed = true
	_, err = js.UpdateStream(ctx, cfg)
	return err
}

func DeleteGameStream(ctx context.Context, js jetstream.JetStream, gameID string) error {
	return js.DeleteStream(ctx, config.GameStream(gameID))
}

// PurgeGameChat removes a game's messages from the shared chat stream.
func PurgeGameChat(ctx context.Context, js jetstream.JetStream, gameID string) error {
	s, err := js.Stream(ctx, config.ChatStream)
	if err != nil {
		return err
	}
	return s.Purge(ctx, jetstream.WithPurgeSubject(config.GameChatSubject(gameID)))
}

// PurgeRosterEntry removes a player who left before the start from the
// roster, or engines would show their board.
func PurgeRosterEntry(ctx context.Context, js jetstream.JetStream, gameID, playerID string) error {
	s, err := js.Stream(ctx, config.GameStream(gameID))
	if err != nil {
		return err
	}
	return s.Purge(ctx, jetstream.WithPurgeSubject(config.RosterSubject(gameID, playerID)))
}

func ListGameStreams(ctx context.Context, js jetstream.JetStream) ([]string, error) {
	sl := js.StreamNames(ctx, jetstream.WithStreamListSubject("jetris.game.>"))
	var names []string
	for name := range sl.Name() {
		names = append(names, name)
	}
	return names, sl.Err()
}

// The replay archive: the best and latest finished games are copied, message
// by message, from their memory stream to one shared file stream, under
// subjects of their own (config.ReplayCopySubject). The marker published last
// makes a replay complete and listed.

// AllowDirect is for the marker lookups.
func EnsureReplayStream(ctx context.Context, js jetstream.JetStream) error {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:        config.ReplayStream,
		Subjects:    []string{config.ReplaySubjectFilter},
		Storage:     jetstream.FileStorage,
		AllowDirect: true,
	})
	return err
}

// replayCopyChunk is how many publishes may be in flight during a copy:
// enough for a remote server, and below the async-pending limit.
const replayCopyChunk = 512

// CopyGameToReplayStream copies a finished game's stream to the replay
// stream: all of it, or nothing on an error. The original timestamp and batch
// ID travel in the replay's own headers; the original headers are dropped, or
// the server would check their expectations against the replay stream.
func CopyGameToReplayStream(ctx context.Context, js jetstream.JetStream, gameID string) error {
	if err := EnsureReplayStream(ctx, js); err != nil {
		return err
	}
	origin, err := js.Stream(ctx, config.GameStream(gameID))
	if err != nil {
		return err
	}
	lastSeq := origin.CachedInfo().State.LastSeq

	fail := func(err error) error {
		_ = PurgeReplay(ctx, js, gameID)
		return err
	}

	ch, cancel, err := NewOrderedConsumer(ctx, js, OrderedConsumerConfig{
		Stream:        config.GameStream(gameID),
		FilterSubject: config.GameSubjectFilter(gameID),
	})
	if err != nil {
		return err
	}
	defer cancel()

	copyCtx, copyCancel := context.WithTimeout(ctx, time.Minute)
	defer copyCancel()

	var pending []jetstream.PubAckFuture
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		select {
		case <-js.PublishAsyncComplete():
		case <-copyCtx.Done():
			return copyCtx.Err()
		}
		for _, f := range pending {
			select {
			case err := <-f.Err():
				return err
			default:
			}
		}
		pending = pending[:0]
		return nil
	}

	var copied uint64
	for done := false; !done; {
		select {
		case <-copyCtx.Done():
			return fail(copyCtx.Err())
		case msg, ok := <-ch:
			if !ok {
				return fail(context.Canceled)
			}
			md, err := msg.Metadata()
			if err != nil {
				continue
			}
			done = md.Sequence.Stream >= lastSeq
			subject := config.ReplayCopySubject(gameID, msg.Subject())
			if subject == "" {
				continue
			}
			header := nats.Header{
				config.ReplayTsHeader: []string{strconv.FormatInt(md.Timestamp.UnixNano(), 10)},
			}
			if id := msg.Headers().Get(jetstreamext.BatchIDHeader); id != "" {
				header.Set(config.ReplayBatchHeader, id)
			}
			f, err := js.PublishMsgAsync(&nats.Msg{
				Subject: subject,
				Data:    msg.Data(),
				Header:  header,
			})
			if err != nil {
				return fail(err)
			}
			copied++
			if pending = append(pending, f); len(pending) >= replayCopyChunk {
				if err := flush(); err != nil {
					return fail(err)
				}
			}
		}
	}
	if err := flush(); err != nil {
		return fail(err)
	}

	// The marker goes last, once every copy is confirmed.
	marker, _ := json.Marshal(struct {
		GameID string `json:"game_id"`
		Msgs   uint64 `json:"msgs"`
	}{gameID, copied})
	if _, err := js.Publish(ctx, config.ReplayMarkerSubject(gameID), marker); err != nil {
		return fail(err)
	}
	return nil
}

// PurgeReplay removes a game's replay, marker included.
func PurgeReplay(ctx context.Context, js jetstream.JetStream, gameID string) error {
	s, err := js.Stream(ctx, config.ReplayStream)
	if err != nil {
		return err
	}
	return s.Purge(ctx, jetstream.WithPurgeSubject(config.ReplayFilter(gameID)))
}

// GetReplayMarkerOn returns the sequence of a replay's marker and how many
// messages precede it. s is the replay stream.
func GetReplayMarkerOn(ctx context.Context, s jetstream.Stream, gameID string) (seq, msgs uint64, err error) {
	msg, err := s.GetLastMsgForSubject(ctx, config.ReplayMarkerSubject(gameID))
	if err != nil {
		return 0, 0, err
	}
	var m struct {
		Msgs uint64 `json:"msgs"`
	}
	_ = json.Unmarshal(msg.Data, &m)
	return msg.Sequence, m.Msgs, nil
}

// ReplayBoardHeightOn returns the height of a replay's boards, that of the
// lowest row ever written. s is the replay stream.
func ReplayBoardHeightOn(ctx context.Context, s jetstream.Stream, gameID string) (int, error) {
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(config.ReplayFilter(gameID)))
	if err != nil {
		return 0, err
	}
	height := 0
	for subject, n := range info.State.Subjects {
		if n == 0 || !strings.Contains(subject, ".playfield.cell.") {
			continue
		}
		if row, _ := ParseCellFromSubject(subject); row >= height {
			height = row + 1
		}
	}
	return height, nil
}

// ListReplayGameIDs returns the games with a complete replay.
func ListReplayGameIDs(ctx context.Context, js jetstream.JetStream) ([]string, error) {
	s, err := js.Stream(ctx, config.ReplayStream)
	if err != nil {
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			return nil, nil
		}
		return nil, err
	}
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(config.ReplayMarkerFilter))
	if err != nil {
		return nil, err
	}
	var ids []string
	for subject := range info.State.Subjects {
		if id := config.GameIDFromReplayMarker(subject); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// EnsureLogStream creates the server log stream. Its duplicate window stores
// a departure that several lobbies log under one message ID once.
func EnsureLogStream(ctx context.Context, js jetstream.JetStream) error {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       config.LogStream,
		Subjects:   []string{config.LogSubjectFilter},
		Storage:    jetstream.FileStorage,
		Replicas:   1,
		MaxAge:     config.LogMaxAge,
		Duplicates: config.LogDuplicateWindow,
	})
	return err
}
