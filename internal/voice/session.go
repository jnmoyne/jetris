package voice

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"jetris/internal/config"
)

// Channel is the room a player talks to.
type Channel int

const (
	ChannelAll Channel = iota
	ChannelTeam
)

// Config is what a Session is built with.
type Config struct {
	GameID, PlayerID string
	Team             int  // the seat's in a teams game, else -1
	Spectator        bool // hears every room
	GateDb           int
	Listen           bool
	OnChange         func() // on edges only, never per packet, and off the UI goroutine
}

// Speaker is a player being heard. Team -1 is the "all" room.
type Speaker struct {
	ID   string
	Team int
}

// Snapshot is the session as the UI draws it.
type Snapshot struct {
	Muted     bool // the player's answer
	Opening   bool // an unmute is waiting for the microphone, or its prompt
	Capturing bool // the microphone is open
	Talking   bool // the gate is open too
	Listen    bool // the others are played
	Channel   Channel
	HasTeam   bool // there is a team room to talk to

	// The meter, in dBFS.
	LevelDb, FloorDb, ThresholdDb float32
	GateDb                        int

	Speakers   []Speaker // sorted by ID
	NextExpiry time.Time // when the first of them drops off; zero without any
	Err        string    // the VOICE section's red line
}

func (s Snapshot) Speaking(id string) (Speaker, bool) {
	for _, sp := range s.Speakers {
		if sp.ID == id {
			return sp, true
		}
	}
	return Speaker{}, false
}

const (
	speakerHold = 250 * time.Millisecond // a player still counts as speaking after their last packet
	senderIdle  = 5 * time.Second        // a silent sender's jitter buffer is kept
	// zeroFramesErr all-zero frames in a row, two seconds, mean a dead
	// microphone: macOS denies an app that way, without failing the open.
	zeroFramesErr = 100
	notifyMin     = 50 * time.Millisecond // between two OnChange calls
	preRollFrames = 2                     // sent from before the gate opened: a word's onset
	refRing       = 1 << 14               // the canceller's far end, a second
	// refMargin is how far behind the speakers' newest samples a microphone
	// frame is paired: never ahead of its echo, and a render callback a frame
	// late still finds its samples.
	refMargin = FrameSamples
	// refMaxLead is how far the speakers may run ahead of the pairing before
	// it is made afresh: ten frames too many, which the microphone lost.
	refMaxLead = FrameSamples + refMargin + 10*FrameSamples
)

var ErrNoSignal = errors.New("no microphone signal — check the system's microphone privacy setting")

// Session is one screen's voice. It starts muted.
type Session struct {
	cfg Config
	dev Device

	nc     *nats.Conn
	subs   []*nats.Subscription
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	capCh  chan [FrameSamples]int16
	once   sync.Once
	stop   sync.Once

	// The player's answers.
	muted   atomic.Bool
	listen  atomic.Bool
	gateDb  atomic.Int32
	channel atomic.Int32

	// mu guards the fields down to zeroErr. The audio thread takes it, so
	// nobody holds it across anything slow.
	mu        sync.Mutex
	senders   map[string]*Jitter
	bufs      [][]int16
	scratch   [FrameSamples]int32
	opening   bool
	capturing bool
	talking   bool
	level     float32
	floor     float32
	thresh    float32
	err       string // the last SetCapture failure, or ErrNoSignal
	devErr    string // Open's failure
	notice    string // the device's status line
	zeroRun   int    // all-zero frames in a row
	zeroErr   bool   // err is ErrNoSignal

	nmu           sync.Mutex // guards the notify throttle
	lastNotify    time.Time
	notifyPending bool

	// The encode loop's own.
	vad     VAD
	enc     CodecState
	seq     uint16
	preRoll []Packet
	pubBuf  []byte

	aec            *echoCanceller // nil on a device that cancels its own echo
	aecRef, aecOut [FrameSamples]int16

	// The canceller's far end, under mu: a ring of what the speakers were
	// handed, and the samples written and read so far.
	ref        []int16
	refW, refR int64
	refSync    bool // pair the microphone with it afresh

	encoded atomic.Uint64 // frames through the encode loop, for the tests
}

// New builds a session. Nothing opens until Start.
func New(cfg Config, dev Device) *Session {
	s := &Session{
		cfg:     cfg,
		dev:     dev,
		senders: map[string]*Jitter{},
		capCh:   make(chan [FrameSamples]int16, 8),
		done:    make(chan struct{}),
		level:   -100,
		floor:   -100,
		thresh:  -100,
		pubBuf:  make([]byte, 0, PacketBytes),
	}
	s.muted.Store(true)
	s.listen.Store(cfg.Listen)
	s.gateDb.Store(int32(cfg.GateDb))
	if ec, ok := dev.(echoCancelling); !ok || !ec.CancelsEcho() {
		s.aec = newEchoCanceller()
		s.ref = make([]int16, refRing)
	}
	if cfg.Team >= 0 {
		s.channel.Store(int32(ChannelTeam))
	}
	return s
}

func (s *Session) Config() Config { return s.cfg }

// Start runs the session until Stop or the end of ctx. A nil nc is an offline
// session. A device that does not open is no error but Snapshot().Err: the
// session still shows who is talking.
func (s *Session) Start(ctx context.Context, nc *nats.Conn) error {
	var err error
	s.once.Do(func() {
		s.ctx, s.cancel = context.WithCancel(ctx)
		s.nc = nc
		if oerr := s.dev.Open(DeviceIO{
			Capture:      s.onCapture,
			Render:       s.Render,
			CaptureState: s.onCaptureState,
			Notice:       s.onNotice,
		}); oerr != nil {
			s.mu.Lock()
			s.devErr = oerr.Error()
			s.mu.Unlock()
		}
		if nc != nil {
			err = s.subscribe(nc)
		}
		go s.encodeLoop()
		context.AfterFunc(s.ctx, s.Stop)
	})
	return err
}

// subscribe joins the rooms this player hears: "all" and their team's, or for a
// spectator every one.
func (s *Session) subscribe(nc *nats.Conn) error {
	var filters []string
	switch {
	case s.cfg.Spectator:
		filters = []string{config.VoiceAnySubjectFilter(s.cfg.GameID)}
	case s.cfg.Team >= 0:
		filters = []string{config.VoiceSubjectFilter(s.cfg.GameID), config.VoiceTeamSubjectFilter(s.cfg.GameID, s.cfg.Team)}
	default:
		filters = []string{config.VoiceSubjectFilter(s.cfg.GameID)}
	}
	for _, f := range filters {
		sub, err := nc.Subscribe(f, func(m *nats.Msg) { s.Receive(m.Subject, m.Data, time.Now()) })
		if err != nil {
			return err
		}
		// A stalled receiver drops audio: old speech is worth nothing.
		_ = sub.SetPendingLimits(256, 256*PacketBytes)
		s.subs = append(s.subs, sub)
	}
	return nil
}

// Stop ends the session. Idempotent.
func (s *Session) Stop() {
	s.stop.Do(func() {
		if s.cancel == nil {
			close(s.done)
			return
		}
		s.cancel()
		for _, sub := range s.subs {
			_ = sub.Unsubscribe()
		}
		s.dev.Close()
		<-s.done
	})
}

// SetMuted opens or closes the microphone, on the caller's goroutine: the
// browser wants its prompt asked within the click. A refusal mutes the player
// again, with the reason in Snapshot().Err.
func (s *Session) SetMuted(m bool) {
	if s.ctx == nil || s.ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	refused := !m && s.devErr != ""
	if !refused {
		s.muted.Store(m)
		s.opening = !m
		if m {
			s.talking = false
		} else {
			s.err, s.zeroErr = "", false
		}
	}
	s.mu.Unlock()
	if !refused {
		s.dev.SetCapture(!m)
	}
	s.notify()
}

func (s *Session) Muted() bool { return s.muted.Load() }

// SetChannel picks the room to talk to, "all" for a player without a team.
func (s *Session) SetChannel(c Channel) {
	if c == ChannelTeam && s.cfg.Team < 0 {
		c = ChannelAll
	}
	s.channel.Store(int32(c))
}

// SetGateDb sets VAD.GateDb.
func (s *Session) SetGateDb(db int) { s.gateDb.Store(int32(db)) }

// SetListen turns the others' sound on or off, not their speaker marks.
func (s *Session) SetListen(on bool) { s.listen.Store(on) }

// Receive is the subscriptions' callback, exported for tests without a server.
func (s *Session) Receive(subject string, data []byte, now time.Time) {
	pid, team, ok := config.ParseVoiceSubject(subject)
	if !ok || pid == s.cfg.PlayerID {
		return
	}
	p, err := Unmarshal(data)
	if err != nil {
		return
	}
	s.mu.Lock()
	j := s.senders[pid]
	if j == nil {
		j = &Jitter{}
		s.senders[pid] = j
	}
	wasActive := now.Sub(j.LastHeard) < speakerHold
	j.Team = team
	j.Push(p, now)
	s.mu.Unlock()
	if !wasActive {
		s.notify()
	}
}

// Render is the speakers' callback: the senders' next frames, mixed.
func (s *Session) Render(out []int16) {
	now := time.Now()
	s.mu.Lock()
	n := 0
	for id, j := range s.senders {
		if now.Sub(j.LastHeard) > senderIdle {
			delete(s.senders, id)
			continue
		}
		if n == len(s.bufs) {
			s.bufs = append(s.bufs, make([]int16, FrameSamples))
		}
		if j.Pop(s.bufs[n]) {
			n++
		}
	}
	if s.listen.Load() {
		Mix(out, &s.scratch, s.bufs[:n]...)
	} else {
		clear(out)
	}
	if s.ref != nil {
		for _, v := range out {
			s.ref[s.refW%refRing] = v
			s.refW++
		}
	}
	s.mu.Unlock()
}

func (s *Session) Snapshot() Snapshot {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := Snapshot{
		Muted:       s.muted.Load(),
		Opening:     s.opening,
		Capturing:   s.capturing,
		Talking:     s.talking,
		Listen:      s.listen.Load(),
		Channel:     Channel(s.channel.Load()),
		HasTeam:     s.cfg.Team >= 0,
		LevelDb:     s.level,
		FloorDb:     s.floor,
		ThresholdDb: s.thresh,
		GateDb:      int(s.gateDb.Load()),
	}
	for id, j := range s.senders {
		if now.Sub(j.LastHeard) < speakerHold {
			snap.Speakers = append(snap.Speakers, Speaker{ID: id, Team: j.Team})
			if exp := j.LastHeard.Add(speakerHold); snap.NextExpiry.IsZero() || exp.Before(snap.NextExpiry) {
				snap.NextExpiry = exp
			}
		}
	}
	slices.SortFunc(snap.Speakers, func(a, b Speaker) int { return strings.Compare(a.ID, b.ID) })
	snap.Err = cmp.Or(s.devErr, s.err, s.notice)
	return snap
}

// onCapture is the microphone's callback. It drops the frame rather than hold
// the audio thread.
func (s *Session) onCapture(pcm []int16) {
	var f [FrameSamples]int16
	copy(f[:], pcm)
	select {
	case s.capCh <- f:
	default:
	}
}

// onCaptureState is the device's answer to SetCapture. A microphone that opened
// after the player had muted again is closed straight back.
func (s *Session) onCaptureState(open bool, err error) {
	s.mu.Lock()
	s.opening = false
	s.capturing = open
	s.zeroRun, s.zeroErr = 0, false
	if open {
		s.refSync = true
	}
	if err != nil {
		s.err = err.Error()
		s.muted.Store(true)
	}
	if !open {
		s.talking = false
		s.level = -100
	}
	closeAgain := open && s.muted.Load()
	s.mu.Unlock()
	if closeAgain {
		go s.dev.SetCapture(false)
	}
	s.notify()
}

func (s *Session) onNotice(msg string) {
	s.mu.Lock()
	changed := s.notice != msg
	s.notice = msg
	s.mu.Unlock()
	if changed {
		s.notify()
	}
}

// encodeLoop gates, encodes and publishes the microphone's frames, off the audio
// thread.
func (s *Session) encodeLoop() {
	defer close(s.done)
	for {
		select {
		case <-s.ctx.Done():
			return
		case f := <-s.capCh:
			s.encodeFrame(f[:])
		}
	}
}

// refFrame (under mu) copies into dst the far end paired with the microphone
// frame being encoded, and reports whether it was paired afresh. The pairing
// goes by sample counts, not callback timing: it holds until one side loses
// samples.
func (s *Session) refFrame(dst []int16) bool {
	lead := s.refW - s.refR
	fresh := s.refSync || lead < 0 || lead > refMaxLead
	if fresh {
		s.refSync = false
		s.refR = s.refW - FrameSamples - refMargin
	}
	for i := range dst {
		if p := s.refR + int64(i); p >= 0 && p < s.refW {
			dst[i] = s.ref[p%refRing]
		} else {
			dst[i] = 0 // the speakers have not started, or are late
		}
	}
	s.refR += FrameSamples
	return fresh
}

func (s *Session) encodeFrame(raw []int16) {
	pcm := raw
	if s.aec != nil {
		s.mu.Lock()
		fresh := s.refFrame(s.aecRef[:])
		s.mu.Unlock()
		if fresh {
			s.aec.reset()
		}
		s.aec.Process(raw, s.aecRef[:], s.aecOut[:])
		pcm = s.aecOut[:]
	}
	s.vad.GateDb = float32(s.gateDb.Load())
	level := LevelDb(pcm)
	open, start := s.vad.Update(level)
	if s.muted.Load() {
		open = false
	} else {
		var p Packet
		p.Header = Header{VerCodec: VerCodec, Seq: s.seq, Predictor: s.enc.Predictor, StepIndex: s.enc.StepIndex}
		s.seq++
		EncodeFrame(&s.enc, pcm, p.Data[:])
		switch {
		case !open:
			if len(s.preRoll) == preRollFrames {
				s.preRoll = slices.Delete(s.preRoll, 0, 1)
			}
			s.preRoll = append(s.preRoll, p)
		case start:
			spurt := append(s.preRoll, p)
			spurt[0].Flags |= FlagStart
			for i := range spurt {
				s.publish(&spurt[i])
			}
			s.preRoll = spurt[:0]
		default:
			s.publish(&p)
		}
	}

	// raw, not pcm: a canceller's cut is no dead microphone.
	zero := !slices.ContainsFunc(raw, func(v int16) bool { return v != 0 })
	s.mu.Lock()
	s.level, s.floor, s.thresh = level, s.vad.FloorDb(), s.vad.ThresholdDb()
	changed := s.talking != open
	s.talking = open
	if zero {
		s.zeroRun++
		if s.zeroRun == zeroFramesErr && s.err == "" {
			s.err, s.zeroErr = ErrNoSignal.Error(), true
			changed = true
		}
	} else {
		s.zeroRun = 0
		if s.zeroErr {
			s.err, s.zeroErr = "", false
			changed = true
		}
	}
	s.mu.Unlock()
	if changed {
		s.notify()
	}
	s.encoded.Add(1)
}

// publish sends one packet, only while the link is up: nats.go would buffer the
// frames and send seconds of stale speech on reconnect.
func (s *Session) publish(p *Packet) {
	if s.nc == nil || !s.nc.IsConnected() {
		return
	}
	subject := config.VoiceSubject(s.cfg.GameID, s.cfg.PlayerID)
	if Channel(s.channel.Load()) == ChannelTeam && s.cfg.Team >= 0 {
		subject = config.VoiceTeamSubject(s.cfg.GameID, s.cfg.Team, s.cfg.PlayerID)
	}
	s.pubBuf = p.Marshal(s.pubBuf[:0])
	_ = s.nc.Publish(subject, s.pubBuf)
}

// notify calls OnChange, never with mu held: at once, or at the end of
// notifyMin since the last call, so that no edge is lost.
func (s *Session) notify() {
	if s.cfg.OnChange == nil {
		return
	}
	s.nmu.Lock()
	if s.notifyPending {
		s.nmu.Unlock()
		return
	}
	now := time.Now()
	if d := now.Sub(s.lastNotify); d < notifyMin {
		s.notifyPending = true
		s.nmu.Unlock()
		time.AfterFunc(notifyMin-d, func() {
			s.nmu.Lock()
			s.notifyPending = false
			s.lastNotify = time.Now()
			s.nmu.Unlock()
			s.cfg.OnChange()
		})
		return
	}
	s.lastNotify = now
	s.nmu.Unlock()
	s.cfg.OnChange()
}
