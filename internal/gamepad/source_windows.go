//go:build windows

package gamepad

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Windows backend: XInput, without cgo, which the arm64 build does not have.
// It knows Xbox pads and what presents itself as one, not a PlayStation pad. The
// first connected of the four slots drives.

const (
	xiDPadUp        = 0x0001
	xiDPadDown      = 0x0002
	xiDPadLeft      = 0x0004
	xiDPadRight     = 0x0008
	xiStart         = 0x0010
	xiBack          = 0x0020
	xiLeftThumb     = 0x0040
	xiRightThumb    = 0x0080
	xiLeftShoulder  = 0x0100
	xiRightShoulder = 0x0200
	xiA             = 0x1000
	xiB             = 0x2000
	xiX             = 0x4000
	xiY             = 0x8000
)

var xiButtons = []struct {
	bit uint16
	b   Button
}{
	{xiDPadUp, DPadUp}, {xiDPadDown, DPadDown}, {xiDPadLeft, DPadLeft}, {xiDPadRight, DPadRight},
	{xiA, South}, {xiB, East}, {xiX, West}, {xiY, North},
	{xiLeftShoulder, LB}, {xiRightShoulder, RB},
	{xiBack, Back}, {xiStart, Start}, {xiLeftThumb, LStick}, {xiRightThumb, RStick},
}

// xinputState is XINPUT_STATE.
type xinputState struct {
	packet  uint32
	buttons uint16
	lt, rt  uint8
	lx, ly  int16
	rx, ry  int16
}

type windowsSource struct {
	*poller
	getState *windows.LazyProc
	slot     int // the slot driving, -1 for none
	retry    int // ticks until the empty slots are asked again
}

// Open returns the platform's Source.
func Open() Source {
	s := &windowsSource{poller: newPoller(), slot: -1}
	for _, name := range []string{"xinput1_4.dll", "xinput9_1_0.dll"} {
		proc := windows.NewLazySystemDLL(name).NewProc("XInputGetState")
		if proc.Find() == nil {
			s.getState = proc
			break
		}
	}
	return s
}

func (s *windowsSource) Start(wake func()) {
	s.setWake(wake)
	if s.getState == nil {
		return // no XInput: never a pad
	}
	s.start(s.read)
}

// scanEvery is a second of ticks: an empty slot is slow to answer.
const scanEvery = 250

func (s *windowsSource) read() (Raw, bool) {
	var st xinputState
	if s.slot >= 0 {
		if s.query(s.slot, &st) {
			return st.decode(), true
		}
		s.slot, s.retry = -1, scanEvery
		return Raw{}, false
	}
	if s.retry > 0 {
		s.retry--
		return Raw{}, false
	}
	s.retry = scanEvery
	for i := range 4 {
		if s.query(i, &st) {
			s.slot = i
			return st.decode(), true
		}
	}
	return Raw{}, false
}

// query asks one slot, and reports whether there is a pad.
func (s *windowsSource) query(slot int, st *xinputState) bool {
	r, _, _ := s.getState.Call(uintptr(slot), uintptr(unsafe.Pointer(st)))
	return r == 0
}

func (st xinputState) decode() Raw {
	r := Raw{
		LX: float32(st.lx) / 32767,
		LY: -float32(st.ly) / 32767, // XInput's +Y is up
		LT: float32(st.lt) / 255,
		RT: float32(st.rt) / 255,
	}
	for _, x := range xiButtons {
		if st.buttons&x.bit != 0 {
			r.Buttons |= x.b.Bit()
		}
	}
	return r
}
