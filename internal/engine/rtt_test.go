package engine

import (
	"testing"
	"time"
)

func TestRTTMeasuredDuringPlay(t *testing.T) {
	e, _, _ := setupEngine(t)
	start(t, e)

	waitUntil(t, 3*time.Second, func() bool {
		return e.Playfield().ActivePieceForPlayer(0) != nil
	}, "first piece to spawn")

	e.MoveLeft()

	waitUntil(t, 3*time.Second, func() bool {
		return e.RTT() > 0
	}, "an RTT measurement to complete")

	// No entry is left once the echoes are in.
	waitUntil(t, 3*time.Second, func() bool {
		e.rttMu.Lock()
		defer e.rttMu.Unlock()
		return len(e.rttPending) == 0
	}, "pending RTT entries to drain")
}

// The echo can arrive before the ack: the measurement completes at once.
func TestTrackRTTEchoBeatsAck(t *testing.T) {
	e, _, _ := setupEngine(t)

	e.noteRTTEcho(7) // echo of seq 5..7 already delivered
	e.trackRTT(time.Now().Add(-time.Millisecond), 7, 3)

	if e.RTT() <= 0 {
		t.Fatal("expected an immediate measurement when the echo precedes trackRTT")
	}
	e.rttMu.Lock()
	defer e.rttMu.Unlock()
	if len(e.rttPending) != 0 {
		t.Fatalf("expected no pending entries, got %d", len(e.rttPending))
	}
}
