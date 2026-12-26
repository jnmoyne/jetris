package main

// The replay archive (guide §5 step 6): before a finished game's stream is
// deleted, it is copied into the shared JETRIS_REPLAY stream as
// jetris.replay.<gameID>.<original tail>, each message with its ORIGINAL
// timestamp in the Jetris-Ts header (nanoseconds). A
// jetris.replay.<gameID>.done marker comes last, and makes the replay complete.
// Kept are the top replayTopN of each (mode, with/without agents) bucket, the
// replayRecentN latest finishes, and the pinned games.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	replayTopN          = 10
	replayRecentN       = 25
	replayStream        = "JETRIS_REPLAY"
	replaySubjectPrefix = "jetris.replay."
	replayTsHeader      = "Jetris-Ts"
	replayPinPrefix     = "pins." // lobby KV keys of the pinned replays
	replayCopyChunk     = 512     // async publishes in flight during a copy
)

func replayFilter(gameID string) string        { return replaySubjectPrefix + gameID + ".>" }
func replayMarkerSubject(gameID string) string { return replaySubjectPrefix + gameID + ".done" }

func (a *Agent) ensureReplayStream(ctx context.Context) error {
	_, err := a.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:        replayStream,
		Subjects:    []string{replaySubjectPrefix + ">"},
		Storage:     jetstream.FileStorage,
		AllowDirect: true,
	})
	return err
}

type replayRecord struct {
	GameID     string    `json:"game_id"`
	Mode       int       `json:"mode"`
	TotalScore int       `json:"total_score"`
	TeamScores []int     `json:"team_scores"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Players    []struct {
		Score int  `json:"score"`
		Agent bool `json:"agent"`
	} `json:"players"`
}

// headlineScore mirrors the GUI's ranking score: the shared total for
// cooperative, else the best team's or the best player's.
func (r replayRecord) headlineScore() int {
	switch r.Mode {
	case modeCooperative:
		return r.TotalScore
	case modeTeams:
		if len(r.TeamScores) > 0 {
			return max(slices.Max(r.TeamScores), 0)
		}
	}
	best := 0
	for _, p := range r.Players {
		best = max(best, p.Score)
	}
	return best
}

func (r replayRecord) hasAgents() bool {
	for _, p := range r.Players {
		if p.Agent {
			return true
		}
	}
	return false
}

func (r replayRecord) duration() time.Duration {
	if r.StartedAt.IsZero() || r.FinishedAt.IsZero() {
		return 0
	}
	return max(r.FinishedAt.Sub(r.StartedAt), 0)
}

// byScore and byRecency are the GUI's orders: every archiver must keep the same
// games.
func (r replayRecord) byScore(o replayRecord) int {
	return cmp.Or(cmp.Compare(o.headlineScore(), r.headlineScore()), cmp.Compare(r.duration(), o.duration()), r.byRecency(o))
}

func (r replayRecord) byRecency(o replayRecord) int {
	return cmp.Or(o.FinishedAt.Compare(r.FinishedAt), cmp.Compare(r.GameID, o.GameID))
}

type replayBucket struct {
	mode   int
	agents bool
}

// replayKeepSet is the retention policy over the archive records (one per game
// ID) and the pinned games. top is the kept games that rank.
func replayKeepSet(recs []replayRecord, pinned map[string]bool) (keep, top map[string]bool) {
	buckets := make(map[replayBucket][]replayRecord)
	for _, r := range recs {
		k := replayBucket{r.Mode, r.hasAgents()}
		buckets[k] = append(buckets[k], r)
	}
	top = make(map[string]bool)
	for _, b := range buckets {
		slices.SortStableFunc(b, replayRecord.byScore)
		for _, r := range b[:min(len(b), replayTopN)] {
			top[r.GameID] = true
		}
	}
	keep = maps.Clone(top)
	maps.Copy(keep, pinned)
	recent := slices.SortedStableFunc(slices.Values(recs), replayRecord.byRecency)
	for _, r := range recent[:min(len(recent), replayRecentN)] {
		keep[r.GameID] = true
	}
	return keep, top
}

// listPinnedReplays reads the pinned games, the lobby KV's `pins.<gameID>` keys
// (guide §5 step 6).
func (a *Agent) listPinnedReplays(ctx context.Context) (map[string]bool, error) {
	pinned := make(map[string]bool)
	lister, err := a.kv.ListKeysFiltered(ctx, replayPinPrefix+">")
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return pinned, nil
		}
		return nil, err
	}
	defer func() { _ = lister.Stop() }()
	for key := range lister.Keys() {
		pinned[strings.TrimPrefix(key, replayPinPrefix)] = true
	}
	return pinned, nil
}

// maybeArchiveReplay applies the retention policy for the record this agent
// JUST published. The displaced replays are purged FIRST and the new marker
// published LAST: the lobby lists again on it. Best effort.
func (a *Agent) maybeArchiveReplay(ctx context.Context, recJSON []byte) {
	var rec replayRecord
	if err := json.Unmarshal(recJSON, &rec); err != nil || rec.GameID == "" {
		return
	}
	prior, err := a.fetchArchiveRecords(ctx)
	if err != nil {
		log.Printf("replay %s: can't read archive records: %v", rec.GameID, err)
		return
	}
	known := make(map[string]bool, len(prior)+1)
	all := make([]replayRecord, 0, len(prior)+1)
	for _, r := range prior {
		if r.GameID != rec.GameID && !known[r.GameID] {
			known[r.GameID] = true
			all = append(all, r)
		}
	}
	known[rec.GameID] = true
	all = append(all, rec)
	// An unreadable pin bucket keeps every listed replay: a purge cannot be
	// undone.
	pinned, err := a.listPinnedReplays(ctx)
	if err != nil {
		log.Printf("replay %s: can't read the pinned replays, purging nothing: %v", rec.GameID, err)
		if ids, err := a.listReplayGameIDs(ctx); err == nil {
			pinned = make(map[string]bool, len(ids))
			for _, id := range ids {
				pinned[id] = true
			}
		}
	}
	keep, top := replayKeepSet(all, pinned)
	if !keep[rec.GameID] {
		return
	}

	// Only a replay whose record we can see may be displaced.
	if ids, err := a.listReplayGameIDs(ctx); err != nil {
		log.Printf("replay %s: displacement check: %v", rec.GameID, err)
	} else {
		for _, id := range ids {
			if known[id] && !keep[id] {
				log.Printf("replay %s: out of the keep set (top %d per bucket, last %d games, or pinned), purging its replay", id, replayTopN, replayRecentN)
				_ = a.purgeReplay(ctx, id)
			}
		}
	}

	if err := a.copyGameToReplayStream(ctx, rec.GameID); err != nil {
		log.Printf("replay %s: %v", rec.GameID, err)
		_ = a.purgeReplay(ctx, rec.GameID)
		return
	}
	why := "recent"
	switch {
	case pinned[rec.GameID]:
		why = "pinned"
	case top[rec.GameID]:
		why = "bucket top"
	}
	log.Printf("replay %s: archived (%s)", rec.GameID, why)
}

// copyGameToReplayStream republishes every game-stream message, without the
// original headers: their CAS expectations are the game stream's.
func (a *Agent) copyGameToReplayStream(ctx context.Context, gameID string) error {
	if err := a.ensureReplayStream(ctx); err != nil {
		return err
	}
	s, err := a.js.Stream(ctx, gameStreamName(gameID))
	if err != nil {
		return err
	}
	lastSeq := s.CachedInfo().State.LastSeq
	if lastSeq == 0 {
		return fmt.Errorf("empty game stream")
	}
	cons, err := s.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{})
	if err != nil {
		return err
	}
	iter, err := cons.Messages()
	if err != nil {
		return err
	}
	copyCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	context.AfterFunc(copyCtx, iter.Stop)

	prefix := "jetris.game." + gameID + "."
	var pending []jetstream.PubAckFuture
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		select {
		case <-a.js.PublishAsyncComplete():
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
		msg, err := iter.Next()
		if err != nil {
			return err
		}
		md, err := msg.Metadata()
		if err != nil {
			continue
		}
		done = md.Sequence.Stream >= lastSeq
		tail, ok := strings.CutPrefix(msg.Subject(), prefix)
		if !ok || tail == "" {
			continue
		}
		f, err := a.js.PublishMsgAsync(&nats.Msg{
			Subject: replaySubjectPrefix + gameID + "." + tail,
			Data:    msg.Data(),
			Header:  nats.Header{replayTsHeader: []string{strconv.FormatInt(md.Timestamp.UnixNano(), 10)}},
		})
		if err != nil {
			return err
		}
		copied++
		if pending = append(pending, f); len(pending) >= replayCopyChunk {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	marker, _ := json.Marshal(map[string]any{"game_id": gameID, "msgs": copied})
	_, err = a.js.Publish(ctx, replayMarkerSubject(gameID), marker)
	return err
}

func (a *Agent) purgeReplay(ctx context.Context, gameID string) error {
	s, err := a.js.Stream(ctx, replayStream)
	if err != nil {
		return err
	}
	return s.Purge(ctx, jetstream.WithPurgeSubject(replayFilter(gameID)))
}

// listReplayGameIDs returns the games whose copy-complete marker is present.
func (a *Agent) listReplayGameIDs(ctx context.Context) ([]string, error) {
	s, err := a.js.Stream(ctx, replayStream)
	if err != nil {
		return nil, err
	}
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(replaySubjectPrefix+"*.done"))
	if err != nil {
		return nil, err
	}
	var ids []string
	for subject := range info.State.Subjects {
		tail := strings.TrimPrefix(subject, replaySubjectPrefix)
		if id, ok := strings.CutSuffix(tail, ".done"); ok && id != "" && !strings.Contains(id, ".") {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// fetchArchiveRecords drains the archive stream up to the last sequence at call
// time.
func (a *Agent) fetchArchiveRecords(ctx context.Context) ([]replayRecord, error) {
	s, err := a.js.Stream(ctx, archiveStream)
	if err != nil {
		return nil, err
	}
	lastSeq := s.CachedInfo().State.LastSeq
	if lastSeq == 0 {
		return nil, nil
	}
	cons, err := s.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{})
	if err != nil {
		return nil, err
	}
	var (
		mu     sync.Mutex
		out    []replayRecord
		done   = make(chan struct{})
		finish = sync.OnceFunc(func() { close(done) })
	)
	cc, err := cons.Consume(func(msg jetstream.Msg) {
		var rec replayRecord
		if json.Unmarshal(msg.Data(), &rec) == nil && rec.GameID != "" {
			mu.Lock()
			out = append(out, rec)
			mu.Unlock()
		}
		if md, err := msg.Metadata(); err == nil && md.Sequence.Stream >= lastSeq {
			finish()
		}
	})
	if err != nil {
		return nil, err
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second): // a partial read beats no decision
	case <-ctx.Done():
	}
	cc.Stop()
	mu.Lock()
	defer mu.Unlock()
	return out, ctx.Err()
}
