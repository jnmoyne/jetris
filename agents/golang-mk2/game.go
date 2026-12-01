package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	mrand "math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/jetstreamext"
)

// errCAS signals a rejected CAS/gated write (wrong expected sequence): the
// caller flashes and resynchronizes rather than treating it as a hard error.
var errCAS = errors.New("cas conflict")

// active is the single falling piece: type, orientation, and anchor position.
type active struct{ pt, orient, row, col int }

// Game is this agent's authoritative engine for its OWN board in one
// game, plus the consumers that watch meta, events, and the garbage
// register. All board mutation is serialized by mu.
type Game struct {
	a   *Agent
	id  string
	idx int

	mode      int // modeCooperative / modeCompetitive / modeTeams
	team      int // teams: 0 = A, 1 = B, …
	teamCount int // teams: how many teams the game is played between (meta team_count; 2 unless the creator asked for more)
	teamSlot  int // teams: section index on the team board
	w         int // board width (competitive 10; a shared board 10 + extra_columns per seat beyond the first — sharedWidth)
	h         int // board height, headroom included (competitive 24; a shared board 24 + extra_rows per seat beyond the first — sharedHeight)
	spawnC    int // our spawn column: among the seats PRESENT on a shared board (spawnColumn), refreshed on every roster change
	extra     int // shared boards: the extra columns per seat (extraColumns), the step between neighbouring spawn points
	runCtx    context.Context
	pub       int // the publish discipline this game is played with (pipeline.go): the agent's --publish

	mu          sync.Mutex
	locked      map[cell]wireCell // settled cells (stack + garbage)
	seqs        map[cell]uint64   // per-cell CAS expectation (last stream seq)
	piece       *active
	ownAct      map[cell]active // our active cells as the stream has them (foldCell, the write-throughs), by the anchor each carries: the piece we hold, and any stray of ours left behind (strayOwnCells)
	othersAct   map[cell]int    // shared boards: other players' active cells → owner idx
	othersPiece map[int]active  // shared boards: other players' pieces by owner idx
	pieceIdx    int
	score       int // OWN cumulative score (line_clear events carry it)
	lines       int // OWN cumulative cleared lines
	// The Guideline scoring's account of our play (scoring.go, scoreLock):
	// comboRun counts the consecutive locks that cleared lines (0: none
	// running; the combo count is one less), b2bChain says the last clear
	// was a difficult one (a quad), so the next one is Back-to-Back.
	comboRun int
	b2bChain bool

	sharedScore  int                     // coop: the one shared score (all senders folded)
	individual   bool                    // coop: every seat scored on its own (meta scoring "individual"): the shared score is nobody's, the top score wins at the end
	totalLines   int                     // coop: all cleared lines (level source)
	teamScores   []int                   // teams: per-team scoreboard, one entry per team
	teamLines    []int                   // teams: per-team line totals (level source), one entry per team
	senderTotals map[string][2]int       // last cumulative {score,lines} folded per sender
	senderTeams  map[string]int          // the team each sender announced, for the line goal's per-playfield count
	senderStats  map[string]*playerStats // every seat's tally of its locks (statsFor) — the record's per-player stats; ours counted at publish time, the rest off their events
	senderPieces map[string]int          // every seat's piece count as its events last announced it
	outAt        map[string]time.Time    // when each seat's game_over landed, as the stream stamped it: where the time it played ends
	lineGoal     int                     // meta line_goal: the game ends when a playfield has cleared this many lines (0 = until top out)
	survival     string                  // meta survival, cooperative only: the rising floor's tier ("too_easy" / "super_easy" / "very_easy" / "easy" / "normal" / "hard"; "" = the floor stays put) — garbage rows rise on the crew's board on a clock that quickens with the level (survival.go)
	goalDecided  bool                    // the goal was reached (the verdict is in goalWon)
	goalWon      bool                    // we are on the playfield that reached it (or the top scorer of a board scored per seat)
	goalBy       string                  // competitive: the player whose board reached the goal — the record's only winner
	goalTeam     int                     // teams: the team whose board reached the goal — the record's winning team

	eliminated map[string]bool
	results    map[string]event
	roster     []playerSummary
	hadRivals  bool // the roster once held someone besides us: a roster down to us alone is a win, not a game never joined
	peerEnded  bool // coop: a peer's top-out ended the game — a finish every seated player makes (finishOnEnd)
	pauseAlone bool // the listing's agents_pause_alone, in an open game: alone on the roster, we wait for company between pieces (pauseWhileAlone)

	// attackRotor picks which opposing team our next attack lands on: past
	// two teams a clear cannot go to "the other" team, so targets rotate
	// (nextGarbageTarget). Guarded by mu.
	attackRotor int

	garbageOwed    int
	garbageBy      int
	garbageSeq     uint64        // the own board's garbage register's last stream sequence — the write-once CAS expectation of a survival raise (runSurvivalClock)
	survivalRaises int           // survival: the register's count of raises (the next raise's rows are drawn from it, survivalRaiseRows)
	survivalKick   chan struct{} // survival: a raise landed on the register (or the game started) — the clock re-arms from it
	txnApplied     int
	txnSeq         uint64
	// transformOpen is the batch of a teammate's transform being folded into
	// our view — its txn register in, its last message not yet
	// (noteTransformBatch) — and transformOpenAt when it opened.
	transformOpen   string
	transformOpenAt time.Time

	// The gravity clock (execute): nextGravity is when the piece's next row
	// falls due — set by the spawn, then advanced a step per row owed, so a
	// late turn of the loop owes every row the schedule passed and the
	// piece falls at the level's speed whatever the wire does; gravityDebt
	// is the rows a lost batch did not deliver (a CAS race, a repair that
	// put the piece back up), owed again at once. Guarded by mu.
	nextGravity time.Time
	gravityDebt int
	thinkLag    time.Duration                   // what a plan takes beyond its think pause, smoothed (noteThinkLag): gravity's rows meanwhile are where the walk starts
	planCost    [maxNextCount + 1]time.Duration // what a search takes at each lookahead depth, as timed in this game (notePlanCost)

	// The shared board's housekeeping (sweep.go): every foreign active cell's
	// idle clock, the deferred spawn's account of its blockers, and when the
	// current deferral began (stats). Guarded by mu.
	peerCells       map[cell]peerCell
	spawnBlock      spawnBlocker
	spawnDeferredAt time.Time

	softDropped  int          // rows the piece in play soft-dropped along its paths (path.go), a point a cell at the lock (scoreLock)
	restingSince time.Time    // shared boards: since when gravity has been blocked by the stack at the piece's current position (the lock delay's grace, coord.go lockDelay); zero while it falls or moves
	planShift    int          // rows a crewmate's collapse moved the piece in play down by since its plan was made (adoptOwnPiece): execute moves the plan's landing with it
	replan       replanReason // set under mu by whoever finds the plan no longer the thing to do (requestReplan): execute returns, playPieces re-plans

	st coordStats // the game's account of its traffic (stats.go)

	// The blackboard (blackboard.go, coord.go): our place on it, the claims
	// of our board's seats as the watch last delivered them, the highest
	// revision delivered and the channel closed on every delivery (awaitRev
	// waits on it), and our own claim in force. Guarded by mu.
	coord         *coordinator
	claims        map[int]claim
	bbRev         uint64
	bbNotify      chan struct{}
	planHoles     int  // the covered cells the plan in play expected its landing to add, on the board it was made on (spoils, and the stats)
	blockedReplan bool // the next plan is for a piece blocked where it stands: only placements it can walk to right now (replanBlocked)
	blockedPlans  int  // such re-plans the piece in play has had (execute bounds them)
	holeReplans   int  // re-plans of the piece in play because its landing would have covered more than planned (spoils)
	myClaim       *claim
	myRev         uint64
	myPrio        uint64         // our claim's place in the right of way (claim.prio): the revision this placement was first claimed at
	hurry         chan struct{}  // closed when a teammate's claim says it waits on our piece while we think (pause)
	postTail      chan struct{}  // closed when the last claim written without waiting (postAsync) is out: the writes keep their order
	myNext        []nextClaim    // the tentative placements our last claim said for the pieces in our NEXT well (claim.Next)
	myIntent      *nextClaim     // the one of them for the piece now in play, or about to be: kept, mostly (projection.intent)
	bbLogOnce     sync.Once      // the once-only log of a blackboard failure
	deps          []depWait      // the claims the piece in play must let land first (coord.go)
	depSince      time.Time      // since when the drop has been held for them (stats)
	ignoredClaims map[int]uint64 // seat → the place (claim.prio) of a claim waited on past its time: planned without until the seat claims anew

	metaSeed    uint64
	playerCount int
	nextCount   int
	holes       int    // holes punched in every garbage row this board raises (meta garbage_holes, 0..maxGarbageHoles; 0 = solid, permanent rows)
	randomHoles bool   // every garbage row draws its own hole columns (meta random_garbage_holes; off = one draw per raise)
	guideline   bool   // attacks follow the Guideline table, 0/1/2/4 rows for 1/2/3/4 lines (meta guideline_garbage; off = one row per line)
	ration      []int  // meta split_pieces: the piece types THIS seat draws from, ascending (rng.go pieceSetFor); nil = the full 7-bag every other game runs
	split       bool   // meta split_pieces on a playfield with seatmates: the deal follows the seats present (redeal)
	seatsOnPF   int    // seats sharing our playfield (coop: player_count; teams: the team size)
	presentPF   []int  // the slots the last deal was made among (sorted); nil = every slot
	bag         string // meta bag: how this seat's set — the seven types, or its ration — is dealt (rng.go pieceAtBag): "" the 7-bag, "double" the double bag, "none" no bag
	dead        bool

	// The batch pipeline (pipeline.go, guide §4.3). inflight counts the move
	// batches sent and not yet acked; inflightCells the in-flight writes per
	// cell (such a cell's expectation can only be none, or optimistic-mode's
	// prediction in inflightSeq); pipePredictedEnd is the predicted stream
	// sequence of the last in-flight batch's commit; pipeBroken marks a lost
	// batch until the repair. All guarded by mu; pipeCond (on mu) wakes
	// settlers and slot-waiters when a batch resolves. streamSeqSeen is the
	// highest stream sequence observed anywhere (consumers, acks, fetches) —
	// the stream's end as the agent knows it, what predictions start from.
	inflight         int
	inflightCells    map[cell]int
	inflightSeq      map[cell]uint64
	pipePredictedEnd uint64
	pipeBroken       bool
	pipeCond         *sync.Cond
	streamSeqSeen    atomic.Uint64

	stream       jetstream.Stream
	started      chan struct{}
	ended        chan struct{}
	startedOnce  sync.Once
	endedOnce    sync.Once
	consumeCtxts []jetstream.ConsumeContext
}

func newGame(a *Agent, id string, idx int) *Game {
	g := &Game{
		a: a, id: id, idx: idx,
		locked: map[cell]wireCell{}, seqs: map[cell]uint64{}, ownAct: map[cell]active{},
		othersAct: map[cell]int{}, othersPiece: map[int]active{}, senderTotals: map[string][2]int{},
		senderStats: map[string]*playerStats{}, senderPieces: map[string]int{}, outAt: map[string]time.Time{},
		eliminated: map[string]bool{}, results: map[string]event{},
		inflightCells: map[cell]int{}, inflightSeq: map[cell]uint64{},
		started: make(chan struct{}), ended: make(chan struct{}), survivalKick: make(chan struct{}, 1),
		claims: map[int]claim{}, bbNotify: make(chan struct{}),
	}
	g.pipeCond = sync.NewCond(&g.mu)
	g.pub = a.pub
	return g
}

func (g *Game) markStarted() { g.startedOnce.Do(func() { close(g.started) }) }
func (g *Game) markEnded()   { g.endedOnce.Do(func() { close(g.ended) }) }
func (g *Game) isEnded() bool {
	select {
	case <-g.ended:
		return true
	default:
		return false
	}
}

// height: 4 headroom + 20 visible for one seat, and the game's extra_rows
// more for every seat beyond the first on a shared board (sharedHeight, set
// in run). The headroom is the top `headroom` rows of every board whatever
// its height: a taller board grows downwards.
func (g *Game) height() int {
	if g.h <= 0 {
		return standardHeight
	}
	return g.h
}

// teams is how many teams this game is played between (2 unless the meta says
// otherwise), and teamSize how many seats each of them holds.
func (g *Game) teams() int {
	if g.teamCount < minTeamCount {
		return defaultTeamCount
	}
	return min(g.teamCount, maxTeamCount)
}

func (g *Game) teamSize() int { return g.playerCount / g.teams() }

// ---- subjects ------------------------------------------------------------

func (g *Game) cellSubject(c cell) string {
	switch g.mode {
	case modeCooperative:
		return fmt.Sprintf("jetris.game.%s.playfield.cell.%d.%d", g.id, c.r, c.c)
	case modeTeams:
		return fmt.Sprintf("jetris.game.%s.team.%d.playfield.cell.%d.%d", g.id, g.team, c.r, c.c)
	default:
		return fmt.Sprintf("jetris.game.%s.player.%s.playfield.cell.%d.%d", g.id, g.a.name, c.r, c.c)
	}
}

// garbageSubject is a victim board's garbage register: per-player in
// competitive, per-team in teams (pid ignored there; t is the team).
func (g *Game) garbageSubject(pid string) string {
	return fmt.Sprintf("jetris.game.%s.player.%s.playfield.garbage", g.id, pid)
}
func (g *Game) teamGarbageSubject(t int) string {
	return fmt.Sprintf("jetris.game.%s.team.%d.playfield.garbage", g.id, t)
}

// ownGarbageSubject is OUR board's garbage register: our private board's in
// competitive, our team's in teams, the crew's in a survival game (the one
// its clock advances, guide §4.4).
func (g *Game) ownGarbageSubject() string {
	switch g.mode {
	case modeCooperative:
		return fmt.Sprintf("jetris.game.%s.playfield.garbage", g.id)
	case modeTeams:
		return g.teamGarbageSubject(g.team)
	default:
		return g.garbageSubject(g.a.name)
	}
}
func (g *Game) txnSubject() string {
	switch g.mode {
	case modeCooperative:
		return fmt.Sprintf("jetris.game.%s.playfield.txn", g.id)
	case modeTeams:
		return fmt.Sprintf("jetris.game.%s.team.%d.playfield.txn", g.id, g.team)
	default:
		return fmt.Sprintf("jetris.game.%s.player.%s.playfield.txn", g.id, g.a.name)
	}
}

// ---- cell payloads -------------------------------------------------------

func (g *Game) activePayload(a active) *wireCell {
	c := &wireCell{T: a.pt, A: true, R: a.orient, Ar: a.row, Ac: a.col}
	if g.idx != 0 {
		c.Pi = g.idx
	}
	return c
}
func (g *Game) lockedPayload(pt int) wireCell {
	c := wireCell{O: true, T: pt}
	if g.idx != 0 {
		c.Pi = g.idx
	}
	return c
}

// maxGarbageHoles is the game's cap on meta garbage_holes (jetris-gameplays.md
// §1b): the empty cells punched in every garbage row a raise lands.
const maxGarbageHoles = 4

// garbageHoleColumns draws one set of hole columns: g.holes distinct random
// columns, always leaving at least one adversarial cell in the row. Empty
// when the game raises solid rows. A raise draws once for all its rows (the
// holes line up into a well) unless the game's random_garbage_holes is set,
// in which case every row draws its own.
func (g *Game) garbageHoleColumns() map[int]bool {
	n := min(g.holes, g.w-1)
	holes := make(map[int]bool, n)
	for _, c := range mrand.Perm(g.w)[:max(n, 0)] {
		holes[c] = true
	}
	return holes
}

func garbagePayload(causer int) wireCell {
	c := wireCell{O: true, T: 1, G: true}
	if causer != 0 {
		c.Pi = causer
	}
	return c
}
func payloadBytes(c *wireCell) []byte {
	if c == nil {
		return []byte("{}")
	}
	return c.bytes()
}

// activeCellSet returns the four cells of piece a as a set.
func cellSet(cs [4]cell) map[cell]bool {
	m := make(map[cell]bool, 4)
	for _, c := range cs {
		m[c] = true
	}
	return m
}

func (g *Game) canPlace(cs [4]cell) bool {
	h := g.height()
	for _, c := range cs {
		if c.r < 0 || c.r >= h || c.c < 0 || c.c >= g.w {
			return false
		}
		if _, ok := g.locked[c]; ok {
			return false
		}
	}
	return true
}

func (g *Game) dropRowLocked(a active) int {
	row := a.row
	for g.canPlace(pieceCells(a.pt, a.orient, row+1, a.col)) {
		row++
	}
	return row
}

// ---- atomic CAS batch publishing (guide §4.3) ----------------------------

type cellUpd struct {
	at    cell
	c     *wireCell // nil vacates
	guard bool      // carry this cell's CAS expectation whatever the batch (a lock's footing; a teammate's piece in a gated batch, where a shared board's cells all carry theirs anyway — publishGatedBatch)
	// forTxn makes the message assert the board's txn register, at the
	// sequence we hold for it, instead of its own subject: a gated lock's
	// footing (lockPiece).
	forTxn bool
}

// gated reports a shared board whose transforms go through the txn gate: a
// team's, and the crew's while its floor rises.
func (g *Game) gated() bool {
	return g.shared() && !(g.mode == modeCooperative && g.survival == "")
}

// transformOpenFor bounds how long a transform's batch is taken to be still
// arriving: its messages are consecutive on the stream, a delivery apart.
const transformOpenFor = 2 * time.Second

// noteTransformBatch follows a teammate's transform onto our view of the
// board, a message at a time. Its batch opens with the txn register (txn:
// one newer than ours) and is whole when its last message has been folded
// (last); between the two the view is neither the board before the
// transform nor the one after it, while the register a lock asserts is
// already the transform's own — so no lock is decided on it
// (transformInPart). Caller holds mu.
func (g *Game) noteTransformBatch(txn bool, batchID string, last bool) {
	switch {
	case txn && last:
		g.transformOpen = "" // a register alone in its batch: nothing follows it
	case txn:
		g.transformOpen, g.transformOpenAt = batchID, time.Now()
	case last && batchID == g.transformOpen:
		g.transformOpen = ""
	}
}

// transformInPart reports a teammate's transform our view holds in part.
// Caller holds mu.
func (g *Game) transformInPart() bool {
	return g.transformOpen != "" && time.Since(g.transformOpenAt) < transformOpenFor
}

// expect sets what a batch's message asserts: the board's txn register at
// the sequence we hold (forTxn — a gated lock's footing: no transform
// committed since the landing was decided), or with cas the cell's own
// sequence.
func (g *Game) expect(h nats.Header, u cellUpd, cas bool) {
	switch {
	case u.forTxn:
		h.Set(hExpectLast, fmt.Sprint(g.txnSeq))
		h.Set(hExpectSubj, g.txnSubject())
	case cas:
		h.Set(hExpectLast, fmt.Sprint(g.seqs[u.at]))
	}
}

func category(c *wireCell) int {
	switch {
	case c != nil && c.A:
		return 0
	case c != nil && c.O:
		return 1
	default:
		return 2
	}
}

func orderCells(cells []cellUpd) {
	sort.SliceStable(cells, func(i, j int) bool {
		ci, cj := category(cells[i].c), category(cells[j].c)
		if ci != cj {
			return ci < cj
		}
		if cells[i].at.r != cells[j].at.r {
			return cells[i].at.r < cells[j].at.r
		}
		return cells[i].at.c < cells[j].at.c
	})
}

// publishBatch publishes cell updates as ONE atomic batch, active→locked→empty
// ordered so a relocating piece never transiently vanishes on ordered
// consumers. With cas, each message carries its per-subject expected-last
// sequence; a mismatch drops the whole batch (errCAS). On success per-cell
// sequences advance by write-through.
func (g *Game) publishBatch(ctx context.Context, cells []cellUpd, cas bool) error {
	orderCells(cells)
	n := len(cells)
	if n == 0 {
		return nil
	}
	if n == 1 {
		u := cells[0]
		h := nats.Header{}
		g.expect(h, u, cas)
		if len(h) == 0 {
			h = nil
		}
		seq, conflict, err := g.a.casRequest(ctx, g.cellSubject(u.at), payloadBytes(u.c), h)
		if err != nil {
			return err
		}
		if conflict {
			return errCAS
		}
		g.noteStreamSeq(seq)
		g.seqs[u.at] = seq
		g.noteOwnWrites(cells)
		return nil
	}
	batchID := randID(22)
	var commitSeq uint64
	for i, u := range cells {
		subj := g.cellSubject(u.at)
		h := nats.Header{hBatchID: []string{batchID}, hBatchSeq: []string{fmt.Sprint(i + 1)}}
		g.expect(h, u, cas)
		last := i == n-1
		if last {
			h.Set(hBatchCommit, "1")
		}
		if i == 0 || last { // first (flow control) and commit are requests
			seq, conflict, err := g.a.casRequest(ctx, subj, payloadBytes(u.c), h)
			if err != nil {
				return err
			}
			if conflict {
				return errCAS
			}
			if last {
				commitSeq = seq
			}
		} else if err := g.a.nc.PublishMsg(&nats.Msg{Subject: subj, Data: payloadBytes(u.c), Header: h}); err != nil {
			return err
		}
	}
	g.noteStreamSeq(commitSeq)
	for i, u := range cells { // write-through
		g.seqs[u.at] = commitSeq - uint64(n-1-i)
	}
	g.noteOwnWrites(cells)
	return nil
}

// noteOwnWrites writes a batch of ours through to ownAct: the cells it made
// active cells of ours are ours there now, the rest — locked, vacated — no
// longer. Caller holds mu.
func (g *Game) noteOwnWrites(cells []cellUpd) {
	for _, u := range cells {
		if u.c != nil && u.c.A && (!g.shared() || u.c.Pi == g.idx) {
			g.ownAct[u.at] = active{u.c.T, u.c.R, u.c.Ar, u.c.Ac}
		} else {
			delete(g.ownAct, u.at)
		}
	}
}

// ownActiveCells returns every active cell of ours as the stream has it —
// the piece we hold, and any stray of ours (strayOwnCells) — for a write of
// the piece to vacate whatever it leaves: the piece's old cells, and the
// strays with them.
func (g *Game) ownActiveCells() []cell {
	return append(g.activeCells(), g.strayOwnCells()...)
}

// strayOwnCells returns the active cells of ours on the stream that are no
// part of the piece we hold — every one of them while we hold none — a copy
// of the piece an older client's stale collapse stranded beside it, left
// out of our vacates until now because they followed the piece alone. The
// cells an un-acked batch is still writing are not strays: theirs is the
// batch's to settle. Ordered top to bottom, left to right.
func (g *Game) strayOwnCells() []cell {
	var own map[cell]bool
	if g.piece != nil {
		own = cellSet(pieceCells(g.piece.pt, g.piece.orient, g.piece.row, g.piece.col))
	}
	var out []cell
	for at := range g.ownAct {
		if own[at] || g.inflightCells[at] > 0 {
			continue
		}
		if _, settled := g.locked[at]; settled {
			// Our view holds the stack there: no cell of ours to vacate,
			// whatever ownAct was left saying. A sweep never empties a
			// settled cell.
			delete(g.ownAct, at)
			continue
		}
		if _, theirs := g.othersAct[at]; theirs {
			delete(g.ownAct, at) // a crewmate's piece: theirs to keep
			continue
		}
		out = append(out, at)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].r != out[j].r {
			return out[i].r < out[j].r
		}
		return out[i].c < out[j].c
	})
	return out
}

// bestOwnPiece is the piece our active cells on the stream make: the anchor
// the most of them carry (a whole piece over a copy of it in part), ties to
// the top-most; nil while we have none. Caller holds mu.
func (g *Game) bestOwnPiece() *active {
	counts := map[active]int{}
	for _, p := range g.ownAct {
		counts[p]++
	}
	var best *active
	for p, n := range counts {
		q := p
		if best == nil || n > counts[*best] || (n == counts[*best] && (q.row < best.row || (q.row == best.row && q.col < best.col))) {
			best = &q
		}
	}
	return best
}

// txnReg is the per-board transaction register that gates bulk transforms.
type txnReg struct {
	Applied int    `json:"applied"`
	Op      string `json:"op,omitempty"`
	By      int    `json:"by,omitempty"`
	Topped  []int  `json:"topped,omitempty"`
	Full    bool   `json:"full,omitempty"`
}

// publishGatedBatch publishes one bulk transform (garbage application or
// line-clear collapse) as a single gated atomic batch: message 1 is the txn
// register carrying the per-subject CAS gate. A stale gate atomically rejects
// the WHOLE batch (errCAS) and nothing is stored. On a board of our own the
// cells after it carry no expectation: nobody else writes them. On a SHARED
// board every one of them carries its own — the gate orders transforms
// against each other, and a teammate's lock is no transform: a piece that
// spawned and locked since our view of the board is in no piece we guard, and
// a collapse committed behind it took the rows from under it and left it in
// the air (a raise wrote the risen stack through its bottom rows). The lock
// wrote its landing and rewrote its footing (footing), so the transform's
// write of either meets a sequence we do not hold, the batch is rejected
// whole, and the caller projects it again off the board as it is (guide
// §4.3).
func (g *Game) publishGatedBatch(ctx context.Context, txn txnReg, cells []cellUpd) error {
	orderCells(cells)
	n := len(cells) + 1
	batchID := randID(22)
	txnPayload, _ := json.Marshal(txn)
	h := nats.Header{hBatchID: []string{batchID}, hBatchSeq: []string{"1"}, hExpectLast: []string{fmt.Sprint(g.txnSeq)}}
	if n == 1 {
		h.Set(hBatchCommit, "1")
	}
	seq, conflict, err := g.a.casRequest(ctx, g.txnSubject(), txnPayload, h)
	if err != nil {
		return err
	}
	if conflict {
		return errCAS
	}
	commitSeq := seq
	for i, u := range cells {
		hh := nats.Header{hBatchID: []string{batchID}, hBatchSeq: []string{fmt.Sprint(i + 2)}}
		if u.guard || g.shared() {
			hh.Set(hExpectLast, fmt.Sprint(g.seqs[u.at]))
		}
		last := i == len(cells)-1
		if last {
			hh.Set(hBatchCommit, "1")
			s, conflict, err := g.a.casRequest(ctx, g.cellSubject(u.at), payloadBytes(u.c), hh)
			if err != nil {
				return err
			}
			if conflict {
				return errCAS
			}
			commitSeq = s
		} else if err := g.a.nc.PublishMsg(&nats.Msg{Subject: g.cellSubject(u.at), Data: payloadBytes(u.c), Header: hh}); err != nil {
			return err
		}
	}
	g.noteStreamSeq(commitSeq)
	g.txnSeq = commitSeq - uint64(n-1)
	g.txnApplied = txn.Applied
	for i, u := range cells {
		g.seqs[u.at] = commitSeq - uint64(n-1-(i+1))
	}
	// Written through to our own cells too, as publishBatch does: a
	// transform of ours that moves our own piece (a raise lifting it) leaves
	// its old cells ours in ownAct otherwise — nobody folds the echo of a
	// batch we hold the sequences of — and the piece's next write swept them
	// as strays, vacating whatever the transform had put there: the stack.
	g.noteOwnWrites(cells)
	return nil
}

// ---- board writes --------------------------------------------------------

func (g *Game) flash(cells []cell) {
	pts := make([][2]int, len(cells))
	for i, c := range cells {
		pts[i] = [2]int{c.r, c.c}
	}
	b, _ := json.Marshal(map[string]any{"pi": g.idx, "c": pts})
	_ = g.a.nc.Publish("jetris.flash."+g.id+"."+g.a.name, b)
	g.st.casLosses.Add(1)
}

// fetchChunk bounds the subjects per multi-subject direct get: the server
// answers at most 1024 results per request (413 Too Many Results, no
// pagination), so larger boards go in chunks.
const fetchChunk = 512

// boardMsg is one cell's last stream message: its sequence and decoded payload.
type boardMsg struct {
	seq uint64
	wc  wireCell
}

// fetchBoard fetches the last message of every cell of OUR board with orbit's
// multi-subject direct get (guide §4.5): one round trip per fetchChunk cells
// instead of one per cell. That matters on a real link — a 2v2 teams board is
// 600 cells, and the per-cell form froze the agent for ~20 s at 33 ms RTT on
// every dropped write. A fetch that needs several chunks is bound to the
// stream's current last sequence so the whole snapshot is consistent at one
// point in the stream; the board consumer's strictly-higher-sequence rule
// folds anything newer. Cells never written are absent from the result.
func (g *Game) fetchBoard(ctx context.Context) (map[cell]boardMsg, error) {
	h := g.height()
	subjects := make([]string, 0, h*g.w)
	for r := 0; r < h; r++ {
		for c := 0; c < g.w; c++ {
			subjects = append(subjects, g.cellSubject(cell{r, c}))
		}
	}
	var opts []jetstreamext.GetLastForOpt
	if len(subjects) > fetchChunk {
		info, err := g.stream.Info(ctx)
		if err != nil {
			return nil, err
		}
		opts = append(opts, jetstreamext.GetLastMsgsUpToSeq(info.State.LastSeq))
	}
	out := make(map[cell]boardMsg, len(subjects))
	for start := 0; start < len(subjects); start += fetchChunk {
		end := min(start+fetchChunk, len(subjects))
		msgs, err := jetstreamext.GetLastMsgsFor(ctx, g.a.js, gameStreamName(g.id), subjects[start:end], opts...)
		if err != nil {
			if errors.Is(err, jetstreamext.ErrNoMessages) {
				continue // nothing written under these subjects yet
			}
			return nil, err
		}
		for m, err := range msgs {
			if err != nil {
				if errors.Is(err, jetstreamext.ErrNoMessages) {
					continue
				}
				return nil, err
			}
			r, c, ok := parseCellSubject(m.Subject)
			if !ok {
				continue
			}
			var wc wireCell
			if len(m.Data) > 0 {
				_ = json.Unmarshal(m.Data, &wc)
			}
			g.noteStreamSeq(m.Sequence)
			out[cell{r, c}] = boardMsg{seq: m.Sequence, wc: wc}
		}
	}
	return out, nil
}

// resync refetches our own board from the stream after a dropped write. A
// fetch that fails outright leaves the current state in place (and logs)
// rather than wiping the board to empty.
func (g *Game) resync(ctx context.Context) {
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		log.Printf("resync: %v", err)
		return
	}
	g.foldSnapshot(snap)
}

// foldSnapshot replaces the local board state — settled cells, our own piece,
// on shared boards the other players' pieces, and every per-cell sequence —
// with one consistent stream snapshot. Caller holds mu.
func (g *Game) foldSnapshot(snap map[cell]boardMsg) {
	g.locked = map[cell]wireCell{}
	g.seqs = map[cell]uint64{}
	g.ownAct = map[cell]active{}
	oldClocks := g.peerCells
	now := time.Now()
	if g.shared() {
		g.othersAct = map[cell]int{}
		g.othersPiece = map[int]active{}
		g.peerCells = map[cell]peerCell{}
	}
	for at, m := range snap {
		g.seqs[at] = m.seq
		wc := m.wc
		switch {
		case wc.A && (!g.shared() || wc.Pi == g.idx):
			g.ownAct[at] = active{wc.T, wc.R, wc.Ar, wc.Ac}
		case wc.A:
			g.othersAct[at] = wc.Pi
			g.othersPiece[wc.Pi] = active{wc.T, wc.R, wc.Ar, wc.Ac}
			// The cell's idle clock survives the snapshot where its
			// sequence did: a resync restarts no clock (sweep.go).
			pc := peerCell{pi: wc.Pi, p: active{wc.T, wc.R, wc.Ar, wc.Ac}, seq: m.seq, at: now}
			if cur, ok := oldClocks[at]; ok && cur.seq == m.seq {
				pc.at = cur.at
			}
			g.peerCells[at] = pc
		case wc.O:
			g.locked[at] = wc
		}
	}
	// Our piece is the anchor most of our cells carry: a copy of it in
	// part, stranded beside it, is a stray for the next write to sweep.
	g.piece = g.bestOwnPiece()
}

func (g *Game) refreshRegisters(ctx context.Context) {
	if g.mode == modeCooperative && g.survival == "" {
		return // the crew's board carries registers only when its floor rises
	}
	if raw, err := g.stream.GetLastMsgForSubject(ctx, g.txnSubject()); err == nil {
		g.txnSeq = raw.Sequence
		var t txnReg
		if len(raw.Data) > 0 {
			_ = json.Unmarshal(raw.Data, &t)
		}
		g.txnApplied = t.Applied
	} else {
		g.txnSeq, g.txnApplied = 0, 0
	}
	if raw, err := g.stream.GetLastMsgForSubject(ctx, g.ownGarbageSubject()); err == nil {
		var reg garbageReg
		if len(raw.Data) > 0 {
			_ = json.Unmarshal(raw.Data, &reg)
		}
		if reg.Total > g.garbageOwed {
			g.garbageOwed = reg.Total
		}
		g.garbageBy = reg.By
		if raw.Sequence > g.garbageSeq {
			g.garbageSeq, g.survivalRaises = raw.Sequence, reg.Raises
		}
	}
}

type garbageReg struct {
	Total  int `json:"total"`
	By     int `json:"by"`
	Raises int `json:"raises,omitempty"` // survival: how many times the floor has risen (guide §4.4)
}

// publishPieceMove CAS-batches the diff between the current active cells and
// `to`. The optimistic mode (--publish optimistic) sends the batch and moves
// on — a loss surfaces later and settles the pipeline (pipeline.go). The
// pessimistic mode blocks on the ack; a dropped write flashes and resyncs.
func (g *Game) publishPieceMove(ctx context.Context, to active) bool {
	cells, old := g.moveBatch(to)
	if g.pub != pubPessimistic {
		if !g.publishBatchAsync(ctx, cells, old) {
			g.settlePipeline(ctx)
			return false
		}
		p := to
		g.piece = &p // the optimistic projection; the ack reconciles sequences
		return true
	}
	if err := g.publishBatch(ctx, cells, true); err != nil {
		if errors.Is(err, errCAS) {
			g.flash(old)
		} else {
			log.Printf("move: %v", err)
		}
		g.resync(ctx)
		return false
	}
	p := to
	g.piece = &p
	return true
}

// moveBatch is the batch that moves our piece to `to`: its cells there,
// and — vacated — every active cell of ours it leaves: the piece's old
// cells, and any stray of ours (ownActiveCells), which is also what
// flashes if the batch is lost. Caller holds mu.
func (g *Game) moveBatch(to active) (cells []cellUpd, old []cell) {
	old = g.ownActiveCells() // the piece's cells, and any stray of ours: swept with the move
	newCells := pieceCells(to.pt, to.orient, to.row, to.col)
	newSet := cellSet(newCells)
	for _, c := range newCells {
		cells = append(cells, cellUpd{at: c, c: g.activePayload(to)})
	}
	for _, c := range old {
		if !newSet[c] {
			cells = append(cells, cellUpd{at: c})
		}
	}
	return cells, old
}

func (g *Game) activeCells() []cell {
	if g.piece == nil {
		return nil
	}
	cs := pieceCells(g.piece.pt, g.piece.orient, g.piece.row, g.piece.col)
	return cs[:]
}

// pieceAt returns the piece type at the given index of THIS seat's sequence:
// the seven types, or — when the game deals its pieces out between teammates
// (meta split_pieces) — this seat's ration alone, dealt the way the game's
// bag rule says (meta bag: the 7-bag, the double bag, or no bag).
func (g *Game) pieceAt(index int) int {
	return pieceAtBag(g.metaSeed, g.ration, g.bag, index)
}

// rationNames spells a ration out in piece letters, for the log line that
// tells the operator which hand this agent was dealt.
func rationNames(set []int) string {
	out := ""
	for _, pt := range set {
		if out != "" {
			out += " "
		}
		out += string("IOTSZJL"[pt])
	}
	return out
}

// spawn publishes a fresh piece. Returns the spawn time, whether the piece is
// on the board, and whether we topped out. A spawn covered by LOCKED cells is
// the top-out; covered only by another player's falling piece it is DEFERRED —
// placed=false, topped=false — and the caller retries (gameplays §3).
func (g *Game) spawn(ctx context.Context) (spawnT time.Time, placed, topped bool) {
	g.settlePipeline(ctx) // barrier: exact expectations, converged board
	if g.piece != nil {
		// We already own a live piece on the board — adopted from a committed
		// transform that moved it (a garbage lift racing our NoCAS lock), or
		// re-adopted by a resync (execute's parked-piece escape). Spawning
		// over it would orphan its cells as a frozen ghost nothing ever
		// vacates (our own vacates follow g.piece). Resume it instead: the
		// caller re-plans from its actual position, same as the native
		// engine's rule of only spawning on the zero-active-cells edge.
		return time.Now(), true, false
	}
	pt := g.pieceAt(g.pieceIdx)
	n := active{pt, 0, spawnRow, g.spawnC}
	cs := pieceCells(pt, 0, spawnRow, g.spawnC)
	if !g.canPlace(cs) {
		return time.Time{}, false, true
	}
	if g.sharedBlocked(cs) {
		return time.Time{}, false, false // a transient piece is crossing our spawn
	}
	var cells []cellUpd
	for _, c := range cs {
		cells = append(cells, cellUpd{at: c, c: g.activePayload(n)})
	}
	for _, c := range g.strayOwnCells() {
		cells = append(cells, cellUpd{at: c}) // a cell of ours left behind goes with the spawn, vacated
	}
	if err := g.publishBatch(ctx, cells, true); err != nil {
		if errors.Is(err, errCAS) {
			g.flash(cs[:])
		} else {
			log.Printf("spawn: %v", err)
		}
		g.resync(ctx)
		return time.Now(), g.piece != nil, false
	}
	p := n
	g.piece = &p
	spawnT = time.Now()
	g.trace("spawned %s at col %d", string("IOTSZJL"[pt]), g.spawnC)
	g.nextGravity, g.gravityDebt = spawnT.Add(g.gravityNow()), 0
	g.softDropped, g.restingSince, g.replan, g.planShift = 0, time.Time{}, replanNone, 0
	g.holeReplans, g.planHoles, g.blockedReplan, g.blockedPlans = 0, 0, false, 0
	g.myClaim, g.myRev, g.myPrio, g.deps, g.depSince, g.ignoredClaims = nil, 0, 0, nil, time.Time{}, nil
	return spawnT, true, false
}

// lockRetries bounds the CAS lock's merge-retry on a shared board.
const lockRetries = 5

// footing is the cell a shared-board lock asserts beside the ones it
// writes: a settled cell right under the landing, written again as it is,
// with its expectation — the agent's carrier (a rewrite with the same
// content, as its transforms guard a crewmate's piece). A landing is where
// it is because of what is under it, and the cells a lock writes say
// nothing of that: a crewmate's clear takes the rows the piece was to stand
// on, leaves the landing's own cells as empty as they were, and the lock
// commits behind it — the piece settled in the air, over the rows that came
// down (an I four rows over the floor of the well, in a game at an 80 ms
// round trip: the crew played around the hole for the rest of it). A clear
// of any row at or under the footing moves the footing's cell — what comes
// down into it is the landing's own column, empty — so one footing cell
// sees every clear that matters; and the other way about, a clear made on
// a snapshot older than this lock meets the footing's new sequence and is
// made again, with the piece in it. None on a board of our own, and none
// for a landing on the floor: nothing clears under that. Caller holds mu.
func (g *Game) footing(dest [4]cell) (cell, wireCell, bool) {
	if !g.shared() {
		return cell{}, wireCell{}, false
	}
	set := cellSet(dest)
	best, found := cell{}, false
	for _, c := range dest {
		under := cell{c.r + 1, c.c}
		if under.r >= g.height() {
			return cell{}, wireCell{}, false
		}
		if set[under] {
			continue
		}
		if _, ok := g.locked[under]; ok && (!found || under.r > best.r) {
			best, found = under, true
		}
	}
	if !found {
		return cell{}, wireCell{}, false
	}
	return best, g.locked[best], true
}

// rests reports whether the landing still stands on something: the floor,
// or a settled cell that is not its own. Caller holds mu.
func (g *Game) rests(dest [4]cell) bool {
	set := cellSet(dest)
	for _, c := range dest {
		under := cell{c.r + 1, c.c}
		if under.r >= g.height() {
			return true
		}
		if _, ok := g.locked[under]; ok && !set[under] {
			return true
		}
	}
	return false
}

// landable reports whether a piece can settle at dest on the board as our
// view holds it: no cell of the landing taken by the stack or by another
// seat's falling piece, and something under it to stand on (rests). Caller
// holds mu.
func (g *Game) landable(dest [4]cell) bool {
	for _, c := range dest {
		if _, settled := g.locked[c]; settled {
			return false
		}
		if _, theirs := g.othersAct[c]; theirs {
			return false
		}
	}
	return g.rests(dest)
}

// lockPiece settles the piece at dest and runs the lock's consequences: the
// clears, the score, the announcement, the piece index. On a competitive
// board the lock is authoritative — NoCAS (guide §4.3): nobody else writes
// there. On a shared board it is a CAS batch with a bounded merge-retry,
// as the GUI's engines lock (publishProjectedCellsWithMergeRetry): the
// landing cells carry their last-seen sequences, so a stale view of ours
// can never bury a crewmate's piece that moved into them within the round
// trip — the batch is rejected instead, the board refetched, and the lock
// retried where the piece stands; unless a landing cell now holds another
// seat's cell (theirs to keep), our piece is gone or moved (a transform
// took it), or the retries run out — then the lock is DROPPED: false, the
// piece active where the stream has it, for the caller to re-plan. Caller
// holds mu.
func (g *Game) lockPiece(ctx context.Context, dest active) bool {
	// The hard drop's fall, two points a cell (scoreLock): from where the
	// piece stood to where it settles, less the rows the path soft-dropped
	// on the way (softDropped, a point a cell) — nothing when gravity
	// landed it there.
	if g.gated() && g.transformInPart() {
		// A teammate's transform our view holds in part: not a board to
		// settle a piece on, and its txn register — which the lock would
		// assert — is in already. Nothing is written; the caller plans
		// again, on the board the transform leaves.
		return false
	}
	fell := 0
	var before active
	if g.piece != nil {
		fell = max(dest.row-g.piece.row-g.softDropped, 0)
		before = *g.piece
	}
	txn := g.txnSeq // the transforms the landing was decided after
	destCells := pieceCells(dest.pt, dest.orient, dest.row, dest.col)
	destSet := cellSet(destCells)
	if !g.landable(destCells) {
		// The landing was worked out a moment ago, and the turn let go of
		// the board since (the pipeline settling ahead of the lock): a
		// transform of our own committed meanwhile — a raise we applied —
		// or a teammate's write was folded, and the board our view holds is
		// not the one the landing stood on. Every sequence the lock would
		// assert is the new board's own, so nothing on the wire would turn
		// it away. Nothing is written; the caller plans again.
		g.st.locksDropped++
		return false
	}
	lp := g.lockedPayload(dest.pt)
	for attempt := 0; ; attempt++ {
		old := g.ownActiveCells() // the piece's cells, and any stray of ours: swept with the lock
		var cells []cellUpd
		for _, c := range destCells {
			cc := lp
			cells = append(cells, cellUpd{at: c, c: &cc})
		}
		for _, c := range old {
			if !destSet[c] {
				cells = append(cells, cellUpd{at: c})
			}
		}
		if at, wc, ok := g.footing(destCells); ok {
			// Behind the gate the footing's message asserts the txn
			// register instead of its own sequence: that NO transform
			// committed since the landing was decided. Every transform
			// moves the register, and not every one moves a cell the
			// lock names — a raise that brings holes up into the landing
			// and the footing's image into its place changes none of
			// them, and the lock committed past what had risen into the
			// piece's way down.
			cells = append(cells, cellUpd{at: at, c: &wc, forTxn: g.gated()})
		}
		err := g.publishBatch(ctx, cells, g.shared())
		if err == nil {
			break
		}
		if !errors.Is(err, errCAS) {
			log.Printf("lock: %v", err)
			g.resync(ctx)
			return false
		}
		g.flash(destCells[:])
		g.st.lockRetries++
		if g.gated() {
			g.refreshRegisters(ctx) // before the board: a transform between the two leaves the register behind, never ahead
		}
		g.resync(ctx)
		if g.gated() && g.txnSeq != txn {
			g.st.locksDropped++
			return false // a transform committed since the landing was decided: it is decided again
		}
		if g.piece == nil || *g.piece != before {
			g.st.locksDropped++
			return false // gone, or moved by a transform: re-plan from where it is
		}
		if !g.rests(destCells) {
			g.st.locksDropped++
			return false // the stack went from under the landing (a clear): it is further down now
		}
		for _, c := range destCells {
			if _, theirs := g.othersAct[c]; theirs {
				g.st.locksDropped++
				return false // a crewmate's piece is where we meant to land
			}
			if _, settled := g.locked[c]; settled {
				g.st.locksDropped++
				return false // the stack rose under us: the landing is elsewhere now
			}
		}
		if attempt+1 >= lockRetries {
			log.Printf("lock: dropped after %d CAS losses", lockRetries)
			g.st.locksDropped++
			return false
		}
		// A short, seat-staggered pause before the retry, as the GUI's.
		time.Sleep(min(time.Duration(attempt+1+g.idx)*200*time.Microsecond, 2*time.Millisecond))
	}
	holesBefore := g.toGridProjected().holes()
	for _, c := range destCells {
		g.locked[c] = lp
	}
	made := g.toGridProjected().holes() - holesBefore
	g.st.holesMade += max(made, 0)
	g.st.holesPlanned += max(g.planHoles, 0)
	g.trace("locked at rot %d col %d row %d after %d attempt(s): holes %+d (the plan expected %+d)", dest.orient, dest.col, dest.row, g.st.lockRetries, made, g.planHoles)
	g.planHoles = 0
	g.st.reachCols += max(dest.col-g.spawnC, g.spawnC-dest.col)
	g.piece = nil
	if g.coord != nil {
		// Tell the board: the claim is fulfilled, at these cells (the
		// teammates project them until the lock's echo reaches them).
		lc := g.claimFor(dest, placement{orient: dest.orient, col: dest.col, dest: destCells}, phaseLocked, 0)
		lc.Next = g.myNext // still where the next ones are meant to go, the first of them the piece about to spawn
		g.postLockedAsync(lc)
		if g.myIntent != nil && g.myIntent.Piece == g.pieceIdx {
			g.st.intentsMade++
			if g.myIntent.Rot == dest.orient && g.myIntent.Col == dest.col {
				g.st.intentsKept++
			}
		}
		g.myIntent = nil
		if len(g.myNext) > 0 && g.myNext[0].Piece == g.pieceIdx+1 {
			n := g.myNext[0]
			g.myIntent = &n
		}
		g.myClaim, g.deps = nil, nil
		g.endDepWait(time.Now())
	}
	done := g.completedRows()
	if g.shared() {
		done = g.completedRowsShared()
	}
	if len(done) > 0 {
		g.clearRows(ctx, done, fell)
	} else {
		g.scoreLock(ctx, 0, fell, nil) // no line: the drop's points, and the combo ends
	}
	g.pieceIdx++
	if g.mode == modeCompetitive {
		g.bumpMetaPieceIdx(ctx) // shared modes: every seat has its own index; the meta field stays the creator's
	}
	return true
}

// completedRows: every cell settled and at least one of them ours/the stack's
// — a solid garbage row is permanent, a garbage row whose holes the stack
// filled clears like any other (gameplays §4).
func (g *Game) completedRows() []int {
	var out []int
	h := g.height()
	for r := 0; r < h; r++ {
		full, stack := true, false
		for c := 0; c < g.w; c++ {
			cc, ok := g.locked[cell{r, c}]
			if !ok {
				full = false
				break
			}
			if !cc.G {
				stack = true
			}
		}
		if full && stack {
			out = append(out, r)
		}
	}
	return out
}

// clearRows collapses completed rows: competitive and teams as a GATED
// transform (teams also shifting teammates' pieces down with the stack), coop
// as a CAS merge-retry batch — unless the crew's floor rises (survival),
// when the crew's board carries the gate and the clear takes it like a
// team's, so it can never race the floor's NoCAS shrink from a stale
// snapshot; then scores the clear, announces it, and routes the attack
// (competitive: every surviving opponent; teams: the opposing board; coop:
// nobody).
func (g *Game) clearRows(ctx context.Context, rows []int, fell int) {
	clearedRows := append([]int(nil), rows...)
	cleared := 0
	if g.mode == modeCooperative && g.survival == "" {
		cleared = g.clearRowsCoop(ctx, rows)
	} else {
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				g.refreshRegisters(ctx)
				g.resync(ctx)
				rows = g.completedRows()
				if g.shared() {
					rows = g.completedRowsShared()
				}
				if len(rows) == 0 {
					return
				}
			}
			var diff []cellUpd
			if g.shared() {
				newLocked, moved := g.clearProjection(rows)
				diff = g.diffCells(newLocked)
				for pi, np := range moved {
					op := g.othersPiece[pi]
					oldCells := cellSet(pieceCells(op.pt, op.orient, op.row, op.col))
					newSet := cellSet(pieceCells(np.pt, np.orient, np.row, np.col))
					pl := wireCell{T: np.pt, A: true, R: np.orient, Ar: np.row, Ac: np.col, Pi: pi}
					// guard: a teammate locking or moving mid-shift must
					// atomically reject this batch (the recompute sees their
					// new reality) — never strand a ghost at the shifted spot.
					for c := range newSet {
						cc := pl
						diff = append(diff, cellUpd{at: c, c: &cc, guard: true})
					}
					for c := range oldCells {
						if !newSet[c] {
							if _, isLocked := newLocked[c]; !isLocked {
								diff = append(diff, cellUpd{at: c, guard: true})
							}
						}
					}
				}
				diff = mergeCells(diff) // a piece shifted into a cell the stack held: one write a cell
				txn := txnReg{Applied: g.txnApplied, Op: "clear", By: g.idx}
				if err := g.publishGatedBatch(ctx, txn, diff); err != nil {
					if errors.Is(err, errCAS) {
						continue
					}
					log.Printf("clear: %v", err)
					return
				}
				g.locked = newLocked
				for pi, np := range moved {
					g.othersPiece[pi] = np
				}
				g.reindexOthers()
			} else {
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
				diff = g.diffCells(newLocked)
				txn := txnReg{Applied: g.txnApplied, Op: "clear", By: g.idx}
				if err := g.publishGatedBatch(ctx, txn, diff); err != nil {
					if errors.Is(err, errCAS) {
						continue
					}
					log.Printf("clear: %v", err)
					return
				}
				g.locked = newLocked
			}
			cleared = len(rows)
			break
		}
	}
	if cleared == 0 {
		return
	}
	c := g.scoreLock(ctx, cleared, fell, clearedRows)
	if rows := c.attackRows(g.guideline); rows > 0 {
		switch g.mode {
		case modeCompetitive:
			g.bumpVictimLedgers(ctx, rows)
		case modeTeams:
			g.bumpTeamLedger(ctx, rows)
		}
	}
}

// attackRows converts a plain clear of lines rows into the garbage it owes:
// one row per line, or under the game's guideline_garbage rule the Guideline
// table — a single sends nothing, a double 1 row, a triple 2, a quad 4
// (gameplays §4). The full rule, with the T-spin rows and the Back-to-Back
// and perfect-clear bonuses, is clearInfo.attackRows.
func (g *Game) attackRows(lines int) int {
	return clearInfo{lines: lines}.attackRows(g.guideline)
}

// scoreLevel is the level the next clear is scored at (the level BEFORE the
// clear): the one gravity falls at (level) — the shared progression's on a
// shared board, this seat's own lines' in competitive, the level the GUI's
// HUD shows.
func (g *Game) scoreLevel() int {
	return g.level()
}

// scoreLock is the Guideline's account of the lock that just settled
// (scoring.go; gameplays § Scoring): a clear of lines rows — the run of
// consecutive clearing locks is the combo, a quad extends the Back-to-Back
// chain and a plain clear breaks it, a board left empty is a perfect clear —
// or no clear at all, which ends the combo and leaves the chain alone. The
// points are the clear's at the level before it plus the hard drop's two a
// cell (fell); they go to our own totals and to the shared or team score.
// Every lock that scored on a shared board is announced with our cumulative
// totals, a clear or not, so every peer's shared score converges on every
// point; in competitive only a clear is (nobody folds our points there).
// Call with g.mu held.
func (g *Game) scoreLock(ctx context.Context, lines, fell int, clearedRows []int) clearInfo {
	level := g.scoreLevel()
	var c clearInfo
	if lines > 0 {
		g.comboRun++
		c = clearInfo{lines: lines, combo: g.comboRun - 1, perfect: len(g.locked) == 0}
		c.backToBack = g.b2bChain && c.difficult()
		g.b2bChain = c.difficult()
	} else {
		g.comboRun = 0
	}
	pts := c.points(level) + dropPoints(g.softDropped, fell)
	g.softDropped = 0
	switch g.mode {
	case modeCooperative:
		g.sharedScore += pts
		g.totalLines += lines
	case modeTeams:
		g.teamScores[g.team] += pts
		g.teamLines[g.team] += lines
	}
	g.score += pts
	g.lines += lines
	if lines > 0 || (pts > 0 && g.shared()) {
		// Our own tally, counted here as every peer counts it off the event.
		g.statsFor(g.a.name).tally(c, int(c.spin), g.mode != modeCooperative, g.guideline)
		g.publishLineClear(ctx, c, pts, clearedRows)
	}
	return c
}

// bumpTeamLedger CAS-adds `lines` to ONE opposing team's garbage register:
// between two teams the other one, and past that the rotation's next, so an
// attack weighs what it always did rather than hitting every opponent at once
// (the same rule the GUI engine plays by — internal/engine/ledger.go).
func (g *Game) bumpTeamLedger(ctx context.Context, lines int) {
	subject := g.teamGarbageSubject(g.nextGarbageTarget())
	for i := 0; i < 20; i++ {
		var total int
		var seq uint64
		if raw, err := g.stream.GetLastMsgForSubject(ctx, subject); err == nil {
			var reg garbageReg
			if len(raw.Data) > 0 {
				_ = json.Unmarshal(raw.Data, &reg)
			}
			total, seq = reg.Total, raw.Sequence
		}
		payload, _ := json.Marshal(garbageReg{Total: total + lines, By: g.idx})
		_, conflict, err := g.a.casRequest(ctx, subject, payload, nats.Header{hExpectLast: []string{fmt.Sprint(seq)}})
		if err != nil {
			log.Printf("team ledger bump: %v", err)
			return
		}
		if !conflict {
			return
		}
	}
}

// diffCells returns the cell updates that turn g.locked into newLocked.
func (g *Game) diffCells(newLocked map[cell]wireCell) []cellUpd {
	var diff []cellUpd
	h := g.height()
	for r := 0; r < h; r++ {
		for c := 0; c < g.w; c++ {
			at := cell{r, c}
			nv, nok := newLocked[at]
			ov, ook := g.locked[at]
			if nok != ook || nv != ov {
				if nok {
					cc := nv
					diff = append(diff, cellUpd{at: at, c: &cc})
				} else {
					diff = append(diff, cellUpd{at: at})
				}
			}
		}
	}
	return diff
}

// bumpVictimLedgers CAS-adds `lines` to every surviving opponent's garbage
// register; the register is a cumulative total so concurrent attackers converge.
func (g *Game) bumpVictimLedgers(ctx context.Context, lines int) {
	for _, p := range g.roster {
		pid := p.PlayerID
		if pid == g.a.name || g.eliminated[pid] {
			continue
		}
		subject := g.garbageSubject(pid)
		for i := 0; i < 20; i++ {
			var total int
			var seq uint64
			if raw, err := g.stream.GetLastMsgForSubject(ctx, subject); err == nil {
				var reg garbageReg
				if len(raw.Data) > 0 {
					_ = json.Unmarshal(raw.Data, &reg)
				}
				total, seq = reg.Total, raw.Sequence
			}
			payload, _ := json.Marshal(garbageReg{Total: total + lines, By: g.idx})
			_, conflict, err := g.a.casRequest(ctx, subject, payload, nats.Header{hExpectLast: []string{fmt.Sprint(seq)}})
			if err != nil {
				log.Printf("ledger bump %s: %v", pid, err)
				break
			}
			if !conflict {
				break
			}
			// lost the add race to another attacker: refresh and re-add
		}
	}
}

func (g *Game) bumpMetaPieceIdx(ctx context.Context) {
	meta, seq, err := g.a.fetchMeta(ctx, g.id)
	if err != nil {
		return
	}
	meta.set("piece_idx", g.pieceIdx)
	_, _, _ = g.a.metaPublish(ctx, g.id, meta.bytes(), seq)
}

// applyOwedGarbage applies the outstanding deficit as one gated cascade: shift
// the stack up, fill the bottom with adversarial rows (punched with the
// game's garbage_holes, the same columns on every row of the raise), lift the
// falling piece the minimum needed to clear the risen stack (top out if it is
// pushed off), and top out if locked cells are shoved past row 0.
func (g *Game) applyOwedGarbage(ctx context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.settlePipeline(ctx) // barrier: the gated batch needs exact expectations
	for attempt := 0; attempt < 3; attempt++ {
		n := g.garbageOwed - g.txnApplied
		if n <= 0 || g.dead {
			return
		}
		causer := g.garbageBy
		gp := garbagePayload(causer)
		h := g.height()
		boardFull := false
		for c := range g.locked {
			if c.r < n {
				boardFull = true
				break
			}
		}
		newLocked := map[cell]wireCell{}
		for c, v := range g.locked {
			if c.r-n >= 0 {
				newLocked[cell{c.r - n, c.c}] = v
			}
		}
		// The floor's holes follow the seed and the rows' ordinals — the
		// board's count of rows applied so far — so the well moves every
		// four rows whichever raises the rows came in, and a recompute after
		// a lost gate draws exactly the same (survivalHoles); an attack's
		// rows draw at random, once per raise or once per row.
		var floor [][]int
		if g.survival != "" {
			floor = survivalHoles(g.w, g.holes, g.txnApplied, n, g.randomHoles, g.metaSeed)
		}
		var holes map[int]bool
		for r := h - n; r < h; r++ {
			switch {
			case floor != nil:
				holes = map[int]bool{}
				for _, c := range floor[r-(h-n)] {
					holes[c] = true
				}
			case holes == nil || g.randomHoles:
				holes = g.garbageHoleColumns()
			}
			for c := 0; c < g.w; c++ {
				if holes[c] {
					continue
				}
				newLocked[cell{r, c}] = gp
			}
		}
		// Lift EVERY falling piece — ours and, in teams, every teammate's —
		// the minimum rows that clear the risen stack. Lifts cascade: a
		// lifted piece is an obstacle for pieces above it (gameplays §5). A
		// piece pushed off the top eliminates its owner (txn.topped).
		type lifted struct {
			owner    int
			from, to active
			squeezed bool
		}
		var pieces []lifted
		if g.piece != nil {
			pieces = append(pieces, lifted{owner: g.idx, from: *g.piece})
		}
		for pi, p := range g.othersPiece {
			pieces = append(pieces, lifted{owner: pi, from: p})
		}
		// Lowest piece first, so a rising column of pieces cascades upward.
		sort.Slice(pieces, func(i, j int) bool { return pieces[i].from.row > pieces[j].from.row })
		obstacles := func(cs [4]cell, settled map[cell]wireCell, placedSoFar map[cell]bool) bool {
			for _, c := range cs {
				if c.c < 0 || c.c >= g.w || c.r >= g.height() {
					return false
				}
				if _, ok := settled[c]; ok {
					return false
				}
				if placedSoFar[c] {
					return false
				}
			}
			return true
		}
		placedCells := map[cell]bool{}
		var toppedOwners []int
		for i := range pieces {
			pc := &pieces[i]
			pc.squeezed = true
			for k := 0; ; k++ {
				cand := active{pc.from.pt, pc.from.orient, pc.from.row - k, pc.from.col}
				cs := pieceCells(cand.pt, cand.orient, cand.row, cand.col)
				minR := cs[0].r
				for _, c := range cs[1:] {
					if c.r < minR {
						minR = c.r
					}
				}
				if minR < 0 {
					break // off the top: squeezed out
				}
				if obstacles(cs, newLocked, placedCells) {
					pc.to, pc.squeezed = cand, false
					for _, c := range cs {
						placedCells[c] = true
					}
					break
				}
			}
			if pc.squeezed {
				toppedOwners = append(toppedOwners, pc.owner)
			}
		}
		diff := g.diffCells(newLocked)
		for _, pc := range pieces {
			oldCells := cellSet(pieceCells(pc.from.pt, pc.from.orient, pc.from.row, pc.from.col))
			if pc.squeezed {
				for c := range oldCells {
					if _, in := newLocked[c]; !in {
						diff = append(diff, cellUpd{at: c, guard: pc.owner != g.idx})
					}
				}
				continue
			}
			if pc.to == pc.from {
				// Untouched teammate piece: guard it with expectation
				// carriers so a concurrent move rejects this whole batch
				// instead of being buried under a stale projection.
				if pc.owner != g.idx {
					for c := range oldCells {
						pl := wireCell{T: pc.from.pt, A: true, R: pc.from.orient, Ar: pc.from.row, Ac: pc.from.col, Pi: pc.owner}
						diff = append(diff, cellUpd{at: c, c: &pl, guard: true})
					}
				}
				continue
			}
			newSet := cellSet(pieceCells(pc.to.pt, pc.to.orient, pc.to.row, pc.to.col))
			pl := wireCell{T: pc.to.pt, A: true, R: pc.to.orient, Ar: pc.to.row, Ac: pc.to.col}
			if pc.owner != 0 {
				pl.Pi = pc.owner
			}
			for c := range newSet {
				cc := pl
				diff = append(diff, cellUpd{at: c, c: &cc, guard: pc.owner != g.idx})
			}
			for c := range oldCells {
				if !newSet[c] {
					if _, in := newLocked[c]; !in {
						diff = append(diff, cellUpd{at: c, guard: pc.owner != g.idx})
					}
				}
			}
		}
		diff = mergeCells(diff) // a piece lifted into a cell another left, or the stack did: one write a cell
		txn := txnReg{Applied: g.garbageOwed, Op: "shrink", By: g.idx}
		txn.Topped = toppedOwners
		if boardFull {
			txn.Full = true
		}
		if err := g.publishGatedBatch(ctx, txn, diff); err != nil {
			if errors.Is(err, errCAS) {
				g.refreshRegisters(ctx)
				g.resync(ctx)
				continue
			}
			log.Printf("garbage: %v", err)
			return
		}
		g.locked = newLocked
		mySqueezed := false
		for _, pc := range pieces {
			if pc.owner == g.idx {
				if pc.squeezed {
					g.piece, mySqueezed = nil, true
				} else if pc.to != pc.from {
					p := pc.to
					g.piece = &p
				}
			} else {
				if pc.squeezed {
					delete(g.othersPiece, pc.owner)
				} else if pc.to != pc.from {
					g.othersPiece[pc.owner] = pc.to
				}
			}
		}
		g.reindexOthers()
		log.Printf("garbage: +%d row(s) from player %d", n, causer)
		if mySqueezed || boardFull {
			g.dead = true
		}
		return
	}
}

// canPlaceIn is canPlace against an explicit locked map (used mid-transform).
func (g *Game) canPlaceIn(locked map[cell]wireCell, cs [4]cell) bool {
	h := g.height()
	for _, c := range cs {
		if c.r < 0 || c.r >= h || c.c < 0 || c.c >= g.w {
			return false
		}
		if _, ok := locked[c]; ok {
			return false
		}
	}
	return true
}

// ---- consumers -----------------------------------------------------------

func (g *Game) startConsumers(ctx context.Context) error {
	metaCons, err := g.consume(ctx, metaSubject(g.id), func(m jetstream.Msg) {
		o := toObj(m.Data())
		st := o.str("status")
		if st == "in_progress" {
			g.markStarted()
		}
		if st == "finished" || st == "archived" || st == "cancelled" {
			g.markEnded()
		}
	}, true)
	if err != nil {
		return err
	}
	eventsCons, err := g.consume(ctx, "jetris.game."+g.id+".events.>", func(m jetstream.Msg) {
		var ev event
		if json.Unmarshal(m.Data(), &ev) != nil {
			return
		}
		switch ev.Kind {
		case "line_clear":
			g.foldLineClear(ev)
			g.checkLineGoal(ev)
		case "game_over":
			// Stamped by the server: where the sender's time played ends
			// (the record's per-player stats).
			if md, err := m.Metadata(); err == nil {
				g.mu.Lock()
				if g.outAt == nil {
					g.outAt = map[string]time.Time{}
				}
				g.outAt[ev.PlayerID] = md.Timestamp
				g.mu.Unlock()
			}
			g.onGameOver(ev)
		}
	}, true)
	if err != nil {
		return err
	}
	g.consumeCtxts = []jetstream.ConsumeContext{metaCons, eventsCons}
	if g.shared() {
		// The shared board's cells (and, in teams, its garbage/txn registers)
		// arrive on one board consumer.
		boardCons, err := g.consume(ctx, g.boardFilter(), g.handleBoardMsg, true)
		if err != nil {
			return err
		}
		g.consumeCtxts = append(g.consumeCtxts, boardCons)
	} else {
		garbageCons, err := g.consume(ctx, g.garbageSubject(g.a.name), func(m jetstream.Msg) {
			var reg garbageReg
			if len(m.Data()) > 0 {
				_ = json.Unmarshal(m.Data(), &reg)
			}
			g.mu.Lock()
			if reg.Total > g.garbageOwed {
				g.garbageOwed = reg.Total
			}
			g.garbageBy = reg.By
			need := g.garbageOwed > g.txnApplied && !g.dead
			g.mu.Unlock()
			if need {
				g.applyOwedGarbage(ctx)
			}
		}, false)
		if err != nil {
			return err
		}
		g.consumeCtxts = append(g.consumeCtxts, garbageCons)
	}
	return nil
}

// consume attaches an ordered consumer filtered to one subject. endOnErr marks
// the game ended if the consumer dies (its stream was deleted).
func (g *Game) consume(ctx context.Context, filter string, handler jetstream.MessageHandler, endOnErr bool) (jetstream.ConsumeContext, error) {
	cons, err := g.stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{FilterSubjects: []string{filter}})
	if err != nil {
		return nil, err
	}
	return cons.Consume(handler, jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
		if endOnErr {
			g.markEnded()
		}
	}))
}

func (g *Game) stopConsumers() {
	for _, c := range g.consumeCtxts {
		if c != nil {
			c.Stop()
		}
	}
}

// ---- the game ------------------------------------------------------------

// opponentNames lists the other seats' display names for the log.
func (g *Game) opponentNames() string {
	var names []string
	for _, p := range g.roster {
		if p.PlayerID == g.a.name {
			continue
		}
		n := p.Name
		if n == "" {
			n = p.PlayerID
		}
		if g.mode == modeTeams {
			n += " (team " + teamLetter(p.Team) + ")"
		}
		names = append(names, n)
	}
	if len(names) == 0 {
		return "nobody else"
	}
	return strings.Join(names, ", ")
}

func (g *Game) run(ctx context.Context) bool {
	meta, _, err := g.a.fetchMeta(ctx, g.id)
	if err != nil {
		log.Printf("fetch meta: %v", err)
		return false
	}
	g.metaSeed = meta.u64("seed")
	g.mode = meta.int("mode")
	g.playerCount = meta.int("player_count")
	g.individual = g.mode == modeCooperative && g.playerCount > 1 && meta.str("scoring") == "individual"
	g.lineGoal = max(meta.int("line_goal"), 0)
	if g.lineGoal > 0 {
		log.Printf("line goal: the first playfield to clear %d lines wins", g.lineGoal)
	}
	if g.mode == modeCooperative {
		g.survival = normalizeSurvival(meta.str("survival")) // absent (pre-field meta, any other mode) = the floor stays put
	}
	if g.survival != "" {
		log.Printf("survival: the floor rises on the %s tier until the crew tops out", g.survival)
	}
	if g.individual {
		log.Printf("scoring: every seat on its own — the top score wins")
	}
	g.teamCount = normalizeTeamCount(meta.int("team_count")) // absent (pre-field meta) = the historical two
	g.nextCount = meta.int("next_count")
	g.holes = min(max(meta.int("garbage_holes"), 0), maxGarbageHoles) // absent (pre-field meta) = 0: solid rows
	if g.survival != "" {
		g.holes = max(g.holes, minSurvivalHoles) // a row the floor raises must be clearable
	}
	g.randomHoles = meta.boolv("random_garbage_holes") && g.holes > 0
	g.guideline = meta.boolv("guideline_garbage")
	g.bag = normalizeBag(meta.str("bag")) // absent (pre-field meta) = the 7-bag
	if g.bag != bagSingle {
		log.Printf("bag rule: %s", bagLabel(g.bag))
	}
	g.a.mu.Lock()
	listing := g.a.listings[g.id]
	g.roster = listing.players()
	g.a.mu.Unlock()
	// The creator's pause-when-alone rule (guide §5 step 4): only an open
	// game's roster can dwindle to us alone, so it is read off the listing
	// there alone.
	g.pauseAlone = listing.boolv("agents_pause_alone") && !listing.boolv("invite_only")
	if g.pauseAlone {
		log.Printf("agents pause when alone: left as the only player, we wait for company")
	}
	// Board geometry and our spawn section (gameplays §2/§3/§5). Every seat
	// tracks its own piece index on shared boards; competitive keeps the
	// legacy meta counter.
	extra := extraColumns(meta.int("extra_columns"))
	extraR := extraRows(meta.int("extra_rows"))
	g.w, g.h, g.spawnC = width, standardHeight, spawnCol
	switch g.mode {
	case modeCooperative:
		g.w = sharedWidth(g.playerCount, extra)
		g.h = sharedHeight(g.playerCount, extraR)
		g.extra = extra
		// The piece split (gameplays §5) on the crew's board: the seven
		// types dealt out between the seats off the game's seed, this seat
		// playing only its own ration. A crew of one is dealt the whole bag.
		g.seatsOnPF = g.playerCount
		// Our spawn point among the seats present (gameplays §3): an open
		// game's roster is whoever holds a seat right now, refreshed by
		// onRoster as it changes.
		g.spawnC = g.spawnColumn(g.presentSlots(g.roster))
		if meta.boolv("split_pieces") && g.playerCount > 1 {
			g.split = true
			g.ration = pieceSetFor(g.metaSeed, g.playerCount, g.idx)
			log.Printf("split pieces: seat %d holds %s", g.idx, rationNames(g.ration))
		}
	case modeTeams:
		g.teamScores, g.teamLines = make([]int, g.teams()), make([]int, g.teams())
		for _, p := range g.roster {
			if p.PlayerID == g.a.name {
				g.team, g.teamSlot = p.Team, p.TeamSlot
			}
		}
		teamSize := g.teamSize()
		g.w = sharedWidth(teamSize, extra)
		g.h = sharedHeight(teamSize, extraR)
		g.extra = extra
		// The piece split (gameplays §5): the seven types dealt out between
		// the teammates off the game's seed, this seat playing only its own
		// ration. A team of one has nobody to split with and is dealt the
		// whole bag, so the deal is only read past that.
		g.seatsOnPF = teamSize
		// Our spawn point among the team's slots present (gameplays §5),
		// refreshed by onRoster as the roster changes.
		g.spawnC = g.spawnColumn(g.presentSlots(g.roster))
		if meta.boolv("split_pieces") && teamSize > 1 {
			g.split = true
			g.ration = pieceSetFor(g.metaSeed, teamSize, g.teamSlot)
			log.Printf("split pieces: slot %d holds %s", g.teamSlot, rationNames(g.ration))
		}
	default:
		g.pieceIdx = meta.int("piece_idx")
	}
	if g.w > maxGridWidth {
		// joinGame turns such a game down off its listing; this is the
		// meta's word on it, for a listing that said otherwise.
		log.Printf("a board of %d columns is wider than golang-mk2 plays (%d) — not playing", g.w, maxGridWidth)
		return false
	}
	// The blackboard (guide §1.4): a team to coordinate with — the crew of
	// a board scored together, or our team — and a bucket to do it on.
	if g.a.coordinate && g.a.blackboard() != nil {
		if b := boardName(g.mode, g.team, g.individual, g.seatsOnPF); b != "" {
			if key := claimKey(g.id, b, g.idx); key != "" {
				g.coord = &coordinator{board: b, key: key, watch: g.id + "." + b + ".*"}
				log.Printf("coordinating with the %s board's agents on the blackboard (%s)", b, key)
				defer func() {
					dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					g.dropClaim(dctx)
				}()
			}
		}
	}
	g.runCtx = ctx
	if g.stream, err = g.a.stream(ctx, g.id); err != nil {
		log.Printf("stream: %v", err)
		return false
	}
	if err := g.startConsumers(ctx); err != nil {
		log.Printf("consumers: %v", err)
		return false
	}
	defer g.stopConsumers()
	if g.coord != nil {
		go g.claimWatch(ctx) // our board's claims, for the life of the game (blackboard.go)
	}

	if g.a.toggleReady(ctx, g.id) {
		log.Print("all ready — running the countdown")
		g.a.runCountdown(ctx, g.id)
	}
	// A game that never fills or readies must not wedge the agent forever:
	// after the wait timeout we walk away cleanly (guide §5 step 6) and return to
	// the lobby.
	start := time.NewTimer(g.a.wait)
	defer start.Stop()
	select {
	case <-g.started:
	case <-start.C:
		log.Printf("game %s did not start within %s — un-joining", g.id, g.a.wait)
		g.a.unjoinGame(ctx, g.id)
		return false
	case <-g.ended:
		return false
	case <-ctx.Done():
		return false
	case <-g.a.stopCh:
		return false
	}
	g.a.mu.Lock()
	if pl := g.a.listings[g.id].players(); len(pl) > 0 {
		g.roster = pl
	}
	g.a.mu.Unlock()
	log.Printf("game started with %s", g.opponentNames())
	g.mu.Lock()
	g.st.started = time.Now()
	g.mu.Unlock()
	if g.survival != "" {
		go g.runSurvivalClock(ctx) // the rising floor's clock, beside the piece loop (survival.go)
	}
	if g.shared() && g.seatsOnPF > 1 {
		go g.sweepLoop(ctx) // the idle-piece sweep every playing peer owes the board (sweep.go)
	}

	won := g.playPieces(ctx)
	g.mu.Lock()
	log.Print(g.statsLine())
	g.mu.Unlock()
	if g.a.stopping() && !g.isEnded() {
		// Stopped mid-game: leave the board clean and the seat free (guide
		// §5 step 7) instead of vanishing with a piece on the board.
		g.leaveRunning()
		return false
	}
	g.mu.Lock()
	byGoal := g.goalDecided
	g.mu.Unlock()
	if won || byGoal || g.finishOnEnd() {
		// A winner finishes the game (the CAS makes it idempotent — every
		// winner may). A goal-ended game, and the crew's game a peer's
		// top-out ended, are finished by every player alike, so the finish
		// never waits on one client that knows the rule or stays connected.
		g.transitionFinishedAndArchive(ctx)
	} else {
		g.waitForEnd(ctx)
	}
	return won
}

func (g *Game) playPieces(ctx context.Context) bool {
	deferrals := 0
	rethinking := false // the piece in play is re-planned from where it stands (requestReplan)
	for !g.isEnded() {
		g.mu.Lock()
		dead := g.dead
		g.mu.Unlock()
		if dead {
			return g.topOut(ctx)
		}
		// Between pieces — no piece of ours on the board — is where an agent
		// left alone waits for company, when the game says so.
		if !g.pauseWhileAlone(ctx) {
			break
		}
		g.mu.Lock()
		spawnT, placed, over := g.spawn(ctx)
		g.mu.Unlock()
		if over {
			return g.topOut(ctx)
		}
		if !placed {
			// Deferred spawn: a teammate's falling piece is crossing our spawn
			// cells (or our spawn batch lost its CAS). Retry shortly — the
			// blocker falls away within a tick (gameplays §3). A blocker that
			// stays put is a piece nobody is moving: after
			// spawnBlockedVacateAfter we vacate it whole and spawn
			// (noteSpawnBlocked, sweep.go); and one that never falls away for
			// another reason is a lock we mis-tracked, so the board is also
			// rebuilt from the stream now and then rather than wedge forever.
			deferrals++
			g.mu.Lock()
			now := time.Now()
			if g.spawnDeferredAt.IsZero() {
				g.spawnDeferredAt = now
				g.st.deferredSpawns++
			}
			if g.piece == nil {
				g.noteSpawnBlocked(ctx, g.spawnCells(), now)
			}
			if strays := g.strayOwnCells(); len(strays) > 0 {
				// Cells of ours left behind hold a crewmate's spawn box as
				// surely as theirs hold ours: swept now, not at our next
				// write, which waits on this spawn.
				vac := make([]cellUpd, 0, len(strays))
				for _, c := range strays {
					vac = append(vac, cellUpd{at: c})
				}
				if err := g.publishBatch(ctx, vac, true); err != nil && errors.Is(err, errCAS) {
					g.resyncShared(ctx)
				}
			}
			if deferrals%30 == 0 {
				g.settlePipeline(ctx)
				g.resyncShared(ctx)
			}
			g.mu.Unlock()
			if !g.wait(ctx, 100*time.Millisecond) {
				break
			}
			continue
		}
		deferrals = 0
		g.mu.Lock()
		if !g.spawnDeferredAt.IsZero() {
			g.st.deferredMs += time.Since(g.spawnDeferredAt).Milliseconds()
			g.spawnDeferredAt = time.Time{}
		}
		g.spawnBlock = spawnBlocker{}
		g.mu.Unlock()
		// The think pause: the difficulty's for a fresh piece, a short one
		// for a re-plan — the piece is on the board already. The plan is
		// made, and claimed, BEFORE it: the claim is on the blackboard for
		// the whole of the pause, which is when the teammates need it.
		delay := g.thinkPause()
		if rethinking {
			delay, rethinking = rethinkDelay, false
		}
		g.mu.Lock()
		piece := g.piece
		g.mu.Unlock()
		if piece == nil {
			continue // spawn was dropped by CAS; resynced, try again
		}
		thinkT := time.Now()
		plan, pending, ok := g.plan(ctx, *piece, delay)
		if !ok {
			return g.topOut(ctx)
		}
		if !g.pause(ctx, g.pauseLeft(delay, thinkT)) {
			break
		}
		plan = g.confirmPlan(ctx, *piece, plan, pending)
		g.mu.Lock()
		g.noteThinkLag(time.Since(thinkT) - delay)
		g.mu.Unlock()
		g.execute(ctx, plan, spawnT)
		g.mu.Lock()
		dead = g.dead
		if g.piece != nil && g.replan != replanNone {
			log.Printf("re-planning: %s", g.replan)
			g.replan, rethinking = replanNone, true
		}
		g.mu.Unlock()
		if dead {
			return g.topOut(ctx)
		}
		if g.winCheck() {
			return true
		}
	}
	return !g.dead && g.winCheck()
}

// plan chooses the piece's placement — and, on a coordinated board, claims
// it (guide §1.4): the placement is planned on the projection of the
// teammates' claims (buildProjection) and posted to the blackboard. What
// follows the post — waiting for the claim's own echo, and with it every
// claim made before it, then yielding to the earlier ones that overlap —
// is confirmPlan's, run once the caller has thought (playPieces): the
// echo's round trip overlaps the pause instead of preceding it. pause is
// how long that will be, part of what the teammates are told to expect.
// Returns false only with nowhere to place the piece at all — a top-out.
// mu is held for the snapshot alone: the blackboard round trip runs
// outside it.
func (g *Game) plan(ctx context.Context, p active, pause time.Duration) (placement, *pendingClaim, bool) {
	g.mu.Lock()
	var gr *grid
	var proj *projection
	if g.coord != nil {
		gr, proj = g.buildProjection()
		if g.blockedReplan {
			// Blocked where it stood: only what the piece can walk to
			// this instant is an answer (replanBlocked).
			proj.route, proj.routeNow = g.routeCostsNow(p), true
			g.blockedReplan = false
		} else {
			// The walk starts where gravity will have the piece by then,
			// not where it stands: what the stack walls off from there is
			// out of reach, however near it looks from the spawn row.
			now := time.Now()
			from := g.fallenAt(p, now.Add(pause+g.thinkLag))
			proj.route, proj.routeNow = g.routeCosts(from, now, pause), from != p
		}
	} else {
		gr = g.toGrid()
	}
	pieceIdx, spawnC := g.pieceIdx, g.spawnC
	g.mu.Unlock()
	upcoming := revealedPieces(g.metaSeed, g.ration, g.bag, pieceIdx, g.nextCount, g.a.tn.lookahead)
	// As far into the preview as the level leaves time for.
	g.mu.Lock()
	upcoming = upcoming[:g.lookaheadWithin(len(upcoming))]
	g.mu.Unlock()
	searchT := time.Now()
	ranked := planPlacementsFrom(gr, p.pt, p.orient, p.row, p.col, spawnC, upcoming, proj)
	g.mu.Lock()
	g.notePlanCost(len(upcoming), time.Since(searchT))
	g.mu.Unlock()
	pl, ok := choose(ranked, g.a.tn, g.a.rng)
	if !ok && proj != nil {
		// Nothing on the projection — a claimed landing walls the piece in
		// where it stands: the board itself decides whether there is
		// nowhere to go (a top-out) or just nowhere clear of the claims.
		g.mu.Lock()
		gr = g.toGrid()
		g.mu.Unlock()
		ranked = planPlacementsFrom(gr, p.pt, p.orient, p.row, p.col, spawnC, upcoming, nil)
		pl, ok = choose(ranked, g.a.tn, g.a.rng)
		proj = nil
	}
	if ok {
		g.notePlanHoles(gr, pl)
	}
	if !ok || g.coord == nil || proj == nil {
		g.trace("planned rot %d col %d row %d (score %.1f, %d candidates)", pl.orient, pl.col, pl.dropRow, pl.score, len(ranked))
		return pl, nil, ok
	}
	g.trace("planned rot %d col %d row %d (score %.1f, %d candidates, wait on %v, well %d on %v high %v ready %d, lines %d)", pl.orient, pl.col, pl.dropRow, pl.score, len(ranked), pl.waitOn, proj.well, proj.wellOn, proj.wellHigh, wellReady(gr, proj.well), pl.lines)
	eta := pause + g.a.tn.moveDelay + 50*time.Millisecond
	c := g.claimFor(p, pl, phasePlanned, eta)
	// Where the pieces in our NEXT well go from here, as the lookahead has
	// it (guide §1.4: our own preview, and no further than the game shows).
	// The search that ranked the placement found the line already, when the
	// placement was in its beam.
	if len(upcoming) > 0 {
		line := pl.pv
		if line == nil {
			after, _, _ := simulateLock(gr, pl.dest)
			line = principalVariation(after, spawnC, upcoming, proj.wellSpec())
		}
		for i, x := range line {
			if i >= maxNextClaims {
				break
			}
			c.Next = append(c.Next, nextClaim{Piece: pieceIdx + 1 + i, Type: upcoming[i], Rot: x.orient, Col: x.col})
		}
	}
	g.mu.Lock()
	g.myNext = c.Next
	g.mu.Unlock()
	rev, err := g.postClaim(ctx, c)
	if err != nil {
		g.bbLogOnce.Do(func() { log.Printf("blackboard: %v (repeats not logged)", err) })
		return pl, nil, true // uncoordinated for this piece
	}
	return pl, &pendingClaim{c: c, rev: rev, ranked: ranked, proj: proj, gr: gr, eta: eta}, true
}

// notePlanHoles records what the plan expects its landing to cover on the
// board it was made on — the stats' measure of the holes a plan chose,
// against the ones its lock then made (lockPiece).
func (g *Game) notePlanHoles(gr *grid, pl placement) {
	sim := gr.clone()
	for _, c := range pl.dest {
		if c.r >= 0 && c.r < sim.h && c.c >= 0 && c.c < sim.w {
			sim.set(c.r, c.c, 1)
		}
	}
	n := sim.holes() - gr.holes()
	g.mu.Lock()
	g.planHoles = n
	g.mu.Unlock()
}

// pendingClaim is a claim posted and not yet confirmed: the placement's
// ranking and projection, for the yields confirmPlan may have to make.
type pendingClaim struct {
	c      claim
	rev    uint64
	ranked []placement
	proj   *projection
	gr     *grid
	eta    time.Duration
}

// confirmPlan is the second half of a coordinated plan: once the claim's
// own echo is in (awaitRev — every claim made before ours has then been
// seen) the placement is checked against those (classify). Overlapped by
// an earlier claim, it yields: the next placement clear of every earlier
// landing — the ranking has it already, no new plan needed — is claimed in
// its turn, until one stands (or three have been tried, and the wire
// decides, as it always did). Ordered after earlier claims, it is kept,
// with the waits they impose (deps). Returns the placement to execute.
func (g *Game) confirmPlan(ctx context.Context, p active, pl placement, pc *pendingClaim) placement {
	if pc == nil {
		return pl
	}
	c, rev, ranked := pc.c, pc.rev, pc.ranked
	if ok, timedOut := g.awaitRev(ctx, rev, echoTimeout); !ok {
		if timedOut {
			g.mu.Lock()
			g.st.echoTimeouts++
			g.mu.Unlock()
		}
		return pl
	}
	for attempt := 0; ; attempt++ {
		g.mu.Lock()
		prio := rev
		if mine, ok := g.claims[g.idx]; ok && mine.rev == rev {
			prio = mine.order() // the same placement claimed again keeps its place
		}
		kind, more, taken := g.classify(p, pl, prio)
		if kind != conflictOverlap || attempt >= 2 {
			g.myClaim, g.myRev, g.myPrio = &c, rev, prio
			g.deps = g.mergeDeps(pl, pc.proj, more)
			g.trace("claimed at rev %d: %v, %d dep(s)", rev, kind, len(g.deps))
			g.mu.Unlock()
			return pl
		}
		g.st.claimsYielded++
		g.trace("yielding at rev %d: an earlier claim overlaps", rev)
		g.mu.Unlock()
		ranked = clearOf(ranked, taken)
		next, ok := choose(ranked, g.a.tn, g.a.rng)
		if !ok {
			return pl // nothing clear of them: the wire decides
		}
		pl = next
		g.notePlanHoles(pc.gr, pl)
		c = g.claimFor(p, pl, phasePlanned, g.a.tn.moveDelay+50*time.Millisecond)
		g.mu.Lock()
		g.myNext = nil // said for another landing of this piece: not for this one
		g.mu.Unlock()
		var err error
		if rev, err = g.postClaim(ctx, c); err != nil {
			return pl
		}
		if ok, _ := g.awaitRev(ctx, rev, echoTimeout); !ok {
			return pl
		}
	}
}

// clearOf is the ranking without the placements whose landing meets any of
// the cells.
func clearOf(ranked []placement, cells map[cell]bool) []placement {
	out := ranked[:0:0]
	for _, pl := range ranked {
		clear := true
		for _, d := range pl.dest {
			if cells[d] {
				clear = false
				break
			}
		}
		if clear {
			out = append(out, pl)
		}
	}
	return out
}

// toGrid snapshots the settled board for the planner (caller holds mu). Other
// players' falling pieces are marked as obstacles (3): solid for placement and
// every feature, but never completing a row — the planner routes around the
// transient obstacle without fantasizing a clear through it.
func (g *Game) toGrid() *grid {
	gr := newGrid(g.height(), g.w)
	for c, v := range g.locked {
		if c.r < 0 || c.r >= gr.h || c.c < 0 || c.c >= gr.w {
			continue
		}
		if v.G {
			gr.set(c.r, c.c, 2)
		} else {
			gr.set(c.r, c.c, 1)
		}
	}
	for c := range g.othersAct {
		if c.r >= 0 && c.r < gr.h && c.c >= 0 && c.c < gr.w {
			gr.set(c.r, c.c, 3)
		}
	}
	return gr
}

// execute drives the piece to its plan — the path to the planned column and
// orientation (findPath), then the hard drop and the lock, as ONE batch when
// the way is clear; with --soft-drop the walk goes alone and the piece then
// soft-drops a row per turn to its landing — honoring gravity all the while: the rows a deadline
// owes fall as one batch first, and the walk follows in the same turn, so a
// fast level never keeps the piece from walking. On a shared board another
// player's falling piece is a TRANSIENT obstacle: blocked by it we wait at
// the spot the path search picks (out of a teammate's spawn box), never
// lock against it, and never top out on it (gameplays §3). It returns when
// the piece has locked, or when the plan is no longer the thing to do —
// g.replan says why (requestReplan), and playPieces re-plans from where the
// piece stands — or when the game or the agent stops.
func (g *Game) execute(ctx context.Context, plan placement, spawnT time.Time) {
	g.mu.Lock()
	if g.nextGravity.IsZero() {
		// A piece adopted before any spawn of ours set the clock.
		g.nextGravity = spawnT.Add(g.gravityNow())
	}
	g.mu.Unlock()
	lastProgress := time.Now()
	var lastPos active
	var staleSince time.Time // when the plan first read as stale (checkPlan)
	// The current wait on a crewmate's piece, for the stats: one episode
	// from the first blocked turn to the next move.
	var waitingSince time.Time
	noteWait := func(now time.Time) {
		if waitingSince.IsZero() {
			waitingSince = now
			g.st.walkWaits++
		}
	}
	// blocked accounts a turn spent behind the seats' falling pieces: the
	// wait is announced on the blackboard when it starts (announceWait),
	// and past our patience with them (blockPatience) the piece is planned
	// again among what it can reach — true, and the caller returns.
	var blockedSince time.Time
	blocked := func(now time.Time, seats []int) bool {
		noteWait(now)
		if len(seats) == 0 {
			return false
		}
		if blockedSince.IsZero() {
			blockedSince = now
			g.announceWait(seats)
		}
		if g.blockedPlans < maxBlockedPlans && now.Sub(blockedSince) > g.blockPatience(seats, now) {
			g.blockedPlans++
			g.blockedReplan = true
			g.requestReplan(replanBlocked)
			return true
		}
		return false
	}
	endWait := func(now time.Time) {
		if !waitingSince.IsZero() {
			g.st.walkWaitMs += now.Sub(waitingSince).Milliseconds()
			waitingSince = time.Time{}
		}
		blockedSince = time.Time{}
	}
	// leave ends the turn with mu held: the wait's account closed, mu released.
	leave := func(now time.Time) {
		endWait(now)
		g.mu.Unlock()
	}
	for {
		g.mu.Lock()
		now := time.Now()
		if g.dead || g.isEnded() {
			leave(now)
			return
		}
		if g.planShift != 0 {
			// A crewmate's clear collapsed rows under the piece and it was
			// re-adopted lower (adoptOwnPiece): the plan keeps its column
			// and orientation, and its landing is derived again on the
			// board as it stands (relandPlan). A clear alone moves the
			// landing down by the rows it moved the piece — the cleared
			// rows were full, so they lay under both. Any other landing
			// means the stack in those columns changed as well (the lock
			// that made the clear left cells there, or another one landed):
			// the plan was made for a board that is gone, and is made again.
			was, shift := plan.dropRow, g.planShift
			plan = g.relandPlan(*g.piece, plan)
			g.planShift = 0
			g.trace("collapse: the piece moved %d row(s), the landing %d → %d", shift, was, plan.dropRow)
			if plan.dropRow != was+shift {
				g.requestReplan(replanCollapse)
				leave(now)
				return
			}
		}
		if g.pipeBroken {
			// A pipelined batch was lost: drain, repair, re-plan.
			g.settlePipeline(ctx)
			leave(now)
			return
		}
		if g.piece == nil {
			leave(now)
			return // a shrink squeezed the piece away
		}
		if g.replan != replanNone {
			leave(now)
			return // the board consumer or the blackboard asked for a re-plan
		}
		if !waitingSince.IsZero() {
			g.trace("waiting %s at rot %d col %d row %d", now.Sub(waitingSince).Round(time.Millisecond), g.piece.orient, g.piece.col, g.piece.row)
		}
		p := *g.piece
		if p != lastPos {
			lastPos, lastProgress = p, now
		} else if g.shared() && now.Sub(lastProgress) > 3*time.Second {
			// Parked behind an obstacle that never moves: a live teammate
			// piece falls away in well under a second, so this is a stale
			// ghost. Rebuild from the stream and re-plan.
			g.settlePipeline(ctx)
			g.resyncShared(ctx)
			g.requestReplan(replanStale)
			leave(now)
			return
		}
		if g.checkPlan(plan) == planStale {
			// Stale twice running, a turn apart: a collapse batch folded
			// halfway (its active cells before its settled ones) reads as
			// a landing with nothing under it for the space of a message.
			if !staleSince.IsZero() {
				g.trace("plan stale: landing %v (placeable %v)", plan.dest, g.canPlace(plan.dest))
				g.requestReplan(replanDropRow)
				leave(now)
				return
			}
			staleSince = now
			g.mu.Unlock()
			if !g.wait(ctx, g.turnStep()) {
				return
			}
			continue
		}
		staleSince = time.Time{}
		locked := false
		atTarget := p.orient == plan.orient && p.col == plan.col
		if g.gravityDebt > 0 || !now.Before(g.nextGravity) {
			// The rows gravity owes: the ones a lost batch did not deliver,
			// and one per interval of the level the schedule has passed —
			// several when the loop was busy (a walk's round trip, a
			// repair) or the level is faster than the loop. They fall as
			// ONE batch, as far as the board allows; the schedule keeps
			// its phase, the next deadline measured from the last.
			owed := g.gravityDebt
			g.gravityDebt = 0
			if !now.Before(g.nextGravity) {
				step := g.gravityNow()
				ticks := min(1+int(now.Sub(g.nextGravity)/step), g.h)
				owed += ticks
				g.nextGravity = g.nextGravity.Add(time.Duration(ticks) * step)
			}
			to, fell, transient := g.fallRows(p, owed)
			g.trace("gravity owes %d: fell %d, transient %v", owed, fell, transient)
			switch {
			case fell > 0:
				if !g.publishPieceMove(ctx, to) {
					// Lost on the wire (the board re-adopted from the
					// stream): the rows are owed again, at once.
					g.gravityDebt += fell
				} else {
					// The walk follows from where the piece fell to, in
					// this same turn: at a level whose rows come faster
					// than the turns do, every turn owes a fall, and a
					// walk that waited for a turn without one would wait
					// until the piece stood on the stack.
					p = to
				}
				g.restingSince = time.Time{}
				endWait(now)
			case transient:
				// Blocked only by another falling piece: wait, don't lock —
				// the lock delay never starts on one (gameplays §3).
				if blocked(now, g.ownersUnder(p)) {
					leave(now)
					return
				}
			default:
				// Resting on the stack or the floor. Where it meant to be,
				// the piece locks now; elsewhere, on a shared board, it
				// gets the lock delay's grace first — the walk below may
				// still move it once the crewmate in its way falls away.
				if g.restingSince.IsZero() {
					g.restingSince = now
				}
				if atTarget || !g.shared() || now.Sub(g.restingSince) >= g.lockDelayNow() {
					if !atTarget && g.blockedPlans < maxBlockedPlans {
						// On the stack, away from its column, and the
						// grace is spent: the plan is out of reach. Rather
						// than lock where it stands (golang-mk1 did, and
						// so did this agent), it is planned again among
						// what it can reach from here.
						g.blockedPlans++
						g.blockedReplan = true
						g.requestReplan(replanBlocked)
						leave(now)
						return
					}
					if g.settleForLock(ctx, p) {
						leave(now)
						return
					}
					if atTarget && g.spoils(p) {
						g.requestReplan(replanHoles)
						leave(now)
						return
					}
					if !g.lockPiece(ctx, p) {
						g.requestReplan(replanLockDropped)
						leave(now)
						return
					}
					locked = true
					if !atTarget {
						g.st.standLocks++
					}
				}
			}
		}
		if !locked && g.piece != nil && *g.piece == p {
			if !atTarget {
				res := g.findPathKeep(p, plan, g.teammateBoxes(), g.keepOut())
				g.trace("path to rot %d col %d: reached %v, %d move(s) to rot %d col %d row %d, transient %v, deps pending %v", plan.orient, plan.col, res.reached, len(res.moves), res.end.orient, res.end.col, res.end.row, res.blockedByTransient, g.depsPending())
				switch {
				case res.reached:
					dr, clear := g.dropClearAt(res.end)
					switch {
					case clear && !g.depsPending() && dr == plan.dropRow && g.a.softDrop:
						// No hard drop: walk to the column, the soft drop
						// follows from there a row a turn.
						g.publishPieceMove(ctx, res.end)
						g.softDropped += res.downs
						g.restingSince = time.Time{}
						endWait(now)
					case clear && !g.depsPending() && dr == plan.dropRow:
						// The walk, the hard drop and the lock as ONE batch:
						// the piece is on the board one round trip less.
						if g.settleForLock(ctx, p) {
							leave(now)
							return
						}
						// The settle lets go of the board while the acks
						// drain: the walk and the landing are worked out
						// again on the board it comes back to, and a turn
						// that finds them changed does nothing — the next
						// one takes the board as it is.
						if again := g.findPathKeep(p, plan, g.teammateBoxes(), g.keepOut()); !again.reached || again.end != res.end {
							break
						} else if dr2, clear2 := g.dropClearAt(again.end); !clear2 || dr2 != dr || g.depsPending() {
							break
						}
						if g.spoils(active{p.pt, plan.orient, dr, plan.col}) {
							g.requestReplan(replanHoles)
							leave(now)
							return
						}
						g.softDropped += res.downs
						if !g.lockPiece(ctx, active{p.pt, plan.orient, dr, plan.col}) {
							g.requestReplan(replanLockDropped)
							leave(now)
							return
						}
						locked = true
						endWait(now)
					case clear && !g.depsPending():
						// The landing is not the plan's any more (an
						// overhang, a collapse): the plan is stale.
						g.requestReplan(replanDropRow)
						leave(now)
						return
					case g.depsPending():
						// A claim we wait on has to land first — through
						// the columns our landing needs, most likely: wait
						// OUT of them (depAside), and give it a while.
						if aside, moved := g.depAside(p); moved {
							g.publishPieceMove(ctx, aside)
							g.restingSince = time.Time{}
						}
						if g.awaitDeps(now) {
							g.requestReplan(replanDepTimeout)
							leave(now)
							return
						}
						noteWait(now)
					default:
						// The drop would rest on a falling piece: walk to
						// the column and wait there for it to fall away.
						if res.end != p {
							g.publishPieceMove(ctx, res.end)
							g.softDropped += res.downs
							g.restingSince = time.Time{}
						}
						if blocked(now, g.ownersUnder(res.end)) {
							leave(now)
							return
						}
					}
				case res.end != p:
					// A partial walk, to the waiting spot the search picked.
					g.publishPieceMove(ctx, res.end)
					g.softDropped += res.downs
					g.restingSince = time.Time{}
					if res.blockedByTransient && blocked(now, res.blockers) {
						leave(now)
						return
					}
				case res.blockedByTransient:
					// A crossing piece is in the way, and we are as close
					// as we get: wait it out — for as long as the right
					// of way says (blocked).
					if blocked(now, res.blockers) {
						leave(now)
						return
					}
				default:
					// Walled off by the stack with nowhere better to stand:
					// the plan is not the thing to do any more. (golang-mk1
					// locked here at the drop row — even onto a teammate's
					// falling piece.)
					g.requestReplan(replanUnreachable)
					leave(now)
					return
				}
			} else {
				// At the planned column: settle before deciding the
				// landing, so the drop row comes from converged state.
				if g.settleForLock(ctx, p) {
					leave(now)
					return
				}
				dr, clear := g.dropClearAt(p)
				g.trace("at target: drop row %d (plan %d), clear %v, deps pending %v", dr, plan.dropRow, clear, g.depsPending())
				switch {
				case !clear:
					// The drop rests on another FALLING piece: move there
					// (a row a turn with --soft-drop) but stay active —
					// gravity resumes once it falls.
					switch {
					case dr == p.row:
						if blocked(now, g.ownersUnder(p)) {
							leave(now)
							return
						}
					case g.a.softDrop:
						if g.publishPieceMove(ctx, active{p.pt, p.orient, p.row + 1, p.col}) {
							g.softDropped++
						}
						g.restingSince = time.Time{}
					default:
						g.publishPieceMove(ctx, active{p.pt, p.orient, dr, p.col})
						g.restingSince = time.Time{}
						if blocked(now, g.ownersUnder(active{p.pt, p.orient, dr, p.col})) {
							leave(now)
							return
						}
					}
				case dr < plan.dropRow:
					// The board stops the piece short of its landing —
					// something locked above it since the plan: no claim
					// of a teammate's can change that, so no waiting.
					g.requestReplan(replanDropRow)
					leave(now)
					return
				case dr > plan.dropRow && g.depsPending():
					// The landing has nothing under it yet: an earlier
					// claim will put that there — falling through these
					// very columns, most likely, so the piece waits OUT of
					// them (depAside), and the walk back is one batch once
					// the claim has landed. Within reason: gravity past
					// the landing, or too long, is a wait that failed.
					if p.row > plan.dropRow {
						g.requestReplan(replanDepTimeout)
						leave(now)
						return
					}
					if aside, moved := g.depAside(p); moved {
						g.publishPieceMove(ctx, aside)
						g.restingSince = time.Time{}
					}
					if g.awaitDeps(now) {
						g.requestReplan(replanDepTimeout)
						leave(now)
						return
					}
					noteWait(now)
				case dr != plan.dropRow:
					g.requestReplan(replanDropRow)
					leave(now)
					return
				case g.a.softDrop && dr > p.row:
					// No hard drop: one row down a turn, a point a row.
					if g.publishPieceMove(ctx, active{p.pt, p.orient, p.row + 1, p.col}) {
						g.softDropped++
					}
					g.restingSince = time.Time{}
					endWait(now)
				case g.spoils(active{p.pt, p.orient, dr, p.col}):
					g.requestReplan(replanHoles)
					leave(now)
					return
				default:
					if !g.lockPiece(ctx, active{p.pt, p.orient, dr, p.col}) {
						g.requestReplan(replanLockDropped)
						leave(now)
						return
					}
					locked = true
					endWait(now)
				}
			}
		}
		g.mu.Unlock()
		if locked {
			return
		}
		if !g.wait(ctx, g.turnStep()) {
			return
		}
	}
}

// maxHoleReplans bounds the re-plans a piece gets because its landing
// would cover more than its plan expected (spoils): past it, the landing is
// taken as it is.
const maxHoleReplans = 3

// spoils reports whether locking the piece at dest, on the board as it
// stands, would cover more empty cells than the plan expected to — the
// plan was made on a projection (a teammate's claim that then went
// elsewhere, a clear, a lock in between), and the board it lands on is not
// that one. The landing is then planned again, on the board that is there,
// rather than locked into a hole nobody chose; maxHoleReplans times a
// piece at most, each one counted. Shared boards only. Call with g.mu held.
func (g *Game) spoils(dest active) bool {
	if !g.shared() || g.holeReplans >= maxHoleReplans {
		return false
	}
	gr := g.toGridProjected()
	before := gr.holes()
	for _, c := range pieceCells(dest.pt, dest.orient, dest.row, dest.col) {
		if c.r >= 0 && c.r < gr.h && c.c >= 0 && c.c < gr.w {
			gr.set(c.r, c.c, 1)
		}
	}
	if gr.holes()-before <= max(g.planHoles, 0) {
		return false
	}
	g.holeReplans++
	return true
}

// dropClearAt is the hard-drop row of a piece standing at a, and whether it
// would LOCK there: not when what stops it is another player's falling piece
// (the GUI's landedOnActivePiece) — then the piece moves there and stays
// active, and gravity resumes once the obstacle falls away. Call with g.mu
// held.
func (g *Game) dropClearAt(a active) (dr int, clear bool) {
	dr = g.dropRowShared(a)
	below := pieceCells(a.pt, a.orient, dr+1, a.col)
	return dr, !(g.canPlace(below) && g.sharedBlocked(below))
}

// fallRows is the piece p fallen up to n rows on the local board: as far as
// canMove allows, and — when it stopped short — whether the blocker is
// another player's falling piece (transient: worth waiting for) rather than
// the stack or the floor. Call with g.mu held.
func (g *Game) fallRows(p active, n int) (to active, fell int, transient bool) {
	to = p
	for fell < n {
		down := active{to.pt, to.orient, to.row + 1, to.col}
		cs := pieceCells(down.pt, down.orient, down.row, down.col)
		if !g.canMove(cs) {
			return to, fell, g.canPlace(cs)
		}
		to = down
		fell++
	}
	return to, fell, false
}

func (g *Game) winCheck() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.goalDecided {
		return g.goalWon
	}
	switch g.mode {
	case modeCooperative:
		// The crew's shared run has no winner: the game ends when anyone
		// tops out. A board scored per seat crowns its top scorer(s) once
		// the game has ended — the topper too, if their score is the best.
		return g.individual && g.isEnded() && g.individualWinnerLocked()
	case modeTeams:
		return g.othersDead() && !g.dead
	}
	others := 0
	for _, p := range g.roster {
		if p.PlayerID == g.a.name {
			continue
		}
		others++
		if !g.eliminated[p.PlayerID] {
			return false
		}
	}
	// Every other board out — or, in an open game, gone: a roster down to
	// us alone after others played is the last board standing (guide §5).
	return (others > 0 || g.hadRivals) && !g.dead
}

// pauseWhileAlone is the creator's agents_pause_alone rule (guide §5 step
// 4): in an open game whose listing sets it, an agent left as the only
// player on the roster stops playing — between pieces, so no piece of ours
// is left hanging on the board; its seat kept and the board followed all
// the while — and plays on the moment anyone, agent or human, takes a seat
// (the lobby watch pushes the roster, onRoster). Without the rule, or with
// company, it returns at once. Returns false when the game or the agent
// stops while waiting.
func (g *Game) pauseWhileAlone(ctx context.Context) bool {
	if !g.pauseAlone {
		return true
	}
	paused := false
	for {
		g.mu.Lock()
		alone := g.aloneLocked()
		g.mu.Unlock()
		if !alone {
			if paused {
				log.Printf("company arrived — playing on")
			}
			return true
		}
		if !paused {
			paused = true
			log.Printf("alone in the game — pausing until someone joins")
		}
		if !g.wait(ctx, 250*time.Millisecond) {
			return false
		}
	}
}

// aloneLocked reports whether nobody but us holds a seat on the roster.
// mu held.
func (g *Game) aloneLocked() bool {
	for _, p := range g.roster {
		if p.PlayerID != g.a.name {
			return false
		}
	}
	return true
}

// onRoster takes the listing's roster as it changes — an open game's seats
// come and go — for the spawn point (spawnColumn: the next piece comes in
// where the company of the moment puts it, the piece in play stays), the
// deal (redeal) and the verdict (winCheck, teamDead: a team, or a board,
// nobody holds any more is out).
func (g *Game) onRoster(players []playerSummary) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.roster = players
	g.spawnC = g.spawnColumn(g.presentSlots(players))
	for _, p := range players {
		if p.PlayerID != g.a.name {
			g.hadRivals = true
		}
	}
	if g.redealLocked(g.presentSlots(players)) {
		log.Printf("re-dealt among the seats present: we hold %s", rationNames(g.ration))
	}
}

// scoreOfLocked is a player's score as this agent knows it: our own, a
// topped-out player's game_over figure, or the last line_clear total folded
// from them. mu held.
func (g *Game) scoreOfLocked(id string) int {
	if id == g.a.name {
		return g.score
	}
	if ev, ok := g.results[id]; ok {
		return ev.TotalScore
	}
	return g.senderTotals[id][0]
}

// topScorersLocked names the roster's top scorer(s) — everyone tied at the
// best score — on a board scored per seat. mu held.
func (g *Game) topScorersLocked() map[string]bool {
	winners := map[string]bool{}
	best, found := 0, false
	for _, p := range g.roster {
		s := g.scoreOfLocked(p.PlayerID)
		switch {
		case !found || s > best:
			best, found = s, true
			winners = map[string]bool{p.PlayerID: true}
		case s == best:
			winners[p.PlayerID] = true
		}
	}
	return winners
}

// individualWinnerLocked reports whether we are among the top scorers of a
// board scored per seat. mu held.
func (g *Game) individualWinnerLocked() bool { return g.topScorersLocked()[g.a.name] }

func (g *Game) topOut(ctx context.Context) bool {
	switch g.mode {
	case modeCooperative:
		// Any top-out ends the game for everyone; the topper finishes and
		// archives it (gameplays §3).
		g.mu.Lock()
		g.dead = true
		g.eliminated[g.a.name] = true
		g.mu.Unlock()
		g.publishGameOver(ctx)
		if g.individual {
			log.Printf("topped out — game over (own score %d)", g.score)
		} else {
			log.Printf("topped out — cooperative game over (shared score %d)", g.sharedScore)
		}
		g.transitionFinishedAndArchive(ctx)
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.individual && g.individualWinnerLocked()
	case modeTeams:
		// A player out is not a team out: vacate our dead piece (gated, so a
		// racing garbage cascade can't resurrect it), announce, and stay for
		// the verdict — our team plays on (gameplays §5).
		g.mu.Lock()
		g.dead = true
		g.vacateOwnPiece(ctx)
		g.eliminated[g.a.name] = true
		g.mu.Unlock()
		g.publishGameOver(ctx)
		log.Printf("topped out — team %s plays on", teamLetter(g.team))
		return g.waitForVerdict(ctx)
	}
	g.mu.Lock()
	g.dead = true
	elim := len(g.eliminated)
	if !g.eliminated[g.a.name] {
		elim++
	}
	pc := g.playerCount
	g.mu.Unlock()
	g.publishGameOver(ctx)
	log.Printf("topped out (score %d)", g.score)
	if elim >= pc { // simultaneous draw: we finish it
		g.transitionFinishedAndArchive(ctx)
	}
	return false
}

// onGameOver folds one player's game_over (ours echoed, or a peer's): its
// totals, the elimination, and what ends here. Coop: anyone's top-out ends
// the game for everyone — and a PEER's is ours to finish too (finishOnEnd):
// the topper finishes it as well, but its client may be gone, and the CAS
// makes the finish idempotent. Teams: the verdict is EVENT-driven, not
// piece-cadence-driven — the enemy team's last elimination must end our
// play loop even if our current piece never reaches a lock-in.
func (g *Game) onGameOver(ev event) {
	g.foldLineClear(ev) // its totals: the ending player's last points, like a line_clear's
	g.mu.Lock()
	g.eliminated[ev.PlayerID] = true
	peer := ev.PlayerID != g.a.name
	if peer {
		g.results[ev.PlayerID] = ev
	}
	if g.mode == modeCooperative && peer {
		g.peerEnded = true
	}
	enemyDead := g.mode == modeTeams && g.othersDead()
	g.mu.Unlock()
	if g.mode == modeCooperative || enemyDead {
		g.markEnded()
	}
}

// finishOnEnd reports whether the game ended on a peer's top-out of the
// crew's board, which every seated player finishes (guide §3).
func (g *Game) finishOnEnd() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peerEnded
}

func (g *Game) publishGameOver(ctx context.Context) {
	// Our cumulative totals ride along, like a line_clear's: the points of
	// our last locks may never have been announced (a drop's are carried by
	// the next event), and every peer's shared score converges on them.
	ev := event{Kind: "game_over", PlayerID: g.a.name, PlayerIdx: g.idx, Team: g.team,
		Score: g.score, Level: levelOf(g.lines), PieceCount: g.pieceIdx,
		TotalScore: g.score, TotalLines: g.lines}
	b, _ := json.Marshal(ev)
	// The announcement is what every peer's game over (coop) or the
	// elimination count (competitive, teams) runs on: retried past a
	// connection blip rather than dropped.
	for attempt := 0; attempt < 5; attempt++ {
		_, err := g.a.js.Publish(ctx, "jetris.game."+g.id+".events.game_over."+g.a.name, b)
		if err == nil {
			return
		}
		log.Printf("game_over: attempt %d failed, retrying: %v", attempt+1, err)
		select {
		case <-time.After(time.Duration(attempt+1) * 250 * time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
}

func (g *Game) transitionFinishedAndArchive(ctx context.Context) {
	if g.a.transitionMeta(ctx, g.id, "finished") {
		g.archive(ctx)
	}
	g.markEnded()
}

// leaveRunning is the way out of a game still in progress when the agent is
// stopping (guide §5 step 7): FIRST vacate our own falling piece — it is
// ours, nothing else moves it, and left behind it would block a crewmate's
// spawn box or walk until a sweep takes it ten seconds later — then drop
// our claim, then free our seat: unjoinGame CAS-removes it from an OPEN
// game's listing while the game runs (an invite game's seat is kept for us
// to rejoin), and the presence goes with the agent's exit. On a context of
// its own: main cancels run's the instant it stops us, and this must land.
func (g *Game) leaveRunning() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.mu.Lock()
	g.settlePipeline(ctx)
	if g.piece != nil {
		if g.mode == modeCooperative && g.survival == "" {
			// The crew's board: one atomic batch emptying the piece's cells
			// at their last-seen sequences, retried from a fresh snapshot
			// when a crewmate's transform moved them meanwhile.
			for attempt := 0; attempt < 3 && g.piece != nil; attempt++ {
				if attempt > 0 {
					g.resync(ctx)
					if g.piece == nil {
						break
					}
				}
				var vac []cellUpd
				for _, c := range g.ownActiveCells() {
					vac = append(vac, cellUpd{at: c})
				}
				err := g.publishBatch(ctx, vac, true)
				if err == nil {
					g.piece = nil
					break
				}
				if !errors.Is(err, errCAS) {
					log.Printf("leave: vacate: %v", err)
					break
				}
			}
		} else {
			g.vacateOwnPiece(ctx) // a team's board, or the crew's under a rising floor: the gated vacate, retried
		}
	}
	g.mu.Unlock()
	g.dropClaim(ctx)
	g.a.unjoinGame(ctx, g.id)
	log.Printf("left game %s", g.id)
}

func (g *Game) waitForEnd(ctx context.Context) {
	select {
	case <-g.ended:
	case <-ctx.Done():
	case <-g.a.stopCh:
	case <-time.After(120 * time.Second):
	}
}

// wait sleeps d, returning false if the game/agent is stopping.
func (g *Game) wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		d = time.Millisecond
	}
	select {
	case <-ctx.Done():
		return false
	case <-g.a.stopCh:
		return false
	case <-g.ended:
		return false
	case <-time.After(d):
		return true
	}
}

// archiveGrace is how long after the finish the game stream and listing
// survive, so every peer receives the final events before they are deleted.
// Only the destructive steps wait: the record is published right away so
// every lobby shows the finished game immediately.
const archiveGrace = 5 * time.Second

// archive: we triggered the finish, so transition finished→archived (CAS elects
// one archiver), publish the record, archive the replay, then — once the
// grace has passed — delete the game's resources (guide §5.5–5.6).
func (g *Game) archive(ctx context.Context) {
	finished := time.Now()
	meta, seq, err := g.a.fetchMeta(ctx, g.id)
	if err != nil || meta.str("status") != "finished" {
		return
	}
	meta.set("status", "archived")
	if _, conflict, err := g.a.metaPublish(ctx, g.id, meta.bytes(), seq); err != nil || conflict {
		return // someone else won the archive CAS
	}
	startedAt, finishedAt := firstNonEmpty(meta.str("started_at"), meta.str("created_at")), firstNonEmpty(meta.str("finished_at"), nowRFC())
	record := map[string]any{
		"version": 4, // the archive record format: levels 1-based, every player's score their own locks' total, every player's stats tally (config.ArchiveRecordVersion)
		"game_id": g.id, "mode": g.mode, "player_count": meta.int("player_count"),
		"players":      g.playerResults(parseRFC(meta.str("started_at")), parseRFC(finishedAt)),
		"started_at":   startedAt,
		"finished_at":  finishedAt,
		"winning_team": -1,
		"boards":       g.boardPictures(ctx),
	}
	// The shared board's width setting travels with the record: without it
	// a replay would rebuild the board a full section per seat wide and lay
	// the recorded cells out on the wrong geometry.
	if extra := meta.int("extra_columns"); extra > 0 && g.mode != modeCompetitive {
		record["extra_columns"] = extra
	}
	if extra := meta.int("extra_rows"); extra > 0 && g.mode != modeCompetitive {
		record["extra_rows"] = extra
	}
	if goal := meta.int("line_goal"); goal > 0 {
		record["line_goal"] = goal
	}
	if tier := normalizeSurvival(meta.str("survival")); tier != "" && g.mode == modeCooperative {
		record["survival"] = tier // the record's rank is the time survived (gameplays §2 Survival)
	}
	switch g.mode {
	case modeCooperative:
		g.mu.Lock()
		if g.individual {
			record["scoring"] = "individual"
		} else {
			record["total_score"] = g.sharedScore
			record["final_level"] = levelOf(g.totalLines)
		}
		g.mu.Unlock()
	case modeTeams:
		g.mu.Lock()
		levels := make([]int, len(g.teamLines))
		for t, l := range g.teamLines {
			levels[t] = levelOf(l)
		}
		record["team_count"] = g.teams()
		record["team_size"] = g.teamSize()
		record["winning_team"] = g.winningTeam()
		record["team_scores"] = append([]int(nil), g.teamScores...)
		record["team_levels"] = levels
		g.mu.Unlock()
	}
	b, _ := json.Marshal(record)
	// The record goes out FIRST — it is what every lobby's history shows.
	if _, err := g.a.js.Publish(ctx, archiveSubject, b); err != nil {
		log.Printf("archive publish: %v", err)
		// An unlisted game could never be ranked or displaced: no replay,
		// and its stream is left for the startup cleanup pass.
		return
	}
	// Replay archive (guide §5 step 6): copy the game stream to the replay
	// stream (purging the replays this game displaces) — after the record,
	// before the game stream is deleted below.
	g.a.maybeArchiveReplay(ctx, b)
	// Let every peer see the final events before the stream goes away.
	if wait := archiveGrace - time.Since(finished); wait > 0 {
		time.Sleep(wait)
	}
	_ = g.a.js.DeleteStream(ctx, gameStreamName(g.id))
	_ = g.a.kv.Delete(ctx, "games."+g.id)
	if s, err := g.a.js.Stream(ctx, chatStream); err == nil {
		_ = s.Purge(ctx, jetstream.WithPurgeSubject("jetris.chat."+g.id))
	}
	log.Printf("archived game %s", g.id)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// parseRFC reads a meta timestamp; zero when absent or malformed.
func parseRFC(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// playerResults is the record's `players`: every seat's totals, verdict and
// tally (`stats`: the clears by name, the attack sent, and the time played —
// from started, the moment the game went in progress, to the seat's
// game_over as the stream stamped it, or to finished for a seat that never
// announced one; no time at all without a start). Caller does not hold mu.
func (g *Game) playerResults(started, finished time.Time) []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	winningTeam := -1
	if g.mode == modeTeams {
		winningTeam = g.winningTeam()
	}
	var winners map[string]bool
	if g.individual {
		winners = g.topScorersLocked()
	}
	out := make([]map[string]any, 0, len(g.roster))
	for _, p := range g.roster {
		var score, level, lines, pieces int
		if p.PlayerID == g.a.name {
			score, level, lines, pieces = g.score, levelOf(g.lines), g.lines, g.pieceIdx
		} else if ev, ok := g.results[p.PlayerID]; ok {
			// Their game_over's total_score: the sender's own locks' total
			// (its score is the board's — shared on a crew's or a team's).
			score, level, lines, pieces = ev.TotalScore, ev.Level, ev.TotalLines, ev.PieceCount
		} else if tot, ok := g.senderTotals[p.PlayerID]; ok {
			// Never topped out (a coop survivor, an alive teams winner):
			// their cumulative line-clear totals are the best record we
			// have, and their last line_clear's piece count.
			score, level, lines, pieces = tot[0], levelOf(tot[1]), tot[1], g.senderPieces[p.PlayerID]
		}
		r := map[string]any{"player_id": p.PlayerID, "score": score, "piece_count": pieces}
		if level != 0 {
			r["level"] = level
		}
		if lines != 0 {
			r["lines"] = lines
		}
		st := playerStats{}
		if have := g.senderStats[p.PlayerID]; have != nil {
			st = *have
		}
		if !started.IsZero() {
			end := finished
			if at, ok := g.outAt[p.PlayerID]; ok && !at.IsZero() {
				end = at
			}
			st.PlayedMs = max(end.Sub(started), 0).Milliseconds()
		}
		r["stats"] = st
		switch g.mode {
		case modeCooperative:
			// The crew's shared run has no winners; a board scored per seat
			// crowns its top scorer(s).
			if g.individual && winners[p.PlayerID] {
				r["winner"] = true
			}
		case modeTeams:
			r["team"] = p.Team
			if p.Team == winningTeam {
				r["winner"] = true
			}
		default:
			// A goal-decided game: only the board that reached it wins,
			// the others still standing (guide §5).
			if g.goalDecided && p.PlayerID == g.goalBy || !g.goalDecided && !g.eliminated[p.PlayerID] {
				r["winner"] = true
			}
		}
		if p.Agent {
			r["agent"] = true
		}
		out = append(out, r)
	}
	return out
}

// boardPictures fetches the finished boards' visible regions from the stream
// before it is deleted (row 0 = first visible row, headroom stripped): one
// picture per player in competitive, ONE shared board in coop, one per team
// in teams.
func (g *Game) boardPictures(ctx context.Context) []map[string]any {
	h := g.height()
	snap := func(label string, idx int, subj func(r, c int) string) map[string]any {
		var cells []map[string]any
		for r := headroom; r < h; r++ {
			for c := 0; c < g.w; c++ {
				raw, err := g.stream.GetLastMsgForSubject(ctx, subj(r, c))
				if err != nil || len(raw.Data) == 0 || string(raw.Data) == "{}" {
					continue
				}
				var d map[string]any
				_ = json.Unmarshal(raw.Data, &d)
				cells = append(cells, map[string]any{"r": r - headroom, "c": c, "d": d})
			}
		}
		return map[string]any{"label": label, "idx": idx, "w": g.w, "h": h - headroom, "cells": cells}
	}
	switch g.mode {
	case modeCooperative:
		return []map[string]any{snap("", -1, func(r, c int) string {
			return fmt.Sprintf("jetris.game.%s.playfield.cell.%d.%d", g.id, r, c)
		})}
	case modeTeams:
		pics := make([]map[string]any, 0, g.teams())
		for t := 0; t < g.teams(); t++ {
			t := t
			pics = append(pics, snap("Team "+teamLetter(t), t, func(r, c int) string {
				return fmt.Sprintf("jetris.game.%s.team.%d.playfield.cell.%d.%d", g.id, t, r, c)
			}))
		}
		return pics
	}
	g.mu.Lock()
	ids := make([]string, 0, len(g.roster))
	for _, p := range g.roster {
		ids = append(ids, p.PlayerID)
	}
	g.mu.Unlock()
	sort.Strings(ids)
	pics := make([]map[string]any, 0, len(ids))
	for i, pid := range ids {
		pid := pid
		pics = append(pics, snap(pid, i, func(r, c int) string {
			return fmt.Sprintf("jetris.game.%s.player.%s.playfield.cell.%d.%d", g.id, pid, r, c)
		}))
	}
	return pics
}
