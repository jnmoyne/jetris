package game

import (
	"math/rand/v2"
	"slices"
	"time"

	"jetris/internal/config"
)

// The rising floor of a survival game (config.Survival). Everything about a
// raise is a pure function of the game's seed, so engines, agents and replays
// agree on it with only the count of raises on the wire. The formulas are
// protocol: the agents port them.

// SurvivalWellSpan is how many consecutive raised rows share their holes: the
// well moves every four rows, so an I in it clears a quad.
const SurvivalWellSpan = 4

// Mixed into the seed so that neither draw shares a PCG state with the other
// or with the piece sequence (rng.Sequence).
const (
	survivalRowsStream uint64 = 0x5375727620726f77 // "Surv row"
	survivalHoleStream uint64 = 0x53757276206f6c65 // "Surv ole"
)

// SurvivalPace is a tier's pace: the time between raises at MinLevel (Start)
// and at MaxLevel (End), and how many rows a raise brings.
type SurvivalPace struct {
	Start, End       time.Duration
	MinRows, MaxRows int
}

// SurvivalPaceOf is the pace of a tier; zero for no rising floor.
func SurvivalPaceOf(tier config.Survival) SurvivalPace {
	switch tier.Normalized() {
	case config.SurvivalTooEasy:
		return SurvivalPace{Start: 20 * time.Second, End: 8 * time.Second, MinRows: 1, MaxRows: 1}
	case config.SurvivalSuperEasy:
		return SurvivalPace{Start: 10 * time.Second, End: 4 * time.Second, MinRows: 1, MaxRows: 1}
	case config.SurvivalVeryEasy:
		return SurvivalPace{Start: 5 * time.Second, End: 2 * time.Second, MinRows: 1, MaxRows: 1}
	case config.SurvivalEasy:
		return SurvivalPace{Start: 2500 * time.Millisecond, End: time.Second, MinRows: 1, MaxRows: 1}
	case config.SurvivalNormal:
		return SurvivalPace{Start: 3 * time.Second, End: 1500 * time.Millisecond, MinRows: 1, MaxRows: 4}
	case config.SurvivalHard:
		return SurvivalPace{Start: 5 * time.Second, End: time.Second, MinRows: 4, MaxRows: 4}
	}
	return SurvivalPace{}
}

// SurvivalInterval is the time between two raises at the given level, on a
// straight line from the tier's Start to its End; zero for no rising floor.
// The arithmetic is in whole nanoseconds so that every peer gets the same.
func SurvivalInterval(tier config.Survival, level int) time.Duration {
	p := SurvivalPaceOf(tier)
	level = min(max(level, MinLevel), MaxLevel)
	return p.Start - (p.Start-p.End)*time.Duration(level-MinLevel)/time.Duration(MaxLevel-MinLevel)
}

// SurvivalRaiseRows is how many rows the raise-th raise (1-based) brings;
// zero for no rising floor.
func SurvivalRaiseRows(tier config.Survival, seed uint64, raise int) int {
	p := SurvivalPaceOf(tier)
	r := rand.New(rand.NewPCG(seed^survivalRowsStream, uint64(raise)))
	return p.MinRows + r.IntN(p.MaxRows-p.MinRows+1)
}

// SurvivalHoles draws the hole columns of the rows a raise lands, for
// ProjectShrinkCascade. firstRow is how many rows the floor has raised before
// them: rows with the same ordinal/SurvivalWellSpan share a draw, whichever
// raise brought them, or with random every row has its own. Unlike an attack's
// garbage, a raised row always has at least config.MinSurvivalHoles, to be
// clearable. Nil for no rows.
func SurvivalHoles(width, holes, firstRow, rows int, random bool, seed uint64) [][]int {
	holes = min(max(holes, config.MinSurvivalHoles), config.MaxGarbageHoles, width-1)
	if rows <= 0 || holes <= 0 {
		return nil
	}
	out := make([][]int, rows)
	for k := range out {
		stream := firstRow + k
		if !random {
			stream /= SurvivalWellSpan
		}
		r := rand.New(rand.NewPCG(seed^survivalHoleStream, uint64(stream)))
		out[k] = r.Perm(width)[:holes]
		slices.Sort(out[k])
	}
	return out
}
