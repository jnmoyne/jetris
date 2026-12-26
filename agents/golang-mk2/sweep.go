package main

// The shared board's housekeeping (guide §5 step 4, gameplays §3), as the GUI's
// engines do it: any PLAYING peer may vacate a crewmate's falling piece that
// nobody has rewritten for ten seconds (gravity rewrites a live one every row)
// or whose seat is gone, and one that has held OUR spawn box unmoved for three.
// The idle clocks are kept per cell and grouped by the piece each cell claims
// to be part of, so that a stray copy goes stale while the seat's live piece
// moves on.

import (
	"cmp"
	"context"
	"errors"
	"log"
	"maps"
	"slices"
	"time"
)

const (
	spawnBlockedVacateAfter = 3 * time.Second  // config.SpawnBlockedVacateAfter
	idlePieceVacateAfter    = 10 * time.Second // config.IdlePieceVacateAfter
	sweepEvery              = 500 * time.Millisecond
)

// peerCell is a foreign active cell as last delivered: its owner, the piece it
// claims to be part of, its sequence, and when that was first seen.
type peerCell struct {
	pi  int
	p   active
	seq uint64
	at  time.Time
}

type pieceKey struct {
	pi int
	p  active
}

// peerGroup is one foreign piece: its cells' sequences, and the newest of their
// clocks.
type peerGroup struct {
	key    pieceKey
	cells  map[cell]uint64
	newest time.Time
}

type spawnBlocker struct {
	cells map[cell]uint64
	since time.Time
}

// notePeerCell restarts the cell's clock when it arrives at a new sequence.
// Caller holds mu.
func (g *Game) notePeerCell(at cell, wc wireCell, seq uint64, now time.Time) {
	if cur, ok := g.peerCells[at]; ok && cur.seq == seq {
		return
	}
	g.peerCells[at] = peerCell{pi: wc.Pi, p: wc.anchor(), seq: seq, at: now}
}

// rebuildPeerCells makes the clocks agree with othersAct after a transform of
// ours, restarting those whose sequence changed. Caller holds mu.
func (g *Game) rebuildPeerCells(now time.Time) {
	fresh := make(map[cell]peerCell, len(g.othersAct))
	for at, pi := range g.othersAct {
		p := g.othersPiece[pi]
		seq := g.seqs[at]
		if cur, ok := g.peerCells[at]; ok && cur.seq == seq && cur.pi == pi {
			cur.p = p
			fresh[at] = cur
			continue
		}
		fresh[at] = peerCell{pi: pi, p: p, seq: seq, at: now}
	}
	g.peerCells = fresh
}

// peerGroups groups the foreign active cells by piece, in seat then anchor
// order. A cell with no clock yet starts one now. Caller holds mu.
func (g *Game) peerGroups(now time.Time) []peerGroup {
	groups := map[pieceKey]*peerGroup{}
	for at, pi := range g.othersAct {
		pc, ok := g.peerCells[at]
		if !ok || pc.pi != pi {
			pc = peerCell{pi: pi, p: g.othersPiece[pi], seq: g.seqs[at], at: now}
			g.peerCells[at] = pc
		}
		k := pieceKey{pc.pi, pc.p}
		grp := groups[k]
		if grp == nil {
			grp = &peerGroup{key: k, cells: map[cell]uint64{}}
			groups[k] = grp
		}
		grp.cells[at] = pc.seq
		if pc.at.After(grp.newest) {
			grp.newest = pc.at
		}
	}
	out := make([]peerGroup, 0, len(groups))
	for _, grp := range groups {
		out = append(out, *grp)
	}
	slices.SortFunc(out, func(a, b peerGroup) int {
		return cmp.Or(a.key.pi-b.key.pi, a.key.p.row-b.key.p.row, a.key.p.col-b.key.p.col)
	})
	return out
}

// staleGroups is every foreign piece a playing peer may vacate. Caller holds
// mu.
func (g *Game) staleGroups(now time.Time) []peerGroup {
	return slices.DeleteFunc(g.peerGroups(now), func(grp peerGroup) bool {
		return g.seatPresentLocked(grp.key.pi) && now.Sub(grp.newest) < idlePieceVacateAfter
	})
}

// seatPresentLocked reports whether the roster holds the seat; true while there
// is no roster yet. Caller holds mu.
func (g *Game) seatPresentLocked(seat int) bool {
	return g.roster == nil || slices.ContainsFunc(g.roster, func(p playerSummary) bool { return p.Seat == seat })
}

// sweepLoop runs sweepPeers every sweepEvery until the game or the agent stops.
func (g *Game) sweepLoop(ctx context.Context) {
	for g.wait(ctx, sweepEvery) {
		g.sweepPeers(ctx)
	}
}

// sweepPeers vacates every stale foreign piece while we play: a dead agent
// vacates nothing. After a lost CAS the next tick looks again.
func (g *Game) sweepPeers(ctx context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dead || g.isEnded() || !g.shared() || g.seatsOnPF <= 1 {
		return
	}
	now := time.Now()
	for _, grp := range g.staleGroups(now) {
		why := "idle for " + now.Sub(grp.newest).Round(time.Second).String()
		if !g.seatPresentLocked(grp.key.pi) {
			why = "its seat is gone"
		}
		log.Printf("sweep: seat %d's piece at (%d,%d), %d cell(s), %s — vacating it", grp.key.pi, grp.key.p.row, grp.key.p.col, len(grp.cells), why)
		if !g.vacateForeignCells(ctx, grp.cells) {
			return
		}
		g.st.idleVacates++
	}
}

func (g *Game) spawnCells() [4]cell {
	return pieceCells(g.pieceAt(g.pieceIdx), 0, spawnRow, g.spawnC)
}

// noteSpawnBlocked keeps the deferred spawn's account (gameplays §3): cells
// that have held our spawn box unmoved for spawnBlockedVacateAfter have their
// pieces vacated whole. Reports whether that landed. Caller holds mu.
func (g *Game) noteSpawnBlocked(ctx context.Context, cs [4]cell, now time.Time) bool {
	blockers := map[cell]uint64{}
	for _, c := range cs {
		if _, ok := g.othersAct[c]; ok {
			blockers[c] = g.seqs[c]
		}
	}
	if len(blockers) == 0 || !maps.Equal(g.spawnBlock.cells, blockers) {
		g.spawnBlock = spawnBlocker{cells: blockers, since: now}
		return false
	}
	held := now.Sub(g.spawnBlock.since)
	if held < spawnBlockedVacateAfter {
		return false
	}
	vac := map[cell]uint64{}
	for _, grp := range g.peerGroups(now) {
		if slices.ContainsFunc(cs[:], func(c cell) bool { _, in := grp.cells[c]; return in }) {
			maps.Copy(vac, grp.cells)
		}
	}
	maps.Copy(vac, blockers)
	log.Printf("spawn box held %s by %d cell(s) nobody has moved: vacating their piece, %d cell(s)", held.Round(time.Millisecond), len(blockers), len(vac))
	g.spawnBlock = spawnBlocker{}
	if !g.vacateForeignCells(ctx, vac) {
		return false
	}
	g.st.spawnUnblocks++
	return true
}

// vacateForeignCells empties a foreign piece's cells at their last-seen
// sequences: a piece that moved fails the batch, and of two sweepers one
// commits. A loss resyncs. Caller holds mu.
func (g *Game) vacateForeignCells(ctx context.Context, cells map[cell]uint64) bool {
	for at, seq := range cells {
		if g.seqs[at] != seq {
			return false
		}
	}
	err := g.publishTransform(ctx, "vacate", vacates(slices.Collect(maps.Keys(cells))))
	if errors.Is(err, errCAS) {
		g.resyncAll(ctx)
		return false
	}
	if err != nil {
		log.Printf("vacate: %v", err)
		return false
	}
	for at := range cells {
		g.dropOwner(at)
		delete(g.peerCells, at)
	}
	return true
}
