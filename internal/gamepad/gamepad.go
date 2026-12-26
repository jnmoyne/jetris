// Package gamepad reads game controllers, which Gio does not: each platform's
// source_*.go takes readings (Raw), one digitizer makes button edges of them, and
// the UI drains those once a frame (Source).
//
// Gio drops an Invalidate made while a frame is running, so waking the window
// once per edge is not enough: a backend wakes it on every tick while edges wait
// (queue.kick).
package gamepad

import (
	"fmt"
	"sync"
	"time"
)

// Button is one control on the pad, named by its place: South is A on an Xbox
// pad and ✕ on a PlayStation one. The left stick's four directions are buttons
// too.
type Button uint8

const (
	DPadUp Button = iota
	DPadDown
	DPadLeft
	DPadRight
	South
	East
	West
	North
	LB
	RB
	LT
	RT
	Back
	Start
	LStick
	RStick
	StickUp
	StickDown
	StickLeft
	StickRight
	buttonCount
)

var buttonNames = [...]string{
	DPadUp: "dpad-up", DPadDown: "dpad-down", DPadLeft: "dpad-left", DPadRight: "dpad-right",
	South: "south", East: "east", West: "west", North: "north",
	LB: "lb", RB: "rb", LT: "lt", RT: "rt",
	Back: "back", Start: "start", LStick: "lstick", RStick: "rstick",
	StickUp: "stick-up", StickDown: "stick-down", StickLeft: "stick-left", StickRight: "stick-right",
}

func (b Button) String() string {
	if int(b) < len(buttonNames) {
		return buttonNames[b]
	}
	return fmt.Sprintf("button(%d)", uint8(b))
}

// Bit is b's bit in Raw.Buttons.
func (b Button) Bit() uint32 { return 1 << b }

// Event is one edge: a button went down (Pressed) or came up.
type Event struct {
	Button  Button
	Pressed bool
}

// Raw is one reading of the pad.
type Raw struct {
	Buttons uint32  // the Bit of each digital button down, digital triggers included
	LX, LY  float32 // the left stick, -1..1, LY -1 up
	LT, RT  float32 // the triggers' travel, 0..1, where reported
}

// Source is a controller as the UI sees it.
type Source interface {
	Start(wake func())
	Drain() []Event // the edges since the last Drain, in order
	Pending() bool  // edges are waiting
	Connected() bool
	Stop() // idempotent
}

// queue is the edges waiting for the UI.
type queue struct {
	mu        sync.Mutex
	evs       []Event
	connected bool
	wake      func()
}

func (q *queue) setWake(wake func()) {
	q.mu.Lock()
	q.wake = wake
	q.mu.Unlock()
}

// push appends evs and wakes the window for them.
func (q *queue) push(evs []Event) {
	if len(evs) == 0 {
		return
	}
	q.mu.Lock()
	q.evs = append(q.evs, evs...)
	q.mu.Unlock()
	q.kick()
}

// kick wakes the window if edges are waiting.
func (q *queue) kick() {
	q.mu.Lock()
	pending := len(q.evs) > 0
	wake := q.wake
	q.mu.Unlock()
	if pending && wake != nil {
		wake()
	}
}

func (q *queue) Drain() []Event {
	q.mu.Lock()
	defer q.mu.Unlock()
	evs := q.evs
	q.evs = nil
	return evs
}

func (q *queue) Pending() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.evs) > 0
}

func (q *queue) Connected() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.connected
}

func (q *queue) setConnected(on bool) {
	q.mu.Lock()
	q.connected = on
	q.mu.Unlock()
}

// FakeSource is a Source for the UI's tests.
type FakeSource struct{ queue }

func (f *FakeSource) Start(wake func())    { f.setWake(wake) }
func (f *FakeSource) Stop()                {}
func (f *FakeSource) Queue(evs ...Event)   { f.push(evs) }
func (f *FakeSource) SetConnected(on bool) { f.setConnected(on) }

func (f *FakeSource) Press(b Button)   { f.Queue(Event{Button: b, Pressed: true}) }
func (f *FakeSource) Release(b Button) { f.Queue(Event{Button: b, Pressed: false}) }

// poller is what every backend reads the pad with, on a goroutine (start) or, in
// the browser, on each animation frame (tick).
type poller struct {
	queue
	d    digitizer
	once sync.Once // closes stop
	stop chan struct{}
	run  sync.WaitGroup
}

func newPoller() *poller { return &poller{stop: make(chan struct{})} }

// tick takes one reading; ok is whether there is a pad.
func (p *poller) tick(r Raw, ok bool) {
	if ok {
		p.setConnected(true)
		p.push(p.d.update(r))
	} else if p.Connected() {
		p.setConnected(false)
		p.push(p.d.releaseAll())
	}
	p.kick()
}

const pollInterval = 4 * time.Millisecond // well under a frame

// start ticks with read every pollInterval until Stop.
func (p *poller) start(read func() (Raw, bool)) {
	p.run.Go(func() {
		t := time.NewTicker(pollInterval)
		defer t.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-t.C:
				p.tick(read())
			}
		}
	})
}

// Stop ends the poll, if one was started, and waits for it.
func (p *poller) Stop() {
	p.once.Do(func() { close(p.stop) })
	p.run.Wait()
}
