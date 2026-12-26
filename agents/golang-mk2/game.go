package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	mrand "math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/jetstreamext"
)

// errCAS is a rejected CAS or gated write: the caller flashes and
// resynchronizes.
var errCAS = errors.New("cas conflict")

type active struct{ pt, orient, row, col int }

func (a active) cells() [4]cell    { return pieceCells(a.pt, a.orient, a.row, a.col) }
func (a active) at(row int) active { a.row = row; return a }

// Game is this agent's engine for its OWN board in one game, plus the consumers
// of meta, events and garbage. mu serializes all board state.
type Game struct {
	a   *Agent
	id  string
	idx int

	mode      int
	team      int // 0 = A, 1 = B, …
	teamCount int
	teamSlot  int // teams: our slot within the team
	w         int
	h         int // headroom included
	spawnC    int // among the seats PRESENT on a shared board (spawnColumn)
	extra     int // shared boards: columns per seat after the first, the step between spawn points
	runCtx    context.Context

	mu          sync.Mutex
	locked      map[cell]wireCell // settled cells, garbage included
	seqs        map[cell]uint64   // last stream sequence: the CAS expectation
	piece       *active
	ownAct      map[cell]active // our active cells as the stream has them, by the anchor each carries: the piece we hold, and any stray (strayOwnCells)
	othersAct   map[cell]int    // shared boards: other players' active cells → seat
	othersPiece map[int]active  // their pieces, by seat
	pieceIdx    int
	score       int // our own cumulative totals (line_clear events carry them)
	lines       int
	// comboRun counts the consecutive locks that cleared lines; b2bChain says
	// the last clear was a difficult one (scoreLock).
	comboRun int
	b2bChain bool

	sharedScore  int                     // coop: everyone's
	individual   bool                    // coop: every seat scored on its own (meta scoring "individual")
	totalLines   int                     // coop: the level's source
	teamScores   []int                   // one entry per team
	teamLines    []int                   // one entry per team: the level's source
	senderTotals map[string][2]int       // last cumulative {score, lines} folded per sender
	senderTeams  map[string]int          // the team each sender announced
	senderStats  map[string]*playerStats // every seat's tally (statsFor)
	senderPieces map[string]int          // as its events last announced it
	outAt        map[string]time.Time    // when each seat's game_over landed, by the stream's clock
	lineGoal     int                     // meta line_goal; 0 = until top out
	survival     string                  // meta survival: the rising floor's tier (survival.go); "" = none
	goalDecided  bool                    // the goal was reached
	goalWon      bool                    // we are on the playfield that reached it (or the top scorer, scored per seat)
	goalBy       string                  // competitive: who reached it
	goalTeam     int                     // teams: the team that reached it

	eliminated map[string]bool
	results    map[string]event
	roster     []playerSummary
	hadRivals  bool // the roster once held someone else: alone now is a win, not a game never joined
	peerEnded  bool // coop: a peer's top-out ended the game (finishOnEnd)
	pauseAlone bool // alone on the roster, we wait for company (agents_pause_alone, open games)

	attackRotor int

	garbageOwed    int
	garbageBy      int
	garbageSeq     uint64        // our garbage register's last sequence: a survival raise's CAS expectation
	survivalRaises int           // survival: how many raises so far (survivalRaiseRows)
	survivalKick   chan struct{} // survival: a raise landed, the clock re-arms
	txnApplied     int
	txnSeq         uint64
	// transformOpen is the batch of a teammate's transform our view holds in
	// part, and transformOpenAt when it opened (noteTransformBatch).
	transformOpen   string
	transformOpenAt time.Time

	// When the next row falls due, a step per row owed on from the last
	// (rowsOwed), and the rows a lost batch did not deliver.
	nextGravity time.Time
	gravityDebt int
	thinkLag    time.Duration                   // a plan's cost beyond its think pause, smoothed (noteThinkLag)
	planCost    [maxNextCount + 1]time.Duration // a search's cost by lookahead depth (notePlanCost)

	// The shared board's housekeeping (sweep.go).
	peerCells       map[cell]peerCell
	spawnBlock      spawnBlocker
	spawnDeferredAt time.Time

	softDropped  int          // rows the piece soft-dropped, a point each at the lock
	restingSince time.Time    // shared boards: since when the stack has blocked the piece where it stands (lockDelay); zero while it moves
	planShift    int          // rows a crewmate's collapse moved the piece down since its plan was made (adoptOwnPiece)
	replan       replanReason // why execute must return for a re-plan (requestReplan)

	st coordStats

	// The blackboard (blackboard.go, coord.go): the seats' claims, the highest
	// revision delivered, and a channel closed on every delivery (awaitRev).
	coord         *coordinator
	claims        map[int]claim
	bbRev         uint64
	bbNotify      chan struct{}
	planHoles     int  // covered cells the plan expected its landing to add (spoils)
	blockedReplan bool // plan only placements the piece can walk to now (replanBlocked)
	blockedPlans  int  // such re-plans of this piece (maxBlockedPlans)
	holeReplans   int  // re-plans of this piece for covering more than planned (spoils)
	myClaim       *claim
	myPrio        uint64        // its place in the right of way (claim.order)
	hurry         chan struct{} // closed when a teammate waits on our piece while we think (pause)
	postTail      chan struct{} // closed when the last postAsync write is out
	myNext        []nextClaim   // the tentative placements our last claim gave (claim.Next)
	myIntent      *nextClaim    // the one of them for the piece in play, or about to be (projection.intent)
	bbLogOnce     sync.Once
	deps          []depWait      // the claims the piece must let land first
	depSince      time.Time      // since when the drop is held for them
	ignoredClaims map[int]uint64 // seat → the order of a claim waited on past its time, ignored until the seat claims anew

	metaSeed    uint64
	playerCount int
	nextCount   int
	holes       int    // meta garbage_holes; 0 = solid rows
	randomHoles bool   // meta random_garbage_holes
	guideline   bool   // meta guideline_garbage
	ration      []int  // meta split_pieces: the types THIS seat draws from; nil = all seven
	split       bool   // the deal follows the seats present (redealLocked)
	seatsOnPF   int    // seats sharing our playfield
	presentPF   []int  // the slots of the last deal, sorted; nil = every slot
	bag         string // meta bag (pieceAtBag)
	dead        bool

	// The batch pipeline (pipeline.go): the move batches sent and not yet
	// acked, their writes and predicted sequences per cell, the last one's
	// predicted commit, and whether one was lost. pipeCond (on mu) wakes the
	// waiters when a batch resolves.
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
		othersAct: map[cell]int{}, othersPiece: map[int]active{}, senderTotals: map[string][2]int{}, senderTeams: map[string]int{},
		senderStats: map[string]*playerStats{}, senderPieces: map[string]int{}, outAt: map[string]time.Time{},
		eliminated: map[string]bool{}, results: map[string]event{},
		inflightCells: map[cell]int{}, inflightSeq: map[cell]uint64{},
		started: make(chan struct{}), ended: make(chan struct{}), survivalKick: make(chan struct{}, 1),
		peerCells: map[cell]peerCell{}, claims: map[int]claim{}, bbNotify: make(chan struct{}),
	}
	g.st.replans = map[replanReason]int{}
	g.pipeCond = sync.NewCond(&g.mu)
	return g
}

func (g *Game) isDead() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dead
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

// height includes the headroom; a Game that has read no meta is the standard
// board.
func (g *Game) height() int {
	if g.h <= 0 {
		return standardHeight
	}
	return g.h
}

// teams is how many teams play: two unless the meta says otherwise.
func (g *Game) teams() int {
	if g.teamCount < minTeamCount {
		return defaultTeamCount
	}
	return min(g.teamCount, maxTeamCount)
}

func (g *Game) teamSize() int { return g.playerCount / g.teams() }

// ---- subjects ----

// playfield is the subject prefix of our board: the crew's, our team's or our
// own.
func (g *Game) playfield() string {
	switch g.mode {
	case modeCooperative:
		return "jetris.game." + g.id + ".playfield."
	case modeTeams:
		return g.teamPlayfield(g.team)
	default:
		return g.playerPlayfield(g.a.name)
	}
}

func (g *Game) teamPlayfield(t int) string {
	return fmt.Sprintf("jetris.game.%s.team.%d.playfield.", g.id, t)
}
func (g *Game) playerPlayfield(pid string) string {
	return fmt.Sprintf("jetris.game.%s.player.%s.playfield.", g.id, pid)
}

func (c cell) subject(playfield string) string {
	return fmt.Sprintf("%scell.%d.%d", playfield, c.r, c.c)
}

func (g *Game) cellSubject(c cell) string { return c.subject(g.playfield()) }

// ownGarbageSubject is our board's garbage register; the crew's exists in a
// survival game only (guide §4.4).
func (g *Game) ownGarbageSubject() string { return g.playfield() + "garbage" }
func (g *Game) txnSubject() string        { return g.playfield() + "txn" }

// ---- cell payloads ----

// pieceCell is the payload of each cell of player pi's falling piece.
func pieceCell(a active, pi int) *wireCell {
	return &wireCell{T: a.pt, A: true, R: a.orient, Ar: a.row, Ac: a.col, Pi: pi}
}

// maxGarbageHoles caps meta garbage_holes (jetris-gameplays.md §1b).
const maxGarbageHoles = 4

// garbageHoleColumns draws a garbage row's hole columns, always leaving a
// filled cell.
func (g *Game) garbageHoleColumns() []int {
	return mrand.Perm(g.w)[:max(min(g.holes, g.w-1), 0)]
}

func payloadBytes(c *wireCell) []byte {
	if c == nil {
		return []byte("{}")
	}
	return c.bytes()
}

func cellSet(cs [4]cell) map[cell]bool {
	m := make(map[cell]bool, 4)
	for _, c := range cs {
		m[c] = true
	}
	return m
}

func (g *Game) canPlace(cs [4]cell) bool {
	for _, c := range cs {
		if _, taken := g.locked[c]; taken || c.r < 0 || c.r >= g.height() || c.c < 0 || c.c >= g.w {
			return false
		}
	}
	return true
}

// ---- atomic CAS batch publishing (guide §4.3) ----

type cellUpd struct {
	at cell
	c  *wireCell // nil vacates
	// forTxn asserts the board's txn register, at the sequence we hold, instead
	// of the cell's own: a gated lock's footing (lockPiece).
	forTxn bool
}

// hasRegisters reports whether our board has a txn and a garbage register: any
// board but the crew's outside a survival game.
func (g *Game) hasRegisters() bool { return g.mode != modeCooperative || g.survival != "" }

// gated reports whether the lock must reckon with others' transforms, which go
// through the txn gate: a team's board, and the crew's in a survival game.
func (g *Game) gated() bool { return g.shared() && g.hasRegisters() }

// transformOpenFor bounds how long a transform's batch is taken to be still
// arriving.
const transformOpenFor = 2 * time.Second

// noteTransformBatch follows a teammate's transform as it arrives: from the txn
// register that opens its batch to its last message our view is neither board,
// and no lock is decided on it (transformInPart). Caller holds mu.
func (g *Game) noteTransformBatch(txn bool, batchID string, last bool) {
	switch {
	case txn && last:
		g.transformOpen = "" // a register alone in its batch
	case txn:
		g.transformOpen, g.transformOpenAt = batchID, time.Now()
	case last && batchID == g.transformOpen:
		g.transformOpen = ""
	}
}

// transformInPart reports whether our view holds a teammate's transform in
// part. Caller holds mu.
func (g *Game) transformInPart() bool {
	return g.transformOpen != "" && time.Since(g.transformOpenAt) < transformOpenFor
}

func vacates(cells []cell) []cellUpd {
	out := make([]cellUpd, len(cells))
	for i, c := range cells {
		out[i].at = c
	}
	return out
}

// cellMsg is a cell's write. It asserts the txn register (forTxn: no transform
// since the landing was decided) or, with cas, the cell's own last sequence.
func (g *Game) cellMsg(u cellUpd, cas bool) *nats.Msg {
	h := nats.Header{}
	switch {
	case u.forTxn:
		h = expectLast(g.txnSeq)
		h.Set(hExpectSubj, g.txnSubject())
	case cas:
		h = expectLast(g.seqs[u.at])
	}
	return &nats.Msg{Subject: g.cellSubject(u.at), Data: payloadBytes(u.c), Header: h}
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
	slices.SortFunc(cells, func(a, b cellUpd) int {
		return cmp.Or(category(a.c)-category(b.c), a.at.compare(b.at))
	})
}

// compare is row, then column order.
func (c cell) compare(o cell) int { return cmp.Or(c.r-o.r, c.c-o.c) }

// asBatch marks the messages as one atomic batch, the last its commit. A
// message alone goes as it is.
func asBatch(msgs []*nats.Msg) {
	if len(msgs) == 1 {
		return
	}
	id := randID(22)
	for i, m := range msgs {
		m.Header.Set(hBatchID, id)
		m.Header.Set(hBatchSeq, fmt.Sprint(i+1))
	}
	msgs[len(msgs)-1].Header.Set(hBatchCommit, "1")
}

// sendBatch publishes the messages as ONE atomic batch and returns its last
// message's sequence. A failed expectation drops the whole batch (errCAS).
func (g *Game) sendBatch(ctx context.Context, msgs []*nats.Msg) (seq uint64, err error) {
	asBatch(msgs)
	for i, m := range msgs {
		if i > 0 && i < len(msgs)-1 {
			if err := g.a.nc.PublishMsg(m); err != nil {
				return 0, err
			}
			continue
		}
		// The first (flow control) and the commit are requests.
		var conflict bool
		if seq, conflict, err = g.a.casRequest(ctx, m); err != nil {
			return 0, err
		}
		if conflict {
			return 0, errCAS
		}
	}
	g.noteStreamSeq(seq)
	return seq, nil
}

// publishBatch publishes the cells as ONE atomic batch, ordered active, locked,
// empty so that a moving piece never vanishes on an ordered consumer. Caller
// holds mu.
func (g *Game) publishBatch(ctx context.Context, cells []cellUpd, cas bool) error {
	if len(cells) == 0 {
		return nil
	}
	orderCells(cells)
	msgs := make([]*nats.Msg, len(cells))
	for i, u := range cells {
		msgs[i] = g.cellMsg(u, cas)
	}
	seq, err := g.sendBatch(ctx, msgs)
	if err == nil {
		g.noteBatch(cells, seq)
	}
	return err
}

// noteBatch writes a committed batch through, seq being its last message's: a
// cell we left must leave ownAct too, or the next write vacates it as a stray,
// whatever a transform put there. Caller holds mu.
func (g *Game) noteBatch(cells []cellUpd, seq uint64) {
	for i, u := range cells {
		g.seqs[u.at] = seq - uint64(len(cells)-1-i)
	}
	g.noteOwnWrites(cells)
}

// noteOwnWrites writes a batch of ours through to ownAct. Caller holds mu.
func (g *Game) noteOwnWrites(cells []cellUpd) {
	for _, u := range cells {
		if u.c != nil && u.c.A && (!g.shared() || u.c.Pi == g.idx) {
			g.ownAct[u.at] = u.c.anchor()
		} else {
			delete(g.ownAct, u.at)
		}
	}
}

// ownActiveCells is every active cell of ours on the stream, strays included:
// what a write of the piece vacates.
func (g *Game) ownActiveCells() []cell {
	if g.piece == nil {
		return g.strayOwnCells()
	}
	cs := g.piece.cells()
	return append(cs[:], g.strayOwnCells()...)
}

// strayOwnCells is the active cells of ours on the stream that are no part of
// the piece we hold; those a batch in flight is still writing are not strays.
func (g *Game) strayOwnCells() []cell {
	var own map[cell]bool
	if g.piece != nil {
		own = cellSet(g.piece.cells())
	}
	var out []cell
	for at := range g.ownAct {
		if own[at] || g.inflightCells[at] > 0 {
			continue
		}
		if _, settled := g.locked[at]; settled {
			// Settled since: never vacate the stack.
			delete(g.ownAct, at)
			continue
		}
		if _, theirs := g.othersAct[at]; theirs {
			delete(g.ownAct, at) // a crewmate's piece: theirs to keep
			continue
		}
		out = append(out, at)
	}
	slices.SortFunc(out, cell.compare)
	return out
}

// bestOwnPiece is the anchor most of our active cells carry, ties to the
// top-most.
func (g *Game) bestOwnPiece() *active {
	counts := map[active]int{}
	for _, p := range g.ownAct {
		counts[p]++
	}
	var best *active
	for p, n := range counts {
		if best == nil || cmp.Or(n-counts[*best], best.row-p.row, best.col-p.col) > 0 {
			best = &p
		}
	}
	return best
}

// txnReg is the per-board transaction register that gates transforms.
type txnReg struct {
	Applied int    `json:"applied"`
	Op      string `json:"op,omitempty"`
	By      int    `json:"by,omitempty"`
	Topped  []int  `json:"topped,omitempty"`
	Full    bool   `json:"full,omitempty"`
}

// publishGatedBatch publishes a transform as one atomic batch that opens with
// the txn register under CAS. On a SHARED board every cell carries its own
// expectation too: a teammate's lock moves no gate, but a transform computed
// without it meets a newer sequence (guide §4.3).
func (g *Game) publishGatedBatch(ctx context.Context, txn txnReg, cells []cellUpd) error {
	orderCells(cells)
	b, _ := json.Marshal(txn)
	msgs := []*nats.Msg{{Subject: g.txnSubject(), Data: b, Header: expectLast(g.txnSeq)}}
	for _, u := range cells {
		msgs = append(msgs, g.cellMsg(u, g.shared()))
	}
	seq, err := g.sendBatch(ctx, msgs)
	if err != nil {
		return err
	}
	g.txnSeq, g.txnApplied = seq-uint64(len(cells)), txn.Applied
	g.noteBatch(cells, seq)
	return nil
}

// publishTransform commits a change to the board as a whole: behind its gate
// or, on the crew's board that has none, under the cells' own CAS alone.
func (g *Game) publishTransform(ctx context.Context, op string, cells []cellUpd) error {
	if !g.hasRegisters() {
		return g.publishBatch(ctx, cells, true)
	}
	return g.publishGatedBatch(ctx, txnReg{Applied: g.txnApplied, Op: op, By: g.idx}, cells)
}

// ---- board writes ----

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
// answers at most 1024 per request.
const fetchChunk = 512

type boardMsg struct {
	seq uint64
	wc  wireCell
}

// fetchBoard fetches the last message of every cell of our board. Several
// chunks are bound to one stream sequence, so that the snapshot is consistent.
// Cells never written are absent.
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
				continue // nothing written there yet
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
			if at, ok := parseCellSubject(m.Subject); ok {
				var wc wireCell
				_ = json.Unmarshal(m.Data, &wc)
				g.noteStreamSeq(m.Sequence)
				out[at] = boardMsg{seq: m.Sequence, wc: wc}
			}
		}
	}
	return out, nil
}

// resync refetches our board after a dropped write; a failed fetch keeps the
// current state. Caller holds mu.
func (g *Game) resync(ctx context.Context) {
	snap, err := g.fetchBoard(ctx)
	if err != nil {
		log.Printf("resync: %v", err)
		return
	}
	g.foldSnapshot(snap)
}

// resyncAll is resync with the registers, which are read first: a transform in
// between leaves them behind the board, never ahead of it. Caller holds mu.
func (g *Game) resyncAll(ctx context.Context) {
	g.refreshRegisters(ctx)
	g.resync(ctx)
}

// foldSnapshot replaces the local board state with a stream snapshot. Caller
// holds mu.
func (g *Game) foldSnapshot(snap map[cell]boardMsg) {
	g.locked = map[cell]wireCell{}
	g.seqs = map[cell]uint64{}
	g.ownAct = map[cell]active{}
	oldClocks, now := g.peerCells, time.Now()
	g.peerCells = map[cell]peerCell{}
	g.othersAct = map[cell]int{}
	g.othersPiece = map[int]active{}
	for at, m := range snap {
		g.seqs[at] = m.seq
		wc := m.wc
		switch {
		case wc.A && (!g.shared() || wc.Pi == g.idx):
			g.ownAct[at] = wc.anchor()
		case wc.A:
			g.othersAct[at] = wc.Pi
			g.othersPiece[wc.Pi] = wc.anchor()
			// A cell whose sequence did not change keeps its idle clock.
			pc := peerCell{pi: wc.Pi, p: wc.anchor(), seq: m.seq, at: now}
			if cur, ok := oldClocks[at]; ok && cur.seq == m.seq {
				pc.at = cur.at
			}
			g.peerCells[at] = pc
		case wc.O:
			g.locked[at] = wc
		}
	}
	// A partial copy of it is a stray, for the next write to sweep.
	g.piece = g.bestOwnPiece()
}

func (g *Game) refreshRegisters(ctx context.Context) {
	if !g.hasRegisters() {
		return
	}
	txn, seq := readRegister[txnReg](ctx, g.stream, g.txnSubject())
	g.txnSeq, g.txnApplied = seq, txn.Applied
	if reg, seq := readRegister[garbageReg](ctx, g.stream, g.ownGarbageSubject()); seq > 0 {
		g.foldGarbage(reg, seq)
	}
}

// readRegister is a register's value and sequence, zero before its first write.
func readRegister[T any](ctx context.Context, s jetstream.Stream, subject string) (v T, seq uint64) {
	raw, err := s.GetLastMsgForSubject(ctx, subject)
	if err != nil {
		return v, 0
	}
	_ = json.Unmarshal(raw.Data, &v)
	return v, raw.Sequence
}

// foldGarbage takes in our garbage register and reports whether it owes us
// rows. Caller holds mu.
func (g *Game) foldGarbage(reg garbageReg, seq uint64) (owed bool) {
	g.garbageOwed = max(g.garbageOwed, reg.Total)
	g.garbageBy = reg.By
	if seq > g.garbageSeq {
		g.garbageSeq, g.survivalRaises = seq, reg.Raises
	}
	return g.garbageOwed > g.txnApplied && !g.dead
}

type garbageReg struct {
	Total  int `json:"total"`
	By     int `json:"by"`
	Raises int `json:"raises,omitempty"` // survival: how many times the floor has risen (guide §4.4)
}

// publishPieceMove moves the piece to `to`. False: the move was lost and the
// board resynced. Caller holds mu.
func (g *Game) publishPieceMove(ctx context.Context, to active) bool {
	cells, old := g.rewrite(to.cells(), pieceCell(to, g.idx))
	if g.a.pub != pubPessimistic {
		if !g.publishBatchAsync(ctx, cells, old) {
			g.settlePipeline(ctx)
			return false
		}
	} else if err := g.publishBatch(ctx, cells, true); err != nil {
		if errors.Is(err, errCAS) {
			g.flash(old)
		} else {
			log.Printf("move: %v", err)
		}
		g.resync(ctx)
		return false
	}
	g.piece = &to // projected at once; a pipelined batch's ack reconciles the sequences
	return true
}

// rewrite is the batch that takes our piece to dest, each cell written wc, and
// the cells it leaves, strays included. Caller holds mu.
func (g *Game) rewrite(dest [4]cell, wc *wireCell) (cells []cellUpd, old []cell) {
	for _, c := range dest {
		cells = append(cells, cellUpd{at: c, c: wc})
	}
	old = g.ownActiveCells()
	left := slices.DeleteFunc(slices.Clone(old), func(c cell) bool { return slices.Contains(dest[:], c) })
	return append(cells, vacates(left)...), old
}

// pieceAt is the piece type at an index of THIS seat's sequence.
func (g *Game) pieceAt(index int) int {
	return pieceAtBag(g.metaSeed, g.ration, g.bag, index)
}

// rationNames spells a ration in piece letters, for the log.
func rationNames(set []int) string {
	names := make([]string, len(set))
	for i, pt := range set {
		names[i] = string("IOTSZJL"[pt])
	}
	return strings.Join(names, " ")
}

// spawn publishes a fresh piece. LOCKED cells over the spawn are a top-out;
// another player's falling piece only defers it: neither placed nor topped
// (gameplays §3). Caller holds mu.
func (g *Game) spawn(ctx context.Context) (spawnT time.Time, placed, topped bool) {
	g.settlePipeline(ctx) // barrier
	if g.piece != nil {
		// Adopted from a transform or a resync: a spawn over it would orphan
		// its cells for good. The caller plans it again where it is.
		return time.Now(), true, false
	}
	n := active{g.pieceAt(g.pieceIdx), 0, spawnRow, g.spawnC}
	cs := n.cells()
	if !g.canPlace(cs) {
		return time.Time{}, false, true
	}
	if g.sharedBlocked(cs) {
		return time.Time{}, false, false
	}
	cells, _ := g.rewrite(cs, pieceCell(n, g.idx)) // a stray of ours goes with the spawn
	if err := g.publishBatch(ctx, cells, true); err != nil {
		if errors.Is(err, errCAS) {
			g.flash(cs[:])
		} else {
			log.Printf("spawn: %v", err)
		}
		g.resync(ctx)
		return time.Now(), g.piece != nil, false
	}
	g.piece = &n
	spawnT = time.Now()
	g.trace("spawned %s at col %d", string("IOTSZJL"[n.pt]), g.spawnC)
	g.nextGravity, g.gravityDebt = spawnT.Add(g.gravityNow()), 0
	g.softDropped, g.restingSince, g.replan, g.planShift = 0, time.Time{}, replanNone, 0
	g.holeReplans, g.planHoles, g.blockedReplan, g.blockedPlans = 0, 0, false, 0
	g.myClaim, g.myPrio, g.deps, g.depSince, g.ignoredClaims = nil, 0, nil, time.Time{}, nil
	return spawnT, true, false
}

// lockRetries bounds the CAS lock's merge-retry on a shared board.
const lockRetries = 5

// footing is the settled cell under the landing that a shared-board lock
// rewrites as it is, to assert it: a crewmate's clear that takes the stack from
// under the landing shows there, and not in the landing's own cells. None for a
// landing on the floor. Caller holds mu.
func (g *Game) footing(dest [4]cell) (at cell, wc wireCell, ok bool) {
	if !g.shared() {
		return at, wc, false
	}
	for _, c := range dest {
		under := cell{c.r + 1, c.c}
		if under.r >= g.height() {
			return cell{}, wireCell{}, false
		}
		if v, settled := g.locked[under]; settled && !slices.Contains(dest[:], under) && (!ok || under.r > at.r) {
			at, wc, ok = under, v, true
		}
	}
	return at, wc, ok
}

// rests reports whether the landing stands on the floor or on a settled cell.
// Caller holds mu.
func (g *Game) rests(dest [4]cell) bool {
	return slices.ContainsFunc(dest[:], func(c cell) bool {
		_, settled := g.locked[cell{c.r + 1, c.c}]
		return settled || c.r+1 >= g.height()
	})
}

// landable reports whether a piece can settle at dest: no cell of it taken, and
// something under it. Caller holds mu.
func (g *Game) landable(dest [4]cell) bool {
	return !slices.ContainsFunc(dest[:], func(c cell) bool {
		_, settled := g.locked[c]
		_, theirs := g.othersAct[c]
		return settled || theirs
	}) && g.rests(dest)
}

// lockPiece settles the piece at dest and runs the consequences. On a
// competitive board it is NoCAS: nobody else writes there. On a shared one it
// is a CAS batch with a bounded merge-retry, so that a stale view never buries
// a crewmate's piece. False: the lock was DROPPED, and the caller re-plans.
// Caller holds mu.
func (g *Game) lockPiece(ctx context.Context, dest active) bool {
	if g.gated() && g.transformInPart() {
		// Not a board to settle a piece on, and the txn register the lock would
		// assert is already the transform's.
		return false
	}
	fell := 0 // rows hard-dropped, the soft-dropped ones left out
	var before active
	if g.piece != nil {
		fell = max(dest.row-g.piece.row-g.softDropped, 0)
		before = *g.piece
	}
	txn := g.txnSeq // the transforms the landing was decided after
	destCells := dest.cells()
	if !g.landable(destCells) {
		// The landing changed since it was worked out (the turn lets go of the
		// board), and nothing on the wire would reject a lock on it.
		g.st.locksDropped++
		return false
	}
	settled := wireCell{O: true, T: dest.pt, Pi: g.idx}
	for attempt := 1; ; attempt++ {
		cells, _ := g.rewrite(destCells, &settled)
		if at, wc, ok := g.footing(destCells); ok {
			// Behind the gate the footing asserts the txn register: a raise can
			// leave every cell the lock names unchanged.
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
		g.resyncAll(ctx)
		// A transform since the landing was decided, our piece gone or moved, or
		// the landing taken or no longer held up.
		if g.txnSeq != txn || g.piece == nil || *g.piece != before || !g.landable(destCells) {
			g.st.locksDropped++
			return false
		}
		if attempt == lockRetries {
			log.Printf("lock: dropped after %d CAS losses", lockRetries)
			g.st.locksDropped++
			return false
		}
		// Seat-staggered, as the GUI's.
		time.Sleep(min(time.Duration(attempt+g.idx)*200*time.Microsecond, 2*time.Millisecond))
	}
	holesBefore := g.toGridProjected().holes()
	for _, c := range destCells {
		g.locked[c] = settled
	}
	made := g.toGridProjected().holes() - holesBefore
	g.st.holesMade += max(made, 0)
	g.st.holesPlanned += max(g.planHoles, 0)
	g.trace("locked at rot %d col %d row %d after %d attempt(s): holes %+d (the plan expected %+d)", dest.orient, dest.col, dest.row, g.st.lockRetries, made, g.planHoles)
	g.planHoles = 0
	g.st.reachCols += max(dest.col-g.spawnC, g.spawnC-dest.col)
	g.piece = nil
	if g.coord != nil {
		// The claim is fulfilled, at these cells.
		lc := g.claimFor(dest, placement{orient: dest.orient, col: dest.col, dest: destCells}, phaseLocked, 0)
		lc.Next = g.myNext // the next pieces are still meant to go there
		g.postAsync(lc)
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
	if done := g.completedRows(); len(done) > 0 {
		g.clearRows(ctx, done, fell)
	} else {
		g.scoreLock(ctx, 0, fell, nil) // the drop's points, and the combo ends
	}
	g.pieceIdx++
	if g.mode == modeCompetitive {
		g.bumpMetaPieceIdx(ctx) // shared modes: every seat has its own index
	}
	return true
}

// completedRows is the full rows that can clear (grid.completedRows).
func (g *Game) completedRows() []int { return g.toGrid().completedRows() }

// clearRows clears completed rows, scores the clear and routes its attack.
// Caller holds mu.
func (g *Game) clearRows(ctx context.Context, rows []int, fell int) {
	cleared := g.collapse(ctx, rows)
	if cleared == 0 {
		return
	}
	attack := g.scoreLock(ctx, cleared, fell, rows).attackRows(g.guideline)
	if attack == 0 {
		return
	}
	switch g.mode {
	case modeCompetitive: // every surviving opponent
		for _, p := range g.roster {
			if p.PlayerID == g.a.name || g.eliminated[p.PlayerID] {
				continue
			}
			if err := g.bumpLedger(ctx, g.playerPlayfield(p.PlayerID)+"garbage", attack); err != nil {
				log.Printf("ledger bump %s: %v", p.PlayerID, err)
			}
		}
	case modeTeams: // one opposing team
		if err := g.bumpLedger(ctx, g.teamPlayfield(g.nextGarbageTarget())+"garbage", attack); err != nil {
			log.Printf("team ledger bump: %v", err)
		}
	}
}

// collapse takes completed rows off the board and returns how many. A
// crewmate's write meanwhile rejects the batch: it is projected again on a
// fresh board, where the rows may no longer be complete. Caller holds mu.
func (g *Game) collapse(ctx context.Context, rows []int) int {
	attempts, what := 3, "clear"
	if !g.hasRegisters() {
		attempts, what = 5, "coop clear"
	}
	for attempt := range attempts {
		if attempt > 0 {
			g.resyncAll(ctx)
			if rows = g.completedRows(); len(rows) == 0 {
				return 0
			}
		}
		newLocked, moved := g.clearProjection(rows)
		diff := g.diffCells(newLocked)
		for pi, to := range moved {
			diff = append(diff, pieceDiff(g.othersPiece[pi], &to, pi, newLocked)...)
		}
		err := g.publishTransform(ctx, "clear", mergeCells(diff))
		if errors.Is(err, errCAS) {
			continue
		}
		if err != nil {
			log.Printf("%s: %v", what, err)
			return 0
		}
		g.locked, g.othersPiece = newLocked, moved
		g.reindexOthers()
		return len(rows)
	}
	if !g.hasRegisters() {
		log.Printf("coop clear: gave up on rows %v after %d attempts", rows, attempts)
	}
	return 0
}

// scoreLock scores the lock that just settled (gameplays § Scoring). On a
// shared board every lock that scored is announced, clear or not, so that the
// scores converge; in competitive only a clear is. Caller holds mu.
func (g *Game) scoreLock(ctx context.Context, lines, fell int, clearedRows []int) clearInfo {
	level := g.level()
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
		// counted here, as peers count it off the event
		g.statsFor(g.a.name).tally(c, int(c.spin), g.mode != modeCooperative, g.guideline)
		g.publishLineClear(ctx, c, pts, clearedRows)
	}
	return c
}

// bumpLedger CAS-adds lines to an opponent's garbage register, a cumulative
// total other attackers add to as well.
func (g *Game) bumpLedger(ctx context.Context, subject string, lines int) error {
	for range 20 {
		reg, seq := readRegister[garbageReg](ctx, g.stream, subject)
		b, _ := json.Marshal(garbageReg{Total: reg.Total + lines, By: g.idx})
		_, conflict, err := g.a.casRequest(ctx, &nats.Msg{Subject: subject, Data: b, Header: expectLast(seq)})
		if err != nil || !conflict {
			return err
		}
	}
	return nil
}

func (g *Game) diffCells(newLocked map[cell]wireCell) []cellUpd {
	var diff []cellUpd
	for r := range g.height() {
		for c := range g.w {
			at := cell{r, c}
			now, stays := newLocked[at]
			if was, held := g.locked[at]; stays == held && now == was {
				continue
			}
			u := cellUpd{at: at}
			if stays {
				u.c = &now
			}
			diff = append(diff, u)
		}
	}
	return diff
}

// pieceDiff moves player pi's falling piece, or takes it off the board (to
// nil); the cells it leaves are vacated unless the new stack has them.
func pieceDiff(from active, to *active, pi int, newLocked map[cell]wireCell) []cellUpd {
	var diff []cellUpd
	if to != nil {
		for _, c := range to.cells() {
			diff = append(diff, cellUpd{at: c, c: pieceCell(*to, pi)})
		}
	}
	for _, c := range from.cells() {
		if _, taken := newLocked[c]; !taken {
			diff = append(diff, cellUpd{at: c})
		}
	}
	return diff
}

func (g *Game) bumpMetaPieceIdx(ctx context.Context) {
	meta, seq, err := g.a.fetchMeta(ctx, g.id)
	if err != nil {
		return
	}
	meta.set("piece_idx", g.pieceIdx)
	_, _, _ = g.a.metaPublish(ctx, g.id, meta.bytes(), seq)
}

// applyOwedGarbage applies the garbage owed as one gated cascade: the stack
// rises over the new rows, and every falling piece is lifted the least that
// clears it. Takes mu.
func (g *Game) applyOwedGarbage(ctx context.Context) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.settlePipeline(ctx) // barrier
	for range 3 {
		n := g.garbageOwed - g.txnApplied
		if n <= 0 || g.dead {
			return
		}
		boardFull := false
		newLocked := map[cell]wireCell{}
		for c, v := range g.locked {
			if c.r < n {
				boardFull = true
			} else {
				newLocked[cell{c.r - n, c.c}] = v
			}
		}
		// A floor's holes follow the rows' ordinals, so a recompute after a
		// lost gate draws the same.
		var floor [][]int
		if g.survival != "" {
			floor = survivalHoles(g.w, g.holes, g.txnApplied, n, g.randomHoles, g.metaSeed)
		}
		var holes []int
		for i := range n {
			if floor != nil {
				holes = floor[i]
			} else if i == 0 || g.randomHoles {
				holes = g.garbageHoleColumns()
			}
			for c := range g.w {
				if !slices.Contains(holes, c) {
					newLocked[cell{g.height() - n + i, c}] = wireCell{O: true, T: 1, G: true, Pi: g.garbageBy}
				}
			}
		}
		// Lift EVERY falling piece, each an obstacle to those above it
		// (gameplays §5). One pushed off the top eliminates its owner
		// (txn.topped).
		type lifted struct {
			owner int
			from  active
			to    *active // nil: pushed off the top
		}
		var pieces []lifted
		if g.piece != nil {
			pieces = append(pieces, lifted{owner: g.idx, from: *g.piece})
		}
		for pi, p := range g.othersPiece {
			pieces = append(pieces, lifted{owner: pi, from: p})
		}
		// Lowest first, so that a column of pieces cascades upward.
		slices.SortFunc(pieces, func(a, b lifted) int { return b.from.row - a.from.row })
		placed := map[cell]bool{}
		blocked := func(c cell) bool {
			_, settled := newLocked[c]
			return settled || placed[c]
		}
		var topped []int
		diff := g.diffCells(newLocked)
		for i := range pieces {
			pc := &pieces[i]
			to := pc.from
			cs := to.cells()
			for slices.ContainsFunc(cs[:], blocked) {
				to.row--
				cs = to.cells()
			}
			if slices.MinFunc(cs[:], cell.compare).r < 0 {
				topped = append(topped, pc.owner)
			} else {
				pc.to = &to
				for _, c := range cs {
					placed[c] = true
				}
			}
			// An untouched teammate's piece is rewritten as it is, so that a
			// concurrent move rejects the batch.
			if pc.owner != g.idx || pc.to == nil || to != pc.from {
				diff = append(diff, pieceDiff(pc.from, pc.to, pc.owner, newLocked)...)
			}
		}
		txn := txnReg{Applied: g.garbageOwed, Op: "shrink", By: g.idx, Topped: topped, Full: boardFull}
		if err := g.publishGatedBatch(ctx, txn, mergeCells(diff)); err != nil {
			if errors.Is(err, errCAS) {
				g.resyncAll(ctx)
				continue
			}
			log.Printf("garbage: %v", err)
			return
		}
		g.locked = newLocked
		for _, pc := range pieces {
			switch {
			case pc.owner == g.idx:
				g.piece = pc.to
			case pc.to == nil:
				delete(g.othersPiece, pc.owner)
			default:
				g.othersPiece[pc.owner] = *pc.to
			}
		}
		g.reindexOthers()
		log.Printf("garbage: +%d row(s) from player %d", n, g.garbageBy)
		if boardFull || slices.Contains(topped, g.idx) {
			g.dead = true
		}
		return
	}
}

// ---- consumers ----

func (g *Game) startConsumers(ctx context.Context) error {
	err := g.consume(ctx, metaSubject(g.id), func(m jetstream.Msg) {
		switch toObj(m.Data()).str("status") {
		case "in_progress":
			g.markStarted()
		case "finished", "archived", "cancelled":
			g.markEnded()
		}
	}, true)
	if err != nil {
		return err
	}
	err = g.consume(ctx, "jetris.game."+g.id+".events.>", func(m jetstream.Msg) {
		var ev event
		if json.Unmarshal(m.Data(), &ev) != nil {
			return
		}
		switch ev.Kind {
		case "line_clear":
			g.foldLineClear(ev)
			g.checkLineGoal(ev)
		case "game_over":
			// The server's clock: where the sender's time played ends.
			if md, err := m.Metadata(); err == nil {
				g.mu.Lock()
				g.outAt[ev.PlayerID] = md.Timestamp
				g.mu.Unlock()
			}
			g.onGameOver(ev)
		}
	}, true)
	if err != nil {
		return err
	}
	if g.shared() {
		// cells and registers on one consumer
		return g.consume(ctx, g.playfield()+">", g.handleBoardMsg, true)
	}
	return g.consume(ctx, g.ownGarbageSubject(), func(m jetstream.Msg) {
		var reg garbageReg
		_ = json.Unmarshal(m.Data(), &reg)
		g.mu.Lock()
		owed := g.foldGarbage(reg, 0)
		g.mu.Unlock()
		if owed {
			g.applyOwedGarbage(ctx)
		}
	}, false)
}

// consume attaches an ordered consumer filtered to one subject (stopConsumers).
// With endOnErr the game ends when the consumer dies (its stream was deleted).
func (g *Game) consume(ctx context.Context, filter string, handler jetstream.MessageHandler, endOnErr bool) error {
	cons, err := g.stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{FilterSubjects: []string{filter}})
	if err != nil {
		return err
	}
	cc, err := cons.Consume(handler, jetstream.ConsumeErrHandler(func(jetstream.ConsumeContext, error) {
		if endOnErr {
			g.markEnded()
		}
	}))
	if err != nil {
		return err
	}
	g.consumeCtxts = append(g.consumeCtxts, cc)
	return nil
}

func (g *Game) stopConsumers() {
	for _, c := range g.consumeCtxts {
		c.Stop()
	}
}

// ---- the game ----

// opponentNames is for the log. Caller holds mu.
func (g *Game) opponentNames() string {
	var names []string
	for _, p := range g.roster {
		if p.PlayerID == g.a.name {
			continue
		}
		n := cmp.Or(p.Name, p.PlayerID)
		if g.mode == modeTeams {
			n += " (team " + teamLetter(p.Team) + ")"
		}
		names = append(names, n)
	}
	return cmp.Or(strings.Join(names, ", "), "nobody else")
}

// configure takes the game's rules from its meta and our seat from the listing,
// and reports whether we can play its board. It holds mu: the lobby watch feeds
// us rosters already.
func (g *Game) configure(meta obj) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.metaSeed = meta.u64("seed")
	g.mode = meta.int("mode")
	g.playerCount = meta.int("player_count")
	g.individual = g.mode == modeCooperative && g.playerCount > 1 && meta.str("scoring") == "individual"
	g.lineGoal = max(meta.int("line_goal"), 0)
	if g.lineGoal > 0 {
		log.Printf("line goal: the first playfield to clear %d lines wins", g.lineGoal)
	}
	g.holes = min(max(meta.int("garbage_holes"), 0), maxGarbageHoles)
	if g.mode == modeCooperative {
		g.survival = normalizeSurvival(meta.str("survival"))
	}
	if g.survival != "" {
		g.holes = max(g.holes, minSurvivalHoles)
		log.Printf("survival: the floor rises on the %s tier until the crew tops out", g.survival)
	}
	if g.individual {
		log.Printf("scoring: every seat on its own — the top score wins")
	}
	g.teamCount = normalizeTeamCount(meta.int("team_count"))
	g.nextCount = meta.int("next_count")
	g.randomHoles = meta.boolv("random_garbage_holes") && g.holes > 0
	g.guideline = meta.boolv("guideline_garbage")
	g.bag = normalizeBag(meta.str("bag"))
	if g.bag != bagSingle {
		log.Printf("bag rule: %s", bagLabel(g.bag))
	}
	g.a.mu.Lock()
	listing := g.a.listings[g.id]
	g.roster = listing.players()
	g.a.mu.Unlock()
	// Only an open game's roster can dwindle to us alone.
	g.pauseAlone = listing.boolv("agents_pause_alone") && !listing.boolv("invite_only")
	if g.pauseAlone {
		log.Printf("agents pause when alone: left as the only player, we wait for company")
	}
	g.w, g.h, g.spawnC = width, standardHeight, spawnCol
	slotName := "seat"
	switch g.mode {
	case modeCooperative:
		g.seatsOnPF = g.playerCount
	case modeTeams:
		slotName = "slot"
		g.seatsOnPF = g.teamSize()
		g.teamScores, g.teamLines = make([]int, g.teams()), make([]int, g.teams())
		// The listing may not show our own join yet: the seat says as much.
		g.team, g.teamSlot = g.idx/max(g.seatsOnPF, 1), g.idx%max(g.seatsOnPF, 1)
		for _, p := range g.roster {
			if p.PlayerID == g.a.name {
				g.team, g.teamSlot = p.Team, p.TeamSlot
			}
		}
	default:
		g.pieceIdx = meta.int("piece_idx")
		return true
	}
	g.extra = extraColumns(meta.int("extra_columns"))
	g.w, g.h = sharedWidth(g.seatsOnPF, g.extra), sharedHeight(g.seatsOnPF, meta.int("extra_rows"))
	g.spawnC = g.spawnColumn(g.presentSlots(g.roster))
	if meta.boolv("split_pieces") && g.seatsOnPF > 1 {
		g.split = true
		g.ration = pieceSetFor(g.metaSeed, g.seatsOnPF, g.mySlot())
		log.Printf("split pieces: %s %d holds %s", slotName, g.mySlot(), rationNames(g.ration))
	}
	if g.w > maxGridWidth {
		// joinGame checks the listing; this is the meta's word.
		log.Printf("a board of %d columns is wider than golang-mk2 plays (%d) — not playing", g.w, maxGridWidth)
		return false
	}
	return true
}

func (g *Game) run(ctx context.Context) bool {
	meta, _, err := g.a.fetchMeta(ctx, g.id)
	if err != nil {
		log.Printf("fetch meta: %v", err)
		return false
	}
	if !g.configure(meta) {
		return false
	}
	if g.a.coordinate && g.a.bb != nil {
		if b := boardName(g.mode, g.team, g.individual, g.seatsOnPF); b != "" {
			if key := claimKey(g.id, b, g.idx); key != "" {
				g.coord = &coordinator{key: key, watch: g.id + "." + b + ".*"}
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
	defer g.stopConsumers()
	if err := g.startConsumers(ctx); err != nil {
		log.Printf("consumers: %v", err)
		return false
	}
	if g.coord != nil {
		go g.claimWatch(ctx)
	}

	if g.a.toggleReady(ctx, g.id) {
		log.Print("all ready — running the countdown")
		g.a.runCountdown(ctx, g.id)
	}
	// A game that never fills must not hold the agent forever (guide §5 step
	// 6).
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
	g.mu.Lock()
	log.Printf("game started with %s", g.opponentNames())
	g.st.started = time.Now()
	g.mu.Unlock()
	if g.survival != "" {
		go g.runSurvivalClock(ctx)
	}
	if g.shared() && g.seatsOnPF > 1 {
		go g.sweepLoop(ctx)
	}

	won := g.playPieces(ctx)
	g.mu.Lock()
	log.Print(g.statsLine())
	g.mu.Unlock()
	if g.a.stopping() && !g.isEnded() {
		// Stopped mid-game: leave the board clean and the seat free (guide §5
		// step 7).
		g.leaveRunning()
		return false
	}
	if won || g.finishOnEnd() {
		// The CAS makes the finish idempotent.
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
		if g.isDead() {
			return g.topOut(ctx)
		}
		// Between pieces is where an agent left alone waits for company.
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
			// A teammate's falling piece in our spawn box, or a lost CAS
			// (gameplays §3). One that stays put is vacated (noteSpawnBlocked),
			// and the board is refetched now and then in case the blocker is a
			// lock we mis-tracked.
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
			// Cells of ours left behind can hold a crewmate's spawn box too:
			// swept now, not at our next write, which waits on this spawn.
			if err := g.publishBatch(ctx, vacates(g.strayOwnCells()), true); errors.Is(err, errCAS) {
				g.resync(ctx)
			}
			if deferrals%30 == 0 {
				g.settlePipeline(ctx)
				g.resync(ctx)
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
		// The plan is claimed BEFORE the think pause, when the teammates need
		// the claim. A re-plan's pause is short.
		delay := g.thinkPause()
		if rethinking {
			delay, rethinking = rethinkDelay, false
		}
		g.mu.Lock()
		piece := g.piece
		g.mu.Unlock()
		if piece == nil {
			continue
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
		if g.piece != nil && g.replan != replanNone {
			log.Printf("re-planning: %s", g.replan)
			g.replan, rethinking = replanNone, true
		}
		g.mu.Unlock()
		if g.isDead() {
			return g.topOut(ctx)
		}
		if g.winCheck() {
			return true
		}
	}
	return !g.isDead() && g.winCheck()
}

// plan chooses the piece's placement and, on a coordinated board, posts its
// claim (guide §1.4), which confirmPlan confirms after the think pause, `pause`
// long, so that the echo's round trip overlaps it. False only with nowhere to
// place the piece: a top-out.
func (g *Game) plan(ctx context.Context, p active, pause time.Duration) (placement, *pendingClaim, bool) {
	g.mu.Lock()
	var gr *grid
	var proj *projection
	if g.coord != nil {
		gr, proj = g.buildProjection()
		if g.blockedReplan {
			// Only what the piece can walk to this instant is an answer.
			proj.route, proj.routeNow = g.routeCostsNow(p), true
			g.blockedReplan = false
		} else {
			// The walk starts where gravity will have the piece by then, not
			// where it stands.
			now := time.Now()
			from := g.fallenAt(p, now.Add(pause+g.thinkLag))
			proj.route, proj.routeNow = g.routeCosts(from, now, pause), from != p
		}
	} else {
		gr = g.toGrid()
	}
	pieceIdx, spawnC := g.pieceIdx, g.spawnC
	upcoming := revealedPieces(g.metaSeed, g.ration, g.bag, pieceIdx, g.nextCount, g.a.tn.lookahead)
	// As far into the preview as the level leaves time for.
	upcoming = upcoming[:g.lookaheadWithin(len(upcoming))]
	g.mu.Unlock()
	searchT := time.Now()
	ranked := planPlacementsFrom(gr, p.pt, p.orient, p.row, p.col, spawnC, upcoming, proj)
	g.mu.Lock()
	g.notePlanCost(len(upcoming), time.Since(searchT))
	g.mu.Unlock()
	pl, ok := choose(ranked, g.a.tn, g.a.rng)
	if !ok && proj != nil {
		// A claimed landing walls the piece in: the board itself decides
		// whether it is a top-out.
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
	if !ok || proj == nil {
		g.trace("planned rot %d col %d row %d (score %.1f, %d candidates)", pl.orient, pl.col, pl.dropRow, pl.score, len(ranked))
		return pl, nil, ok
	}
	g.trace("planned rot %d col %d row %d (score %.1f, %d candidates, wait on %v, well %d on %v high %v ready %d, lines %d)", pl.orient, pl.col, pl.dropRow, pl.score, len(ranked), pl.waitOn, proj.well, proj.wellOn, proj.wellHigh, wellReady(gr, proj.well), pl.lines)
	eta := pause + g.a.tn.moveDelay + 50*time.Millisecond
	c := g.claimFor(p, pl, phasePlanned, eta)
	// Where our NEXT pieces go from here (guide §1.4), as far as the game shows
	// them. The search has the line when the placement was in its beam.
	if len(upcoming) > 0 {
		line := pl.pv
		if line == nil {
			after, _, _ := simulateLock(gr, pl.dest)
			_, line = lookahead(after, spawnC, upcoming, proj.wellSpec())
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
	return pl, &pendingClaim{c: c, rev: rev, ranked: ranked, proj: proj, gr: gr}, true
}

// notePlanHoles records what the plan expects its landing to cover, against
// what its lock then does (lockPiece, spoils).
func (g *Game) notePlanHoles(gr *grid, pl placement) {
	sim := gr.clone()
	sim.stamp(pl.dest, 1)
	n := sim.holes() - gr.holes()
	g.mu.Lock()
	g.planHoles = n
	g.mu.Unlock()
}

// pendingClaim is a claim posted and not yet confirmed, with the ranking and
// projection confirmPlan may need to yield.
type pendingClaim struct {
	c      claim
	rev    uint64
	ranked []placement
	proj   *projection
	gr     *grid
}

// confirmPlan is the second half of a coordinated plan. The claim's own echo
// brings every claim made before it: overlapped by one, we yield and claim the
// next placement clear of them all, three tries at most, and then the wire
// decides; ordered after some, we keep it with the waits they impose (deps).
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
			g.myClaim, g.myPrio = &c, prio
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
		g.myNext = nil // said for another landing of this piece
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

// clearOf is the ranking without the placements whose landing meets any of the
// cells.
func clearOf(ranked []placement, cells map[cell]bool) []placement {
	return slices.DeleteFunc(ranked, func(pl placement) bool {
		return slices.ContainsFunc(pl.dest[:], func(c cell) bool { return cells[c] })
	})
}

// toGrid snapshots the board for the planner, the other players' falling pieces
// as obstacles. Caller holds mu.
func (g *Game) toGrid() *grid {
	gr := g.toGridProjected()
	for c := range g.othersAct {
		if gr.inside(c) {
			gr.set(c.r, c.c, 3)
		}
	}
	return gr
}

// execute drives the piece to its plan: the rows gravity owes, then the path to
// the planned column and orientation (findPath), the hard drop and the lock as
// ONE batch when the way is clear; with --soft-drop the piece falls a row per
// turn instead.
// Another player's falling piece is a TRANSIENT obstacle: we wait at the spot
// the path search picks, never lock against it and never top out on it
// (gameplays §3).
// It returns when the piece has locked, when it must be planned again (g.replan
// says why), or when the game or the agent stops.
func (g *Game) execute(ctx context.Context, plan placement, spawnT time.Time) {
	g.mu.Lock()
	if g.nextGravity.IsZero() {
		// A piece adopted before any spawn of ours set the clock.
		g.nextGravity = spawnT.Add(g.gravityNow())
	}
	g.mu.Unlock()
	lastProgress := time.Now()
	var lastPos active
	stale := false // the plan read as stale last turn (planStale)
	// The current wait on a crewmate's piece, for the stats: from the first
	// blocked turn to the next move.
	var waitingSince, blockedSince time.Time
	noteWait := func(now time.Time) {
		if waitingSince.IsZero() {
			waitingSince = now
			g.st.walkWaits++
		}
	}
	endWait := func(now time.Time) {
		if !waitingSince.IsZero() {
			g.st.walkWaitMs += now.Sub(waitingSince).Milliseconds()
		}
		waitingSince, blockedSince = time.Time{}, time.Time{}
	}
	// replan and the closures below report whether the turn is the plan's last.
	replan := func(r replanReason) bool {
		g.requestReplan(r)
		return true
	}
	// outOfReach plans again among what the piece can reach.
	outOfReach := func() bool {
		g.blockedPlans++
		g.blockedReplan = true
		return replan(replanBlocked)
	}
	// blocked accounts a turn spent behind the seats' falling pieces: the wait
	// is announced when it starts, and past our patience the plan given up on.
	blocked := func(now time.Time, seats []int) bool {
		noteWait(now)
		if len(seats) == 0 {
			return false
		}
		if blockedSince.IsZero() {
			blockedSince = now
			g.announceWait(seats)
		}
		return g.blockedPlans < maxBlockedPlans && now.Sub(blockedSince) > g.blockPatience(seats, now) && outOfReach()
	}
	turn := func() (done bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		now := time.Now()
		defer func() {
			if done {
				endWait(now)
			}
		}()
		if g.dead || g.isEnded() || g.piece == nil {
			return true
		}
		if g.planShift != 0 {
			// A crewmate's clear moved the piece down (adoptOwnPiece): the plan
			// keeps its column and orientation. A clear alone moves the landing
			// by as many rows; any other landing means the stack there changed
			// too.
			was, shift := plan.dropRow, g.planShift
			plan = g.relandPlan(*g.piece, plan)
			g.planShift = 0
			g.trace("collapse: the piece moved %d row(s), the landing %d → %d", shift, was, plan.dropRow)
			if plan.dropRow != was+shift {
				return replan(replanCollapse)
			}
		}
		if g.pipeBroken {
			// A pipelined batch was lost: drain, repair, re-plan.
			g.settlePipeline(ctx)
			return true
		}
		if g.replan != replanNone {
			return true // the board consumer or the blackboard asked for it
		}
		if !waitingSince.IsZero() {
			g.trace("waiting %s at rot %d col %d row %d", now.Sub(waitingSince).Round(time.Millisecond), g.piece.orient, g.piece.col, g.piece.row)
		}
		p := *g.piece
		if p != lastPos {
			lastPos, lastProgress = p, now
		} else if g.shared() && now.Sub(lastProgress) > 3*time.Second {
			// A live piece falls away in well under a second: this is a stale
			// ghost. Rebuild from the stream and re-plan.
			g.settlePipeline(ctx)
			g.resync(ctx)
			return replan(replanStale)
		}
		if g.planStale(plan) {
			// Only when stale twice running: a collapse folded halfway, its
			// active cells before its settled ones, reads as a landing with
			// nothing under it.
			if stale {
				g.trace("plan stale: landing %v (placeable %v)", plan.dest, g.canPlace(plan.dest))
				return replan(replanDropRow)
			}
			stale = true
			return false
		}
		stale = false
		atTarget := p.orient == plan.orient && p.col == plan.col
		if owed := g.rowsOwed(now); owed > 0 {
			to, fell, transient := g.fallRows(p, owed)
			g.trace("gravity owes %d: fell %d, transient %v", owed, fell, transient)
			switch {
			case fell > 0:
				if g.publishPieceMove(ctx, to) {
					p = to
				} else {
					g.gravityDebt += fell // lost on the wire: owed again, at once
				}
				g.restingSince = time.Time{}
				endWait(now)
			case transient:
				// The lock delay never starts on another falling piece
				// (gameplays §3).
				if blocked(now, g.ownersUnder(p)) {
					return true
				}
			default:
				// At rest. Off its target on a shared board the piece gets the
				// lock delay's grace: the walk below may still move it once the
				// crewmate in its way falls away.
				if g.restingSince.IsZero() {
					g.restingSince = now
				}
				if atTarget || !g.shared() || now.Sub(g.restingSince) >= g.lockDelayNow() {
					switch {
					case !atTarget && g.blockedPlans < maxBlockedPlans:
						return outOfReach() // rather than lock where it stands
					case g.settleForLock(ctx, p):
						return true
					case atTarget && g.spoils(p):
						return replan(replanHoles)
					case !g.lockPiece(ctx, p):
						return replan(replanLockDropped)
					case !atTarget:
						g.st.standLocks++
					}
					return true
				}
			}
		}
		if g.piece == nil || *g.piece != p {
			return false
		}
		// waitAside waits for an earlier claim to land first, most likely
		// through the very columns our landing needs: OUT of them (depAside).
		waitAside := func() bool {
			if aside, moved := g.depAside(p); moved {
				g.publishPieceMove(ctx, aside)
				g.restingSince = time.Time{}
			}
			if g.awaitDeps(now) {
				return replan(replanDepTimeout)
			}
			noteWait(now)
			return false
		}
		if !atTarget {
			res := g.findPath(p, plan, g.teammateBoxes(), g.keepOut())
			g.trace("path to rot %d col %d: reached %v, %d move(s) to rot %d col %d row %d, transient %v, deps pending %v", plan.orient, plan.col, res.reached, len(res.moves), res.end.orient, res.end.col, res.end.row, len(res.blockers) > 0, g.depsPending())
			walk := func() {
				g.publishPieceMove(ctx, res.end)
				g.softDropped += res.downs
				g.restingSince = time.Time{}
			}
			if !res.reached {
				if res.end != p {
					walk() // part of the way, to the waiting spot the search picked
				} else if len(res.blockers) == 0 {
					// Walled off by the stack, with nowhere better to stand.
					return replan(replanUnreachable)
				}
				return len(res.blockers) > 0 && blocked(now, res.blockers)
			}
			dr, clear := g.dropClearAt(res.end)
			switch {
			case g.depsPending():
				return waitAside()
			case !clear:
				// The drop would rest on a falling piece: walk to the column and
				// wait there for it to fall away.
				walk()
				return blocked(now, g.ownersUnder(res.end))
			case dr != plan.dropRow:
				// Not the plan's landing any more (an overhang, a collapse).
				return replan(replanDropRow)
			case g.a.softDrop:
				walk() // the soft drop follows from there, a row a turn
				endWait(now)
				return false
			}
			// The walk, the hard drop and the lock as ONE batch: one round trip
			// less on the board.
			if g.settleForLock(ctx, p) {
				return true
			}
			// The settle lets go of the board while the acks drain: a walk or a
			// landing that changed is left to the next turn.
			if again := g.findPath(p, plan, g.teammateBoxes(), g.keepOut()); !again.reached || again.end != res.end {
				return false
			}
			if again, clear := g.dropClearAt(res.end); !clear || again != dr || g.depsPending() {
				return false
			}
			dest := res.end.at(dr)
			if g.spoils(dest) {
				return replan(replanHoles)
			}
			g.softDropped += res.downs
			if !g.lockPiece(ctx, dest) {
				return replan(replanLockDropped)
			}
			return true
		}
		// Settle first, so that the drop row comes from converged state.
		if g.settleForLock(ctx, p) {
			return true
		}
		dr, clear := g.dropClearAt(p)
		g.trace("at target: drop row %d (plan %d), clear %v, deps pending %v", dr, plan.dropRow, clear, g.depsPending())
		stepDown := func() {
			if g.publishPieceMove(ctx, p.at(p.row+1)) {
				g.softDropped++
			}
			g.restingSince = time.Time{}
		}
		switch {
		case !clear && dr > p.row && g.a.softDrop:
			stepDown()
			return false
		case !clear:
			// The drop rests on another FALLING piece: move there but stay
			// active, gravity resumes once it falls.
			if dr > p.row {
				g.publishPieceMove(ctx, p.at(dr))
				g.restingSince = time.Time{}
			}
			return blocked(now, g.ownersUnder(p.at(dr)))
		case dr > plan.dropRow && g.depsPending():
			// Nothing under the landing yet: an earlier claim will put it there.
			// Gravity past the landing is a wait that failed.
			if p.row > plan.dropRow {
				return replan(replanDepTimeout)
			}
			return waitAside()
		case dr != plan.dropRow:
			return replan(replanDropRow)
		case g.a.softDrop && dr > p.row:
			stepDown()
			endWait(now)
			return false
		case g.spoils(p.at(dr)):
			return replan(replanHoles)
		case !g.lockPiece(ctx, p.at(dr)):
			return replan(replanLockDropped)
		}
		return true
	}
	for !turn() && g.wait(ctx, g.turnStep()) {
	}
}

// maxHoleReplans bounds a piece's re-plans by spoils: past it, the landing is
// taken as it is.
const maxHoleReplans = 3

// spoils reports whether locking at dest would cover more empty cells than the
// plan expected: the projection it was made on did not come true, and the piece
// is planned again (maxHoleReplans at most). Shared boards only. Caller holds
// mu.
func (g *Game) spoils(dest active) bool {
	if !g.shared() || g.holeReplans >= maxHoleReplans {
		return false
	}
	gr := g.toGridProjected()
	before := gr.holes()
	gr.stamp(dest.cells(), 1)
	if gr.holes()-before <= max(g.planHoles, 0) {
		return false
	}
	g.holeReplans++
	return true
}

// dropClearAt is the hard-drop row of a piece at a, and whether it would LOCK
// there: not on another player's falling piece, on which it only waits. Caller
// holds mu.
func (g *Game) dropClearAt(a active) (dr int, clear bool) {
	dr = g.dropRowShared(a)
	below := pieceCells(a.pt, a.orient, dr+1, a.col)
	return dr, !(g.canPlace(below) && g.sharedBlocked(below))
}

// fallRows is p fallen up to n rows. transient: what stopped it short is
// another player's falling piece, not the stack. Caller holds mu.
func (g *Game) fallRows(p active, n int) (to active, fell int, transient bool) {
	to = p
	for fell < n {
		down := to.at(to.row + 1)
		cs := down.cells()
		if !g.canMove(cs) {
			return to, fell, g.canPlace(cs)
		}
		to = down
		fell++
	}
	return to, fell, false
}

// rowsOwed takes the rows gravity owes by now: those a lost batch did not
// deliver, and one per interval passed. The schedule keeps its phase. Caller
// holds mu.
func (g *Game) rowsOwed(now time.Time) int {
	owed := g.gravityDebt
	g.gravityDebt = 0
	if !now.Before(g.nextGravity) {
		step := g.gravityNow()
		ticks := min(1+int(now.Sub(g.nextGravity)/step), g.height())
		owed += ticks
		g.nextGravity = g.nextGravity.Add(time.Duration(ticks) * step)
	}
	return owed
}

func (g *Game) winCheck() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.goalDecided {
		return g.goalWon
	}
	switch g.mode {
	case modeCooperative:
		// The crew's shared run has no winner. A board scored per seat crowns
		// its top scorers once the game has ended, the topper included.
		return g.individual && g.isEnded() && g.individualWinnerLocked()
	case modeTeams:
		return g.othersDead() && !g.dead
	}
	for _, p := range g.roster {
		if p.PlayerID != g.a.name && !g.eliminated[p.PlayerID] {
			return false
		}
	}
	// Every other board out or, in an open game, gone: a roster down to us
	// alone after others played is the last board standing (guide §5).
	return (!g.aloneLocked() || g.hadRivals) && !g.dead
}

// pauseWhileAlone holds an agent alone in an open game between pieces, its seat
// kept, until anyone joins (agents_pause_alone, guide §5 step 4). False when
// the game or the agent stops.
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

// aloneLocked reports whether nobody but us holds a seat. Caller holds mu.
func (g *Game) aloneLocked() bool {
	return !slices.ContainsFunc(g.roster, func(p playerSummary) bool { return p.PlayerID != g.a.name })
}

// onRoster takes the listing's roster as an open game's seats come and go: it
// moves our spawn point, the deal and the verdict.
func (g *Game) onRoster(players []playerSummary) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.roster = players
	g.hadRivals = g.hadRivals || !g.aloneLocked()
	present := g.presentSlots(players)
	g.spawnC = g.spawnColumn(present)
	if g.redealLocked(present) {
		log.Printf("re-dealt among the seats present: we hold %s", rationNames(g.ration))
	}
}

// scoreOfLocked is a player's score as far as we know it. Caller holds mu.
func (g *Game) scoreOfLocked(id string) int {
	if id == g.a.name {
		return g.score
	}
	if ev, ok := g.results[id]; ok {
		return ev.TotalScore
	}
	return g.senderTotals[id][0]
}

// topScorersLocked names everyone tied at the best score on a board scored per
// seat. Caller holds mu.
func (g *Game) topScorersLocked() map[string]bool {
	winners, best := map[string]bool{}, math.MinInt
	for _, p := range g.roster {
		s := g.scoreOfLocked(p.PlayerID)
		if s > best {
			clear(winners)
			best = s
		}
		if s == best {
			winners[p.PlayerID] = true
		}
	}
	return winners
}

// individualWinnerLocked reports whether we are among the top scorers of a
// board scored per seat. Caller holds mu.
func (g *Game) individualWinnerLocked() bool { return g.topScorersLocked()[g.a.name] }

func (g *Game) topOut(ctx context.Context) bool {
	g.mu.Lock()
	g.dead = true
	if g.mode == modeTeams {
		// A player out is not a team out: our dead piece must not stand in the
		// others' way.
		g.vacateOwnPiece(ctx)
	}
	g.eliminated[g.a.name] = true
	allOut := len(g.eliminated) >= g.playerCount
	score, shared := g.score, g.sharedScore
	g.mu.Unlock()
	g.publishGameOver(ctx)
	switch g.mode {
	case modeCooperative:
		// Any top-out ends the crew's game; the topper finishes and archives it
		// (gameplays §3).
		if g.individual {
			log.Printf("topped out — game over (own score %d)", score)
		} else {
			log.Printf("topped out — cooperative game over (shared score %d)", shared)
		}
		g.transitionFinishedAndArchive(ctx)
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.individual && g.individualWinnerLocked()
	case modeTeams: // we stay for the verdict (gameplays §5)
		log.Printf("topped out — team %s plays on", teamLetter(g.team))
		return g.waitForVerdict(ctx)
	}
	log.Printf("topped out (score %d)", score)
	if allOut { // simultaneous draw: we finish it
		g.transitionFinishedAndArchive(ctx)
	}
	return false
}

// onGameOver folds a player's game_over. Coop: any top-out ends the game.
// Teams: the last enemy team's end ends our play loop, even if our current
// piece never locks.
func (g *Game) onGameOver(ev event) {
	g.foldLineClear(ev) // the ending player's last points, like a line_clear's
	g.mu.Lock()
	g.eliminated[ev.PlayerID] = true
	if ev.PlayerID != g.a.name {
		g.results[ev.PlayerID] = ev
		g.peerEnded = g.mode == modeCooperative
	}
	enemyDead := g.mode == modeTeams && g.othersDead()
	g.mu.Unlock()
	if g.mode == modeCooperative || enemyDead {
		g.markEnded()
	}
}

// finishOnEnd reports whether every seated player is to finish the game (guide
// §3), so that the finish never waits on one client: a goal reached, or a
// peer's top-out on the crew's board.
func (g *Game) finishOnEnd() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.goalDecided || g.peerEnded
}

func (g *Game) publishGameOver(ctx context.Context) {
	// Our cumulative totals ride along: the points of our last locks may never
	// have been announced, and every peer's shared score converges on them.
	ev := event{Kind: "game_over", PlayerID: g.a.name, PlayerIdx: g.idx, Team: g.team,
		Score: g.score, Level: levelOf(g.lines), PieceCount: g.pieceIdx,
		TotalScore: g.score, TotalLines: g.lines}
	b, _ := json.Marshal(ev)
	// Every peer's game over (coop) or elimination count (competitive, teams)
	// runs on this: retried past a connection blip rather than dropped.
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

// leaveRunning leaves a game in progress when the agent is stopping (guide §5
// step 7): it vacates our falling piece, drops our claim, then frees our seat
// (an invite game keeps it). On a context of its own: main cancels run's the
// instant it stops us.
func (g *Game) leaveRunning() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.mu.Lock()
	g.vacateOwnPiece(ctx)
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

// wait sleeps d, returning false if the game or the agent is stopping.
func (g *Game) wait(ctx context.Context, d time.Duration) bool { return g.waitOr(ctx, d, nil) }

// waitOr is wait, cut short when wake closes.
func (g *Game) waitOr(ctx context.Context, d time.Duration, wake <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case <-g.a.stopCh:
		return false
	case <-g.ended:
		return false
	case <-wake:
		return true
	case <-time.After(max(d, time.Millisecond)):
		return true
	}
}

// archiveGrace is how long the game's stream and listing survive the finish,
// for every peer to receive the final events.
const archiveGrace = 5 * time.Second

// archive follows the finish we triggered (guide §5.5–5.6): the CAS on
// finished→archived elects one archiver, which publishes the record and the
// replay and, after the grace, deletes the game's resources.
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
	startedAt, finishedAt := cmp.Or(meta.str("started_at"), meta.str("created_at")), cmp.Or(meta.str("finished_at"), nowRFC())
	record := map[string]any{
		"version": 4, // config.ArchiveRecordVersion: levels 1-based, every player's score their own locks' total, every player's stats tally
		"game_id": g.id, "mode": g.mode, "player_count": meta.int("player_count"),
		"players":      g.playerResults(parseRFC(meta.str("started_at")), parseRFC(finishedAt)),
		"started_at":   startedAt,
		"finished_at":  finishedAt,
		"winning_team": -1,
		"boards":       g.boardPictures(ctx),
	}
	// Without the shared board's extra columns and rows a replay would lay the
	// recorded cells out on the wrong geometry.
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
		record["team_scores"] = slices.Clone(g.teamScores)
		record["team_levels"] = levels
		g.mu.Unlock()
	}
	b, _ := json.Marshal(record)
	// The record goes out FIRST: it is what every lobby's history shows.
	if _, err := g.a.js.Publish(ctx, archiveSubject, b); err != nil {
		log.Printf("archive publish: %v", err)
		// An unlisted game could never be ranked or displaced: no replay, and
		// its stream is left for the startup cleanup pass.
		return
	}
	// The replay (guide §5 step 6): after the record, before the game stream is
	// deleted.
	g.a.maybeArchiveReplay(ctx, b)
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

// parseRFC reads a meta timestamp; zero when absent or malformed.
func parseRFC(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// playerResults is the record's `players`. The time played runs from started
// (none without) to the seat's game_over as the stream stamped it, or to
// finished. Takes mu.
func (g *Game) playerResults(started, finished time.Time) []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]map[string]any, 0, len(g.roster))
	for _, p := range g.roster {
		var score, level, lines, pieces int
		if p.PlayerID == g.a.name {
			score, level, lines, pieces = g.score, levelOf(g.lines), g.lines, g.pieceIdx
		} else if ev, ok := g.results[p.PlayerID]; ok {
			// total_score is the sender's own locks' total; its score is the
			// board's, shared on a crew's or a team's.
			score, level, lines, pieces = ev.TotalScore, ev.Level, ev.TotalLines, ev.PieceCount
		} else if tot, ok := g.senderTotals[p.PlayerID]; ok {
			// Never topped out: the last cumulative totals and piece count of
			// their line_clears.
			score, level, lines, pieces = tot[0], levelOf(tot[1]), tot[1], g.senderPieces[p.PlayerID]
		}
		st := *g.statsFor(p.PlayerID)
		if !started.IsZero() {
			end := finished
			if at := g.outAt[p.PlayerID]; !at.IsZero() {
				end = at
			}
			st.PlayedMs = max(end.Sub(started), 0).Milliseconds()
		}
		r := map[string]any{"player_id": p.PlayerID, "score": score, "piece_count": pieces, "stats": st}
		var won bool
		switch g.mode {
		case modeCooperative:
			// The crew's shared run has no winners; a board scored per seat
			// crowns its top scorers.
			won = g.individual && g.topScorersLocked()[p.PlayerID]
		case modeTeams:
			r["team"] = p.Team
			won = p.Team == g.winningTeam()
		default:
			// In a goal-decided game only the board that reached it wins (guide
			// §5).
			won = !g.eliminated[p.PlayerID]
			if g.goalDecided {
				won = p.PlayerID == g.goalBy
			}
		}
		if level != 0 {
			r["level"] = level
		}
		if lines != 0 {
			r["lines"] = lines
		}
		if won {
			r["winner"] = true
		}
		if p.Agent {
			r["agent"] = true
		}
		out = append(out, r)
	}
	return out
}

// boardPictures fetches the finished boards' visible regions: one a player in
// competitive, one a team, ONE for the crew.
func (g *Game) boardPictures(ctx context.Context) []map[string]any {
	h := g.height()
	snap := func(label string, idx int, playfield string) map[string]any {
		var cells []map[string]any
		for r := headroom; r < h; r++ {
			for c := range g.w {
				raw, err := g.stream.GetLastMsgForSubject(ctx, cell{r, c}.subject(playfield))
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
	pics := []map[string]any{}
	switch g.mode {
	case modeCooperative:
		pics = append(pics, snap("", -1, g.playfield()))
	case modeTeams:
		for t := range g.teams() {
			pics = append(pics, snap("Team "+teamLetter(t), t, g.teamPlayfield(t)))
		}
	default:
		var ids []string
		g.mu.Lock()
		for _, p := range g.roster {
			ids = append(ids, p.PlayerID)
		}
		g.mu.Unlock()
		slices.Sort(ids)
		for i, pid := range ids {
			pics = append(pics, snap(pid, i, g.playerPlayfield(pid)))
		}
	}
	return pics
}
