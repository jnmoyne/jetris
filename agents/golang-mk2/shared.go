package main

// Shared-board play (jetris-gameplays.md §3/§5, guide §4). Cooperative is ONE
// board for every player, without attack garbage, over at any top-out. Teams is
// one such board per team, with the garbage ledger and txn-gated transforms
// between them.

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	modeCooperative = 0
	modeTeams       = 2
)

// extra_columns is what every seat after the first adds to a shared board's
// width, and the step between the seats' spawn points (gameplays §2).
const (
	minExtraColumns = 4
	maxExtraColumns = width
)

// extraColumns clamps the meta's extra_columns. Absent (zero, as in older
// games) means a full `width` per seat.
func extraColumns(v int) int {
	if v <= 0 {
		return maxExtraColumns
	}
	return min(max(v, minExtraColumns), maxExtraColumns)
}

func sharedWidth(seats, extra int) int {
	return width + max(seats-1, 0)*extra
}

// extra_rows is what every seat after the first adds to a shared board's
// height, at the bottom.
const (
	standardHeight = headroom + 20
	minExtraRows   = 0
	maxExtraRows   = 10
)

// extraRows clamps the meta's extra_rows. Absent means none, unlike the
// columns.
func extraRows(v int) int {
	return min(max(v, minExtraRows), maxExtraRows)
}

func sharedHeight(seats, extra int) int {
	return standardHeight + max(seats-1, 0)*extraRows(extra)
}

// The number of teams (meta team_count); absent means two.
const (
	defaultTeamCount = 2
	minTeamCount     = 2
	maxTeamCount     = 6
)

// normalizeTeamCount clamps a meta's team_count, reading absent as the default.
func normalizeTeamCount(n int) int {
	if n <= 0 {
		return defaultTeamCount
	}
	return min(max(n, minTeamCount), maxTeamCount)
}

func teamLetter(t int) string {
	if t < 0 || t >= 26 {
		return strconv.Itoa(t)
	}
	return string(rune('A' + t))
}

// teamNames is the GUI's default team names (meta team_names): the piece
// colours in piece order.
func teamNames(n int) []string {
	colors := []string{"Green", "Blue", "Amber", "Violet", "Teal", "Coral", "Navy"}
	out := make([]string, n)
	for t := range out {
		out[t] = colors[t%len(colors)]
	}
	return out
}

const (
	minLevel      = 1
	maxLevel      = 15
	linesPerLevel = 10
)

func levelOf(lines int) int {
	return min(minLevel+max(lines, 0)/linesPerLevel, maxLevel)
}

// gravityInterval is Tetris Worlds' curve (gameplays §7): seconds per row =
// (0.8 − (L − 1) × 0.007)^(L − 1) at level L.
func gravityInterval(level int) time.Duration {
	level = min(max(level, minLevel), maxLevel)
	l := float64(level - 1)
	return time.Duration(math.Pow(0.8-l*0.007, l) * float64(time.Second))
}

// level is the level gravity falls at and the next clear scores at.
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

func (g *Game) shared() bool { return g.mode != modeCompetitive }

// sharedBlocked reports whether ANOTHER player's falling piece holds any of the
// cells: an obstacle that passes, and never locks or tops a piece out.
func (g *Game) sharedBlocked(cs [4]cell) bool {
	for _, c := range cs {
		if _, ok := g.othersAct[c]; ok {
			return true
		}
	}
	return false
}

// canMove is canPlace plus the other players' falling pieces.
func (g *Game) canMove(cs [4]cell) bool {
	return g.canPlace(cs) && !g.sharedBlocked(cs)
}

// dropRowShared is the hard-drop row, stopped by other players' pieces too. A
// piece resting on another ACTIVE piece does not lock there.
func (g *Game) dropRowShared(a active) int {
	row := a.row
	for g.canMove(pieceCells(a.pt, a.orient, row+1, a.col)) {
		row++
	}
	return row
}

// ---- the shared-board consumer ----

// handleBoardMsg folds one delivered board message into local state. Our own
// echoes are no-ops: the write-through recorded their sequences.
func (g *Game) handleBoardMsg(m jetstream.Msg) {
	var seq uint64
	if md, _ := m.Metadata(); md != nil {
		seq = md.Sequence.Stream
	}
	g.noteStreamSeq(seq)
	// The batch tells when a transform has arrived whole.
	batchID, batchEnd := m.Headers().Get(hBatchID), m.Headers().Get(hBatchCommit) != ""
	if m.Subject() == g.ownGarbageSubject() {
		var reg garbageReg
		_ = json.Unmarshal(m.Data(), &reg)
		g.mu.Lock()
		owed := g.foldGarbage(reg, seq)
		g.mu.Unlock()
		if owed {
			go g.applyOwedGarbage(g.runCtx)
		}
		if g.survival != "" {
			// The clock re-arms from the raise, whoever made it.
			select {
			case g.survivalKick <- struct{}{}:
			default:
			}
		}
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if m.Subject() == g.txnSubject() {
		var t txnReg
		_ = json.Unmarshal(m.Data(), &t)
		if seq <= g.txnSeq {
			return
		}
		g.txnSeq = seq
		g.noteTransformBatch(true, batchID, batchEnd)
		g.txnApplied = max(g.txnApplied, t.Applied)
		if slices.Contains(t.Topped, g.idx) {
			// Pushed off the top by a cascade: an elimination, not a lock-in.
			g.dead, g.piece = true, nil
		}
		if t.Full {
			g.dead = true // locked rows past the top: the whole board is out
		}
		return
	}
	if at, ok := parseCellSubject(m.Subject()); ok {
		var wc wireCell
		_ = json.Unmarshal(m.Data(), &wc)
		g.noteTransformBatch(false, batchID, batchEnd)
		g.foldCell(at, wc, seq)
	}
}

// foldCell folds one delivered cell into the board. Caller holds mu.
func (g *Game) foldCell(at cell, wc wireCell, seq uint64) {
	if seq <= g.seqs[at] {
		return
	}
	g.seqs[at] = seq
	switch {
	case wc.A && (!g.shared() || wc.Pi == g.idx):
		delete(g.locked, at)
		delete(g.othersAct, at)
		delete(g.peerCells, at)
		g.ownAct[at] = wc.anchor()
		g.adoptOwnPiece(wc.anchor())
	case wc.A:
		delete(g.locked, at)
		delete(g.ownAct, at)
		g.othersAct[at] = wc.Pi
		g.othersPiece[wc.Pi] = wc.anchor()
		g.notePeerCell(at, wc, seq, time.Now())
	default:
		delete(g.ownAct, at)
		delete(g.peerCells, at)
		g.dropOwner(at)
		if wc.O {
			g.locked[at] = wc
		} else {
			delete(g.locked, at)
		}
	}
}

// adoptOwnPiece adopts p as our piece once the stream holds it WHOLE: a
// crewmate's transform moved it. Not while batches of ours are in flight, whose
// echoes only catch up to our projection, and never from a part, which may be a
// stray copy. What an adoption leaves behind is swept with our next write.
// Caller holds mu.
func (g *Game) adoptOwnPiece(p active) {
	if g.inflight > 0 || (g.piece != nil && *g.piece == p) {
		return
	}
	for _, c := range p.cells() {
		if q, ok := g.ownAct[c]; !ok || q != p {
			return
		}
	}
	was := g.piece
	g.piece = &p
	if was == nil {
		return
	}
	if d := p.row - was.row; d > 0 && p.col == was.col && p.orient == was.orient && p.pt == was.pt {
		// A collapse moved the stack down too, so the plan moves with the piece
		// (execute).
		g.planShift += d
	} else {
		// Lifted, or moved some other way: the plan's rows no longer hold.
		g.requestReplan(replanCollapse)
	}
}

// dropOwner removes a cell from othersAct, and the owner's piece with its LAST
// cell. Caller holds mu.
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

// parseCellSubject extracts the cell from ...playfield.cell.<r>.<c>.
func parseCellSubject(subject string) (at cell, ok bool) {
	_, rest, _ := strings.Cut(subject, ".playfield.cell.")
	r, c, _ := strings.Cut(rest, ".")
	var errR, errC error
	at.r, errR = strconv.Atoi(r)
	at.c, errC = strconv.Atoi(c)
	return at, errR == nil && errC == nil
}

// ---- clears on shared boards ----

// clearProjection computes the board after a clear: the new settled map, and
// every OTHER player's falling piece shifted down with the stack, by owner.
func (g *Game) clearProjection(rows []int) (map[cell]wireCell, map[int]active) {
	under := func(r int) (n int) { // the cleared rows below row r
		for _, cleared := range rows {
			if cleared > r {
				n++
			}
		}
		return n
	}
	newLocked := make(map[cell]wireCell, len(g.locked))
	for at, v := range g.locked {
		if !slices.Contains(rows, at.r) {
			newLocked[cell{at.r + under(at.r), at.c}] = v
		}
	}
	moved := make(map[int]active, len(g.othersPiece))
	for pi, p := range g.othersPiece {
		cs := p.cells() // no cleared row crosses them
		moved[pi] = p.at(p.row + under(slices.MaxFunc(cs[:], cell.compare).r))
	}
	return newLocked, moved
}

// mergeCells is the batch with one update a cell, a cell written beating one
// vacated: an atomic batch with two writes to one subject always fails its CAS,
// and a piece moved with the stack may land on cells the batch also empties.
func mergeCells(cells []cellUpd) []cellUpd {
	at := make(map[cell]int, len(cells))
	var out []cellUpd
	for _, u := range cells {
		if i, ok := at[u.at]; !ok {
			at[u.at] = len(out)
			out = append(out, u)
		} else if u.c != nil {
			out[i] = u
		}
	}
	return out
}

// reindexOthers rebuilds othersAct from othersPiece after a transform of ours,
// and the idle clocks with it: the echoes that would restart them are ignored.
func (g *Game) reindexOthers() {
	g.othersAct = map[cell]int{}
	for pi, p := range g.othersPiece {
		for _, c := range p.cells() {
			g.othersAct[c] = pi
		}
	}
	g.rebuildPeerCells(time.Now())
}

// ---- events ----

// publishLineClear announces a lock that scored. The totals are CUMULATIVE, so
// a missed event costs receivers nothing.
func (g *Game) publishLineClear(ctx context.Context, c clearInfo, pts int, rows []int) {
	ev := map[string]any{
		"kind": "line_clear", "player_id": g.a.name, "player_idx": g.idx,
		"lines_cleared": c.lines, "cleared_rows": rows, "score": pts,
		"team": g.team, "total_score": g.score, "total_lines": g.lines,
		"piece_count": g.pieceIdx + 1, // the locking piece included: the index advances after the lock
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

// foldLineClear folds another player's cumulative totals, from a line_clear or
// a game_over, into the scoreboards as the difference from the last ones seen.
func (g *Game) foldLineClear(ev event) {
	if ev.PlayerID == g.a.name {
		return // our own echo: counted at publish time
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	last := g.senderTotals[ev.PlayerID]
	ds, dl := ev.TotalScore-last[0], ev.TotalLines-last[1]
	if ds < 0 || dl < 0 {
		return
	}
	g.senderTotals[ev.PlayerID] = [2]int{ev.TotalScore, ev.TotalLines}
	// An event that moves no total is a replay of one already counted.
	g.senderPieces[ev.PlayerID] = max(g.senderPieces[ev.PlayerID], ev.PieceCount)
	if ev.Kind == "line_clear" && (ds > 0 || dl > 0) {
		g.statsFor(ev.PlayerID).tally(ev.clear(), ev.TSpin, g.mode != modeCooperative, g.guideline)
	}
	g.senderTeams[ev.PlayerID] = ev.Team
	switch g.mode {
	case modeCooperative:
		// A board scored per seat shares the lines (the level), not the points.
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
	if g.senderStats[id] == nil {
		g.senderStats[id] = &playerStats{}
	}
	return g.senderStats[id]
}

// ---- outcomes ----

// teamDead reports whether every roster member of team t is eliminated. Caller
// holds mu.
func (g *Game) teamDead(t int) bool {
	seated := false
	for _, p := range g.roster {
		if p.Team == t {
			if !g.eliminated[p.PlayerID] {
				return false
			}
			seated = true
		}
	}
	// A team nobody holds a seat on any more is out: the game started with one.
	return seated || g.hadRivals
}

// othersDead reports whether every team but ours is out, i.e. we have won.
// Caller holds mu.
func (g *Game) othersDead() bool {
	for t := range g.teams() {
		if t != g.team && !g.teamDead(t) {
			return false
		}
	}
	return true
}

// winningTeam is the team that reached the line goal, else the one team still
// standing, else -1. Caller holds mu.
func (g *Game) winningTeam() int {
	if g.goalDecided {
		return g.goalTeam
	}
	alive := -1
	for t := 0; t < g.teams(); t++ {
		if g.teamDead(t) {
			continue
		}
		if alive >= 0 {
			return -1
		}
		alive = t
	}
	return alive
}

// nextGarbageTarget rotates our attacks over the opposing teams still standing,
// as the GUI's engine does (internal/engine/ledger.go). Caller holds mu.
func (g *Game) nextGarbageTarget() (t int) {
	n := g.teams()
	for range n - 1 {
		t = (g.team + 1 + g.attackRotor%(n-1)) % n
		g.attackRotor++
		if !g.teamDead(t) {
			break
		}
	}
	return t
}

// vacateOwnPiece takes our piece, strays included, off the board. It retries
// persistently: a piece left behind is an obstacle nobody can ever lock
// against. Caller holds mu.
func (g *Game) vacateOwnPiece(ctx context.Context) {
	g.settlePipeline(ctx) // barrier
	const maxAttempts = 10
	for range maxAttempts {
		if g.piece == nil {
			return
		}
		err := g.publishTransform(ctx, "vacate", vacates(g.ownActiveCells()))
		if !errors.Is(err, errCAS) {
			if err != nil {
				log.Printf("vacate: %v", err)
			}
			g.piece = nil
			return
		}
		// The winner's transform may have moved our cells, or vacated us
		// already.
		g.resyncAll(ctx)
	}
	log.Printf("vacate: gave up after %d attempts — dead piece may linger until the next board transform", maxAttempts)
	g.piece = nil
}

// waitForVerdict stays until one team is left, and reports whether it is OURS.
// The winning side archives.
func (g *Game) waitForVerdict(ctx context.Context) bool {
	verdict := func() (enemyDead, ownDead bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.othersDead(), g.teamDead(g.team)
	}
	for deadline := time.Now().Add(10 * time.Minute); time.Now().Before(deadline); {
		enemyDead, ownDead := verdict()
		if enemyDead {
			g.transitionFinishedAndArchive(ctx)
			return true
		}
		if ownDead {
			g.waitForEnd(ctx)
			return false
		}
		if !g.wait(ctx, 500*time.Millisecond) {
			enemyDead, _ = verdict()
			return enemyDead && g.isEnded()
		}
	}
	return false
}

// mySlot is this seat's slot on its playfield.
func (g *Game) mySlot() int {
	if g.mode == modeTeams {
		return g.teamSlot
	}
	return g.idx
}

// spawnColumn is our spawn column among the slots PRESENT on our playfield.
func (g *Game) spawnColumn(present []int) int { return g.spawnColumnFor(g.mySlot(), present) }

// spawnColumnFor is the spawn column of a slot among the present ones, itself
// included (gameplays §3/§5): ranked in slot order, an extra-columns step
// apart, the group centred on the board.
func (g *Game) spawnColumnFor(slot int, present []int) int {
	seats := g.seatsOnPF
	if seats <= 1 {
		return spawnCol
	}
	if slot < 0 || slot >= seats {
		return max(slot, 0)*g.extra + spawnCol
	}
	ranked := g.seatedSlots(present)
	if !slices.Contains(ranked, slot) {
		ranked = g.seatedSlots(append(ranked, slot))
	}
	// A step per empty seat is split evenly to either side.
	return (seats-len(ranked))*g.extra/2 + slices.Index(ranked, slot)*g.extra + spawnCol
}

// presentSlots is the slots seated on our playfield, per a listing's roster.
func (g *Game) presentSlots(roster []playerSummary) []int {
	var slots []int
	for _, p := range roster {
		switch {
		case g.mode == modeCooperative:
			slots = append(slots, p.Seat)
		case g.mode == modeTeams && p.Team == g.team:
			slots = append(slots, p.TeamSlot)
		}
	}
	slices.Sort(slots)
	return slots
}

// seatedSlots is the valid slots among those present, in slot order; every slot
// of the playfield when there is none.
func (g *Game) seatedSlots(present []int) []int {
	var all, seated []int
	for s := range g.seatsOnPF {
		all = append(all, s)
		if slices.Contains(present, s) {
			seated = append(seated, s)
		}
	}
	if seated == nil {
		return all
	}
	return seated
}

// redealLocked deals a split game's pieces out between the slots PRESENT on our
// playfield, as the GUI's engine does (outcome.go). Only our own sequence
// depends on it, so nobody has to agree. Returns whether the slots changed.
// Caller holds mu.
func (g *Game) redealLocked(present []int) bool {
	if !g.split || g.seatsOnPF <= 1 {
		return false
	}
	slots := g.seatedSlots(present)
	if slices.Equal(slots, g.presentPF) {
		return false
	}
	g.presentPF = slots
	rank := max(slices.Index(slots, g.mySlot()), 0) // -1: a seat we are leaving
	g.ration = pieceSetFor(g.metaSeed, len(slots), rank)
	return true
}

// playfieldLinesLocked is the lines cleared so far on the playfield of ev's
// sender, ours included (the GUI's goal.go). Caller holds mu.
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

// checkLineGoal ends the game when a line_clear (our own echo too) brings its
// sender's playfield to the goal (guide §5).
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
