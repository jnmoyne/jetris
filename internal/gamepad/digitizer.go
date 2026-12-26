package gamepad

// digitizer turns one pad's readings into button edges. The stick and the
// triggers have hysteresis, so that a hand resting near a threshold does not
// stutter presses.
type digitizer struct {
	down [buttonCount]bool
}

// The thresholds, as fractions of full travel: down past On, up inside Off.
const (
	stickOn    = 0.5
	stickOff   = 0.35
	triggerOn  = 0.5
	triggerOff = 0.3
)

// update takes one reading and returns the edges it makes, in Button order.
func (d *digitizer) update(r Raw) []Event {
	var evs []Event
	set := func(b Button, on bool) {
		if d.down[b] != on {
			d.down[b] = on
			evs = append(evs, Event{Button: b, Pressed: on})
		}
	}
	analog := func(b Button, v, on, off float32) {
		switch {
		case v >= on:
			set(b, true)
		case v <= off:
			set(b, false)
		}
	}
	for b := DPadUp; b <= RStick; b++ {
		on := r.Buttons&b.Bit() != 0
		switch {
		case b == LT && !on:
			analog(b, r.LT, triggerOn, triggerOff)
		case b == RT && !on:
			analog(b, r.RT, triggerOn, triggerOff)
		default:
			set(b, on)
		}
	}
	analog(StickUp, -r.LY, stickOn, stickOff)
	analog(StickDown, r.LY, stickOn, stickOff)
	analog(StickLeft, -r.LX, stickOn, stickOff)
	analog(StickRight, r.LX, stickOn, stickOff)
	return evs
}

// releaseAll lets go of every button held, for a pad unplugged.
func (d *digitizer) releaseAll() []Event {
	var evs []Event
	for b, down := range d.down {
		if down {
			evs = append(evs, Event{Button: Button(b)})
		}
	}
	d.down = [buttonCount]bool{}
	return evs
}
