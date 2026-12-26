package voice

import (
	"errors"
	"math"
	"sync"
)

// DeviceIO is what a Device calls. Capture and Render run on its audio thread:
// they must not block or allocate.
type DeviceIO struct {
	// Capture takes one frame from the microphone, in a slice that is reused.
	Capture func(pcm []int16)
	// Render fills one frame to play. out arrives zeroed.
	Render func(out []int16)
	// CaptureState reports the outcome of a SetCapture, on any goroutine and
	// maybe long after it: there can be a permission prompt.
	CaptureState func(open bool, err error)
	// Notice is a one-line status, "" to clear it.
	Notice func(msg string)
}

// Device is the platform's audio: the speakers from Open, which never prompts,
// and the microphone from SetCapture, which may.
type Device interface {
	Open(io DeviceIO) error
	SetCapture(on bool)
	Close()
}

// echoCancelling is a Device whose microphone comes echo-cancelled already. On
// any other the Session runs its own canceller.
type echoCancelling interface {
	CancelsEcho() bool
}

// ErrUnavailable is Open's error in a build without audio.
var ErrUnavailable = errors.New("voice is not available in this build")

// FakeDevice is a Device for tests, here and in the UI: Feed is the
// microphone, Pull the speakers.
type FakeDevice struct {
	OpenErr    error
	CaptureErr error // fails every SetCapture(true)
	RawMic     bool  // no echo cancellation of its own

	mu        sync.Mutex
	io        DeviceIO
	open      bool
	capturing bool
}

func (f *FakeDevice) Open(io DeviceIO) error {
	if f.OpenErr != nil {
		return f.OpenErr
	}
	f.mu.Lock()
	f.io, f.open = io, true
	f.mu.Unlock()
	return nil
}

func (f *FakeDevice) SetCapture(on bool) {
	f.mu.Lock()
	io := f.io
	err := f.CaptureErr
	if on && err != nil {
		on = false
	}
	f.capturing = on
	f.mu.Unlock()
	if io.CaptureState != nil {
		io.CaptureState(on, err)
	}
}

func (f *FakeDevice) Close() {
	f.mu.Lock()
	f.open, f.capturing = false, false
	f.mu.Unlock()
}

func (f *FakeDevice) Capturing() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.capturing
}

func (f *FakeDevice) CancelsEcho() bool { return !f.RawMic }

// Feed delivers one frame, if the microphone is open.
func (f *FakeDevice) Feed(pcm []int16) {
	f.mu.Lock()
	io, on := f.io, f.capturing
	f.mu.Unlock()
	if on {
		io.Capture(pcm)
	}
}

// Pull asks for one frame.
func (f *FakeDevice) Pull() []int16 {
	out := make([]int16, FrameSamples)
	f.mu.Lock()
	io, open := f.io, f.open
	f.mu.Unlock()
	if open {
		io.Render(out)
	}
	return out
}

// SineFrames is n frames of a sine at hz, peaking at dbfs.
func SineFrames(hz, dbfs float64, n int) [][]int16 {
	amp := 32767 * math.Pow(10, dbfs/20)
	frames := make([][]int16, n)
	for f := range frames {
		frames[f] = make([]int16, FrameSamples)
		for i := range frames[f] {
			t := float64(f*FrameSamples+i) / SampleRate
			frames[f][i] = int16(amp * math.Sin(2*math.Pi*hz*t))
		}
	}
	return frames
}
