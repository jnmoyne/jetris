package gamepad

import (
	"slices"
	"testing"
)

func expect(t *testing.T, what string, got []Event, want ...Event) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: edges %v, want %v", what, got, want)
	}
}

func TestDigitizerButtons(t *testing.T) {
	var d digitizer
	both := Raw{Buttons: South.Bit() | DPadLeft.Bit()}
	expect(t, "press", d.update(both), Event{DPadLeft, true}, Event{South, true})
	expect(t, "the same reading", d.update(both))
	expect(t, "release", d.update(Raw{Buttons: South.Bit()}), Event{DPadLeft, false})
}

func TestDigitizerStickHysteresis(t *testing.T) {
	var d digitizer
	expect(t, "under the threshold", d.update(Raw{LX: -0.4}))
	expect(t, "past it", d.update(Raw{LX: -0.6}), Event{StickLeft, true})
	expect(t, "inside the band", d.update(Raw{LX: -0.4}))
	expect(t, "back inside off", d.update(Raw{LX: -0.2}), Event{StickLeft, false})
	d.update(Raw{LX: -1})
	expect(t, "a swing across", d.update(Raw{LX: 1}), Event{StickLeft, false}, Event{StickRight, true})

	var e digitizer
	expect(t, "up", e.update(Raw{LY: -1}), Event{StickUp, true})
	expect(t, "down", e.update(Raw{LY: 1}), Event{StickUp, false}, Event{StickDown, true})
}

func TestDigitizerTriggers(t *testing.T) {
	var d digitizer
	expect(t, "a light pull", d.update(Raw{RT: 0.4}))
	expect(t, "a pull", d.update(Raw{RT: 0.7}), Event{RT, true})
	expect(t, "eased inside the band", d.update(Raw{RT: 0.4}))
	expect(t, "let go", d.update(Raw{RT: 0.1}), Event{RT, false})
	expect(t, "a digital pull", d.update(Raw{Buttons: LT.Bit()}), Event{LT, true})
	expect(t, "digital let go", d.update(Raw{}), Event{LT, false})
}

func TestDigitizerDPadAndStick(t *testing.T) {
	var d digitizer
	expect(t, "both left", d.update(Raw{Buttons: DPadLeft.Bit(), LX: -1}), Event{DPadLeft, true}, Event{StickLeft, true})
	expect(t, "the D-pad up", d.update(Raw{LX: -1}), Event{DPadLeft, false})
}

func TestDigitizerReleaseAll(t *testing.T) {
	var d digitizer
	d.update(Raw{Buttons: East.Bit() | RB.Bit(), LX: 1})
	expect(t, "unplugged", d.releaseAll(), Event{East, false}, Event{RB, false}, Event{StickRight, false})
	expect(t, "again", d.releaseAll())
}

// push wakes once per batch, kick only while something waits.
func TestQueue(t *testing.T) {
	var q queue
	wakes := 0
	q.setWake(func() { wakes++ })
	q.push(nil)
	if wakes != 0 {
		t.Fatal("an empty push woke")
	}
	q.push([]Event{{South, true}})
	q.push([]Event{{South, false}})
	if wakes != 2 || !q.Pending() {
		t.Fatalf("wakes=%d pending=%v after two pushes", wakes, q.Pending())
	}
	q.kick()
	if wakes != 3 {
		t.Fatal("kick with edges waiting did not wake")
	}
	expect(t, "Drain", q.Drain(), Event{South, true}, Event{South, false})
	if q.Pending() || q.Drain() != nil {
		t.Fatal("Drain left something")
	}
	q.kick()
	if wakes != 3 {
		t.Fatal("kick with nothing waiting woke")
	}
}

// A pad coming and going: connected, its edges, and let go of on unplug.
func TestPollerTick(t *testing.T) {
	p := newPoller()
	p.tick(Raw{}, false)
	if p.Connected() {
		t.Fatal("connected without a pad")
	}
	p.tick(Raw{Buttons: South.Bit()}, true)
	if !p.Connected() {
		t.Fatal("not connected")
	}
	p.tick(Raw{}, false)
	if p.Connected() {
		t.Fatal("connected after the unplug")
	}
	expect(t, "Drain", p.Drain(), Event{South, true}, Event{South, false})
	p.Stop() // never started
	p.Stop()
}
