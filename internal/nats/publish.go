package nats

import (
	"context"
	"errors"
	"fmt"
	"strings"

	natsclient "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/jetstreamext"

	"jetris/internal/config"
)

// ExpectMode is what a batch message expects of the stream (CAS). A message
// can carry only one expectation.
type ExpectMode int

const (
	// ExpectOwnSubject expects ExpectLastSeq to be the last sequence of the
	// message's own subject.
	ExpectOwnSubject ExpectMode = iota
	// ExpectNone overwrites, guarded by another message of the batch if at all.
	ExpectNone
	// ExpectForSubject expects ExpectLastSeq to be the last sequence of
	// ExpectSubject, guarding a cell without rewriting it. It must come
	// before any write to that subject in the batch, or the server rejects
	// the batch.
	ExpectForSubject
)

// CellUpdate is one message of a batch.
type CellUpdate struct {
	Subject       string
	Payload       []byte
	ExpectLastSeq uint64
	Expect        ExpectMode
	ExpectSubject string // for ExpectForSubject
}

// Outcomes of a batch, for errors.Is. In each of them nothing was stored.
var (
	// ErrCASFailure: an expectation was not met.
	ErrCASFailure = errors.New("CAS sequence expectation not met")
	// ErrBatchTransient: the server refused the batch for now; recompute and
	// retry.
	ErrBatchTransient = errors.New("transient batch publish failure")
	// ErrBatchTooLarge: a bug, the caller must split its batches.
	ErrBatchTooLarge = errors.New("atomic batch exceeds server limit")
)

func batchMsgOpts(u CellUpdate) []jetstreamext.BatchMsgOpt {
	switch u.Expect {
	case ExpectNone:
		return nil
	case ExpectForSubject:
		return []jetstreamext.BatchMsgOpt{jetstreamext.WithBatchExpectLastSequenceForSubject(u.ExpectLastSeq, u.ExpectSubject)}
	default:
		return []jetstreamext.BatchMsgOpt{jetstreamext.WithBatchExpectLastSequencePerSubject(u.ExpectLastSeq)}
	}
}

// PublishMoveAtomically publishes the updates as one atomic batch: they are
// all stored, or none is. A batch must stay within the server's limit, 1000
// messages by default.
//
// It returns the sequence of the last message. The batch's sequences are
// consecutive: message i of N has the returned one less N-1-i.
func PublishMoveAtomically(
	ctx context.Context,
	js jetstream.JetStream,
	updates []CellUpdate,
) (uint64, error) {
	if len(updates) == 0 {
		return 0, nil
	}

	// AckFirst would cost a round trip for nothing: expectations are only
	// checked at commit.
	batch, err := jetstreamext.NewBatchPublisher(js, jetstreamext.BatchFlowControl{AckFirst: false})
	if err != nil {
		return 0, err
	}
	msg := func(u CellUpdate) *natsclient.Msg {
		return &natsclient.Msg{Subject: u.Subject, Data: u.Payload, Header: natsclient.Header{}}
	}
	last := len(updates) - 1
	for _, u := range updates[:last] {
		if err := batch.AddMsg(msg(u), batchMsgOpts(u)...); err != nil {
			_ = batch.Discard()
			return 0, classifyPublishErr(err)
		}
	}
	ack, err := batch.CommitMsg(ctx, msg(updates[last]), batchMsgOpts(updates[last])...)
	if err != nil {
		return 0, classifyPublishErr(err)
	}
	return ack.Sequence, nil
}

// PublishCellsAtomicallyNoCAS is PublishMoveAtomically without expectations,
// whatever the updates say: for writes that are the new truth, such as a lock.
func PublishCellsAtomicallyNoCAS(
	ctx context.Context,
	js jetstream.JetStream,
	updates []CellUpdate,
) (uint64, error) {
	plain := make([]CellUpdate, len(updates))
	for i, u := range updates {
		plain[i] = CellUpdate{Subject: u.Subject, Payload: u.Payload, Expect: ExpectNone}
	}
	return PublishMoveAtomically(ctx, js, plain)
}

// PublishMeta publishes the game's meta if its last one is at expectLastSeq.
func PublishMeta(
	ctx context.Context,
	js jetstream.JetStream,
	gameID string,
	payload []byte,
	expectLastSeq uint64,
) error {
	_, err := js.Publish(ctx, config.MetaSubject(gameID), payload,
		jetstream.WithExpectLastSequencePerSubject(expectLastSeq))
	return classifyPublishErr(err)
}

// classifyPublishErr maps publish errors onto the package's own; any other is
// returned unchanged.
func classifyPublishErr(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode {
		case 10071, 10164: // wrong last sequence; the same, within a batch
			return ErrCASFailure
		case 10176, 10210, 10211: // batch incomplete; too many batches in flight
			return fmt.Errorf("%w: %s", ErrBatchTransient, apiErr.Description)
		case 10199:
			return fmt.Errorf("%w: %s", ErrBatchTooLarge, apiErr.Description)
		}
		return err
	}
	if strings.Contains(err.Error(), "wrong last msg seq") ||
		strings.Contains(err.Error(), "wrong last sequence") {
		return ErrCASFailure
	}
	return err
}
