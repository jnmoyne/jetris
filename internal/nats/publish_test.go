package nats

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
)

// lastSeqFor returns 0 for a subject never written.
func lastSeqFor(t *testing.T, js jetstream.JetStream, gameID, subject string) uint64 {
	t.Helper()
	s, err := js.Stream(context.Background(), config.GameStream(gameID))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := s.GetLastMsgForSubject(context.Background(), subject)
	if err != nil {
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return 0
		}
		t.Fatal(err)
	}
	return msg.Sequence
}

// One register with a CAS and cells without: a stale register rejects the
// whole batch, and a committed batch gets consecutive sequences.
func TestGatedBatchMixedExpectations(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	gameID := "test-gated-batch"
	if err := CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}

	txn := "jetris.game." + gameID + ".player.p1.playfield.txn"
	cellA := config.CompetitiveCellSubject(gameID, "p1", 5, 0)
	cellB := config.CompetitiveCellSubject(gameID, "p1", 5, 1)
	cellC := config.CompetitiveCellSubject(gameID, "p1", 5, 2)

	seedSeq, err := PublishMoveAtomically(ctx, js, []CellUpdate{
		{Subject: txn, Payload: []byte(`{"applied":0}`), ExpectLastSeq: 0},
	})
	if err != nil {
		t.Fatal(err)
	}

	occupied, _ := game.Cell{Occupied: true, PieceType: game.PieceT}.Marshal()
	commitSeq, err := PublishMoveAtomically(ctx, js, []CellUpdate{
		{Subject: txn, Payload: []byte(`{"applied":1}`), ExpectLastSeq: seedSeq},
		{Subject: cellA, Payload: occupied, Expect: ExpectNone},
		{Subject: cellB, Payload: occupied, Expect: ExpectNone},
	})
	if err != nil {
		t.Fatalf("gated batch should commit: %v", err)
	}

	wants := map[string]uint64{txn: commitSeq - 2, cellA: commitSeq - 1, cellB: commitSeq}
	for subj, want := range wants {
		if got := lastSeqFor(t, js, gameID, subj); got != want {
			t.Errorf("subject %s: seq %d, want %d", subj, got, want)
		}
	}

	_, err = PublishMoveAtomically(ctx, js, []CellUpdate{
		{Subject: txn, Payload: []byte(`{"applied":2}`), ExpectLastSeq: seedSeq},
		{Subject: cellC, Payload: occupied, Expect: ExpectNone},
	})
	if !errors.Is(err, ErrCASFailure) {
		t.Fatalf("stale gate should classify as ErrCASFailure, got %v", err)
	}
	if got := lastSeqFor(t, js, gameID, cellC); got != 0 {
		t.Errorf("rejected batch stored cellC at seq %d; nothing must be stored", got)
	}
	if got := lastSeqFor(t, js, gameID, txn); got != commitSeq-2 {
		t.Errorf("rejected batch moved the register to %d", got)
	}
}

// An expectation about a subject the batch does not write guards the batch.
func TestForSubjectExpectationGuardsForeignCell(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	gameID := "test-forsubject"
	if err := CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}

	foreign := config.CompetitiveCellSubject(gameID, "p2", 8, 3)
	cellA := config.CompetitiveCellSubject(gameID, "p1", 5, 0)
	cellB := config.CompetitiveCellSubject(gameID, "p1", 5, 1)

	occupied, _ := game.Cell{Occupied: true, PieceType: game.PieceL}.Marshal()
	if _, err := PublishCellsAtomicallyNoCAS(ctx, js, []CellUpdate{{Subject: foreign, Payload: occupied}}); err != nil {
		t.Fatal(err)
	}
	foreignSeq := lastSeqFor(t, js, gameID, foreign)

	if _, err := PublishMoveAtomically(ctx, js, []CellUpdate{
		{Subject: cellA, Payload: occupied, Expect: ExpectForSubject, ExpectSubject: foreign, ExpectLastSeq: foreignSeq},
		{Subject: cellB, Payload: occupied, Expect: ExpectNone},
	}); err != nil {
		t.Fatalf("carrier with fresh foreign seq should commit: %v", err)
	}
	seqA := lastSeqFor(t, js, gameID, cellA)

	if _, err := PublishCellsAtomicallyNoCAS(ctx, js, []CellUpdate{{Subject: foreign, Payload: occupied}}); err != nil {
		t.Fatal(err)
	}

	_, err := PublishMoveAtomically(ctx, js, []CellUpdate{
		{Subject: cellA, Payload: []byte(`{}`), Expect: ExpectForSubject, ExpectSubject: foreign, ExpectLastSeq: foreignSeq},
		{Subject: cellB, Payload: []byte(`{}`), Expect: ExpectNone},
	})
	if !errors.Is(err, ErrCASFailure) {
		t.Fatalf("stale foreign expectation should classify as ErrCASFailure, got %v", err)
	}
	if got := lastSeqFor(t, js, gameID, cellA); got != seqA {
		t.Errorf("rejected batch changed cellA: seq %d, want %d", got, seqA)
	}
}

// The server's ordering rule: an expectation about a subject the batch
// already wrote is rejected.
func TestExpectationAfterInBatchWriteRejected(t *testing.T) {
	js := setupJS(t)
	ctx := context.Background()
	gameID := "test-inbatch-order"
	if err := CreateGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}

	s := config.CompetitiveCellSubject(gameID, "p1", 4, 4)
	other := config.CompetitiveCellSubject(gameID, "p1", 4, 5)
	occupied, _ := game.Cell{Occupied: true}.Marshal()

	_, err := PublishMoveAtomically(ctx, js, []CellUpdate{
		{Subject: s, Payload: occupied, Expect: ExpectNone},
		{Subject: other, Payload: occupied, Expect: ExpectForSubject, ExpectSubject: s, ExpectLastSeq: 0},
	})
	if !errors.Is(err, ErrCASFailure) {
		t.Fatalf("expectation after in-batch write should be a CAS-class rejection, got %v", err)
	}
	if got := lastSeqFor(t, js, gameID, s); got != 0 {
		t.Errorf("rejected batch stored subject %s at seq %d", s, got)
	}
}

func TestClassifyPublishErr(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want error
	}{
		{"wrong last subject seq", &jetstream.APIError{ErrorCode: 10071}, ErrCASFailure},
		{"wrong last seq constant", &jetstream.APIError{ErrorCode: 10164}, ErrCASFailure},
		{"incomplete batch", &jetstream.APIError{ErrorCode: 10176}, ErrBatchTransient},
		{"atomic too many inflight", &jetstream.APIError{ErrorCode: 10210}, ErrBatchTransient},
		{"batch too many inflight", &jetstream.APIError{ErrorCode: 10211}, ErrBatchTransient},
		{"batch too large", &jetstream.APIError{ErrorCode: 10199}, ErrBatchTooLarge},
		{"string fallback", fmt.Errorf("nats: wrong last msg seq: 42"), ErrCASFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPublishErr(tc.in); !errors.Is(got, tc.want) {
				t.Errorf("classifyPublishErr(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}

	other := &jetstream.APIError{ErrorCode: 10058}
	if got := classifyPublishErr(other); !errors.As(got, new(*jetstream.APIError)) {
		t.Errorf("unrelated API error should pass through, got %v", got)
	}
	if got := classifyPublishErr(nil); got != nil {
		t.Errorf("nil should stay nil, got %v", got)
	}
}
