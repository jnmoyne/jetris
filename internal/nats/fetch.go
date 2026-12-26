package nats

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/jetstreamext"

	"jetris/internal/config"
)

// PlayfieldCellMsg is the last message of one playfield subject. Row and Col
// are -1 for the board's registers.
type PlayfieldCellMsg struct {
	Row     int
	Col     int
	Subject string
	Payload []byte
	Seq     uint64
}

// fetchChunkSize is how many subjects one multi-last direct get asks for; the
// server refuses to return more than 1024 messages.
const fetchChunkSize = 512

// FetchPlayfieldState returns the last message of each of the subjects that
// has one, all as of the same point in the game's stream.
func FetchPlayfieldState(
	ctx context.Context,
	js jetstream.JetStream,
	gameID string,
	subjects []string,
) ([]PlayfieldCellMsg, error) {
	var opts []jetstreamext.GetLastForOpt
	if len(subjects) > fetchChunkSize {
		stream, err := js.Stream(ctx, config.GameStream(gameID))
		if err != nil {
			return nil, err
		}
		opts = append(opts, jetstreamext.GetLastMsgsUpToSeq(stream.CachedInfo().State.LastSeq))
	}

	var result []PlayfieldCellMsg
	for chunk := range slices.Chunk(subjects, fetchChunkSize) {
		msgs, err := jetstreamext.GetLastMsgsFor(ctx, js, config.GameStream(gameID), chunk, opts...)
		if errors.Is(err, jetstreamext.ErrNoMessages) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for msg, err := range msgs {
			if errors.Is(err, jetstreamext.ErrNoMessages) {
				continue
			}
			if err != nil {
				return nil, err
			}
			row, col := ParseCellFromSubject(msg.Subject)
			result = append(result, PlayfieldCellMsg{
				Row:     row,
				Col:     col,
				Subject: msg.Subject,
				Payload: msg.Data,
				Seq:     msg.Sequence,
			})
		}
	}
	return result, nil
}

// FetchGameMeta returns the game's meta and the sequence of its message.
func FetchGameMeta(
	ctx context.Context,
	js jetstream.JetStream,
	gameID string,
) (config.GameMeta, uint64, error) {
	meta, metaSeq, _, err := FetchGameMetaAndLastSeq(ctx, js, gameID)
	return meta, metaSeq, err
}

// FetchGameMetaAndLastSeq is FetchGameMeta with the stream's last sequence
// just before the fetch.
func FetchGameMetaAndLastSeq(
	ctx context.Context,
	js jetstream.JetStream,
	gameID string,
) (meta config.GameMeta, metaSeq, lastSeq uint64, err error) {
	stream, err := js.Stream(ctx, config.GameStream(gameID))
	if err != nil {
		return config.GameMeta{}, 0, 0, err
	}
	msg, err := stream.GetLastMsgForSubject(ctx, config.MetaSubject(gameID))
	if err != nil {
		return config.GameMeta{}, 0, 0, err
	}
	if err := json.Unmarshal(msg.Data, &meta); err != nil {
		return config.GameMeta{}, 0, 0, err
	}
	return meta, msg.Sequence, stream.CachedInfo().State.LastSeq, nil
}

// ParseCellFromSubject returns the position in a cell subject, its last two
// tokens, or (-1, -1) if they are not numbers.
func ParseCellFromSubject(subject string) (row, col int) {
	if parts := strings.Split(subject, "."); len(parts) >= 2 {
		row, rowErr := strconv.Atoi(parts[len(parts)-2])
		col, colErr := strconv.Atoi(parts[len(parts)-1])
		if rowErr == nil && colErr == nil {
			return row, col
		}
	}
	return -1, -1
}
