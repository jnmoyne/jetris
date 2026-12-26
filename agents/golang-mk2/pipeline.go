package main

// The batch pipeline (guide §4.3): how the piece's move batches are committed.
// --publish pessimistic waits for each commit ack, every cell under its exact
// CAS. Optimistic SENDS the batch and makes the next move at once: a cell that
// a batch in flight wrote then carries the sequence it is PREDICTED to get (a
// batch's messages take consecutive ones after the stream's end as we know it)
// or, on our own competitive board, none.
//
// A lost batch marks the pipeline BROKEN, since those behind it were computed
// on a false premise: the acks are drained, the board refetched, the strays
// vacated, and the piece planned again. Everything but a piece move is a
// BARRIER that settles the pipeline first, so that its expectations are exact.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// --publish
const (
	pubPessimistic = iota
	pubOptimistic
)

func parsePublishMode(s string) (int, error) {
	switch s {
	case "pessimistic":
		return pubPessimistic, nil
	case "optimistic":
		return pubOptimistic, nil
	}
	return 0, fmt.Errorf("unknown publish mode %q (want pessimistic or optimistic)", s)
}

// maxInflightBatches bounds the pipeline's depth; at the limit the next batch
// waits.
const maxInflightBatches = 1

// batchAckTimeout is when a missing commit ack makes a batch lost.
const batchAckTimeout = 10 * time.Second

// noteStreamSeq raises the high-water mark of the stream's end, which
// predictions start from.
func (g *Game) noteStreamSeq(seq uint64) {
	for {
		cur := g.streamSeqSeen.Load()
		if seq <= cur || g.streamSeqSeen.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// publishBatchAsync sends a move batch without waiting for its commit ack.
// False means the pipeline is broken and the caller must settle. Caller holds
// mu, which pipeCond releases while it waits for a slot.
func (g *Game) publishBatchAsync(ctx context.Context, cells []cellUpd, flashCells []cell) bool {
	if len(cells) == 0 {
		return true
	}
	for g.inflight >= maxInflightBatches && !g.pipeBroken {
		g.pipeCond.Wait()
	}
	if g.pipeBroken || g.isEnded() {
		return false
	}
	orderCells(cells)
	keys := make([]cell, len(cells))
	msgs := make([]*nats.Msg, len(cells))
	for i, u := range cells {
		keys[i] = u.at
		msgs[i] = g.cellMsg(u, true)
		if g.inflightCells[u.at] == 0 {
			continue
		}
		if g.shared() {
			msgs[i].Header = expectLast(g.inflightSeq[u.at])
		} else {
			msgs[i].Header = nats.Header{} // nobody else writes on our own board
		}
	}
	asBatch(msgs)
	base := max(g.streamSeqSeen.Load(), g.pipePredictedEnd) // before our own echoes raise it
	var ack jetstream.PubAckFuture
	var err error
	last := len(msgs) - 1
	for _, m := range msgs[:last] {
		if err = g.a.nc.PublishMsg(m); err != nil {
			break
		}
	}
	if err == nil {
		ack, err = g.a.js.PublishMsgAsync(msgs[last])
	}
	if err != nil {
		// Never left the client whole: the batch is lost.
		log.Printf("pipelined publish: %v", err)
		g.pipeBroken = true
		g.pipeCond.Broadcast()
		return false
	}
	for i, k := range keys {
		g.inflightCells[k]++
		g.inflightSeq[k] = base + uint64(i) + 1
	}
	g.pipePredictedEnd = base + uint64(len(keys))
	g.inflight++
	g.noteOwnWrites(cells) // projected at once; a lost batch resyncs
	go g.awaitBatch(ctx, ack, keys, flashCells)
	return true
}

// awaitBatch folds a pipelined batch's outcome in: the cells' ACTUAL sequences,
// consecutive and ending at the ack's, or a broken pipeline.
func (g *Game) awaitBatch(ctx context.Context, fut jetstream.PubAckFuture, keys []cell, flashCells []cell) {
	var seq uint64
	var err error
	select {
	case ack := <-fut.Ok():
		seq = ack.Sequence
	case err = <-fut.Err():
	case <-time.After(batchAckTimeout):
		err = fmt.Errorf("no commit ack within %s", batchAckTimeout)
	case <-ctx.Done():
		err = ctx.Err()
	}
	var flash bool
	g.mu.Lock()
	g.inflight--
	for _, k := range keys {
		if g.inflightCells[k]--; g.inflightCells[k] <= 0 {
			delete(g.inflightCells, k)
			delete(g.inflightSeq, k)
		}
	}
	if err == nil {
		g.noteStreamSeq(seq)
		for i, k := range keys {
			g.seqs[k] = max(g.seqs[k], seq-uint64(len(keys)-1-i))
		}
	} else {
		conflict := isCASConflictErr(err)
		flash = conflict && !g.pipeBroken // only the loss itself flashes, not the poisoned tail
		g.pipeBroken = true
		if !conflict && !errors.Is(err, context.Canceled) {
			log.Printf("pipelined batch: %v", err)
		}
	}
	if g.inflight == 0 {
		// Predict from the stream's end as observed again.
		g.pipePredictedEnd = 0
	}
	g.pipeCond.Broadcast()
	g.mu.Unlock()
	if flash {
		g.flash(flashCells)
	}
}

// isCASConflictErr reports whether a pipelined publish failed its expectation.
func isCASConflictErr(err error) bool {
	if apiErr, ok := errors.AsType[*jetstream.APIError](err); ok {
		return isCASCode(int(apiErr.ErrorCode))
	}
	return strings.Contains(err.Error(), "wrong last")
}

// settlePipeline is the barrier: it returns once no batch is in flight and
// reports whether one was lost and the board repaired. Caller holds mu.
func (g *Game) settlePipeline(ctx context.Context) (repaired bool) {
	for g.inflight > 0 {
		g.pipeCond.Wait()
	}
	if !g.pipeBroken {
		return false
	}
	g.pipeBroken = false
	g.pipePredictedEnd = 0
	g.repairPipeline(ctx)
	return true
}

// settleForLock settles the pipeline before a lock and reports whether to
// re-plan instead. Caller holds mu.
func (g *Game) settleForLock(ctx context.Context, p active) bool {
	return g.settlePipeline(ctx) || g.piece == nil || *g.piece != p
}

// repairPipeline adopts the committed board, our own piece included, and
// vacates every cell of ours outside that piece. Caller holds mu, with nothing
// in flight.
func (g *Game) repairPipeline(ctx context.Context) {
	for range 3 {
		snap, err := g.fetchBoard(ctx)
		if err != nil {
			log.Printf("repair: %v", err)
			return
		}
		before := g.piece
		g.foldSnapshot(snap)
		if before != nil && g.piece != nil {
			// The rows of gravity among the lost batches are owed again.
			g.gravityDebt += max(before.row-g.piece.row, 0)
		}
		strays := g.strayOwnCells()
		if len(strays) == 0 {
			return
		}
		if err := g.publishBatch(ctx, vacates(strays), true); errors.Is(err, errCAS) {
			continue
		} else if err != nil {
			log.Printf("repair: %v", err)
		} else {
			log.Printf("pipeline repaired: %d stray cell(s) vacated", len(strays))
		}
		return
	}
	log.Print("repair: gave up after 3 attempts — the next resync converges")
}
