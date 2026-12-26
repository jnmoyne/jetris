//go:build js

package gamepad

import (
	"log"
	"syscall/js"
)

// The browser backend: the Gamepad API, read on every animation frame. Browsers
// show a page the pad only after a button is pressed on it, and only over https
// or on localhost. Another mapping than the "standard" one is read as if it were.

// jsButtons is Button by standard-mapping index.
var jsButtons = [...]Button{
	0: South, 1: East, 2: West, 3: North,
	4: LB, 5: RB, 6: LT, 7: RT,
	8: Back, 9: Start, 10: LStick, 11: RStick,
	12: DPadUp, 13: DPadDown, 14: DPadLeft, 15: DPadRight,
}

type jsSource struct {
	*poller
	nav     js.Value
	frame   js.Func
	raf     js.Value // the pending request
	stopped bool
	warned  bool // of a mapping
}

// Open returns the platform's Source.
func Open() Source {
	return &jsSource{poller: newPoller(), nav: js.Global().Get("navigator")}
}

func (s *jsSource) Start(wake func()) {
	s.setWake(wake)
	if !s.nav.Truthy() || !s.nav.Get("getGamepads").Truthy() {
		return // no Gamepad API: never a pad
	}
	s.frame = js.FuncOf(func(js.Value, []js.Value) any {
		if !s.stopped {
			s.tick(s.read())
			s.raf = js.Global().Call("requestAnimationFrame", s.frame)
		}
		return nil
	})
	s.raf = js.Global().Call("requestAnimationFrame", s.frame)
}

// read is the first pad the browser lists, or none.
func (s *jsSource) read() (Raw, bool) {
	pads := s.nav.Call("getGamepads")
	if !pads.Truthy() {
		return Raw{}, false
	}
	for i := range pads.Length() {
		gp := pads.Index(i)
		if !gp.Truthy() || !gp.Get("connected").Bool() {
			continue
		}
		if m := gp.Get("mapping").String(); m != "standard" && !s.warned {
			s.warned = true
			log.Printf("gamepad: %q reports the %q mapping; reading it as standard", gp.Get("id").String(), m)
		}
		var r Raw
		btns := gp.Get("buttons")
		for j := range min(btns.Length(), len(jsButtons)) {
			if btns.Index(j).Get("pressed").Bool() {
				r.Buttons |= jsButtons[j].Bit()
			}
		}
		if axes := gp.Get("axes"); axes.Length() >= 2 {
			r.LX = float32(axes.Index(0).Float())
			r.LY = float32(axes.Index(1).Float())
		}
		return r, true
	}
	return Raw{}, false
}

func (s *jsSource) Stop() {
	if s.stopped {
		return
	}
	s.stopped = true
	if s.frame.Truthy() {
		js.Global().Call("cancelAnimationFrame", s.raf)
		s.frame.Release()
	}
}
