package voice

import "math"

// VAD is one microphone's gate: a floor that follows the room, a threshold
// above it, and a hangover.
type VAD struct {
	GateDb float32 // how far above the floor speech has to rise; 0 sends everything

	floorDb    float32
	warm, hang int
	open       bool
}

const (
	// quietFloorDb is the least the gate is measured from: a quiet
	// microphone's floor, down to -90, would put the slider's whole range
	// under its hiss.
	quietFloorDb = -70
	hangFrames   = 15   // open this long, 300 ms, after the last speech
	floorRiseDb  = 0.05 // per frame, only while closed: speech must not raise its own floor
	floorFall    = 0.3  // the fraction of the way to a quieter frame
	floorMinDb   = -90
	floorMaxDb   = -20
	// warmFrames seed the floor with the quietest so far: a microphone may
	// open mid-sentence.
	warmFrames = 10
)

// LevelDb is a frame's RMS level in dBFS, at least -100: digital silence.
func LevelDb(pcm []int16) float32 {
	var sum float64
	for _, s := range pcm {
		sum += float64(s) * float64(s)
	}
	if sum == 0 {
		return -100
	}
	rms := math.Sqrt(sum / float64(len(pcm)))
	return float32(max(20*math.Log10(rms/32768), -100))
}

// Update takes one frame's level and reports whether to send the frame, and
// whether it starts a talk-spurt.
func (v *VAD) Update(levelDb float32) (open, start bool) {
	switch {
	case v.warm < warmFrames:
		if v.warm == 0 || levelDb < v.floorDb {
			v.floorDb = levelDb
		}
		v.warm++
	case levelDb < v.floorDb:
		v.floorDb += floorFall * (levelDb - v.floorDb)
	case !v.open:
		v.floorDb += floorRiseDb
	}
	v.floorDb = min(max(v.floorDb, floorMinDb), floorMaxDb)

	speech := v.GateDb == 0 || levelDb > v.ThresholdDb()
	switch {
	case speech:
		start = !v.open
		v.open = true
		v.hang = hangFrames
	case v.open && v.hang > 0:
		v.hang--
	default:
		v.open = false
	}
	return v.open, start
}

// FloorDb is the room's estimated level.
func (v *VAD) FloorDb() float32 {
	return v.floorDb
}

// ThresholdDb is the level that opens the gate; for an open microphone the
// floor, for the meter to draw.
func (v *VAD) ThresholdDb() float32 {
	if v.GateDb == 0 {
		return v.floorDb
	}
	return max(v.floorDb, quietFloorDb) + v.GateDb
}
