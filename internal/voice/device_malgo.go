//go:build !js && cgo

package voice

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/gen2brain/malgo"
)

// The desktop's audio is miniaudio, which converts between the wire's format and
// the hardware's. The speakers and the microphone are two devices, not a duplex
// one: the microphone opens only at the first unmute, and the two may run on
// different clocks.
//
// The release is a bare binary, so on macOS the microphone permission belongs
// to the terminal it was started from.

// malgoBackends is in priority order. Naming them leaves out the Null backend:
// a machine without a sound library must fail Open.
var malgoBackends = []malgo.Backend{
	malgo.BackendCoreaudio,
	malgo.BackendWasapi,
	malgo.BackendPulseaudio,
	malgo.BackendAlsa,
	malgo.BackendJack,
}

type malgoDevice struct {
	mu        sync.Mutex // guards everything below but the accumulators
	io        DeviceIO
	ctx       *malgo.AllocatedContext
	play      *malgo.Device
	cap       *malgo.Device // from the first SetCapture(true), kept across stops
	capturing bool

	// The accumulators, out and in, belong to each device's audio thread. The
	// callbacks must not take mu: SetCapture holds it across Start and Stop,
	// which wait for them.
	out    [FrameSamples]int16
	outPos int // next sample to play; FrameSamples once out is spent
	in     [FrameSamples]int16
	inPos  int
}

// NewDevice returns the desktop's audio.
func NewDevice() Device {
	return &malgoDevice{outPos: FrameSamples}
}

// malgoConfig is both devices' configuration: the wire's format, a frame per
// period. NoMMap keeps ALSA on its read/write path, where every plugin works.
func malgoConfig(kind malgo.DeviceType) malgo.DeviceConfig {
	cfg := malgo.DefaultDeviceConfig(kind)
	cfg.SampleRate = SampleRate
	cfg.PeriodSizeInFrames = FrameSamples
	cfg.Alsa.NoMMap = 1
	cfg.Playback.Format = malgo.FormatS16
	cfg.Playback.Channels = 1
	cfg.Capture.Format = malgo.FormatS16
	cfg.Capture.Channels = 1
	return cfg
}

func (d *malgoDevice) Open(io DeviceIO) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx != nil {
		return errors.New("voice: device already open")
	}
	d.io = io // even if this fails: a mute still reports to it
	ctx, err := malgo.InitContext(malgoBackends, malgo.ContextConfig{}, nil)
	if err != nil {
		return fmt.Errorf("voice: no audio backend: %w", err)
	}
	d.ctx, d.outPos = ctx, FrameSamples
	d.play, err = malgo.InitDevice(ctx.Context, malgoConfig(malgo.Playback), malgo.DeviceCallbacks{Data: d.onPlay})
	if err != nil {
		d.release()
		return fmt.Errorf("voice: open speakers: %w", err)
	}
	if err := d.play.Start(); err != nil {
		d.release()
		return fmt.Errorf("voice: start speakers: %w", err)
	}
	return nil
}

// onPlay serves periods of any size: the backend may not keep to a frame.
func (d *malgoDevice) onPlay(out, _ []byte, frameCount uint32) {
	for i := 0; i+1 < len(out); i += 2 {
		if d.outPos == FrameSamples {
			clear(d.out[:])
			d.io.Render(d.out[:])
			d.outPos = 0
		}
		binary.LittleEndian.PutUint16(out[i:], uint16(d.out[d.outPos]))
		d.outPos++
	}
}

func (d *malgoDevice) onCapture(_, in []byte, frameCount uint32) {
	for i := 0; i+1 < len(in); i += 2 {
		d.in[d.inPos] = int16(binary.LittleEndian.Uint16(in[i:]))
		d.inPos++
		if d.inPos == FrameSamples {
			d.io.Capture(d.in[:])
			d.inPos = 0
		}
	}
}

// SetCapture opens the microphone on a goroutine: that takes tens of
// milliseconds, and the UI is calling. Closing is immediate, so that an open on
// its way does not outrun a mute. Never call it from an audio callback.
func (d *malgoDevice) SetCapture(on bool) {
	if on {
		go d.applyCapture(true)
	} else {
		d.applyCapture(false)
	}
}

func (d *malgoDevice) applyCapture(on bool) {
	d.mu.Lock()
	err := d.setCapture(on)
	io, open := d.io, d.capturing
	d.mu.Unlock()
	io.CaptureState(open, err)
}

// setCapture runs under mu.
func (d *malgoDevice) setCapture(on bool) error {
	if !on {
		if d.capturing {
			// Still initialised, so that the next unmute is instant.
			_ = d.cap.Stop()
		}
		d.capturing = false
		return nil
	}
	if d.capturing {
		return nil
	}
	if d.ctx == nil {
		return errors.New("the audio device is not open")
	}
	if d.cap == nil {
		dev, err := malgo.InitDevice(d.ctx.Context, malgoConfig(malgo.Capture), malgo.DeviceCallbacks{Data: d.onCapture})
		if err != nil {
			return micError(err)
		}
		d.cap = dev
	}
	if err := d.cap.Start(); err != nil {
		// Unplugged, say: the next attempt starts from a fresh init.
		d.cap.Uninit()
		d.cap = nil
		return micError(err)
	}
	d.capturing = true
	return nil
}

// micError is what the player reads.
func micError(err error) error {
	switch {
	case errors.Is(err, malgo.ErrNoDevice):
		return errors.New("no microphone found")
	case errors.Is(err, malgo.ErrAccessDenied):
		return errors.New("microphone access denied")
	}
	return fmt.Errorf("could not open the microphone: %v", err)
}

// Close releases everything. Idempotent. Never call it from an audio callback,
// which it waits for.
func (d *malgoDevice) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.release()
}

// release runs under mu. The context must outlive its devices.
func (d *malgoDevice) release() {
	if d.cap != nil {
		d.cap.Uninit()
		d.cap = nil
	}
	d.capturing = false
	if d.play != nil {
		d.play.Uninit()
		d.play = nil
	}
	if d.ctx != nil {
		_ = d.ctx.Uninit()
		d.ctx.Free()
		d.ctx = nil
	}
}
