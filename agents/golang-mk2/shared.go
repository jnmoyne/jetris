package main

// Shared-board play: everything cooperative and teams mode add on top of the
// competitive machinery in game.go (jetris-gameplays.md §3/§5, guide §4).
// Cooperative: ONE board of playerCount×10, every player's falling piece on
// it, per-cell CAS with merge-retry, no garbage, game over on any top-out.
// Teams: one coop-style board per team plus the competitive garbage ledger
// between the boards, txn-gated transforms, and team-level outcomes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	modeCooperative = 0
	modeTeams       = 2
)

// A shared board (cooperative, or one team's board) is `width` columns for
// its first seat and the game's `extra_columns` more for every seat after
// it — the creator's board-width setting, between minExtraColumns and
// maxExtraColumns (gameplays §2). The same step spaces the seats' spawn
// points, so seat i spawns at i×extra + spawnCol.
const (
	minExtraColumns = 4
	maxExtraColumns = width
)

// extraColumns clamps the meta's extra_columns to its legal range. Absent —
// zero, as every game created before the setting existed reads — means the
// historical board: a full `width` section per seat, i.e. maxExtraColumns.
func extraColumns(v int) int {
	if v <= 0 {
		return maxExtraColumns
	}
	return min(max(v, minExtraColumns), maxExtraColumns)
}

// sharedWidth is the width of a board shared by seats players.
func sharedWidth(seats, extra int) int {
	return width + max(seats-1, 0)*extra
}

// A shared board is `standardHeight` rows (headroom included) for its first
// seat and the game's `extra_rows` more for every seat after it — the
// creator's extra-rows setting, between minExtraRows and maxExtraRows. The
// headroom stays the top rows: the board grows downwards, so the spawn rows
// and the top-out rule are the same on every board.
const (
	standardHeight = headroom + 20
	minExtraRows   = 0
	maxExtraRows   = 10
)

// extraRows clamps the meta's extra_rows to its legal range. Absent — zero,
// as every game created before the setting existed reads — means exactly
// that: no extra rows, unlike the columns.
func extraRows(v int) int {
	return min(max(v, minExtraRows), maxExtraRows)
}

// sharedHeight is the height of a board shared by seats players.
func sharedHeight(seats, extra int) int {
	return standardHeight + max(seats-1, 0)*extraRows(extra)
}

// The number of teams a teams game is played between (meta team_count). Two —
// Team A vs Team B — is the default and what every meta written before the
// field reads as; team indices run 0..count-1 and are named by their letter.
const (
	defaultTeamCount = 2
	minTeamCount     = 2
	maxTeamCount     = 6
)

// normalizeTeamCount reads a meta's team_count: absent is the historical two,
// out of range is clamped.
func normalizeTeamCount(n int) int {
	if n <= 0 {
		return defaultTeamCount
	}
	return min(max(n, minTeamCount), maxTeamCount)
}

// teamLetter names a team index the way every screen shows it: A, B, C, …
func teamLetter(t int) string {
	if t < 0 || t >= 26 {
		return strconv.Itoa(t)
	}
	return string(rune('A' + t))
}

// teamNames names n teams after the piece colours in piece order — the
// GUI's default (meta team_names) when the creator renames none.
func teamNames(n int) []string {
	colors := []string{"Green", "Blue", "Amber", "Violet", "Teal", "Coral", "Navy"}
	out := make([]string, 0, n)
	for t := 0; t < n; t++ {
		out = append(out, colors[t%len(colors)])
	}
	return out
}

// The level and the speed curve are Tetris Worlds' (gameplays §7,
// https://harddrop.com/wiki/Tetris_Worlds), the same in every mode: the
// level starts at 1 and rises every ten lines, 15 at most.
const (
	minLevel      = 1
	maxLevel      = 15
	linesPerLevel = 10
)

// levelOf is the level a line total has reached.
func levelOf(lines int) int {
	return min(minLevel+max(lines, 0)/linesPerLevel, maxLevel)
}

// gravityInterval is the speed curve, exactly: seconds per row =
// (0.8 − (L − 1) × 0.007)^(L − 1) at level L — 1000 ms at level 1 down to
// 7 ms at level 15, the top two levels faster than a 60 Hz frame (execute
// moves the rows a deadline owes as one batch). A level outside
// minLevel..maxLevel reads as the nearer bound.
func gravityInterval(level int) time.Duration {
	level = min(max(level, minLevel), maxLevel)
	l := float64(level - 1)
	return time.Duration(math.Pow(0.8-l*0.007, l) * float64(time.Second))
}

// level is the level gravity falls at and the next clear is scored at: this
// seat's own lines in competitive, every clear on the board in cooperative,
// the OWN team's in teams.
func (g *Game) level() int {
	switch g.mode {
	case modeCooperative:
		return levelOf(g.totalLines)
	case modeTeams:
		return levelOf(g.teamLines[g.team])
	default:
		return levelOf(g.lines)
	}
}

func (g *Game) gravityNow() time.Duration { return gravityInterval(g.level()) }

// shared reports whether this game's board is shared with other pieces.
func (g *Game) shared() bool { return g.mode != modeCompetitive }

// sharedBlocked reports whether any of the cells is held by ANOTHER player's
// falling piece — the transient obstacle class that never locks or tops out.
func (g *Game) sharedBlocked(cs [4]cell) bool {
	for _, c := range cs {
		if _, ok := g.othersAct[c]; ok {
			return true
		}
	}
	return false
}

// canMove is the full collision rule for this board: bounds + locked cells
// (canPlace) + other players' active pieces on shared boards.
func (g *Game) canMove(cs [4]cell) bool {
	return g.canPlace(cs) && !g.sharedBlocked(cs)
}

// dropRowShared is dropRowLocked honoring other players' pieces: the hard-drop
// row (a piece resting on another ACTIVE piece does not lock there — gravity
// resumes when the obstacle falls away).
func (g *Game) dropRowShared(a active) int {
	row := a.row
	for g.canMove(pieceCells(a.pt, a.orient, row+1, a.col)) {
		row++
	}
	return row
}

// ---- the shared-board consumer -------------------------------------------

// boardFilter is the consumer filter covering this game's OWN board: cells
// plus, in teams, the board's garbage and txn registers.
func (g *Game) boardFilter() string {
	switch g.mode {
	case modeCooperative:
		return "jetris.game." + g.id + ".playfield.>"
	case modeTeams:
		return fmt.Sprintf("jetris.game.%s.team.%d.playfield.>", g.id, g.team)
	default:
		return ""
	}
}

// handleBoardMsg folds one delivered board message into local state. Own
// echoes no-op via the strictly-higher-sequence rule (write-through already
// recorded them); everything newer — teammates' moves and locks, another
// clearer's collapse, a garbage cascade — updates the settled map, the
// other-active map, and even OUR OWN piece (an external transform may
// legitimately shift or lift it; we adopt the committed position).
func (g *Game) handleBoardMsg(m jetstream.Msg) {
	subject := m.Subject()
	var seq uint64
	if md, _ := m.Metadata(); md != nil {
		seq = md.Sequence.Stream
	}
	g.noteStreamSeq(seq)
	// The batch the message committed in, and whether it is that batch's
	// last: how a transform is known to have arrived whole.
	var batchID string
	var batchEnd bool
	if h := m.Headers(); h != nil {
		batchID, batchEnd = h.Get(hBatchID), h.Get(hBatchCommit) != ""
	}
	if strings.HasSuffix(subject, ".playfield.garbage") {
		var reg garbageReg
		if len(m.Data()) > 0 {
			_ = json.Unmarshal(m.Data(), &reg)
		}
		g.mu.Lock()
		if reg.Total > g.garbageOwed {
			g.garbageOwed = reg.Total
		}
		g.garbageBy = reg.By
		if seq > g.garbageSeq {
			g.garbageSeq, g.survivalRaises = seq, reg.Raises
		}
		need := g.garbageOwed > g.txnApplied && !g.dead
		g.mu.Unlock()
		if need && (g.mode == modeTeams || g.survival != "") {
			// Any alive member may apply; the txn gate admits exactly one.
			go g.applyOwedGarbage(g.runCtx)
		}
		if g.survival != "" {
			// A raise landed (ours or a crewmate's): the clock re-arms from it.
			select {
			case g.survivalKick <- struct{}{}:
			default:
			}
		}
		return
	}
	if strings.HasSuffix(subject, ".playfield.txn") {
		var t txnReg
		if len(m.Data()) > 0 {
			_ = json.Unmarshal(m.Data(), &t)
		}
		g.mu.Lock()
		if seq > g.txnSeq {
			g.txnSeq = seq
			g.noteTransformBatch(true, batchID, batchEnd)
			if t.Applied > g.txnApplied {
				g.txnApplied = t.Applied
			}
			for _, idx := range t.Topped {
				if idx == g.idx {
					// A garbage cascade pushed our piece off the top: the
					// zero-active edge is an elimination, not a lock-in.
					g.dead = true
					g.piece = nil
				}
			}
			if t.Full {
				g.dead = true // locked rows past the top: the whole board is out
			}
		}
		g.mu.Unlock()
		return
	}
	r, c, ok := parseCellSubject(subject)
	if !ok {
		return
	}
	var wc wireCell
	if len(m.Data()) > 0 {
		_ = json.Unmarshal(m.Data(), &wc)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.noteTransformBatch(false, batchID, batchEnd)
	g.foldCell(cell{r, c}, wc, seq)
}

// foldCell folds one delivered cell into the board — handleBoardMsg's cell
// branch, on its own so the adoption rule below is testable without a
// stream. Caller holds mu.
func (g *Game) foldCell(at cell, wc wireCell, seq uint64) {
	if seq <= g.seqs[at] {
		return // our own write-through (or older) — already accounted
	}
	g.seqs[at] = seq
	switch {
	case wc.A:
		delete(g.locked, at)
		if !g.shared() || wc.Pi == g.idx {
			p := active{wc.T, wc.R, wc.Ar, wc.Ac}
			g.ownAct[at] = p
			delete(g.othersAct, at)
			g.forgetPeerCell(at)
			g.adoptOwnPiece(p)
		} else {
			delete(g.ownAct, at)
			g.othersAct[at] = wc.Pi
			g.othersPiece[wc.Pi] = active{wc.T, wc.R, wc.Ar, wc.Ac}
			g.notePeerCell(at, wc, seq, time.Now()) // its idle clock (sweep.go)
		}
	case wc.O:
		delete(g.ownAct, at)
		g.dropOwner(at)
		g.locked[at] = wc
		g.forgetPeerCell(at)
	default:
		delete(g.ownAct, at)
		delete(g.locked, at)
		g.dropOwner(at)
		g.forgetPeerCell(at)
	}
}

// adoptOwnPiece adopts p as our piece once the stream holds it WHOLE: a
// committed transform of a crewmate's (a clear shifting it down, a cascade
// lifting it) moved our piece, and we play on from where it put it. Not
// while our own batches are in flight — then the echo is just the stream
// catching up to the projection, and adopting it would snap the piece back
// mid-pipeline (a real external transform rejects an in-flight batch, and
// the repair adopts its truth). And never from a part of a piece: a stale
// collapse of an older client's, merged cell by cell, once copied three
// cells of our piece beside its live four; adopting the copy orphaned the
// piece, and its cells sat on the board as a ghost for the rest of the game
// (jetris-eu, 2026-09-12, game 0ca68b24). Whatever the adoption leaves
// behind is a stray, swept with our next write (strayOwnCells). Caller
// holds mu.
func (g *Game) adoptOwnPiece(p active) {
	if g.inflight > 0 || (g.piece != nil && *g.piece == p) {
		return
	}
	for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
		if q, ok := g.ownAct[c]; !ok || q != p {
			return
		}
	}
	var was *active
	if g.piece != nil {
		was = g.piece
	}
	g.piece = &p
	if was == nil {
		return
	}
	if d := p.row - was.row; d > 0 && p.col == was.col && p.orient == was.orient && p.pt == was.pt {
		// A crewmate's clear collapsed rows under the piece we were
		// playing: its plan moves down with it (execute, planShift).
		g.planShift += d
	} else {
		// Lifted by a rising stack, or moved some other way: the rows its
		// plan was made on are not there — plan it again (coord.go).
		g.requestReplan(replanCollapse)
	}
}

// dropOwner removes a cell from the other-actives map; when that was the
// owner's LAST active cell (their piece locked, vacated, or was squeezed
// out), the reconstructed piece goes with it. Caller holds mu.
func (g *Game) dropOwner(at cell) {
	pi, ok := g.othersAct[at]
	if !ok {
		return
	}
	delete(g.othersAct, at)
	for _, owner := range g.othersAct {
		if owner == pi {
			return
		}
	}
	delete(g.othersPiece, pi)
}

// parseCellSubject extracts row/col from a ...playfield.cell.<r>.<c> subject.
func parseCellSubject(subject string) (int, int, bool) {
	i := strings.Index(subject, ".playfield.cell.")
	if i < 0 {
		return 0, 0, false
	}
	rest := subject[i+len(".playfield.cell."):]
	dot := strings.IndexByte(rest, '.')
	if dot < 0 {
		return 0, 0, false
	}
	r, err1 := strconv.Atoi(rest[:dot])
	c, err2 := strconv.Atoi(rest[dot+1:])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return r, c, true
}

// resyncShared rebuilds the whole shared board — settled cells, every other
// player's active cells, our own piece if the stream still has it, and every
// per-cell sequence — from one multi-get snapshot of the stream (fetchBoard)
// after a dropped write. It IS resync (foldSnapshot handles both board
// kinds); the name survives at the shared-board call sites.
func (g *Game) resyncShared(ctx context.Context) { g.resync(ctx) }

// ---- clears on shared boards ---------------------------------------------

// completedRowsShared: full-width, all settled, no garbage, and no ACTIVE cell
// anywhere in the row (a row a falling piece crosses cannot clear).
func (g *Game) completedRowsShared() []int {
	rows := g.completedRows()
	out := rows[:0]
	for _, r := range rows {
		blocked := false
		for c := 0; c < g.w; c++ {
			if _, ok := g.othersAct[cell{r, c}]; ok {
				blocked = true
				break
			}
		}
		if !blocked {
			out = append(out, r)
		}
	}
	return out
}

// clearProjection computes the post-clear board: settled cells collapse down,
// and every OTHER player's falling piece shifts down with the stack (its owner
// keeps dropping, gameplays §3 — the batch's active-first ordering keeps it
// continuously present). Returns the new settled map and each shifted piece
// keyed by owner.
func (g *Game) clearProjection(rows []int) (map[cell]wireCell, map[int]active) {
	removed := make(map[int]bool, len(rows))
	for _, r := range rows {
		removed[r] = true
	}
	newLocked := map[cell]wireCell{}
	shift := 0
	for r := g.height() - 1; r >= 0; r-- {
		if removed[r] {
			shift++
			continue
		}
		for c := 0; c < g.w; c++ {
			if cc, ok := g.locked[cell{r, c}]; ok {
				newLocked[cell{r + shift, c}] = cc
			}
		}
	}
	// Every other falling piece keeps dropping, shifted down with the stack:
	// by the number of cleared rows below its lowest cell (rows above it
	// collapse nothing under it; a cleared row can never cross a piece — a
	// row with an active cell is not complete).
	moved := map[int]active{}
	for pi, p := range g.othersPiece {
		bottom := p.row
		for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
			if c.r > bottom {
				bottom = c.r
			}
		}
		down := 0
		for _, r := range rows {
			if r > bottom {
				down++
			}
		}
		moved[pi] = active{p.pt, p.orient, p.row + down, p.col}
	}
	return newLocked, moved
}

// clearRowsCoop collapses completed rows on the cooperative board with the
// shared-board CAS merge-retry: every changed cell carries its per-subject
// expectation, so a teammate's simultaneous move atomically rejects the whole
// batch; we refetch, recompute (the rows may no longer be complete), and
// retry a bounded number of times.
func (g *Game) clearRowsCoop(ctx context.Context, rows []int) int {
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			g.resyncShared(ctx)
			rows = g.completedRowsShared()
			if len(rows) == 0 {
				return 0
			}
		}
		newLocked, moved := g.clearProjection(rows)
		diff := g.diffCells(newLocked)
		for pi, np := range moved {
			op := g.othersPiece[pi]
			oldCells := cellSet(pieceCells(op.pt, op.orient, op.row, op.col))
			newCells := pieceCells(np.pt, np.orient, np.row, np.col)
			newSet := cellSet(newCells)
			pl := wireCell{T: np.pt, A: true, R: np.orient, Ar: np.row, Ac: np.col, Pi: pi}
			for c := range newSet {
				cc := pl
				diff = append(diff, cellUpd{at: c, c: &cc})
			}
			for c := range oldCells {
				if !newSet[c] {
					if _, isLocked := newLocked[c]; !isLocked {
						diff = append(diff, cellUpd{at: c})
					}
				}
			}
		}
		diff = mergeCells(diff)
		if err := g.publishBatch(ctx, diff, true); err != nil {
			g.trace("clear of rows %v: attempt %d, a batch of %d cell(s): %v", rows, attempt+1, len(diff), err)
			if errors.Is(err, errCAS) {
				continue
			}
			log.Printf("coop clear: %v", err)
			return 0
		}
		g.trace("cleared rows %v on attempt %d, a batch of %d cell(s)", rows, attempt+1, len(diff))
		g.locked = newLocked
		for pi, np := range moved {
			p := np
			g.othersPiece[pi] = p
		}
		g.reindexOthers()
		return len(rows)
	}
	log.Printf("coop clear: gave up on rows %v after 5 attempts", rows)
	return 0
}

// mergeCells is the batch with one update a cell: where it holds several
// for the same cell, a cell written beats a cell vacated (of two written,
// the later), and the guard of any of them is kept. A transform's batch is
// the settled cells' diff followed by the falling pieces it moves with the
// stack — and a piece moves INTO cells the batch also empties: a collapse
// shifts one that hung just over the stack into cells the stack held, a
// raise lifts one into the cells the piece right above it leaves. Two
// writes to one subject in an atomic batch carry the same expected
// sequence, and the second can never match: the batch was rejected as a
// CAS conflict every time it was tried, by every seat that tried it, and
// the rows stood full until the crew topped out — a single row needs a
// piece resting on the stack for that, four rows at once only one within
// four rows of it. (Where neither write is guarded the batch commits, and
// the empty one, ordered last, wins: a piece on the wire short of a cell.)
func mergeCells(cells []cellUpd) []cellUpd {
	at := make(map[cell]int, len(cells))
	out := cells[:0:0]
	for _, u := range cells {
		i, ok := at[u.at]
		if !ok {
			at[u.at] = len(out)
			out = append(out, u)
			continue
		}
		guard := u.guard || out[i].guard
		if u.c != nil || out[i].c == nil {
			out[i] = u
		}
		out[i].guard = guard
	}
	return out
}

// reindexOthers rebuilds the cell→owner map from the per-owner pieces, and
// the cells' idle clocks with it (a transform of ours rewrote the moved
// cells; their echoes are ignored, so their clocks start here).
func (g *Game) reindexOthers() {
	g.othersAct = map[cell]int{}
	for pi, p := range g.othersPiece {
		for _, c := range pieceCells(p.pt, p.orient, p.row, p.col) {
			g.othersAct[c] = pi
		}
	}
	g.rebuildPeerCells(time.Now())
}

// ---- events ---------------------------------------------------------------

// publishLineClear announces a lock that scored — a clear, or on a shared
// board a drop's points alone (lines_cleared 0) — with our CUMULATIVE totals
// (receivers fold deltas, so a retention-trimmed intermediate event is
// subsumed) and the Guideline's names for the clear, as the GUI does.
func (g *Game) publishLineClear(ctx context.Context, c clearInfo, pts int, rows []int) {
	ev := map[string]any{
		"kind": "line_clear", "player_id": g.a.name, "player_idx": g.idx,
		"lines_cleared": c.lines, "cleared_rows": rows, "score": pts,
		"team": g.team, "total_score": g.score, "total_lines": g.lines,
		"piece_count": g.pieceIdx + 1, // our pieces so far, the locking one included (the index advances after the lock) — every seat's count is read off its last event
	}
	if c.spin != spinNone {
		ev["t_spin"] = int(c.spin)
	}
	if c.backToBack {
		ev["back_to_back"] = true
	}
	if c.combo > 0 {
		ev["combo"] = c.combo
	}
	if c.perfect {
		ev["perfect"] = true
	}
	b, _ := json.Marshal(ev)
	_, _ = g.a.js.Publish(ctx, "jetris.game."+g.id+".events.line_clear."+g.a.name, b)
}

// foldLineClear folds another player's cumulative totals — a line_clear
// event's, or the ones its game_over carries — into the shared/team
// scoreboards, as deltas against the last totals seen from that sender.
func (g *Game) foldLineClear(ev event) {
	if ev.PlayerID == g.a.name {
		return // our own echo: already folded (and tallied) at publish time
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	last := g.senderTotals[ev.PlayerID]
	ds, dl := ev.TotalScore-last[0], ev.TotalLines-last[1]
	if ds < 0 || dl < 0 {
		return
	}
	g.senderTotals[ev.PlayerID] = [2]int{ev.TotalScore, ev.TotalLines}
	// The sender's tally (statsFor): a line_clear that moves their totals
	// is a lock to count — one that moves nothing is a replay of one
	// counted — and their piece count is the highest their events announced.
	if g.senderPieces == nil {
		g.senderPieces = map[string]int{}
	}
	g.senderPieces[ev.PlayerID] = max(g.senderPieces[ev.PlayerID], ev.PieceCount)
	if ev.Kind == "line_clear" && (ds > 0 || dl > 0) {
		g.statsFor(ev.PlayerID).tally(ev.clear(), ev.TSpin, g.mode != modeCooperative, g.guideline)
	}
	if g.senderTeams == nil {
		g.senderTeams = map[string]int{}
	}
	g.senderTeams[ev.PlayerID] = ev.Team
	switch g.mode {
	case modeCooperative:
		// A board scored per seat folds the crew's lines (the shared level)
		// but never their points.
		if !g.individual {
			g.sharedScore += ds
		}
		g.totalLines += dl
	case modeTeams:
		if ev.Team >= 0 && ev.Team < len(g.teamScores) {
			g.teamScores[ev.Team] += ds
			g.teamLines[ev.Team] += dl
		}
	}
}

// statsFor is a seat's tally, made on first use. Caller holds mu.
func (g *Game) statsFor(id string) *playerStats {
	if g.senderStats == nil {
		g.senderStats = map[string]*playerStats{}
	}
	st := g.senderStats[id]
	if st == nil {
		st = &playerStats{}
		g.senderStats[id] = st
	}
	return st
}

// ---- outcomes -------------------------------------------------------------

// teamDead reports whether every roster member of team t is eliminated.
// Caller holds mu.
func (g *Game) teamDead(t int) bool {
	n := 0
	for _, p := range g.roster {
		if p.Team != t {
			continue
		}
		n++
		if !g.eliminated[p.PlayerID] {
			return false
		}
	}
	// Every member out — or, in an open game, every member gone: a team
	// nobody holds a seat on any more is out (the game started with one).
	return n > 0 || g.hadRivals
}

// othersDead reports whether every team but our own is fully out — the moment
// we have won. With two teams that is simply the other one; with more it is
// the last-team-standing rule the whole game plays by. Caller holds mu.
func (g *Game) othersDead() bool {
	for t := 0; t < g.teams(); t++ {
		if t != g.team && !g.teamDead(t) {
			return false
		}
	}
	return true
}

// winningTeam is the game's verdict: the team whose board reached the line
// goal, else the one team still standing, or -1 while more than one is (and
// on a draw, every team out together). Caller holds mu.
func (g *Game) winningTeam() int {
	if g.goalDecided {
		return g.goalTeam // the team whose board reached the line goal, others still standing
	}
	alive := -1
	for t := 0; t < g.teams(); t++ {
		if g.teamDead(t) {
			continue
		}
		if alive >= 0 {
			return -1 // more than one team left: undecided
		}
		alive = t
	}
	return alive
}

// nextGarbageTarget picks the opposing team our next attack lands on: the
// other team in a duel, and past that the rotation's next, so consecutive
// raises spread over the opponents instead of every one of them taking the
// full raise. Same rule as the GUI engine's (internal/engine/ledger.go).
// Caller holds mu (the whole lock/clear/attack path runs under it).
func (g *Game) nextGarbageTarget() int {
	n := g.teams()
	t := (g.team + 1 + g.attackRotor%max(n-1, 1)) % n
	g.attackRotor++
	return t
}

// vacateOwnPiece removes our dead piece from the team board as a txn-gated
// transform (op "vacate"), so a racing garbage application can never
// resurrect it from a stale snapshot. Caller holds mu.
//
// It retries persistently: on a busy board the gate keeps losing to teammate
// moves and other transforms, and a dead piece that is never vacated becomes
// a ghost obstacle every falling piece hovers on forever (nobody ever locks
// against another player's "active" cells). Each retry resyncs, so a cascade
// that already vacated us ends the loop with piece == nil.
func (g *Game) vacateOwnPiece(ctx context.Context) {
	g.settlePipeline(ctx) // barrier: converge before the gated vacate
	const maxAttempts = 10
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			// Refresh from converged state: the winner's transform may have
			// moved our cells (or already vacated us — resync then clears
			// g.piece and we are done).
			g.resyncShared(ctx)
			g.refreshRegisters(ctx)
		}
		if g.piece == nil {
			return
		}
		var diff []cellUpd
		for _, c := range g.activeCells() {
			diff = append(diff, cellUpd{at: c})
		}
		txn := txnReg{Applied: g.txnApplied, Op: "vacate", By: g.idx}
		err := g.publishGatedBatch(ctx, txn, diff)
		if err == nil {
			g.piece = nil
			return
		}
		if !errors.Is(err, errCAS) {
			log.Printf("vacate: %v", err)
			g.piece = nil
			return
		}
	}
	log.Printf("vacate: gave up after %d attempts — dead piece may linger until the next board transform", maxAttempts)
	g.piece = nil
}

// waitForVerdict is the teams endgame for an eliminated (or winning) member:
// stay connected until every team but one is fully dead, then report whether
// OUR team is the one left. The winning side archives (CAS-deduplicated).
func (g *Game) waitForVerdict(ctx context.Context) bool {
	deadline := time.After(10 * time.Minute)
	for {
		g.mu.Lock()
		enemyDead := g.othersDead()
		ownDead := g.teamDead(g.team)
		g.mu.Unlock()
		if enemyDead {
			g.transitionFinishedAndArchive(ctx)
			return true
		}
		if ownDead {
			g.waitForEnd(ctx)
			return false
		}
		select {
		case <-g.ended:
			g.mu.Lock()
			enemyDead = g.othersDead()
			g.mu.Unlock()
			return enemyDead
		case <-ctx.Done():
			return false
		case <-g.a.stopCh:
			return false
		case <-deadline:
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// ---- the deal --------------------------------------------------------------

// mySlot is this seat's slot on its playfield: the seat itself on the crew's
// board, the slot within the team on a team's.
func (g *Game) mySlot() int {
	if g.mode == modeTeams {
		return g.teamSlot
	}
	return g.idx
}

// spawnColumn is our spawn column among the slots PRESENT on our playfield
// (the GUI's config.SharedSpawnOffsetAmong, mirrored — gameplays §3/§5):
// the seats present, ranked in slot order, spawn one extra-columns step
// apart as ever, and the group is centred on the board, so alone we spawn
// in the middle of it, two seats sit either side of the middle, and a full
// house is the historical layout of slot × extra + spawnCol. A slot not in
// the roster (ours, before the listing caught up with our join) counts as
// present; no roster at all is every seat. Competitive boards, and a
// shared board of one seat, spawn at the standard column.
func (g *Game) spawnColumn(present []int) int { return g.spawnColumnFor(g.mySlot(), present) }

// spawnColumnFor is spawnColumn for any slot of our playfield — a
// teammate's spawn box is where THEIR next piece appears among the seats
// present, which the path a piece of ours takes keeps out of (path.go).
func (g *Game) spawnColumnFor(slot int, present []int) int {
	seats := g.seatsOnPF
	if seats <= 1 {
		return spawnCol
	}
	if slot < 0 || slot >= seats {
		return max(slot, 0)*g.extra + spawnCol
	}
	seen := map[int]bool{}
	var ranked []int
	for _, s := range present {
		if s >= 0 && s < seats && !seen[s] {
			seen[s] = true
			ranked = append(ranked, s)
		}
	}
	if len(ranked) == 0 {
		return slot*g.extra + spawnCol
	}
	if !seen[slot] {
		ranked = append(ranked, slot)
	}
	sort.Ints(ranked)
	// The group's spawn boxes span the standard width plus a step per seat
	// after the first; the board's columns beyond that — a step per empty
	// seat — are split evenly to either side.
	base := (seats - len(ranked)) * g.extra / 2
	return base + slices.Index(ranked, slot)*g.extra + spawnCol
}

// presentSlots is the slots seated on our playfield per a listing's roster:
// every seat on the crew's board, our team's slots on a team's.
func (g *Game) presentSlots(roster []playerSummary) []int {
	var slots []int
	for _, p := range roster {
		switch g.mode {
		case modeCooperative:
			slots = append(slots, p.Seat)
		case modeTeams:
			if p.Team == g.team {
				slots = append(slots, p.TeamSlot)
			}
		}
	}
	sort.Ints(slots)
	return slots
}

// redeal follows the GUI's engine (outcome.go redealLocked): in a game that
// splits its pieces, the seven types are dealt out between the slots
// PRESENT on our playfield — the seats an open game has right now — ranked
// in slot order, and this seat draws from its rank's ration. Every slot
// present (or no roster at all) is the deal at creation. Only our own
// sequence depends on it, so nobody has to agree; the piece index stands.
// Returns whether the ration changed. mu held.
func (g *Game) redealLocked(present []int) bool {
	if !g.split || g.seatsOnPF <= 1 {
		return false
	}
	var slots []int
	seen := map[int]bool{}
	for _, s := range present {
		if s >= 0 && s < g.seatsOnPF && !seen[s] {
			seen[s] = true
			slots = append(slots, s)
		}
	}
	sort.Ints(slots)
	if len(slots) == 0 {
		slots = slots[:0]
		for i := 0; i < g.seatsOnPF; i++ {
			slots = append(slots, i)
		}
		g.presentPF = nil
	} else if slices.Equal(slots, g.presentPF) {
		return false
	} else {
		g.presentPF = slots
	}
	rank := slices.Index(slots, g.mySlot())
	if rank < 0 {
		rank = 0 // not in the deal (a seat we are leaving): the first ration
	}
	g.ration = pieceSetFor(g.metaSeed, len(slots), rank)
	return true
}

// ---- the line goal ---------------------------------------------------------

// playfieldLinesLocked is the lines the playfield ev's sender plays on has
// cleared, as the stream told us so far — our own included: every seat's on
// the crew's board, our team's seats' on a team's board, the sender's own on
// a competitive board (the GUI's goal.go, mirrored). mu held.
func (g *Game) playfieldLinesLocked(ev event) int {
	switch g.mode {
	case modeCooperative:
		n := g.lines
		for _, t := range g.senderTotals {
			n += t[1]
		}
		return n
	case modeTeams:
		n := 0
		if ev.Team == g.team {
			n = g.lines
		}
		for id, t := range g.senderTotals {
			if g.senderTeams[id] == ev.Team {
				n += t[1]
			}
		}
		return n
	default:
		if ev.PlayerID == g.a.name {
			return g.lines
		}
		return g.senderTotals[ev.PlayerID][1]
	}
}

// checkLineGoal runs on every line_clear consumed (our own echo too): when
// the sender's playfield has reached the goal the game is decided — the
// crew wins together, a board scored per seat by its top scorer(s), a team
// by its members, a competitive board by its player — and the play loop
// ends; run finishes the meta (guide §5).
func (g *Game) checkLineGoal(ev event) {
	if g.lineGoal <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.goalDecided || g.playfieldLinesLocked(ev) < g.lineGoal {
		return
	}
	g.goalDecided = true
	g.goalBy, g.goalTeam = ev.PlayerID, ev.Team
	switch g.mode {
	case modeCooperative:
		g.goalWon = !g.individual || g.individualWinnerLocked()
	case modeTeams:
		g.goalWon = ev.Team == g.team
	default:
		g.goalWon = ev.PlayerID == g.a.name
	}
	log.Printf("line goal reached by %s's playfield — %s", ev.PlayerID, map[bool]string{true: "we win", false: "we lose"}[g.goalWon])
	g.markEnded()
}
