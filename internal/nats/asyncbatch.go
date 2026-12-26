package nats

import (
	"context"
	"fmt"
	"strconv"
	"time"

	natsclient "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nuid"
	"github.com/synadia-io/orbit.go/jetstreamext"
)

// BatchFuture is an atomic batch whose commit was sent but not acknowledged.
type BatchFuture struct {
	fut jetstream.PubAckFuture
}

// PublishMoveAtomicallyAsync is PublishMoveAtomically without the wait for
// the ack, which is Wait's. Everything is sent on the calling goroutine, so
// the server applies the batches in the order of the calls.
//
//	The sequences a batch gets are unknown until its ack, so what the next one expects of a cell this one wrote can only be ExpectNone.
func PublishMoveAtomicallyAsync(js jetstream.JetStream, updates []CellUpdate) (*BatchFuture, error) {
	if len(updates) == 0 {
		return nil, fmt.Errorf("empty batch")
	}
	nc := js.Conn()
	id := nuid.Next()
	last := len(updates) - 1
	for i, u := range updates[:last] {
		if err := nc.PublishMsg(batchMsg(u, id, i+1, false)); err != nil {
			return nil, err
		}
	}
	fut, err := js.PublishMsgAsync(batchMsg(updates[last], id, len(updates), true))
	if err != nil {
		return nil, classifyPublishErr(err)
	}
	return &BatchFuture{fut: fut}, nil
}

// batchMsg builds message seq (1-based) of the batch.
func batchMsg(u CellUpdate, id string, seq int, commit bool) *natsclient.Msg {
	h := natsclient.Header{}
	if u.Expect == ExpectForSubject {
		h.Set(jetstream.ExpectedLastSubjSeqSubjHeader, u.ExpectSubject)
	}
	if u.Expect != ExpectNone {
		h.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(u.ExpectLastSeq, 10))
	}
	h.Set(jetstreamext.BatchIDHeader, id)
	h.Set(jetstreamext.BatchSeqHeader, strconv.Itoa(seq))
	if commit {
		h.Set(jetstreamext.BatchCommitHeader, "1")
	}
	return &natsclient.Msg{Subject: u.Subject, Data: u.Payload, Header: h}
}

// Wait returns the batch's outcome as PublishMoveAtomically does, with
// ErrBatchTransient when no ack comes within timeout.
func (f *BatchFuture) Wait(ctx context.Context, timeout time.Duration) (uint64, error) {
	select {
	case ack := <-f.fut.Ok():
		return ack.Sequence, nil
	case err := <-f.fut.Err():
		return 0, classifyPublishErr(err)
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(timeout):
		return 0, fmt.Errorf("%w: no commit ack within %s", ErrBatchTransient, timeout)
	}
}
