package engine

import "time"

// RTT is the time from sending a batch to its first message coming back on the own
// board's consumer. A batch's n messages have consecutive sequences, so the first has
// commitSeq-(n-1). The echo can arrive before the ack is handled: lastEchoSeq tells, and
// the measurement completes at once.

// rttStale is when an entry whose echo never came is dropped.
const rttStale = 10 * time.Second

// RTT returns the latest round trip, 0 before the first.
func (e *Engine) RTT() time.Duration {
	return time.Duration(e.rttNanos.Load())
}

// trackRTT starts, or completes, the measurement of a committed batch of n messages
// sent at t0.
func (e *Engine) trackRTT(t0 time.Time, commitSeq uint64, n int) {
	if commitSeq == 0 || n <= 0 {
		return
	}
	// The ack beats the echo to the stream's new end.
	e.noteStreamSeq(commitSeq)
	firstSeq := commitSeq - uint64(n-1)
	e.rttMu.Lock()
	if e.lastEchoSeq >= firstSeq {
		e.rttMu.Unlock()
		e.setRTT(time.Since(t0))
		return
	}
	for seq, t := range e.rttPending {
		if seq <= e.lastEchoSeq || time.Since(t) > rttStale {
			delete(e.rttPending, seq)
		}
	}
	e.rttPending[firstSeq] = t0
	e.rttMu.Unlock()
}

// noteRTTEcho completes the measurement of the batch seq is the first message of.
func (e *Engine) noteRTTEcho(seq uint64) {
	if seq == 0 {
		return
	}
	e.rttMu.Lock()
	if seq > e.lastEchoSeq {
		e.lastEchoSeq = seq
	}
	t0, ok := e.rttPending[seq]
	if ok {
		delete(e.rttPending, seq)
	}
	e.rttMu.Unlock()
	if ok {
		e.setRTT(time.Since(t0))
	}
}

func (e *Engine) setRTT(d time.Duration) {
	e.rttNanos.Store(int64(d))
	e.emitUpdate(EngineUpdate{Kind: UpdateRTT, RTT: d})
}
