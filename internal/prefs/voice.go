package prefs

// The microphone gate's range, in dB above the room's noise floor; 0 is an open
// microphone. The mute is not saved: every connection to a lobby starts muted.
const (
	MinGateDb     = 0
	MaxGateDb     = 60
	DefaultGateDb = 12
)

// Voice is the voice chat's settings.
type Voice struct {
	GateDb int  `json:"gate_db"`
	Listen bool `json:"listen"` // play the others
}

func DefaultVoice() Voice {
	return Voice{GateDb: DefaultGateDb, Listen: true}
}

// LoadVoice reads the saved settings, clamped: the defaults when there are none
// or, with the error, when they do not read.
func LoadVoice() (Voice, error) {
	v := DefaultVoice()
	if err := load(voiceStore, &v); err != nil {
		return DefaultVoice(), err
	}
	return clampVoice(v), nil
}

// SaveVoice writes the settings, clamped.
func SaveVoice(v Voice) error { return save(voiceStore, clampVoice(v)) }

func clampVoice(v Voice) Voice {
	v.GateDb = min(max(v.GateDb, MinGateDb), MaxGateDb)
	return v
}
