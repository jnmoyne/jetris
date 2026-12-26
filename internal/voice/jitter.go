package voice

import "time"

const (
	primeFrames = 3  // the fill, 60 ms, playback waits for at the start of a talk-spurt
	maxFrames   = 8  // the ring; a sender further ahead has its oldest frames dropped
	concealMax  = 2  // missing frames in a row covered by a fading repeat before silence
	dryFrames   = 15 // empty frames, 300 ms, that end a talk-spurt
)

// Jitter buffers one sender's packets, which arrive bunched, late, out of order
// or not at all, for speakers that want a frame every 20 ms.
type Jitter struct {
	slots     [maxFrames]Packet // by Seq % maxFrames
	have      [maxFrames]bool
	next      uint16              // the Seq the next Pop plays
	count     int                 // slots held
	primed    bool                // playing rather than filling
	dry       int                 // silent Pops in a row
	last      [FrameSamples]int16 // the last frame played, for concealment
	concealed int                 // frames concealed in a row

	// The Session's own.
	LastHeard time.Time
	Team      int // the room last heard in, -1 for everyone's
}

// seqDist is how far a is ahead of b, sequence numbers wrapping.
func seqDist(a, b uint16) int {
	return int(int16(a - b))
}

// Push takes a packet in. A talk-spurt's first packet, one for an empty buffer
// between spurts, and one too far off the expected sequence start the buffer
// afresh. One whose turn has passed is dropped. One ahead of what the ring
// holds makes playback skip forward.
func (j *Jitter) Push(p Packet, now time.Time) {
	d := seqDist(p.Seq, j.next)
	if p.Flags&FlagStart != 0 || (j.count == 0 && !j.primed) || d > maxFrames || d < -maxFrames {
		j.reset(p.Seq)
		d = 0
	}
	if d < 0 {
		// Late, unless nothing has played yet: then it is the spurt's true
		// start.
		if j.primed || !j.fits(p.Seq) {
			return
		}
		j.next, d = p.Seq, 0
	}
	for d >= maxFrames {
		j.evict(j.next)
		j.next++
		d--
	}
	i := p.Seq % maxFrames
	if !j.have[i] {
		j.count++
	}
	j.slots[i], j.have[i] = p, true
	j.LastHeard = now
	if j.count >= primeFrames {
		j.primed = true
	}
}

// Pop plays the next frame into out and reports whether there is anything to
// hear: not while the buffer primes, nor past concealment.
func (j *Jitter) Pop(out []int16) bool {
	if !j.primed {
		return false
	}
	n := min(len(out), FrameSamples)
	if i := j.next % maxFrames; j.have[i] {
		p := &j.slots[i]
		DecodeFrame(CodecState{Predictor: p.Predictor, StepIndex: p.StepIndex}, p.Data[:], out[:n])
		copy(j.last[:], out[:n])
		j.have[i] = false
		j.count--
		j.next++
		j.concealed, j.dry = 0, 0
		return true
	}
	j.next++
	if j.concealed < concealMax {
		j.concealed++
		div := int32(1) << j.concealed
		for i := range n {
			out[i] = int16(int32(j.last[i]) / div)
		}
		return true
	}
	clear(out[:n])
	j.dry++
	if j.dry > dryFrames {
		j.primed, j.count = false, 0
		j.have = [maxFrames]bool{}
	}
	return false
}

// reset empties the buffer to start a spurt at seq.
func (j *Jitter) reset(seq uint16) {
	j.have = [maxFrames]bool{}
	j.last = [FrameSamples]int16{}
	j.next = seq
	j.count, j.dry, j.concealed = 0, 0, 0
	j.primed = false
}

func (j *Jitter) evict(seq uint16) {
	if i := seq % maxFrames; j.have[i] {
		j.have[i] = false
		j.count--
	}
}

// fits reports whether the ring could hold its packets if it started at seq.
func (j *Jitter) fits(seq uint16) bool {
	for i, ok := range j.have {
		if ok && seqDist(j.slots[i].Seq, seq) >= maxFrames {
			return false
		}
	}
	return true
}
