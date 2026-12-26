package voice

import (
	"context"
	"errors"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"jetris/internal/config"
	"jetris/internal/testutil"
)

// rig is a session on a real server and a fake device.
type rig struct {
	nc   *nats.Conn
	dev  *FakeDevice
	sess *Session
}

func startRig(t *testing.T, url string, cfg Config) *rig {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	dev := &FakeDevice{}
	s := New(cfg, dev)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := s.Start(ctx, nc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return &rig{nc: nc, dev: dev, sess: s}
}

// speak feeds the frames to the microphone, paced: the far side's jitter buffer
// has to see a stream.
func (r *rig) speak(frames [][]int16) {
	for _, f := range frames {
		r.dev.Feed(f)
		time.Sleep(4 * time.Millisecond)
	}
}

// hears reports whether n frames of the speakers hold any sound.
func (r *rig) hears(n int) bool {
	for i := 0; i < n; i++ {
		if LevelDb(r.dev.Pull()) > -40 {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func speakerIDs(s Snapshot) []string {
	var ids []string
	for _, sp := range s.Speakers {
		ids = append(ids, sp.ID)
	}
	return ids
}

func TestSessionAliceToBob(t *testing.T) {
	url, _ := testutil.StartServer(t)
	game := "game-1"
	alice := startRig(t, url, Config{GameID: game, PlayerID: "alice", Team: -1, GateDb: 0, Listen: true})
	bob := startRig(t, url, Config{GameID: game, PlayerID: "bob", Team: -1, GateDb: 12, Listen: true})

	sent := tap(t, bob.nc, config.VoiceAnySubjectFilter(game))

	alice.sess.SetMuted(false)
	if alice.sess.Muted() || !alice.dev.Capturing() {
		t.Fatal("unmuting did not open the fake microphone")
	}
	alice.speak(SineFrames(440, -20, 50))

	eventually(t, "bob to receive alice's packets", func() bool { return len(sent.all()) >= 50 })
	for i, p := range sent.all() {
		if (p.Flags&FlagStart != 0) != (i == 0) {
			t.Fatalf("packet %d has flags %#x, want the start flag on the first alone", i, p.Flags)
		}
	}
	if !bob.hears(60) {
		t.Fatal("bob's speakers stayed silent while alice talked")
	}
	if ids := speakerIDs(bob.sess.Snapshot()); len(ids) != 1 || ids[0] != "alice" {
		t.Fatalf("bob's speakers = %v, want [alice]", ids)
	}
	if sp := bob.sess.Snapshot().Speakers[0]; sp.Team != -1 {
		t.Fatalf("alice was heard in room %d, want the all room (-1)", sp.Team)
	}
	if ids := speakerIDs(alice.sess.Snapshot()); len(ids) != 0 {
		t.Fatalf("alice lists %v as speaking — her own frames came back", ids)
	}
	if snap := alice.sess.Snapshot(); !snap.Talking || !snap.Capturing {
		t.Fatalf("alice's snapshot = %+v, want talking on an open mic", snap)
	}
	eventually(t, "the speaker mark to expire", func() bool { return len(bob.sess.Snapshot().Speakers) == 0 })
}

// Silence publishes nothing; an onset goes out after the two frames before it.
func TestSessionGateAndPreRoll(t *testing.T) {
	url, _ := testutil.StartServer(t)
	game := "game-2"
	alice := startRig(t, url, Config{GameID: game, PlayerID: "alice", Team: -1, GateDb: 12, Listen: true})

	sent := tap(t, alice.nc, config.VoiceSubjectFilter(game))

	alice.sess.SetMuted(false)
	// A quiet room, long enough for the floor to settle; then a voice.
	alice.speak(SineFrames(200, -70, 40))
	time.Sleep(50 * time.Millisecond)
	if n := len(sent.all()); n != 0 {
		t.Fatalf("%d packets published from a quiet room", n)
	}
	if alice.sess.Snapshot().Talking {
		t.Fatal("the gate opened on room noise")
	}
	alice.speak(SineFrames(440, -20, 20))
	eventually(t, "the onset to publish", func() bool { return len(sent.all()) >= 20 })
	got := sent.all()
	if got[0].Flags&FlagStart == 0 {
		t.Fatal("the first published packet does not open the spurt")
	}
	if got[2].Seq != got[0].Seq+2 {
		t.Fatalf("pre-roll seqs %d,%d,%d are not consecutive", got[0].Seq, got[1].Seq, got[2].Seq)
	}
	var pcm [FrameSamples]int16
	DecodeFrame(CodecState{Predictor: got[0].Predictor, StepIndex: got[0].StepIndex}, got[0].Data[:], pcm[:])
	if LevelDb(pcm[:]) > -50 {
		t.Fatalf("the first published packet is loud (%.1f dBFS): not a pre-roll frame", LevelDb(pcm[:]))
	}
	DecodeFrame(CodecState{Predictor: got[2].Predictor, StepIndex: got[2].StepIndex}, got[2].Data[:], pcm[:])
	if LevelDb(pcm[:]) < -30 {
		t.Fatalf("the third published packet is quiet (%.1f dBFS): not the onset", LevelDb(pcm[:]))
	}
	for i := 1; i < len(got); i++ {
		if got[i].Flags&FlagStart != 0 {
			t.Fatalf("packet %d carries a second start flag", i)
		}
	}
}

// A team's room reaches teammates and spectators, not the other team.
func TestSessionTeamRooms(t *testing.T) {
	url, _ := testutil.StartServer(t)
	game := "game-3"
	alice := startRig(t, url, Config{GameID: game, PlayerID: "alice", Team: 0, GateDb: 0, Listen: true})
	bob := startRig(t, url, Config{GameID: game, PlayerID: "bob", Team: 1, GateDb: 0, Listen: true})
	carol := startRig(t, url, Config{GameID: game, PlayerID: "carol", Team: 0, GateDb: 0, Listen: true})
	dave := startRig(t, url, Config{GameID: game, PlayerID: "dave", Team: -1, Spectator: true, GateDb: 0, Listen: true})

	if alice.sess.Snapshot().Channel != ChannelTeam {
		t.Fatal("a seated player in a teams game does not start in the team room")
	}
	alice.sess.SetMuted(false)
	alice.speak(SineFrames(440, -20, 30))
	eventually(t, "carol to hear alice", func() bool { return len(carol.sess.Snapshot().Speakers) == 1 })
	if sp := carol.sess.Snapshot().Speakers[0]; sp.ID != "alice" || sp.Team != 0 {
		t.Fatalf("carol hears %+v, want alice in team 0's room", sp)
	}
	if !dave.hears(40) {
		t.Fatal("the spectator did not hear the team room")
	}
	if ids := speakerIDs(bob.sess.Snapshot()); len(ids) != 0 {
		t.Fatalf("bob on the other team hears %v", ids)
	}

	alice.sess.SetChannel(ChannelAll)
	eventually(t, "the team-room mark to expire", func() bool { return len(carol.sess.Snapshot().Speakers) == 0 })
	alice.speak(SineFrames(440, -20, 30))
	eventually(t, "bob to hear alice in the all room", func() bool {
		s := bob.sess.Snapshot()
		return len(s.Speakers) == 1 && s.Speakers[0].Team == -1
	})
	if !bob.hears(40) {
		t.Fatal("bob's speakers stayed silent on the all room")
	}
	// A spectator talks to everyone.
	dave.sess.SetMuted(false)
	dave.speak(SineFrames(440, -20, 30))
	eventually(t, "alice to hear the spectator", func() bool {
		_, ok := alice.sess.Snapshot().Speaking("dave")
		return ok
	})
}

// Without a connection: a refused microphone, "Play voice" off, and a device
// that does not open.
func TestSessionOffline(t *testing.T) {
	dev := &FakeDevice{CaptureErr: errors.New("microphone permission denied")}
	s := New(Config{GameID: "g", PlayerID: "alice", Team: -1, GateDb: 12, Listen: true}, dev)
	if err := s.Start(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if !s.Muted() {
		t.Fatal("a new session is not muted")
	}
	s.SetMuted(false)
	if !s.Muted() {
		t.Fatal("a refused microphone left the player unmuted")
	}
	if snap := s.Snapshot(); snap.Err != "microphone permission denied" || snap.Opening || snap.Capturing {
		t.Fatalf("snapshot after a refusal = %+v", snap)
	}

	var p Packet
	p.Header = Header{VerCodec: VerCodec, Flags: FlagStart}
	tone := SineFrames(440, -12, 4)
	var st CodecState
	now := time.Now()
	for i, f := range tone {
		p.Seq = uint16(i)
		p.Predictor, p.StepIndex = st.Predictor, st.StepIndex
		EncodeFrame(&st, f, p.Data[:])
		s.Receive(config.VoiceSubject("g", "bob"), p.Marshal(nil), now)
		p.Flags = 0
	}
	s.Receive(config.VoiceSubject("g", "alice"), p.Marshal(nil), now) // her own: dropped
	s.Receive("jetris.flash.g.bob", p.Marshal(nil), now)              // not a voice subject: dropped
	s.Receive(config.VoiceSubject("g", "eve"), []byte("junk"), now)   // not a packet: dropped
	snap := s.Snapshot()
	if ids := speakerIDs(snap); len(ids) != 1 || ids[0] != "bob" {
		t.Fatalf("speakers = %v, want [bob]", ids)
	}
	if snap.NextExpiry.IsZero() {
		t.Fatal("a speaker without an expiry")
	}
	heard := false
	for i := 0; i < 4; i++ {
		if LevelDb(dev.Pull()) > -40 {
			heard = true
		}
	}
	if !heard {
		t.Fatal("bob's frames were not rendered")
	}
	s.SetListen(false)
	for i, f := range tone {
		p.Seq = uint16(4 + i)
		p.Predictor, p.StepIndex = st.Predictor, st.StepIndex
		EncodeFrame(&st, f, p.Data[:])
		s.Receive(config.VoiceSubject("g", "bob"), p.Marshal(nil), time.Now())
	}
	for i := 0; i < 4; i++ {
		if LevelDb(dev.Pull()) > -90 {
			t.Fatal("Play voice off still rendered bob")
		}
	}
	if _, ok := s.Snapshot().Speaking("bob"); !ok {
		t.Fatal("Play voice off dropped the speaker mark")
	}

	none := New(Config{GameID: "g", PlayerID: "alice", Team: -1}, &FakeDevice{OpenErr: ErrUnavailable})
	if err := none.Start(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	defer none.Stop()
	none.SetMuted(false)
	if snap := none.Snapshot(); snap.Err != ErrUnavailable.Error() || !snap.Muted {
		t.Fatalf("snapshot without audio = %+v", snap)
	}
}

// Stopping is idempotent, and so is the context's end.
func TestSessionStop(t *testing.T) {
	dev := &FakeDevice{}
	s := New(Config{GameID: "g", PlayerID: "alice", Team: -1}, dev)
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	s.SetMuted(false)
	cancel()
	eventually(t, "the session to stop on its context", func() bool { return !dev.Capturing() })
	s.Stop()
	s.Stop()
	s.SetMuted(false)
	if dev.Capturing() {
		t.Fatal("unmuting a stopped session opened the microphone")
	}
}

type packets struct {
	mu   sync.Mutex
	pkts []Packet
}

func (c *packets) all() []Packet {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.pkts)
}

// tap collects the packets sent to filter, in order.
func tap(t *testing.T, nc *nats.Conn, filter string) *packets {
	t.Helper()
	var c packets
	if _, err := nc.Subscribe(filter, func(m *nats.Msg) {
		p, err := Unmarshal(m.Data)
		if err != nil {
			t.Errorf("bad packet on %s: %v", m.Subject, err)
			return
		}
		c.mu.Lock()
		c.pkts = append(c.pkts, p)
		c.mu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	return &c
}

// Alice, in the lobby's room, is neither heard nor listed in a game's.
func TestVoiceRoomsDoNotLeak(t *testing.T) {
	url, _ := testutil.StartServer(t)
	alice := startRig(t, url, Config{GameID: config.LobbyVoiceRoom, PlayerID: "alice", Team: -1, GateDb: 0, Listen: true})
	carol := startRig(t, url, Config{GameID: config.LobbyVoiceRoom, PlayerID: "carol", Team: -1, GateDb: 0, Listen: true})
	bob := startRig(t, url, Config{GameID: "game-7", PlayerID: "bob", Team: -1, GateDb: 0, Listen: true})
	spec := startRig(t, url, Config{GameID: "game-7", PlayerID: "spec", Spectator: true, Team: -1, GateDb: 0, Listen: true})

	alice.sess.SetMuted(false)
	alice.speak(SineFrames(440, -20, 50))
	if !carol.hears(60) {
		t.Fatal("carol, in the lobby room with alice, did not hear her")
	}
	if ids := speakerIDs(carol.sess.Snapshot()); len(ids) != 1 || ids[0] != "alice" {
		t.Fatalf("carol's speakers = %v, want [alice]", ids)
	}
	for _, r := range []struct {
		name string
		rig  *rig
	}{{"bob, a player in a game", bob}, {"the game's spectator", spec}} {
		if r.rig.hears(20) {
			t.Fatalf("%s heard the lobby's voice", r.name)
		}
		if ids := speakerIDs(r.rig.sess.Snapshot()); len(ids) != 0 {
			t.Fatalf("%s lists %v as speaking — the lobby leaked into the game", r.name, ids)
		}
	}
}

// echoRoom is a desktop on speakers: bob's voice (far) arrives as packets, and
// the room hands what is played back to the microphone 60 ms late, with the
// player's own voice (near). It reports, frame by frame, whether the gate was
// open.
func echoRoom(t *testing.T, s *Session, dev *FakeDevice, far, near []float64) []bool {
	t.Helper()
	rng := rand.New(rand.NewSource(11))
	path := newRoom(rng, 960, 1600, -6)
	n := len(far) / FrameSamples
	played := make([]float64, 0, len(far))
	talking := make([]bool, n)
	var st CodecState
	pcm := make([]int16, FrameSamples)
	mic := make([]int16, FrameSamples)
	for f := 0; f < n; f++ {
		var p Packet
		p.Header = Header{VerCodec: VerCodec, Seq: uint16(f), Predictor: st.Predictor, StepIndex: st.StepIndex}
		if f == 0 {
			p.Flags |= FlagStart
		}
		for i := range pcm {
			pcm[i] = clamp16(far[f*FrameSamples+i])
		}
		EncodeFrame(&st, pcm, p.Data[:])
		s.Receive(config.VoiceSubject("echo", "bob"), p.Marshal(nil), time.Now())
		for _, v := range dev.Pull() {
			played = append(played, float64(v))
		}
		for i := range mic {
			k := f*FrameSamples + i
			mic[i] = clamp16(path.echo(played, k) + near[k] + 3*rng.NormFloat64())
		}
		dev.Feed(mic)
		deadline := time.Now().Add(3 * time.Second)
		for s.encoded.Load() < uint64(f+1) {
			if time.Now().After(deadline) {
				t.Fatalf("frame %d never went through the encode loop", f)
			}
			time.Sleep(50 * time.Microsecond)
		}
		talking[f] = s.Snapshot().Talking
	}
	return talking
}

// On a raw microphone the session cancels the room's echo: bob's voice coming
// back does not open the gate, and the player's own, over it, does.
func TestSessionCancelsTheRoomsEcho(t *testing.T) {
	rng := rand.New(rand.NewSource(12))
	n := 7 * SampleRate
	far := talk(rng, n, 3000)
	near := silence(n)
	copy(near[5*SampleRate:], talk(rng, 2*SampleRate, 1500))
	run := func(dev *FakeDevice) []bool {
		// GateDb 12 is the default gate (prefs.DefaultGateDb).
		s := New(Config{GameID: "echo", PlayerID: "alice", Team: -1, GateDb: 12, Listen: true}, dev)
		if err := s.Start(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Stop)
		s.SetMuted(false)
		return echoRoom(t, s, dev, far, near)
	}
	openings := func(talking []bool, from, to float64) int {
		a, b := int(from*SampleRate)/FrameSamples, int(to*SampleRate)/FrameSamples
		k := 0
		for f := max(a, 1); f < b; f++ {
			if talking[f] && !talking[f-1] {
				k++
			}
		}
		return k
	}
	open := func(talking []bool, from, to float64) float64 {
		a, b := int(from*SampleRate)/FrameSamples, int(to*SampleRate)/FrameSamples
		k := 0
		for _, on := range talking[a:b] {
			if on {
				k++
			}
		}
		return float64(k) / float64(b-a)
	}
	cancelled := run(&FakeDevice{RawMic: true})
	trusted := run(&FakeDevice{})
	for s := 0; s < 7; s++ {
		t.Logf("second %d: gate open on %.0f%% of frames cancelled, %.0f%% not", s,
			100*open(cancelled, float64(s), float64(s+1)), 100*open(trusted, float64(s), float64(s+1)))
	}
	if got := open(trusted, 1, 5); got < 0.3 {
		t.Fatalf("with nothing cancelled the echo opened the gate on %.0f%% of frames: the room is too quiet to test anything", 100*got)
	}
	// A faint blip may get through while it learns the room.
	if got := openings(cancelled, 0, 2); got > 1 {
		t.Errorf("while the canceller learned the room bob's echo opened the gate %d times, want at most once", got)
	}
	if got := openings(cancelled, 2, 5); got > 0 {
		t.Errorf("once the canceller had learned the room bob's echo opened the gate %d times, want never", got)
	}
	if got := open(cancelled, 5.5, 7); got < 0.6 {
		t.Errorf("the player talking over bob opened the gate on %.0f%% of frames, want most", 100*got)
	}
}
