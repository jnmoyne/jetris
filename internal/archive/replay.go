package archive

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	natspkg "jetris/internal/nats"
)

// maybeArchiveReplay purges the replays that rec's game, just finished,
// pushes out of the keep set (config.ReplayKeepSet) and copies its own, best
// effort. The caller has won the archive race and published rec.
//
// The records and the pins (none with a nil kv) are read off the server, so
// as not to depend on a client's lobby state. The lobby watches for the
// marker that ends the copy, so everything else must be done by then.
func maybeArchiveReplay(ctx context.Context, js jetstream.JetStream, kv jetstream.KeyValue, rec config.ArchiveRecord) {
	all, err := fetchArchiveRecords(ctx, js)
	if err != nil {
		log.Printf("replay %s: skipping, can't read archive records: %v", rec.GameID, err)
		return
	}
	all = slices.DeleteFunc(all, func(r config.ArchiveRecord) bool { return r.GameID == rec.GameID })
	all = append(all, rec)

	var pinned map[string]bool
	if kv != nil {
		if pinned, err = natspkg.ListPinnedReplays(ctx, kv); err != nil {
			// Any of them may be pinned, and a purge is for good.
			log.Printf("replay %s: can't read the pinned replays, purging nothing: %v", rec.GameID, err)
			if ids, err := natspkg.ListReplayGameIDs(ctx, js); err == nil {
				pinned = make(map[string]bool, len(ids))
				for _, id := range ids {
					pinned[id] = true
				}
			}
		}
	}
	keep := config.ReplayKeepSet(all, pinned)
	if !keep[rec.GameID] {
		return
	}

	// A replay whose record is not there yet is another archiver's business.
	known := make(map[string]bool, len(all))
	for _, r := range all {
		known[r.GameID] = true
	}
	ids, err := natspkg.ListReplayGameIDs(ctx, js)
	if err != nil {
		log.Printf("replay %s: displacement check: %v", rec.GameID, err)
	}
	for _, id := range ids {
		if known[id] && !keep[id] {
			log.Printf("replay %s: no longer in the keep set (top %d per bucket, last %d games, or pinned), purging its replay", id, config.ReplayTopN, config.ReplayRecentN)
			_ = natspkg.PurgeReplay(ctx, js, id)
		}
	}

	if err := natspkg.CopyGameToReplayStream(ctx, js, rec.GameID); err != nil {
		log.Printf("replay %s: %v", rec.GameID, err)
		return
	}
	why := "recent"
	switch {
	case pinned[rec.GameID]:
		why = "pinned"
	case config.ReplayTopRanked(all)[rec.GameID]:
		why = "bucket top"
	}
	log.Printf("replay %s: archived (%s, %s)", rec.GameID, rec.Mode, why)
}

// fetchArchiveRecords returns the records on the archive stream, or those it
// could read in 10 s.
func fetchArchiveRecords(ctx context.Context, js jetstream.JetStream) ([]config.ArchiveRecord, error) {
	s, err := js.Stream(ctx, config.ArchiveStream)
	if err != nil {
		return nil, err
	}
	lastSeq := s.CachedInfo().State.LastSeq
	if lastSeq == 0 {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ch, _, err := natspkg.NewOrderedConsumer(ctx, js, natspkg.OrderedConsumerConfig{
		Stream:        config.ArchiveStream,
		FilterSubject: config.ArchiveSubject,
	})
	if err != nil {
		return nil, err
	}
	var out []config.ArchiveRecord
	for msg := range ch {
		var rec config.ArchiveRecord
		if json.Unmarshal(msg.Data(), &rec) == nil && rec.GameID != "" {
			rec.Normalize()
			out = append(out, rec)
		}
		if md, err := msg.Metadata(); err == nil && md.Sequence.Stream >= lastSeq {
			break
		}
	}
	return out, nil
}
