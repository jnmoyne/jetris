//go:build linux

package gamepad

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"syscall"
	"unsafe"
)

// The Linux backend: the kernel's joystick device, /dev/input/js0 to js3. It
// streams 8-byte records, {time u32; value s16; type u8; number u8}, one per
// change, and on open replays every control's state with jsEventInit set.
//
// Axes are the same for every driver: 0 and 1 the left stick, 2 and 5 the
// triggers, resting at -32767, 6 and 7 the D-pad. Buttons are not: the device's
// name picks the table.

const (
	jsEventButton = 0x01
	jsEventAxis   = 0x02
	jsEventInit   = 0x80
	jsAxisMax     = 32767

	jsNameLen  = 128
	jsiocgname = (2 << 30) | ('j' << 8) | 0x13 | (jsNameLen << 16) // JSIOCGNAME(jsNameLen)
)

const jsNoButton Button = 0xff

// Button by joydev number.
var (
	jsXboxButtons = []Button{South, East, West, North, LB, RB, Back, Start, jsNoButton, LStick, RStick}
	jsSonyButtons = []Button{South, East, North, West, LB, RB, LT, RT, Back, Start, jsNoButton, LStick, RStick}
)

// jsSonyNames are found in a PlayStation pad's name.
var jsSonyNames = []string{"Sony", "DualSense", "DualShock", "PLAYSTATION", "Wireless Controller"}

type linuxSource struct {
	*poller
	dev    *jsDevice // the poll goroutine's, until Stop has waited for it
	wait   int       // ticks until the next scan
	warned map[string]bool
}

// jsDevice is one open joystick node and the state its records built.
type jsDevice struct {
	fd      int
	name    string
	buttons []Button
	raw     Raw
	buf     [8 * 64]byte
}

// Open returns the platform's Source.
func Open() Source { return &linuxSource{poller: newPoller(), warned: map[string]bool{}} }

func (s *linuxSource) Start(wake func()) {
	s.setWake(wake)
	s.start(s.read)
}

const scanEvery = 250 // ticks: a second

func (s *linuxSource) read() (Raw, bool) {
	if s.dev == nil {
		if s.wait > 0 {
			s.wait--
			return Raw{}, false
		}
		if s.dev = s.scan(); s.dev == nil {
			s.wait = scanEvery
			return Raw{}, false
		}
	}
	if err := s.dev.pump(); err != nil {
		s.close()
		return Raw{}, false
	}
	return s.dev.raw, true
}

// scan opens the first joystick node that will open. Not every distribution lets
// the user.
func (s *linuxSource) scan() *jsDevice {
	for i := range 4 {
		path := fmt.Sprintf("/dev/input/js%d", i)
		d, err := openJoystick(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && !s.warned[path] {
				s.warned[path] = true
				log.Printf("gamepad: %s: %v", path, err)
			}
			continue
		}
		log.Printf("gamepad: %s: %q", path, d.name)
		return d
	}
	return nil
}

// openJoystick opens a bare descriptor: an os.File's Read would wait for the next
// record instead of failing with EAGAIN.
func openJoystick(path string) (*jsDevice, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var buf [jsNameLen]byte // stays empty when the ioctl fails
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), jsiocgname, uintptr(unsafe.Pointer(&buf[0])))
	name, _, _ := strings.Cut(string(buf[:]), "\x00")
	d := &jsDevice{fd: fd, name: name, buttons: jsXboxButtons}
	if slices.ContainsFunc(jsSonyNames, func(n string) bool { return strings.Contains(name, n) }) {
		d.buttons = jsSonyButtons
	}
	return d, nil
}

// pump folds every record waiting into raw. An error is the pad gone.
func (d *jsDevice) pump() error {
	for {
		n, err := syscall.Read(d.fd, d.buf[:])
		switch {
		case err == syscall.EAGAIN || err == syscall.EINTR:
			return nil
		case err != nil:
			return err
		case n == 0:
			return io.EOF
		}
		for rec := range slices.Chunk(d.buf[:n-n%8], 8) {
			value := int16(binary.LittleEndian.Uint16(rec[4:6]))
			num := int(rec[7])
			switch rec[6] &^ jsEventInit {
			case jsEventButton:
				if num < len(d.buttons) && d.buttons[num] != jsNoButton {
					d.set(d.buttons[num], value != 0)
				}
			case jsEventAxis:
				d.axis(num, value)
			}
		}
	}
}

func (d *jsDevice) set(b Button, on bool) {
	d.raw.Buttons &^= b.Bit()
	if on {
		d.raw.Buttons |= b.Bit()
	}
}

func (d *jsDevice) axis(num int, value int16) {
	v := float32(value) / jsAxisMax
	switch num {
	case 0:
		d.raw.LX = v
	case 1:
		d.raw.LY = v
	case 2:
		d.raw.LT = (v + 1) / 2
	case 5:
		d.raw.RT = (v + 1) / 2
	case 6:
		d.set(DPadLeft, value < 0)
		d.set(DPadRight, value > 0)
	case 7:
		d.set(DPadUp, value < 0)
		d.set(DPadDown, value > 0)
	}
}

func (s *linuxSource) close() {
	if s.dev != nil {
		_ = syscall.Close(s.dev.fd)
		s.dev = nil
	}
}

func (s *linuxSource) Stop() {
	s.poller.Stop()
	s.close()
}
