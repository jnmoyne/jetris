//go:build linux

package gamepad

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO stands in for the joystick node. pump must return when no record is
// waiting: the poll goroutine, and Stop with it, would hang otherwise.
func TestJoystickPump(t *testing.T) {
	path := filepath.Join(t.TempDir(), "js0")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	pad, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	d, err := openJoystick(path)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(d.fd)

	pump := func() error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- d.pump() }()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("pump is waiting for a record")
			return nil
		}
	}
	send := func(typ, num byte, value int16) {
		t.Helper()
		rec := binary.LittleEndian.AppendUint16(make([]byte, 4, 8), uint16(value))
		if _, err := pad.Write(append(rec, typ, num)); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want Raw) {
		t.Helper()
		if err := pump(); err != nil {
			t.Fatal(err)
		}
		if d.raw != want {
			t.Fatalf("raw = %+v, want %+v", d.raw, want)
		}
	}

	check(Raw{})
	send(jsEventButton|jsEventInit, 0, 1)
	send(jsEventButton, 8, 1)  // no button of ours
	send(jsEventButton, 40, 1) // past the table
	send(jsEventAxis, 0, -jsAxisMax)
	send(jsEventAxis, 2, -jsAxisMax) // a trigger at rest
	send(jsEventAxis, 5, jsAxisMax)
	send(jsEventAxis, 6, -jsAxisMax)
	check(Raw{Buttons: South.Bit() | DPadLeft.Bit(), LX: -1, RT: 1})
	send(jsEventButton, 0, 0)
	send(jsEventAxis, 6, jsAxisMax)
	check(Raw{Buttons: DPadRight.Bit(), LX: -1, RT: 1})

	pad.Close()
	if err := pump(); err == nil {
		t.Fatal("no error from a pad that is gone")
	}
}
