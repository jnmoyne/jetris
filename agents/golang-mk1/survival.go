package main

import (
	"context"
	"encoding/json"
	"log"
	mrand "math/rand/v2"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
)

// A survival game's rising floor (gameplays §2 "Survival", guide §4.4): garbage
// rows rise from the bottom of the crew's board on a clock that quickens with
// the level. How many, and where their holes go, are functions of the game's
// seed, bit for bit the GUI's (internal/game/survival.go).

// minSurvivalHoles floors garbage_holes: a raised row must be clearable.
const minSurvivalHoles = 1

// survivalWellSpan is how many raised rows share one hole draw.
const survivalWellSpan = 4

// The survival draws' streams, mixed into the game's seed: the GUI's constants.
const (
	survivalRowsStream uint64 = 0x5375727620726f77
	survivalHoleStream uint64 = 0x53757276206f6c65
)

// survivalPaces is each tier's time between raises at level 1 and at level 15,
// and the rows a raise brings. No tier, the zero pace, is no rising floor.
var survivalPaces = map[string]struct {
	start, end       time.Duration
	minRows, maxRows int
}{
	"too_easy":   {20 * time.Second, 8 * time.Second, 1, 1},
	"super_easy": {10 * time.Second, 4 * time.Second, 1, 1},
	"very_easy":  {5 * time.Second, 2 * time.Second, 1, 1},
	"easy":       {2500 * time.Millisecond, time.Second, 1, 1},
	"normal":     {3 * time.Second, 1500 * time.Millisecond, 1, 4},
	"hard":       {5 * time.Second, time.Second, 4, 4},
}

// normalizeSurvival reads anything but the six tiers as no rising floor.
func normalizeSurvival(s string) string {
	if _, ok := survivalPaces[s]; ok {
		return s
	}
	return ""
}

// survivalInterval is the time between two raises: a straight line between the
// pace's ends.
func survivalInterval(tier string, level int) time.Duration {
	p := survivalPaces[tier]
	level = min(max(level, minLevel), maxLevel)
	return p.start - (p.start-p.end)*time.Duration(level-minLevel)/time.Duration(maxLevel-minLevel)
}

// survivalRaiseRows is how many rows the raise-th raise (1-based) brings.
func survivalRaiseRows(tier string, seed uint64, raise int) int {
	p := survivalPaces[tier]
	if p.maxRows == p.minRows {
		return p.minRows
	}
	r := mrand.New(mrand.NewPCG(seed^survivalRowsStream, uint64(raise)))
	return p.minRows + r.IntN(p.maxRows-p.minRows+1)
}

// survivalHoles is the hole columns of the rows a raise lands, top to bottom.
// Rows draw by their ordinal (firstRow were raised before), so a well lines up
// across raises; with random set every row draws its own.
func survivalHoles(width, holes, firstRow, rows int, random bool, seed uint64) [][]int {
	holes = min(max(holes, minSurvivalHoles), maxGarbageHoles, width-1)
	if rows <= 0 || holes <= 0 {
		return nil
	}
	out := make([][]int, rows)
	for k := range out {
		stream := firstRow + k
		if !random {
			stream /= survivalWellSpan
		}
		r := mrand.New(mrand.NewPCG(seed^survivalHoleStream, uint64(stream)))
		out[k] = r.Perm(width)[:holes]
		slices.Sort(out[k])
	}
	return out
}

// runSurvivalClock raises the floor until the game ends (guide §4.4). A raise
// is ONE write to the crew's garbage register under a CAS at its last-seen
// sequence. Every engine on the board keeps this clock; the CAS lets one raise
// land per tick, and every clock re-arms on its echo (survivalKick).
func (g *Game) runSurvivalClock(ctx context.Context) {
	anchor := time.Now()
	g.mu.Lock()
	armedSeq := g.garbageSeq
	g.mu.Unlock()
	for {
		g.mu.Lock()
		level, seq, owed, raises, dead := g.level(), g.garbageSeq, g.garbageOwed, g.survivalRaises, g.dead
		g.mu.Unlock()
		if dead || g.isEnded() {
			return
		}
		if wait := time.Until(anchor.Add(survivalInterval(g.survival, level))); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-g.ended:
				return
			case <-g.a.stopCh:
				return
			case <-g.survivalKick:
				anchor = time.Now()
				g.mu.Lock()
				armedSeq = g.garbageSeq
				g.mu.Unlock()
			case <-time.After(min(wait, 250*time.Millisecond)):
			}
			continue
		}
		if seq != armedSeq {
			// A crewmate's raise landed since the clock was armed: raising now
			// would be a second one on top of it.
			anchor, armedSeq = time.Now(), seq
			continue
		}
		rows := survivalRaiseRows(g.survival, g.metaSeed, raises+1)
		payload, _ := json.Marshal(garbageReg{Total: owed + rows, Raises: raises + 1, By: g.idx})
		if _, conflict, err := g.a.casRequest(ctx, &nats.Msg{Subject: g.ownGarbageSubject(), Data: payload, Header: expectLast(seq)}); err != nil {
			log.Printf("survival raise: %v", err)
		} else if !conflict {
			log.Printf("survival: the floor rises %d row(s) (raise %d)", rows, raises+1)
		}
		// Ours or a crewmate's, the raise's echo re-arms the clock; one lost to
		// the wire is tried again an interval on.
		anchor = time.Now()
	}
}
