package main

import (
	"cmp"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// coordStats is one game's account, printed once as the `stats:` line that
// scripts/bench-mk2.sh reads. Guarded by g.mu, except casLosses.
type coordStats struct {
	casLosses      atomic.Int64
	walkWaits      int // waits on a teammate's falling piece
	walkWaitMs     int64
	deferredSpawns int // by a foreign piece on our spawn box
	deferredMs     int64
	spawnUnblocks  int // stale spawn blockers vacated
	idleVacates    int
	lockRetries    int
	locksDropped   int // given up on: the piece re-planned
	claimsYielded  int // re-planned because an earlier claim overlapped
	depWaits       int
	depWaitMs      int64
	echoTimeouts   int // claims played uncoordinated because their echo never came
	reachCols      int // columns between our spawn point and each landing, summed
	standLocks     int // locks away from the planned column
	hurries        int // think pauses cut short by a teammate waiting on our piece
	intentsMade    int // next-piece placements announced (claim.Next), first in line only
	intentsKept    int // of those, the ones then played
	holesMade      int // covered empty cells our locks added
	holesPlanned   int // what the plans expected them to add
	replans        map[replanReason]int
	started        time.Time
}

// statsLine is the game's account in one greppable line, a contract with
// scripts/bench-mk2.sh. Caller holds mu.
func (g *Game) statsLine() string {
	mode := map[int]string{modeCooperative: "coop", modeCompetitive: "competitive", modeTeams: "teams"}[g.mode]
	shared := g.score
	switch g.mode {
	case modeCooperative:
		shared = g.sharedScore
	case modeTeams:
		if g.team >= 0 && g.team < len(g.teamScores) {
			shared = g.teamScores[g.team]
		}
	}
	var replans []string
	for _, k := range slices.Sorted(maps.Keys(g.st.replans)) {
		replans = append(replans, fmt.Sprintf("%s:%d", k, g.st.replans[k]))
	}
	duration := 0.0
	if !g.st.started.IsZero() {
		duration = time.Since(g.st.started).Seconds()
	}
	reach := 0.0
	if g.pieceIdx > 0 {
		reach = float64(g.st.reachCols) / float64(g.pieceIdx)
	}
	quads := 0
	if g.a != nil {
		quads = g.statsFor(g.a.name).Quads
	}
	return fmt.Sprintf("stats: game=%s mode=%s seat=%d coordinate=%v pieces=%d lines=%d score=%d shared_score=%d cas_losses=%d walk_waits=%d/%dms deferred_spawns=%d/%dms spawn_unblocks=%d idle_vacates=%d lock_retries=%d locks_dropped=%d replans=%s claims_yielded=%d dep_waits=%d/%dms echo_timeouts=%d reach=%.1f quads=%d stand_locks=%d hurries=%d intents=%d/%d holes=%d/%d duration=%.1fs",
		g.id, mode, g.idx, g.coord != nil, g.pieceIdx, g.lines, g.score, shared, g.st.casLosses.Load(),
		g.st.walkWaits, g.st.walkWaitMs, g.st.deferredSpawns, g.st.deferredMs, g.st.spawnUnblocks, g.st.idleVacates,
		g.st.lockRetries, g.st.locksDropped, cmp.Or(strings.Join(replans, ","), "none"), g.st.claimsYielded, g.st.depWaits, g.st.depWaitMs, g.st.echoTimeouts,
		reach, quads, g.st.standLocks, g.st.hurries, g.st.intentsKept, g.st.intentsMade, g.st.holesMade, g.st.holesPlanned, duration)
}

// trace logs one step of a piece's lifecycle when --trace is on.
func (g *Game) trace(format string, args ...any) {
	if g.a == nil || !g.a.trace {
		return
	}
	log.Printf("%s seat %d piece %d: "+format, append([]any{time.Now().Format("15:04:05.000000"), g.idx, g.pieceIdx}, args...)...)
}
