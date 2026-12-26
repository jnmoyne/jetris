//go:build !js && cgo

package voice

import (
	"os"
	"testing"
	"time"

	"github.com/gen2brain/malgo"
)

// A machine without a sound library: Open fails, and a mute still answers.
func TestMalgoNoBackend(t *testing.T) {
	defer func(b []malgo.Backend) { malgoBackends = b }(malgoBackends)
	malgoBackends = []malgo.Backend{malgo.BackendCustom}
	dev, answers := NewDevice(), 0
	if err := dev.Open(DeviceIO{CaptureState: func(bool, error) { answers++ }}); err == nil {
		t.Fatal("opened without a backend")
	}
	dev.SetCapture(false)
	dev.Close()
	if answers != 1 {
		t.Fatalf("%d answers to a mute, want 1", answers)
	}
}

// TestMalgoSpeakers opens the machine's real speakers, so only when asked.
func TestMalgoSpeakers(t *testing.T) {
	if os.Getenv("JETRIS_AUDIO_TEST") == "" {
		t.Skip("set JETRIS_AUDIO_TEST=1 to open the real speakers")
	}
	dev := NewDevice()
	rendered := make(chan struct{}, 1)
	err := dev.Open(DeviceIO{
		Render: func(out []int16) {
			select {
			case rendered <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("open speakers: %v", err)
	}
	defer dev.Close()
	select {
	case <-rendered:
	case <-time.After(2 * time.Second):
		t.Fatal("the speakers never asked for a frame")
	}
}
