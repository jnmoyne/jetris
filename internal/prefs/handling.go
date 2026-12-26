package prefs

// The handling knobs' ranges and defaults.
const (
	MaxHandlingMs = 200 // DAS, ARR and the drop guard run from 0 to this
	DefaultDASMs  = 160
	DefaultARRMs  = 30
	// The soft drop factor is a multiple of the level's gravity. MaxSDF is
	// instant.
	MinSDF     = 1
	MaxSDF     = 40
	DefaultSDF = 6

	DefaultDropGuardMs = 30
)

// Handling is the keyboard's tuning.
type Handling struct {
	DASMs       int `json:"das_ms"`        // before a held ← → repeats
	ARRMs       int `json:"arr_ms"`        // between repeats; 0 slides all the way at once
	SDF         int `json:"sdf"`           // the soft drop's multiple of gravity
	DropGuardMs int `json:"drop_guard_ms"` // no hard drop this long after a piece locked on its own; 0 is off
}

func DefaultHandling() Handling {
	return Handling{
		DASMs:       DefaultDASMs,
		ARRMs:       DefaultARRMs,
		SDF:         DefaultSDF,
		DropGuardMs: DefaultDropGuardMs,
	}
}

// LoadHandling reads the saved tuning, clamped: the defaults when there is none
// or, with the error, when it does not read.
func LoadHandling() (Handling, error) {
	h := DefaultHandling()
	if err := load(handlingStore, &h); err != nil {
		return DefaultHandling(), err
	}
	return clampHandling(h), nil
}

// SaveHandling writes the tuning, clamped.
func SaveHandling(h Handling) error { return save(handlingStore, clampHandling(h)) }

func clampHandling(h Handling) Handling {
	ms := func(v int) int { return min(max(v, 0), MaxHandlingMs) }
	if h.SDF < MinSDF {
		h.SDF = DefaultSDF // no factor at all, not the slowest one
	}
	return Handling{
		DASMs:       ms(h.DASMs),
		ARRMs:       ms(h.ARRMs),
		SDF:         min(h.SDF, MaxSDF),
		DropGuardMs: ms(h.DropGuardMs),
	}
}
