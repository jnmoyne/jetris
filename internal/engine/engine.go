package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
	"jetris/internal/rng"
)

// Mode represents the engine's operating mode.
type Mode int

const (
	ModePlayer Mode = iota
	ModeSpectator
	ModeGameOver
)

// batchIDHeader is the JetStream atomic-batch header the server stores on
// every message of a batch; tapMsg reads it so the UI can group a move's
// cells as one transaction.
const batchIDHeader = "Nats-Batch-Id"

// batchCommitHeader is the header the server stores on the LAST message of
// an atomic batch: the consumer's mark that a batch has been delivered whole
// (transformOpen).
const batchCommitHeader = "Nats-Batch-Commit"

// Engine manages a single game session.
type Engine struct {
	gameID      string
	playerID    string
	gameMode    config.GameMode
	initialMode Mode // original mode at creation (ModePlayer or ModeSpectator)
	playerIdx   int  // 0 for creator, 1 for joiner; used on shared boards for Cell.PlayerIdx
	playerCount int  // number of players in the game
	nextCount   int  // how many upcoming pieces this game reveals (from meta at Start; 0 = none)
	noGhost     bool // this game hides the hard-drop ghost preview (GameMeta.NoGhost at Start)
	// showHeadroom is whether this game draws the hidden headroom rows above
	// the playfield, behind smoked glass (GameMeta.ShowHeadroom at Start).
	// Presentation only: the engine's own visible region (visibleRowStart)
	// is untouched, and so is everything that reads it.
	showHeadroom bool
	// hold is whether this game has the Guideline hold queue (GameMeta.Hold
	// at Start). The slot is local state — nothing of it is on the wire
	// beyond the swap's own cell batch (the piece that comes out simply
	// appears at the spawn point, like any spawn): heldPiece is the piece
	// in the slot (meaningful while hasHeld), holdUsed that the piece in
	// play already came out of a hold — one hold per piece, the allowance
	// renewed by the next spawn from the queue (spawnPiece). Guarded by e.mu.
	hold      bool
	heldPiece game.PieceType
	hasHeld   bool
	holdUsed  bool
	// spawnGen counts the pieces that entered play — every spawn and every
	// hold swap — so the lock delay can tell a fresh piece from the one it
	// was timing. pieceIdx alone cannot: a swap out of the hold slot puts a
	// new piece in play without advancing the queue.
	spawnGen atomic.Uint64
	// garbageHoles is how many empty cells every garbage row this board
	// raises is punched with (GameMeta.GarbageHoles at Start, clamped; 0 =
	// solid rows that never clear); randomGarbageHoles makes every row of a
	// raise draw its own columns instead of sharing one draw
	// (GameMeta.RandomGarbageHoles). garbageRaiseHoles draws the hole
	// columns of a raise's rows (game.RaiseHoles; tests pin it).
	garbageHoles       int
	randomGarbageHoles bool
	garbageRaiseHoles  func(width, holes, rows int, random bool) [][]int
	// guidelineGarbage makes this player's clears attack by the Guideline
	// table (0/1/2/4 rows for 1/2/3/4 lines — game.AttackRows) instead of
	// one row per line (GameMeta.GuidelineGarbage at Start).
	guidelineGarbage bool
	// bag is the piece randomizer e.seq deals with (GameMeta.Bag at Start,
	// normalized): the standard 7-bag, the double bag, or no bag at all —
	// one rule for every seat, a split-pieces ration included.
	bag      config.Bag
	teamIdx  int // teams mode: which team this player is on (0 = A, 1 = B, …)
	teamSlot int // teams mode: section index within the team board (spawn column offset)
	teamSize int // teams mode: players per team (from meta at Start)
	// teamCount is how many teams the game is played between (GameMeta.Teams
	// at Start — two unless the creator asked for more). Team indices run
	// 0..teamCount-1; every team but our own is an opponent, so the number
	// also sizes the opposing-board consumers, the garbage rotation and the
	// endgame count.
	teamCount int
	// attackRotor picks which opposing team our next attack lands on: with
	// more than two teams a clear cannot go to "the other" team, so targets
	// rotate — consecutive attacks spread evenly over the opponents rather
	// than multiplying the garbage in the game (see nextGarbageTarget).
	// Guarded by e.mu.
	attackRotor int
	// extraCols is the shared board's width setting (GameMeta.ExtraColumns at
	// Start): the columns every seat beyond the first adds to the standard
	// 10, and the step between neighbouring spawn points. Zero — a meta
	// written before the setting existed — reads as a full section per seat
	// (config.ExtraColumnsPerPlayer), the board Jetris always had.
	extraCols int
	// extraRows is the shared board's height setting (GameMeta.ExtraRows at
	// Start): the rows every seat beyond the first adds below the standard
	// twenty visible ones. The headroom — and so the spawn rows and the
	// top-out rule — stays the top config.HeadroomRows rows of every board.
	// Zero (the default, and every meta written before the setting) adds
	// nothing.
	extraRows int
	// teamNames is what the game's teams are called (GameMeta.TeamNames at
	// Start; nil = the letters), for every screen that names a team.
	teamNames []string
	// individual is the single shared playfield's scoring rule
	// (GameMeta.IndividualScoring at Start): every seat scored on its own —
	// the shown score is ours alone, the top score wins at the end.
	individual bool
	// lineGoal is the game's length in lines (GameMeta.LineGoal at Start):
	// the game ends the moment a playfield has cleared this many lines
	// (goal.go); 0 is until top out.
	lineGoal    int
	goalReached bool // the game ended by reaching the goal (goal.go); guarded by e.mu
	// The decided outcome (outcome.go): the winners' IDs, the winning team
	// (-1 otherwise), and whether it has been decided. Guarded by e.mu.
	winners        map[string]bool
	winTeam        int
	outcomeDecided bool
	// roster is who is seated, as the lobby last pushed it (SetRoster); nil
	// until then. Guarded by e.mu.
	roster []Seat
	// peerCells is every other seat's active cell on the own shared board
	// as last delivered, with its idle clock (roster.go); idleVacateAfter
	// is the threshold a piece's cells may go unwritten before this engine
	// vacates them (config.IdlePieceVacateAfter; tests shorten it). Guarded
	// by e.mu.
	peerCells       map[game.CellPos]peerCell
	idleVacateAfter time.Duration
	// A spawn deferred behind another seat's active cells (spawnPending)
	// keeps an account: spawnDeferredSince is when the deferral began,
	// spawnBlock the blocking cells at the sequences they were last written
	// and since when those same cells, unchanged, have blocked. Past
	// spawnBlockedAfter (config.SpawnBlockedVacateAfter; tests shorten it)
	// they are nobody's live piece and the engine vacates them; past
	// spawnHoldRelease (config.SpawnHoldRelease) the moves held behind the
	// player's own drop (awaitSpawn) are let go (deferSpawnLocked). Guarded
	// by e.mu.
	spawnDeferredSince time.Time
	spawnBlock         spawnBlocker
	spawnBlockedAfter  time.Duration
	spawnHoldRelease   time.Duration

	// gameStarted flips true when this engine learns the game is in_progress
	// (at Start, or from the meta consumer). The piece-less watchdog is gated
	// on it: runInput's housekeeping ticker runs from engine start — during
	// the pre-game countdown — and an ungated watchdog would force-spawn
	// pieces and start the game mid-countdown.
	gameStarted atomic.Bool
	// started: Start has run (the engine's goroutines are up and the board
	// is live). Off for an engine that was only constructed — the UI tests'
	// transport-less ones.
	started atomic.Bool
	// watchdogSpawns counts the spawns the piece-less watchdog had to force
	// (retrySpawnIfPending): each one is a piece that came a second or two
	// late. A diagnostic (the browser page's touch badge shows it).
	watchdogSpawns atomic.Int64
	// spawnUnblocks counts the spawn boxes this engine had to clear of
	// another seat's cells nobody moved (deferSpawnLocked): each one a
	// piece that came seconds late, behind a stale piece. A diagnostic too.
	spawnUnblocks atomic.Int64

	// wonGame records the engine's game-over verdict (0 = not over, 1 = won,
	// 2 = lost) as set by transitionToSpectator; in teams an eliminated
	// member's "lost" flips to "won" when their team prevails (last write
	// wins). Exported via GameOutcome for the archiver: a post-game event
	// replay recovers per-player stats but would mis-score near-simultaneous
	// final top-outs — the engine that lived through the game is the
	// authoritative record of who was eliminated.
	wonGame atomic.Int32

	// mode/score/level/totalLines/pieceIdx are read and written from several
	// goroutines (the row/meta/events consumers, runInput, the UI, tests) with
	// no single lock covering every path — transitionToSpectator in particular
	// runs both under and without e.mu — so they are atomic rather than e.mu-
	// guarded. e.mu still guards the structured state (playfield, the maps).
	mode atomic.Int32 // current Mode

	mu        sync.Mutex
	playfield *game.Playfield
	// ackedField is the ACKED replica of the own board: what the stream has
	// committed — written through at every ack, kept by the consumer's echo.
	// On a shared board it is e.playfield itself (the same pointer): the
	// replica is the board the game is played on. A solo engine (solo.go)
	// plays on the local board e.playfield instead and keeps this one apart,
	// a round trip behind it, for the acked display and the resync after a
	// lost batch. soloLost notes a solo batch that did not commit — the
	// link's failure, never a race — until the local board is journaled
	// again (resyncLocal). Both guarded by e.mu.
	ackedField *game.Playfield
	soloLost   bool

	opponentPlayfields map[string]*game.Playfield // keyed by playerID (competitive)
	opponentPlayerID   string                     // single opponent (for 2-player join)

	// seq is this seat's piece sequence (rng.Sequence), read wherever a piece
	// is drawn or previewed — the input loop, the hold, the UI's NEXT well —
	// and swapped whole by a re-deal (redealLocked), so it is an atomic
	// pointer: seqNow reads it.
	seq      atomic.Pointer[rng.Sequence]
	pieceIdx atomic.Uint64
	metaSeq  uint64

	// joinSeq is the stream's last sequence when this engine started — the
	// point it joined the game at. The events consumer replays the whole
	// retained history (that is how the scoreboards converge, foldTotals),
	// and eventReplay is true while it is still behind that point: the
	// events it delivers then are history, not news — their lines are on
	// the board already, so nothing is flashed or named on the award
	// banner for them. The consumer clears it on the first event past the
	// join. An engine that never started (the UI tests' transport-less
	// ones) is never replaying.
	joinSeq     uint64
	eventReplay atomic.Bool

	// The piece split (GameMeta.SplitsPieces, read at Start): the seven
	// types dealt out between the seats sharing this engine's playfield.
	// pieceSets is the deal — one ration per slot of the playfield (a coop
	// seat, a team slot; the same on every team), nil for a slot nobody
	// holds — and e.seq draws only from this seat's. Nil in every game that
	// does not split, where every seat runs the full 7-bag. The deal follows
	// the seed and the slots PRESENT: an open game re-deals whenever the
	// roster changes (SetRoster → redealLocked), among the seats there are.
	// Guarded by e.mu.
	pieceSets     [][]game.PieceType
	splitPieces   bool   // the game deals its pieces out (GameMeta.SplitsPieces)
	seed          uint64 // the game's seed, for the deal and the sequences
	seatsPerBoard int    // slots on this engine's playfield (GameMeta.SeatsPerPlayfield)
	presentSlots  []int  // the slots the last deal was made among (sorted); nil = every slot

	score         atomic.Int64
	totalLines    atomic.Int64
	level         atomic.Int64
	ownScore      atomic.Int64 // cumulative points from this player's OWN locks (clears, drops, T-spins) — the line_clear event's TotalScore
	ownClearLines atomic.Int64 // cumulative lines from OWN clears only — the line_clear event's TotalLines
	// The Guideline scoring's account of this player's play (award.go;
	// guarded by e.mu). spin and softDropCells describe the falling piece:
	// whether its last successful step was a rotation, and by which SRS
	// kick — what makes a T-spin — and how many cells the player
	// soft-dropped it. lockAward is the worth of the lock we published,
	// consumed by handleLockIn. comboRun counts the consecutive locks that
	// cleared lines (0: none running; the Guideline's combo count is one
	// less), and b2bChain says the last clear was a difficult one (a quad
	// or a T-spin clear), so the next difficult clear is Back-to-Back.
	spin          game.SpinState
	softDropCells int
	lockAward     lockAward
	comboRun      int
	b2bChain      bool

	teamScores        [config.MaxTeamCount]atomic.Int64 // teams: per-team score totals, folded from line-clear events on EVERY engine (every team's players and spectators); only the game's first teamCount entries are ever read
	teamLines         [config.MaxTeamCount]atomic.Int64 // teams: per-team cleared-line totals, folded like teamScores; drives the per-team level display
	hadActivePiece    bool                              // guarded by e.mu (plus one pre-goroutine write in Start); written by the own-rows consumer, spawnPiece, and handleTeamTopOut
	spawnPending      bool                              // shared boards: spawn deferred because another player's ACTIVE piece covers the spawn cells; guarded by e.mu; retried on every board change (consumer) and from runInput's housekeeping tick (retrySpawnIfPending). Never set in competitive mode.
	awaitSpawn        bool                              // the player's own hard drop took their piece off the board and the next has not landed on it yet: the moves queued meanwhile are that piece's and wait for it (runInput, noteDropGap); guarded by e.mu; cleared by spawnPiece
	spawning          bool                              // the lock-in is between its lock and its spawn's commit, off the lock (handleLockIn): the piece-less watchdog must not count the gap, let alone spawn into it (retrySpawnIfPending); guarded by e.mu
	lockInFlight      bool                              // the engine's own lock — a hard drop's, the lock delay's — is written through and its lock-in is on its way back on the echo (noteLockSent, cleared by handleLockIn): the watchdog leaves the piece-less board alone meanwhile, up to lockEchoGrace; guarded by e.mu
	lockSentAt        time.Time                         // when lockInFlight was set; guarded by e.mu
	pieceLessTicks    int                               // consecutive housekeeping ticks (a second apart) spent alive with NO active piece and NO pending spawn; guarded by e.mu; at 2 the piece-less watchdog forces a spawn (see retrySpawnIfPending)
	eliminatedPlayers map[string]bool                   // players who have topped out (competitive/teams); guarded by e.mu
	eliminatedTeam    map[string]int                    // teams: eliminated player → team; guarded by e.mu
	teamOutcomeDone   bool                              // teams: win/loss/draw already decided; guarded by e.mu
	visibleRowStart   int                               // first visible row index (varies per game mode/player count)

	// Garbage ledger + txn gate mirrors (competitive/teams; guarded by e.mu).
	// garbageOwed/garbageOwedSeq mirror the own board's garbage register (rows
	// owed, written by attackers); txnApplied/txnSeq mirror its txn register
	// (rows applied, advanced by gated transforms). toppedByShrink is set when
	// a txn echo lists THIS player as topped (or the whole board as full), so
	// the imminent zero-active edge in runConsumer routes to handleTopOut
	// instead of handleLockIn. opponentGarbage caches each opponent/opposing-
	// team board's garbage register (keyed like opponentPlayfields) so the
	// attacker-side CAS-add bump starts from the replica.
	garbageOwed    int
	garbageOwedSeq uint64
	garbageOwedBy  int
	txnApplied     int
	txnSeq         uint64
	// transformOpen is the batch of a crewmate's transform the consumer is
	// in the middle of delivering — its txn register applied, its last
	// message not yet (transformOpenLocked) — and transformOpenAt when it
	// opened. Guarded by e.mu.
	transformOpen   string
	transformOpenAt time.Time
	toppedByShrink  bool
	opponentGarbage map[string]opponentLedger

	// The rising floor of a survival game (GameMeta.SurvivalTier at Start;
	// none in any other game). survivalRaises mirrors the own board's
	// garbage register's count of raises (GarbageRegister.Raises) — what the
	// next raise's row count is drawn from (game.SurvivalRaiseRows); guarded
	// by e.mu. survivalKick wakes runInput's raise clock: the game's start
	// and every register echo re-arm it, so the clock keeps phase with the
	// stream rather than with itself (ledger.go). soloRaises and soloRaised
	// are the solo journal's own count of raises and of rows raised (solo.go;
	// runInput only). startedAt is when the game went in progress, as the
	// meta says (unix nanoseconds; 0 until known), survivalEnd when it ended
	// for this engine: the time survived is the span between them (Survived).
	survival       config.Survival
	survivalRaises int
	survivalKick   chan struct{}
	soloRaises     int
	soloRaised     int
	startedAt      atomic.Int64
	survivalEnd    atomic.Int64

	// eventTotals tracks, per sender, the last cumulative line_clear totals
	// folded from the events stream, so handleGameEvent folds deltas — a
	// full-history replay (mid-game spectator) or a missed intermediate event
	// converges to the same totals. Touched only by the events-consumer
	// goroutine — no lock needed.
	eventTotals map[string]struct{ score, lines, team int } // guarded by e.mu
	// eventStats is every seat's tally of what its locks did (stats.go),
	// folded from the same events beside eventTotals — a lock is tallied
	// when its event moves the sender's totals, so a replayed event counts
	// nothing twice. Guarded by e.mu.
	eventStats map[string]config.PlayerStats

	Updates        chan EngineUpdate
	OnGameFinished func() // called after game transitions to finished (for archiving)
	// OnStreamMsg, when set before Start, receives every message delivered by
	// this engine's game-stream consumers (own/opponent/team cells, events,
	// meta, countdown, roster): the message's JetStream stream timestamp, its
	// subject, its raw payload, and the id of the atomic batch it was committed
	// in ("" for a single-message publish), which lets the UI group a move's
	// cells as one transaction. Drives the UI's "Show NATS messages" panel.
	// It is called from the consumer goroutines and must not block.
	OnStreamMsg func(ts time.Time, subject string, payload []byte, batchID string)

	js       jetstream.JetStream
	ctx      context.Context
	cancelFn context.CancelFunc
	// moveReady (cap 1) wakes runInput when the move queue (bufferedMoves)
	// has something for it.
	moveReady   chan struct{}
	cellUpdated chan struct{}
	// levelChanged (cap 1) tells runInput the level moved (refreshLevel), so
	// the gravity clock takes the new interval at once.
	levelChanged chan struct{}

	// applyGarbage (cap 1) signals runInput to run one garbage-application
	// attempt against the own board (competitive/teams). Signaled by the
	// register echo handlers whenever owed > applied.
	applyGarbage chan struct{}

	// testHookBeforeGatedCommit, when set by a test, runs between a gated
	// transform's projection and its batch publish — the seam deterministic
	// race tests use to interleave a competing write and assert the gate
	// rejects and the recompute converges. Nil in production.
	testHookBeforeGatedCommit func(op string)
	// testHookBeforeCoopClearPublish, when set by a test, runs between the
	// crew board's collapse projection off the live replica and its first
	// publish (publishCoopTransform), off the lock — the seam a race test
	// uses to move a crewmate's piece under the projection and assert the
	// collapse is projected again rather than merged. Nil in production.
	testHookBeforeCoopClearPublish func()
	// testHookBeforeLockPublish, when set by a test, runs between a
	// shared-board lock's landing being decided (and its intent taken) and
	// its publish — the window a crewmate's clear takes the rows under the
	// landing in, or a raise brings the stack up into it.
	testHookBeforeLockPublish func()

	// lockDelay is this engine's lock delay (config.LockDelay; tests shorten
	// it) and lockState times the current piece's lock — see lockdelay.go.
	// Both are runInput's alone (lockDelay is read only after Start).
	lockDelay time.Duration
	lockState lockDelayState

	// The player's move queue, oldest first, UNBOUNDED: dispatch appends,
	// runInput takes from the front one move at a time (takeBufferedMove),
	// and nothing is ever dropped — the UI's MOVE BUFFER strip shows the
	// first eight and a +N marker for the rest. Guarded by bufferedMu.
	bufferedMu    sync.Mutex
	bufferedMoves []MoveType

	// RTT measurement (see rtt.go): time from initiating a batch publish to
	// the consumer delivering the batch's first message back.
	rttMu       sync.Mutex
	rttPending  map[uint64]time.Time // batch first-seq → publish start time
	lastEchoSeq uint64               // highest own-board seq seen by the consumer; guarded by rttMu
	rttNanos    atomic.Int64         // latest measurement, for RTT()

	// The step pipeline (pipeline.go). publishMode is how steps are
	// committed (PublishMode); echoField the echo-only replica of the own
	// board — the consumer's deliveries and nothing else, what EchoSnapshot
	// shows (nil before Start). inflight lists the steps in flight, oldest
	// first; inflightCells counts, per cell, the in-flight writes to it (an
	// async step's expectation on such a cell can only be none); pipeTouched
	// is every cell the episode's steps wrote since the pipeline was last
	// idle — the repair re-projects them all; pipeBroken/pipeRollback mark a
	// lost step and the piece as it stood before it. All guarded by e.mu.
	// pipeChanged (cap 1) wakes settlePipeline when a step resolves,
	// pipeRepair (cap 1) wakes runInput when a broken pipeline has drained.
	publishMode   atomic.Int32
	inflightLimit atomic.Int32 // how many batches may be in flight before the queued moves wait and coalesce (SetInflightLimit)
	echoField     *game.Playfield
	inflight      []*inflightStep
	inflightCells map[game.CellPos]int
	pipeTouched   map[game.CellPos]bool
	pipeBroken    bool
	pipeRollback  game.Piece
	pipeHeld      bool         // runInput is holding the queued moves behind a full pipeline: they go out together (coalescing)
	pieceFrozen   MoveType     // the barrier being committed (MoveHardDrop, MoveHold): the piece is shown where it stands, the queue behind it is the next piece's (IntentPiece); a step value means none
	lastReplayLen int          // how many moves the last repair replayed: a barrier deferred by that repair goes back into the queue behind them
	batchesTaken  atomic.Int64 // batches of player moves taken off the queue so far (BatchesTaken)
	pipeReplay    []MoveType   // the player moves of the steps pipelined behind a lost one, in order: put back at the queue's head by the repair
	pipeChanged   chan struct{}
	pipeRepair    chan struct{}
	// The optimistic mode's sequence prediction (PublishOptimistic):
	// streamSeqSeen is the highest stream sequence any of this engine's
	// consumers has delivered (tapMsg — together they cover the whole game
	// stream, so it is the engine's best knowledge of the stream's end);
	// inflightSeq is, per cell with an in-flight write, the sequence that
	// write is predicted to get; pipePredictedEnd the predicted sequence of
	// the last in-flight batch's last message. The latter two guarded by e.mu.
	streamSeqSeen    atomic.Uint64
	inflightSeq      map[game.CellPos]uint64
	pipePredictedEnd uint64
	// testHookBeforeStepSend runs on runInput after an async step's batch is
	// built and before it is sent (with the batch); testHookBeforeStepResolve
	// runs on the ack goroutine before the outcome is folded in. Seams for
	// the pipeline tests to race a competing write and hold the acks. Nil in
	// production.
	testHookBeforeStepSend    func(updates []natspkg.CellUpdate)
	testHookBeforeStepResolve func()
}

// New creates a new engine instance. Call Start() to begin. teamIdx/teamSlot
// come from lobby.JoinGame's JoinResult and are only meaningful in teams mode
// (spectators and other modes pass 0, 0).
func New(
	js jetstream.JetStream,
	gameID, playerID, opponentPlayerID string,
	gameMode config.GameMode,
	mode Mode,
	playerIdx, teamIdx, teamSlot int,
) *Engine {
	e := &Engine{
		gameID:             gameID,
		playerID:           playerID,
		opponentPlayerID:   opponentPlayerID,
		gameMode:           gameMode,
		initialMode:        mode,
		playerIdx:          playerIdx,
		teamIdx:            teamIdx,
		teamSlot:           teamSlot,
		playfield:          game.NewPlayfield(config.StandardWidth),
		opponentPlayfields: make(map[string]*game.Playfield),
		Updates:            make(chan EngineUpdate, 64),
		js:                 js,
		moveReady:          make(chan struct{}, 1),
		levelChanged:       make(chan struct{}, 1),
		cellUpdated:        make(chan struct{}, 1),
		applyGarbage:       make(chan struct{}, 1),
		survivalKick:       make(chan struct{}, 1),
		eliminatedPlayers:  make(map[string]bool),
		eliminatedTeam:     make(map[string]int),
		opponentGarbage:    make(map[string]opponentLedger),
		garbageRaiseHoles:  game.RaiseHoles,
		eventTotals:        make(map[string]struct{ score, lines, team int }),
		eventStats:         make(map[string]config.PlayerStats),
		winTeam:            -1,
		peerCells:          make(map[game.CellPos]peerCell),
		idleVacateAfter:    config.IdlePieceVacateAfter,
		spawnBlockedAfter:  config.SpawnBlockedVacateAfter,
		spawnHoldRelease:   config.SpawnHoldRelease,
		rttPending:         make(map[uint64]time.Time),
		lockDelay:          config.LockDelay,
		inflightCells:      make(map[game.CellPos]int),
		inflightSeq:        make(map[game.CellPos]uint64),
		pipeTouched:        make(map[game.CellPos]bool),
		pipeChanged:        make(chan struct{}, 1),
		pipeRepair:         make(chan struct{}, 1),
	}
	e.ackedField = e.playfield
	e.level.Store(game.MinLevel) // the level starts at 1 (game.Level): the HUD's stat and the gravity clock read it before any clear
	e.setMode(mode)
	e.inflightLimit.Store(DefaultInflightLimit)
	return e
}

// Start begins all consumer goroutines and (if ModePlayer) the combined
// input+gravity goroutine.
func (e *Engine) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	e.ctx = ctx
	e.cancelFn = cancel
	e.started.Store(true)

	// 1. Fetch meta — and the stream position this engine joins at, which
	// the events consumer replays up to silently (eventReplay).
	meta, metaSeq, joinSeq, err := natspkg.FetchGameMetaAndLastSeq(ctx, e.js, e.gameID)
	if err != nil {
		cancel()
		return err
	}
	e.joinSeq = joinSeq
	e.eventReplay.Store(joinSeq > 0)
	e.playerCount = meta.PlayerCount
	e.teamCount = meta.Teams()
	e.teamSize = meta.TeamSize
	e.extraCols = meta.ExtraColumns
	e.extraRows = meta.ExtraRows
	e.teamNames = append([]string(nil), meta.TeamNames...)
	e.individual = meta.IndividualScoring()
	e.lineGoal = config.NormalizeLineGoal(meta.LineGoal)
	e.nextCount = meta.NextCount
	e.noGhost = meta.NoGhost
	e.showHeadroom = meta.ShowHeadroom
	e.hold = meta.Hold
	e.garbageHoles = min(max(meta.GarbageHoles, 0), config.MaxGarbageHoles)
	e.survival = meta.SurvivalTier()
	if e.survival != config.SurvivalNone {
		// A row the floor raises must be clearable (config.MinSurvivalHoles).
		e.garbageHoles = max(e.garbageHoles, config.MinSurvivalHoles)
	}
	e.randomGarbageHoles = meta.RandomGarbageHoles && e.garbageHoles > 0
	e.guidelineGarbage = meta.GuidelineGarbage
	e.bag = meta.Bag.Normalized()

	// The visible region starts below the headroom on every board, in every mode.
	e.visibleRowStart = config.VisibleRowStart

	// playerIdx was supplied by the caller (lobby.JoinGame return value)
	// at engine construction time; no discovery needed here.

	e.seed = meta.Seed
	switch e.gameMode {
	case config.ModeCooperative, config.ModeTeams:
		// A shared board — the crew's, or one team's — with coop-style RNG:
		// every player gets the full deterministic 7-bag from the shared
		// seed with an independent pieceIdx, so every seat (and both teams)
		// sees the identical, fair piece sequence — unless the game splits
		// the pieces, when the seven types are dealt out between the seats
		// of the playfield (rng.PieceSets, off the same seed, so both teams'
		// slot N hold the same ration) and this seat draws only from its
		// own. A spectator has no seat of its own; it keeps the deal for the
		// HUD and reads slot 0's sequence, which it never spawns from. Either
		// way the game's bag rule says how the set is dealt.
		e.seatsPerBoard = meta.SeatsPerPlayfield()
		e.splitPieces = meta.SplitsPieces()
		e.redealLocked(nil)
		e.pieceIdx.Store(0)
		// Shared playfield, grown per seat by the meta's settings
		e.playfield = game.NewPlayfieldWithHeight(meta.BoardWidth(), meta.BoardHeight())
	default:
		e.seatsPerBoard = 1
		e.redealLocked(nil)
		e.pieceIdx.Store(meta.PieceIdx)
		// Competitive: a private standard board
		e.playfield = game.NewPlayfieldWithHeight(config.StandardWidth, config.StandardHeight)
	}
	e.metaSeq = metaSeq
	// The echo-only replica mirrors the own board's dimensions; the snapshot
	// below seeds it (stream truth), the consumer keeps it (consumer.go).
	e.echoField = game.NewPlayfieldWithHeight(e.playfield.Width, e.playfield.Height)
	// The acked replica is the board itself, unless this engine is the only
	// writer to its game: then the game is played on the local board and the
	// acked replica trails it (solo.go).
	e.ackedField = e.playfield
	if e.solo() {
		e.ackedField = game.NewPlayfieldWithHeight(e.playfield.Width, e.playfield.Height)
	}

	// 2+3. Board state and its consumer. A PLAYER fetches a last-per-subject
	// snapshot and tails the stream from just past it — the snapshot seeds the
	// per-cell CAS expectations and the garbage/txn late-join reconcile. A
	// SPECTATOR skips the snapshot and consumes from the START of the stream
	// (startSeq 0 → DeliverAll): the full retained history replays the game
	// quickly from its first move and then tracks live play. The register
	// mirrors rebuild from the replayed register echoes, and every gameplay
	// side effect in the consumer is gated on ModePlayer, so a replay drives
	// rendering only.
	var startSeq uint64
	if e.initialMode != ModeSpectator {
		// The snapshot: every cell and register of the board — and the last
		// line_clear this player published, which carries the cumulative
		// totals they had when they last played this game (a rejoin).
		ownClears := config.EventKindSubject(e.gameID, string(EventLineClear), e.playerID)
		cells, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, append(e.snapshotSubjects(), ownClears))
		if err != nil {
			cancel()
			return err
		}
		var maxSeq uint64
		for _, c := range cells {
			if c.Subject == ownClears {
				e.restoreOwnTotals(c.Payload)
				continue
			}
			if c.Seq > maxSeq {
				maxSeq = c.Seq
			}
			if c.Row < 0 {
				// A board register: fold it through the same path the live
				// consumer uses. A positive deficit is retained on applyGarbage
				// until runInput starts — the late-join/reconnect reconcile.
				e.captureRegisterSnapshot(ctx, "", false, c.Subject, c.Payload, c.Seq)
				continue
			}
			data, _ := game.UnmarshalCell(c.Payload)
			e.playfield.Apply(c.Row, c.Col, data, c.Seq)
			e.echoField.Apply(c.Row, c.Col, data, c.Seq)
			if e.ackedField != e.playfield {
				e.ackedField.Apply(c.Row, c.Col, data, c.Seq)
			}
			// A peer's cells found on the board start their idle clock now:
			// a piece left behind by a player who is gone is vacated a
			// threshold from here (roster.go).
			e.notePeerCell(game.CellPos{Row: c.Row, Col: c.Col}, data, c.Seq, time.Now())
		}

		// Check if there's already an active piece for this player
		e.hadActivePiece = e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
		startSeq = maxSeq + 1
	}

	// The own-board consumer keeps the acked replica — the board itself on a
	// shared board, the trailing replica of a solo game.
	go e.runConsumer(ctx, e.ackedField, e.cellFilterSubject(), "", startSeq, false)

	// 4. Competitive: set up known opponent and discover others via roster
	if e.gameMode == config.ModeCompetitive {
		if e.opponentPlayerID != "" {
			e.startOpponentConsumer(ctx, e.opponentPlayerID)
		}
		// Always run roster consumer to discover all opponents
		go e.runRosterConsumer(ctx)
	}

	// Teams: one consumer over every OTHER team's shared board (rendered in
	// the opponent sidebar). The roster is fixed before the game starts and
	// elimination events carry the player's team, so no roster consumer is
	// needed. Spectators consume team 0 as their "own" board (teamIdx defaults
	// to 0) and every remaining team here.
	if e.gameMode == config.ModeTeams {
		for t := 0; t < e.teamCount; t++ {
			if t != e.teamIdx {
				e.startTeamBoardConsumer(ctx, t)
			}
		}
	}

	// 6. Start events consumer and meta consumer
	go e.runEventsConsumer(ctx)
	go e.runMetaConsumer(ctx)
	go e.runCountdownConsumer(ctx)

	// Spectators watch every player's CAS-failure flashes (players see only
	// their own, emitted locally; spectators see all, broadcast over core
	// NATS). Players do not subscribe.
	if e.initialMode == ModeSpectator {
		go e.runFlashConsumer(ctx)
	}

	// 7. Start the combined input+gravity goroutine if playing. Gravity and
	// player input share one goroutine so a player's own gravity drop and move
	// never publish to their cell subjects concurrently and lose the per-subject
	// CAS race (in either game mode).
	if meta.Status == config.GameStatusInProgress {
		e.noteGameStarted(meta)
	}
	if e.getMode() == ModePlayer {
		// If game is already in progress and no active piece, spawn immediately
		if e.playfield.ActivePieceForPlayer(e.playerIdx) == nil && meta.Status == config.GameStatusInProgress {
			e.spawnPiece(ctx, false) // Start holds no lock
		}
		go e.runInput(ctx)
	}

	return nil
}

// Stop tears down all goroutines.
func (e *Engine) Stop() {
	if e.cancelFn != nil {
		e.cancelFn()
	}
}

// Playfield returns a race-free deep copy of the current playfield, taken under
// e.mu so callers (UI, tests) can read it while the consumer and publish
// write-through keep mutating the live playfield.
func (e *Engine) Playfield() *game.Playfield {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.playfield.Clone()
}

// Started reports whether Start has run: the engine's goroutines are up and
// its board is live.
func (e *Engine) Started() bool { return e.started.Load() }

// WatchdogSpawns is how many pieces the piece-less watchdog had to force so
// far — pieces that came late (retrySpawnIfPending).
func (e *Engine) WatchdogSpawns() int64 { return e.watchdogSpawns.Load() }

// SpawnUnblocks is how many times this engine's spawn box had to be cleared
// of another seat's cells nobody moved for config.SpawnBlockedVacateAfter
// (deferSpawnLocked) — pieces that came seconds late, behind a stale piece.
func (e *Engine) SpawnUnblocks() int64 { return e.spawnUnblocks.Load() }

// AwaitingSpawn reports the lock-to-spawn gap behind the player's OWN hard
// drop: their piece is off the board because they dropped it, and the next
// one has not landed on it yet — a round trip on the wire. The moves made
// in that gap are the next piece's, and the engine holds them for it in
// order (runInput), so the UI dispatches them at once instead of holding
// them itself (nativeui/autoshift.go shiftEmit, gesture.go). The gap after a
// lock the player did not make is not this: there a move dispatched is a
// no-op, as ever, and the UI decides what to hold and what to refuse.
func (e *Engine) AwaitingSpawn() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.awaitSpawn
}

// lockEchoGrace bounds lockInFlight: an own lock whose lock-in has not come
// back in this long is treated as lost, and the piece-less watchdog is free
// to respawn (retrySpawnIfPending). Far beyond any round trip a game is
// playable over.
const lockEchoGrace = 3 * time.Second

// noteLockSent is called right after the engine's own lock publishes — a
// hard drop's (ownDrop) or the lock delay's. If it took the piece off the
// acked board (it may not have: a coop drop resting on a teammate's falling
// piece keeps it, and so does a lock the wire rejected; and on a journal the
// lock-in has already spawned the next piece by the time the publish
// returns), the lock-in is now on its way back on the echo, the piece-less
// watchdog stands down for it (lockInFlight), and — behind the player's own
// drop — the moves queued meanwhile are the next piece's and wait for it
// (awaitSpawn, runInput).
func (e *Engine) noteLockSent(ownDrop bool) {
	e.mu.Lock()
	if e.playfield.ActivePieceForPlayer(e.playerIdx) == nil {
		e.lockInFlight, e.lockSentAt = true, time.Now()
		if ownDrop {
			e.awaitSpawn = true
		}
	}
	e.mu.Unlock()
}

// HasActivePiece reports whether this player's falling piece is on the board
// right now. It is not between a lock and the next spawn — a NATS round trip
// — when a move dispatched is a no-op; the UI holds gesture moves back in
// that gap (nativeui/gesture.go). Cheaper than Playfield: no clone.
func (e *Engine) HasActivePiece() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
}

// OpponentPlayfields returns race-free deep copies of all opponent playfields
// keyed by playerID.
func (e *Engine) OpponentPlayfields() map[string]*game.Playfield {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]*game.Playfield, len(e.opponentPlayfields))
	for k, v := range e.opponentPlayfields {
		out[k] = v.Clone()
	}
	return out
}

// BoardSnapshot is an immutable, deep-copied view of a playfield plus the render
// dimensions a UI needs. Unlike Playfield(), the rows are clones taken under
// e.mu, so a UI goroutine can read them while the consumer mutates the live
// playfield — no data race.
type BoardSnapshot struct {
	Width        int
	Height       int
	VisibleStart int
	Rows         []game.Row
}

// Snapshot returns a race-free deep copy of the local playfield for rendering.
func (e *Engine) Snapshot() BoardSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return BoardSnapshot{
		Width:        e.playfield.Width,
		Height:       e.playfield.Height,
		VisibleStart: e.visibleRowStart,
		Rows:         game.CloneRows(e.playfield.Rows),
	}
}

// OpponentSnapshots returns race-free deep copies of all opponent playfields,
// keyed by playerID (competitive mode).
func (e *Engine) OpponentSnapshots() map[string]BoardSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]BoardSnapshot, len(e.opponentPlayfields))
	for k, pf := range e.opponentPlayfields {
		out[k] = BoardSnapshot{
			Width:        pf.Width,
			Height:       pf.Height,
			VisibleStart: e.visibleRowStart,
			Rows:         game.CloneRows(pf.Rows),
		}
	}
	return out
}

// TeamBoardKey is the opponentPlayfields/OpponentSnapshots key under which a
// team board consumer files the given team's board (teams mode).
func TeamBoardKey(team int) string { return "team-" + strconv.Itoa(team) }

// TeamFromBoardKey is TeamBoardKey read back: the team index a board key
// names, and false for any other opponent key (a competitive player ID).
func TeamFromBoardKey(key string) (int, bool) {
	rest, ok := strings.CutPrefix(key, "team-")
	if !ok {
		return 0, false
	}
	t, err := strconv.Atoi(rest)
	if err != nil {
		return 0, false
	}
	return t, true
}

// startTeamBoardConsumer creates a playfield and consumer for the given team's
// shared board (teams mode). It is the team-board analog of
// startOpponentConsumer and files the board in opponentPlayfields under
// TeamBoardKey(team) so OpponentSnapshots flows to the UI unchanged.
func (e *Engine) startTeamBoardConsumer(ctx context.Context, team int) {
	key := TeamBoardKey(team)
	e.mu.Lock()
	if _, exists := e.opponentPlayfields[key]; exists {
		e.mu.Unlock()
		return
	}
	pf := game.NewPlayfieldWithHeight(config.TeamBoardWidth(e.teamSize, e.extraCols), config.TeamBoardHeight(e.teamSize, e.extraRows))
	e.opponentPlayfields[key] = pf
	e.mu.Unlock()

	// Spectators consume from the stream start instead of snapshot+tail: the
	// replayed history animates the game so far, then tracks live (see Start).
	var startSeq uint64
	if e.initialMode != ModeSpectator {
		subjects := make([]string, 0, pf.Height*pf.Width+2)
		for r := 0; r < pf.Height; r++ {
			for c := 0; c < pf.Width; c++ {
				subjects = append(subjects, config.TeamCellSubject(e.gameID, team, r, c))
			}
		}
		subjects = append(subjects,
			config.TeamGarbageSubject(e.gameID, team),
			config.TeamTxnSubject(e.gameID, team))
		cells, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, subjects)
		if err != nil {
			log.Printf("fetch team %d board state: %v", team, err)
			return
		}
		var maxSeq uint64
		for _, c := range cells {
			if c.Seq > maxSeq {
				maxSeq = c.Seq
			}
			if c.Row < 0 {
				e.captureRegisterSnapshot(ctx, key, true, c.Subject, c.Payload, c.Seq)
				continue
			}
			data, _ := game.UnmarshalCell(c.Payload)
			e.mu.Lock()
			pf.Apply(c.Row, c.Col, data, c.Seq)
			e.mu.Unlock()
		}
		startSeq = maxSeq + 1
	}

	go e.runConsumer(ctx, pf, config.TeamPlayfieldFilter(e.gameID, team), key, startSeq, true)
}

// startOpponentConsumer creates a playfield and consumer for a single opponent.
func (e *Engine) startOpponentConsumer(ctx context.Context, oppID string) {
	e.mu.Lock()
	if _, exists := e.opponentPlayfields[oppID]; exists {
		e.mu.Unlock()
		return // already tracking this opponent
	}
	pf := game.NewPlayfieldWithHeight(config.StandardWidth, config.StandardHeight)
	e.opponentPlayfields[oppID] = pf
	e.mu.Unlock()

	// Spectators consume from the stream start instead of snapshot+tail: the
	// replayed history animates the game so far, then tracks live (see Start).
	var oppStartSeq uint64
	if e.initialMode != ModeSpectator {
		oppSubjects := make([]string, 0, pf.Height*pf.Width+2)
		for r := 0; r < pf.Height; r++ {
			for c := 0; c < pf.Width; c++ {
				oppSubjects = append(oppSubjects, config.CompetitiveCellSubject(e.gameID, oppID, r, c))
			}
		}
		oppSubjects = append(oppSubjects,
			config.CompetitiveGarbageSubject(e.gameID, oppID),
			config.CompetitiveTxnSubject(e.gameID, oppID))
		oppCells, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, oppSubjects)
		if err != nil {
			log.Printf("fetch opponent %s state: %v", oppID, err)
			return
		}
		var oppMaxSeq uint64
		for _, c := range oppCells {
			if c.Seq > oppMaxSeq {
				oppMaxSeq = c.Seq
			}
			if c.Row < 0 {
				e.captureRegisterSnapshot(ctx, oppID, true, c.Subject, c.Payload, c.Seq)
				continue
			}
			data, _ := game.UnmarshalCell(c.Payload)
			e.mu.Lock()
			pf.Apply(c.Row, c.Col, data, c.Seq)
			e.mu.Unlock()
		}
		oppStartSeq = oppMaxSeq + 1
	}

	go e.runConsumer(ctx, pf, config.CompetitivePlayfieldFilter(e.gameID, oppID), oppID, oppStartSeq, true)
}

func (e *Engine) GameID() string   { return e.gameID }
func (e *Engine) PlayerID() string { return e.playerID }
func (e *Engine) Score() int       { return int(e.score.Load()) }
func (e *Engine) Level() int       { return int(e.level.Load()) }

// PlayerCount reports the game's seat count (GameMeta.PlayerCount, captured
// at Start and immutable after — the game is full before it can begin).
func (e *Engine) PlayerCount() int { return e.playerCount }

// TeamScores returns every team's current score (teams mode), one entry per
// team in index order. The line-clear events subject is consumed by every
// engine, so the totals converge on every team's players, eliminated players,
// and spectators alike.
func (e *Engine) TeamScores() []int {
	ts := make([]int, e.TeamCount())
	for i := range ts {
		ts[i] = int(e.teamScores[i].Load())
	}
	return ts
}

// TeamLevels returns every team's current level (teams mode), derived from the
// per-team cleared-line totals the same way TeamScores converges everywhere.
func (e *Engine) TeamLevels() []int {
	tl := make([]int, e.TeamCount())
	for i := range tl {
		tl[i] = game.Level(int(e.teamLines[i].Load()))
	}
	return tl
}

// OwnLines is how many lines this player's own pieces cleared (the archive's
// per-player line count; on a shared board the crew's total is TotalLines).
func (e *Engine) OwnLines() int { return int(e.ownClearLines.Load()) }

// OwnScore is the points this player's own locks earned — the cumulative
// total their line_clear events announce (the archive's per-player score),
// which on a shared board is their contribution to the score Score() shows
// and on a private one is that score itself.
func (e *Engine) OwnScore() int { return int(e.ownScore.Load()) }

// AchievedLevel returns the level reached by this engine's line total (own

// clears plus folded shared-board clears). Used for the end-of-game archive
// record; unlike Level() it is meaningful in every mode.
func (e *Engine) AchievedLevel() int {
	return game.Level(int(e.totalLines.Load()))
}

// refreshLevel recomputes the level from the line total (this player's own
// in competitive, the board's on a shared board), stores it, and notifies
// the UI and the gravity clock (runInput, through levelChanged) when it
// changed. Called after any fold into totalLines — our own clear or another
// shared-board player's line-clear event — from any goroutine; never blocks.
func (e *Engine) refreshLevel() {
	newLevel := game.Level(int(e.totalLines.Load()))
	if int64(newLevel) != e.level.Load() {
		e.level.Store(int64(newLevel))
		e.emitUpdate(EngineUpdate{Kind: UpdateLevel, Level: newLevel})
		select {
		case e.levelChanged <- struct{}{}:
		default:
		}
	}
}

// emitTeamStats pushes the current per-team score and level totals to the UI.
func (e *Engine) emitTeamStats() {
	e.emitUpdate(EngineUpdate{Kind: UpdateTeamStats, TeamScores: e.TeamScores(), TeamLevels: e.TeamLevels()})
}
func (e *Engine) Mode() Mode                { return e.getMode() }
func (e *Engine) GameMode() config.GameMode { return e.gameMode }

// InitialMode reports the mode the engine was created with. Unlike Mode it is
// never rewritten by transitionToSpectator, so it distinguishes "joined as a
// player" (even one who has since topped out) from "joined as a spectator".
func (e *Engine) InitialMode() Mode { return e.initialMode }

// getMode/setMode read and write the atomic mode field.
func (e *Engine) getMode() Mode  { return Mode(e.mode.Load()) }
func (e *Engine) setMode(m Mode) { e.mode.Store(int32(m)) }

func (e *Engine) MoveLeft()  { e.dispatch(MoveLeft) }
func (e *Engine) MoveRight() { e.dispatch(MoveRight) }
func (e *Engine) MoveDown()  { e.dispatch(MoveDown) }
func (e *Engine) RotateCW()  { e.dispatch(RotateCW) }
func (e *Engine) RotateCCW() { e.dispatch(RotateCCW) }
func (e *Engine) Rotate180() { e.dispatch(Rotate180) }
func (e *Engine) HardDrop()  { e.dispatch(MoveHardDrop) }

// Hold is the Guideline hold: swap the falling piece for the one in the hold
// slot — or, with the slot empty, stash it and play the next piece of the
// queue. A no-op in a game without the hold rule, and after a hold until the
// next piece spawns from the queue (one hold per piece). See attemptHold.
func (e *Engine) Hold() { e.dispatch(MoveHold) }

// dispatch hands a player input to the engine's single input goroutine. Inputs
// are SERIALIZED and BUFFERED: they queue on e.bufferedMoves and runInput
// processes them one at a time, and because each move's publish blocks on its
// batch commit ack (and applies the write-through) before the next move is
// taken, a new move issued while the previous one is still awaiting its commit
// ack waits in the queue — the engine never has two of a player's input
// batches in flight at once. The queue has no depth limit and never drops a
// move: a player who outruns the ack round-trip (a burst of gestures on a
// high-RTT server) sees the queue grow in the MOVE BUFFER strip and every
// move land in order. Safe from any goroutine; never blocks.
func (e *Engine) dispatch(m MoveType) {
	if e.getMode() != ModePlayer {
		return
	}
	e.bufferedMu.Lock()
	e.bufferedMoves = append(e.bufferedMoves, m)
	e.bufferedMu.Unlock()
	e.signalMoves()
	e.emitUpdate(EngineUpdate{Kind: UpdateBufferedMoves})
}

// signalMoves wakes runInput to take the next queued move; a wake-up already
// pending is enough.
func (e *Engine) signalMoves() {
	select {
	case e.moveReady <- struct{}{}:
	default:
	}
}

// takeBufferedMove removes and returns the oldest queued move (ok false when
// the queue is empty) and whether more are queued behind it; called by
// runInput the moment it starts processing a move (its batch publish is
// starting), which is when the move leaves the MOVE BUFFER strip.
func (e *Engine) takeBufferedMove() (m MoveType, ok, more bool) {
	e.bufferedMu.Lock()
	if len(e.bufferedMoves) > 0 {
		m, ok = e.bufferedMoves[0], true
		e.bufferedMoves = e.bufferedMoves[1:]
		if more = len(e.bufferedMoves) > 0; !more {
			e.bufferedMoves = nil // let a drained burst's backing array go
		}
	}
	e.bufferedMu.Unlock()
	if ok {
		e.emitUpdate(EngineUpdate{Kind: UpdateBufferedMoves})
	}
	return m, ok, more
}

// BufferedMoves returns the moves currently queued behind the in-flight
// publish, oldest first.
func (e *Engine) BufferedMoves() []MoveType {
	e.bufferedMu.Lock()
	defer e.bufferedMu.Unlock()
	return append([]MoveType(nil), e.bufferedMoves...)
}

// sharedBoard reports whether this engine's own playfield is shared with other
// players (cooperative's single board, or a team's board in teams mode). Shared
// boards use Cell.PlayerIdx ownership, coop collision (CanPlaceCoop), and
// merge-retry for engine-driven writes — a crew of one included, whose
// merge-retry is the journal (solo.go): the rules are the shared board's,
// the writer is alone.
func (e *Engine) sharedBoard() bool {
	return e.gameMode == config.ModeCooperative || e.gameMode == config.ModeTeams
}

// cellSubject returns the subject for one cell of THIS engine's own playfield,
// using the subject scheme for the engine's game mode: cooperative shares a
// single board with no player token (ownership lives in the payload via
// Cell.PlayerIdx), teams shares a board scoped by team index, competitive
// scopes the board by the player's ID.
func (e *Engine) cellSubject(row, col int) string {
	switch e.gameMode {
	case config.ModeCooperative:
		return config.CoopCellSubject(e.gameID, row, col)
	case config.ModeTeams:
		return config.TeamCellSubject(e.gameID, e.teamIdx, row, col)
	}
	return config.CompetitiveCellSubject(e.gameID, e.playerID, row, col)
}

// cellFilterSubject returns the wildcard filter for this engine's own-board
// consumer. Competitive and teams filter the whole playfield namespace
// (cells + the garbage/txn registers); so does the crew's board when its
// floor rises through registers (survivalRegisters); any other cooperative
// board has no registers and filters cells only.
func (e *Engine) cellFilterSubject() string {
	switch e.gameMode {
	case config.ModeCooperative:
		if e.survivalRegisters() {
			return config.CoopPlayfieldFilter(e.gameID)
		}
		return config.CoopCellSubjectFilter(e.gameID)
	case config.ModeTeams:
		return config.TeamPlayfieldFilter(e.gameID, e.teamIdx)
	}
	return config.CompetitivePlayfieldFilter(e.gameID, e.playerID)
}

// boardRegisterSubjects returns the garbage/txn register subjects for this
// engine's own board (empty on a crew's board without a rising floor — no
// garbage there).
func (e *Engine) boardRegisterSubjects() []string {
	switch e.gameMode {
	case config.ModeCompetitive:
		return []string{
			config.CompetitiveGarbageSubject(e.gameID, e.playerID),
			config.CompetitiveTxnSubject(e.gameID, e.playerID),
		}
	case config.ModeTeams:
		return []string{
			config.TeamGarbageSubject(e.gameID, e.teamIdx),
			config.TeamTxnSubject(e.gameID, e.teamIdx),
		}
	case config.ModeCooperative:
		if e.survivalRegisters() {
			return []string{
				config.CoopGarbageSubject(e.gameID),
				config.CoopTxnSubject(e.gameID),
			}
		}
	}
	return nil
}

// garbageSubject is the own board's garbage (rows-owed) register subject —
// the one a survival game's clock advances (publishSurvivalRaise).
func (e *Engine) garbageSubject() string {
	switch e.gameMode {
	case config.ModeCooperative:
		return config.CoopGarbageSubject(e.gameID)
	case config.ModeTeams:
		return config.TeamGarbageSubject(e.gameID, e.teamIdx)
	}
	return config.CompetitiveGarbageSubject(e.gameID, e.playerID)
}

// survivalRegisters reports whether this engine's board carries the crew's
// garbage and txn registers: a survival game's shared board with company —
// the rising floor is raised through the garbage register and applied
// through the gate, exactly once among the engines sharing the board, and
// the crew's clears and vacates take the gate too (a NoCAS shrink must never
// race a merge-retry write made from a stale snapshot). A crew of one raises
// its floor on the journal instead (solo.go), and a spectator of that game
// reads the journal like any board: the seat count decides, not whether
// this engine is the writer.
func (e *Engine) survivalRegisters() bool {
	return e.survival != config.SurvivalNone && e.gameMode == config.ModeCooperative && e.playerCount > 1
}

// noteGameStarted records that the game is in progress, from a meta that
// says so: the moment it started (the meta's StartedAt, or now for a meta
// without one), kept once — the first word is the truth — and, the first
// time, the rising floor's clock kicked (runInput). Called from Start and
// from every in-progress meta echo.
func (e *Engine) noteGameStarted(meta config.GameMeta) {
	first := e.gameStarted.CompareAndSwap(false, true)
	at := meta.StartedAt
	if at.IsZero() {
		at = time.Now()
	}
	e.startedAt.CompareAndSwap(0, at.UnixNano())
	if first && e.survival != config.SurvivalNone {
		e.kickSurvival()
	}
}

// kickSurvival wakes the rising floor's clock: runInput re-arms the next
// raise from now. Non-blocking, at most one kick pending, and a kick sent
// before runInput starts (the Start snapshot's register) is retained.
func (e *Engine) kickSurvival() {
	select {
	case e.survivalKick <- struct{}{}:
	default:
	}
}

// Survival is the rising floor's tier (config.Survival): none in any game
// but a survival game.
func (e *Engine) Survival() config.Survival { return e.survival }

// SurvivalRaises is how many times the floor has risen so far, as the
// board's register counts them (a crew of one counts its own).
func (e *Engine) SurvivalRaises() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.solo() {
		return e.soloRaises
	}
	return e.survivalRaises
}

// Survived is how long the game has been running: from the moment it went
// in progress until now, or until it ended for this engine — the time
// survived, a survival game's result. Zero before the game starts.
func (e *Engine) Survived() time.Duration {
	start := e.startedAt.Load()
	if start == 0 {
		return 0
	}
	end := e.survivalEnd.Load()
	if end == 0 {
		end = time.Now().UnixNano()
	}
	return max(time.Duration(end-start), 0)
}

// cellSubjects returns the subjects for every cell of this engine's own
// playfield (row-major).
func (e *Engine) cellSubjects() []string {
	subjects := make([]string, 0, e.playfield.Height*e.playfield.Width)
	for r := 0; r < e.playfield.Height; r++ {
		for c := 0; c < e.playfield.Width; c++ {
			subjects = append(subjects, e.cellSubject(r, c))
		}
	}
	return subjects
}

// snapshotSubjects returns every subject of this engine's own board snapshot:
// all cells plus the board registers.
func (e *Engine) snapshotSubjects() []string {
	return append(e.cellSubjects(), e.boardRegisterSubjects()...)
}

// cellCategory ranks a cell's NEW content for publish ordering: active cells
// first, locked/occupied cells second, empty (vacate) cells last. See
// orderedCellKeys for why.
func cellCategory(c game.Cell) int {
	switch {
	case c.Active:
		return 0
	case c.Occupied:
		return 1
	default:
		return 2
	}
}

// orderedCellKeys returns the keys of a cell-projection map in publish/apply
// order: by category of the cell's NEW content (active, then locked, then
// empty), tie-broken by ascending (row, col) for determinism.
//
// The ordered consumer applies a batch's messages one at a time, and lock-in
// fires the instant a player's active-cell count hits zero — so the order
// within a batch matters even though the batch commits atomically. This single
// rule keeps two invariants for every write path:
//
//   - A relocating piece (gravity, lateral move, rotation, hard drop with the
//     piece staying active) never transiently has ZERO active cells: its new
//     active cells are all applied before its old positions are vacated, so no
//     spurious lock-in fires (this covers the single-row horizontal I, which
//     has no overlap between old and new footprints).
//   - A lock (in-place or hard drop) fires lock-in exactly once, at the LAST
//     message that removes the player's final active cell — by which point all
//     locked/landing cells are already applied, so a line completed by the
//     lock is detected at that lock, not one piece later.
//
// The same argument covers a coop line clear (the other player's shifted
// active piece is applied before its old cells are vacated) and a competitive
// shrink (the re-stamped piece first, the rising stack second, vacates last).
func orderedCellKeys(m map[game.CellPos]game.Cell) []game.CellPos {
	keys := make([]game.CellPos, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ci, cj := cellCategory(m[keys[i]]), cellCategory(m[keys[j]])
		if ci != cj {
			return ci < cj
		}
		if keys[i].Row != keys[j].Row {
			return keys[i].Row < keys[j].Row
		}
		return keys[i].Col < keys[j].Col
	})
	return keys
}

// diffCells returns the cells of a row projection that differ from the live
// board — only those are published, so a move costs ~4-8 cell messages (the
// new footprint plus the vacated old positions) instead of whole rows. Call
// with e.mu held (it reads the live cur rows).
func diffCells(cur []game.Row, projected map[int]game.Row) map[game.CellPos]game.Cell {
	out := make(map[game.CellPos]game.Cell)
	for r, row := range projected {
		if r < 0 || r >= len(cur) {
			continue
		}
		for c := range row.Cells {
			if c >= len(cur[r].Cells) {
				break
			}
			if row.Cells[c] != cur[r].Cells[c] {
				out[game.CellPos{Row: r, Col: c}] = row.Cells[c]
			}
		}
	}
	return out
}

// changedCells returns the cells of projected[fromRow:toRow) whose content
// differs from cur. Bulk transforms (clear collapse, garbage application,
// vacate) republish only the cells that actually changed — a low stack
// changes only a handful — and always diff the FULL row range (fromRow 0):
// truncating to the visible range used to discard the headroom rows'
// projection, stranding duplicated or orphaned cells in rows 0-3. Callers
// pass a snapshot or hold e.mu for the live rows.
func changedCells(cur, projected []game.Row, fromRow, toRow int) map[game.CellPos]game.Cell {
	out := make(map[game.CellPos]game.Cell)
	for r := fromRow; r < toRow && r < len(projected) && r < len(cur); r++ {
		for c := range projected[r].Cells {
			if c >= len(cur[r].Cells) {
				break
			}
			if projected[r].Cells[c] != cur[r].Cells[c] {
				out[game.CellPos{Row: r, Col: c}] = projected[r].Cells[c]
			}
		}
	}
	return out
}

func (e *Engine) emitUpdate(u EngineUpdate) {
	select {
	case e.Updates <- u:
	default:
	}
}

// tapMsg forwards one delivered game-stream message to the OnStreamMsg hook.
// Consumers call it before taking e.mu, so the hook never runs under the
// engine lock. The atomic-batch headers survive into the stream, so the
// stored message still carries the Nats-Batch-Id of the batch it committed in
// (empty for a plain single-message publish).
func (e *Engine) tapMsg(msg jetstream.Msg) {
	var ts time.Time
	if md, err := msg.Metadata(); err == nil {
		ts = md.Timestamp
		// Every consumer feeds the engine's knowledge of the stream's end —
		// what the optimistic mode predicts its next sequences from.
		e.noteStreamSeq(md.Sequence.Stream)
	}
	if e.OnStreamMsg == nil {
		return
	}
	var batchID string
	if h := msg.Headers(); h != nil {
		batchID = h.Get(batchIDHeader)
	}
	e.OnStreamMsg(ts, msg.Subject(), msg.Data(), batchID)
}

// emitFullBoardRerender triggers a re-render of EVERY visible row from the
// current (consumer-converged) e.playfield. Used after bulk changes — line
// clears and shrinks — that republish the whole visible range. The UI always
// renders from e.playfield, so the row list is only a "which rows to repaint"
// hint; covering all visible rows in a single update guarantees the board
// reflects the new state even if individual per-row update triggers were
// dropped by the lossy Updates fan-out. visibleRowStart/Height are immutable
// after Start, so this is safe to call without holding e.mu.
func (e *Engine) emitFullBoardRerender() {
	rows := make([]int, 0, e.playfield.Height-e.visibleRowStart)
	for r := e.visibleRowStart; r < e.playfield.Height; r++ {
		rows = append(rows, r)
	}
	e.emitUpdate(EngineUpdate{Kind: UpdateLineClear, ChangedRows: rows})
}

func (e *Engine) transitionToSpectator(won bool) {
	if won {
		e.wonGame.Store(1)
	} else {
		e.wonGame.Store(2)
	}
	e.survivalEnd.CompareAndSwap(0, time.Now().UnixNano()) // the clock stops here (Survived)
	e.setMode(ModeGameOver)
	e.emitUpdate(EngineUpdate{Kind: UpdateGameOver, Won: won})
}

// GameOutcome reports this engine's game-over verdict: over is true once the
// game ended for this player, and won reports the final result (in teams an
// early elimination flips to won when the team prevails). This is the
// authoritative post-game record — the stream's events subject keeps only its
// last message, so eliminations cannot be reconstructed by replay.
func (e *Engine) GameOutcome() (won, over bool) {
	switch e.wonGame.Load() {
	case 1:
		return true, true
	case 2:
		return false, true
	}
	return false, false
}

// spawnPiece publishes a freshly spawned piece. locked reports whether the
// caller already holds e.mu (handleLockIn and the meta consumer spawn under the
// lock; Start spawns with the lock released) so the publish write-through can
// avoid re-locking.
func (e *Engine) spawnPiece(ctx context.Context, locked bool) {
	if !locked {
		e.mu.Lock()
	}
	if e.eliminatedPlayers[e.playerID] {
		// Out: nothing spawns for us again, whichever path asks (the
		// lock-in edge, a deferred spawn's retry, the watchdog) in the
		// moment between the elimination and the engine turning spectator.
		if !locked {
			e.mu.Unlock()
		}
		return
	}
	p := e.spawnPositionLocked(e.seqNow().Piece(e.pieceIdx.Load()))

	// Check placement (shared boards check against other players' active pieces too)
	var canPlace bool
	if e.sharedBoard() {
		canPlace = game.CanPlaceCoop(p, e.playfield, e.playerIdx)
		if !canPlace && game.CanPlace(p, e.playfield) {
			// The spawn cells are covered ONLY by another player's ACTIVE
			// (falling) piece — the same transient obstacle gravity waits out
			// in attemptMoveCoop rather than locking. Topping out here would
			// spuriously eliminate the player (in teams permanently; in coop
			// it would end the game for everyone) just because a teammate's
			// piece happened to cross the spawn area. Defer instead:
			// the consumer retries on every board change, and runInput's
			// housekeeping tick via retrySpawnIfPending, until the blocker
			// falls clear (spawn succeeds), locks into the spawn cells (a
			// genuine top-out on the next attempt), or turns out to be
			// nobody's live piece and is vacated (deferSpawnLocked).
			if e.deferSpawnLocked(ctx, p) {
				if !locked {
					e.mu.Unlock()
				}
				return
			}
			canPlace = true // the stale blockers are gone: the spawn goes on
		}
	} else {
		canPlace = game.CanPlace(p, e.playfield)
	}
	if !canPlace {
		// e.mu is held here in both cases (acquired above when !locked).
		e.endSpawnDeferralLocked()
		e.handleTopOut(ctx, true)
		if !locked {
			e.mu.Unlock()
		}
		return
	}
	e.endSpawnDeferralLocked()
	// A piece from the queue renews the hold allowance (one hold per piece)
	// and is a fresh piece for the lock delay.
	e.holdUsed = false
	e.spawnGen.Add(1)
	e.resetPieceScoring()

	// Here we compute the projection, diff it to cells, and publish; the
	// publish write-through (applyPublishedCells) advances e.playfield on
	// commit, and the consumer sets hadActivePiece via the lock-in detector
	// when the echo arrives.
	affected := make([]int, 0, 4)
	seen := make(map[int]bool, 4)
	for _, c := range p.Cells() {
		if !seen[c[0]] {
			seen[c[0]] = true
			affected = append(affected, c[0])
		}
	}
	affected = e.sweepRowsLocked(e.playfield, affected) // a cell of ours left behind goes with the spawn, vacated
	rows := e.playfield.ProjectMove(affected, &p, e.playerIdx)
	cells := diffCells(e.playfield.Rows, rows)
	seqs := e.decidedSeqsLocked(cells)
	// Cells to flash if this spawn is ultimately dropped by CAS.
	flashCells := p.Cells()
	if !locked {
		e.mu.Unlock()
	}
	if e.sharedBoard() {
		// On a shared board (coop, teams) all players write the same shared
		// cell subjects, so two near-simultaneous spawns (e.g. when meta
		// transitions to in_progress) race for the headroom cells. Spawning
		// MUST succeed — the loser must not be left without a piece — so we
		// merge-retry on CAS failure: refetch the latest cells from the
		// stream, keep ours where allowed, retry. This is the only
		// CAS path in the engine that retries; player moves never do.
		if !e.publishProjectedCellsWithMergeRetry(ctx, cells, seqs, flashCells, locked) {
			// The spawn did not land: under another player's piece by the
			// time it reached the stream, or lost to the wire. Deferred,
			// like a spawn blocked on the replica — the consumer's next
			// board change and the housekeeping tick try again
			// (retrySpawnIfPending) — and NOT marked as on the board: an
			// optimistic hadActivePiece here made the next echo fire a
			// lock-in for a piece that never was, and skip it.
			if !locked {
				e.mu.Lock()
			}
			if !e.spawnPending {
				log.Printf("engine %s: spawn deferred (its publish did not land)", e.playerID)
				e.spawnPending, e.spawnDeferredSince = true, time.Now()
			}
			if !locked {
				e.mu.Unlock()
			}
			return
		}
	} else {
		// Competitive: each player writes their own subjects, so a race is
		// extremely unlikely, but if CAS ever does reject the spawn we flash too.
		e.publishProjectedCells(ctx, cells, seqs, flashCells, locked)
	}

	// Mark the piece as seen for the consumer's lock-in edge detector, AFTER
	// the publish so the write-through has already stamped the active cells
	// (setting it before would let a concurrently-processed echo observe "had
	// a piece, none on board" and fire a spurious lock-in). Without this,
	// spawns that don't go through handleLockIn (Start, the meta consumer's
	// game-start spawn, a deferred-spawn retry) leave hadActivePiece false —
	// and a player who hard-drops that piece before its spawn echo is
	// processed misses the lock-in edge forever and sits piece-less. If the
	// spawn publish was ultimately dropped, this optimistic set makes the
	// next echo fire a lock-in and respawn: a skipped piece instead of a
	// permanent stall.
	if !locked {
		e.mu.Lock()
	}
	e.hadActivePiece = true
	// The next piece is on the board: the moves held for it behind the
	// player's own drop (awaitSpawn) go out now — the rows of gravity still
	// queued were the last piece's and must not fall on this one.
	e.awaitSpawn = false
	if !locked {
		e.mu.Unlock()
	}
	e.dropQueuedGravity()
	e.signalMoves()
}

// spawnBlocker is the account of a deferred spawn's blockers: the other
// seats' active cells under the spawn cells, at the stream sequences they
// were last written, and since when those same cells at those same
// sequences have been there.
type spawnBlocker struct {
	cells map[game.CellPos]uint64
	since time.Time
}

// deferSpawnLocked keeps a spawn deferred behind another player's active
// cells (spawnPending) and reports whether it still is. Two clocks run on
// the deferral. The blockers': the same cells at the same sequences — not
// rewritten since — for spawnBlockedAfter are nobody's live piece (a
// falling piece is rewritten every row it falls, one resting on the stack
// locks a lock delay after its last shift, every shift a rewrite) but cells
// left behind — a crashed crewmate's, a copy of a piece an older client's
// stale collapse stranded — and they are vacated, at those sequences (a
// cell rewritten meanwhile fails the batch, and the next retry looks
// again), so the seat can play on; false then, and the caller spawns. The
// hold's: the moves queued behind the player's own hard drop wait for the
// next piece (awaitSpawn) for one round trip, which a spawn deferred past
// spawnHoldRelease is not: the hold ends, the moves are let go with a flash
// on the spawn cells, and the queue stops growing at a board with no piece
// on it. e.mu held; the vacate's round trip runs under it, like the spawn
// publish the consumer makes under it.
func (e *Engine) deferSpawnLocked(ctx context.Context, p game.Piece) bool {
	now := time.Now()
	if !e.spawnPending {
		log.Printf("engine %s: spawn deferred (cells covered by another player's active piece)", e.playerID)
		e.spawnPending, e.spawnDeferredSince = true, now
	}
	blockers := foreignActiveUnder(p, e.playfield, e.playerIdx)
	if !sameBlockers(e.spawnBlock.cells, blockers) {
		e.spawnBlock = spawnBlocker{cells: blockers, since: now}
	} else if held := now.Sub(e.spawnBlock.since); held >= e.spawnBlockedAfter && len(blockers) > 0 {
		vac := e.stalePieceCellsLocked(blockers)
		log.Printf("engine %s: spawn box held %s by %d cell(s) nobody has moved: vacating their piece, %d cell(s)", e.playerID, held.Round(time.Millisecond), len(blockers), len(vac))
		e.spawnUnblocks.Add(1)
		e.spawnBlock = spawnBlocker{} // whatever blocks next starts a fresh account
		if e.vacateCells(ctx, vac, true) && game.CanPlaceCoop(p, e.playfield, e.playerIdx) {
			return false
		}
	}
	if e.awaitSpawn && now.Sub(e.spawnDeferredSince) >= e.spawnHoldRelease {
		e.awaitSpawn = false
		if n := e.dropQueuedPlayerMoves(); n > 0 {
			log.Printf("engine %s: spawn deferred for %s: %d held move(s) let go", e.playerID, now.Sub(e.spawnDeferredSince).Round(time.Millisecond), n)
			e.emitCASFlash(p.Cells(), nil)
		}
	}
	return true
}

// endSpawnDeferralLocked closes a deferred spawn's account: the piece is on
// the board, or the seat topped out. e.mu held.
func (e *Engine) endSpawnDeferralLocked() {
	e.spawnPending = false
	e.spawnDeferredSince = time.Time{}
	e.spawnBlock = spawnBlocker{}
}

// stalePieceCellsLocked returns, for cells that block the spawn box, every
// cell on the board of the pieces they belong to — seat and anchor — so a
// piece nobody moves is vacated whole, not only where it covers the box.
// e.mu held.
func (e *Engine) stalePieceCellsLocked(blockers map[game.CellPos]uint64) map[game.CellPos]game.Cell {
	pieces := make(map[game.Cell]bool, len(blockers))
	for pos := range blockers {
		pieces[pieceKey(e.playfield.Rows[pos.Row].Cells[pos.Col])] = true
	}
	out := make(map[game.CellPos]game.Cell, 4*len(pieces))
	for r, row := range e.playfield.Rows {
		for col, c := range row.Cells {
			if c.Active && c.PlayerIdx != e.playerIdx && pieces[pieceKey(c)] {
				out[game.CellPos{Row: r, Col: col}] = game.Cell{}
			}
		}
	}
	return out
}

// pieceKey is the piece an active cell claims to be part of: its seat, type,
// orientation and anchor — what groups a seat's cells into pieces.
func pieceKey(c game.Cell) game.Cell {
	return game.Cell{Active: true, PieceType: c.PieceType, Orientation: c.Orientation, AnchorRow: c.AnchorRow, AnchorCol: c.AnchorCol, PlayerIdx: c.PlayerIdx}
}

// foreignActiveUnder returns the cells of p that other seats' active cells
// cover on pf, each at the stream sequence it was last written.
func foreignActiveUnder(p game.Piece, pf *game.Playfield, own int) map[game.CellPos]uint64 {
	out := make(map[game.CellPos]uint64, 4)
	for _, c := range p.Cells() {
		r, col := c[0], c[1]
		if r < 0 || r >= pf.Height || col < 0 || col >= pf.Width {
			continue
		}
		if cell := pf.Rows[r].Cells[col]; cell.Active && cell.PlayerIdx != own {
			out[game.CellPos{Row: r, Col: col}] = pf.CellLastSeq(r, col)
		}
	}
	return out
}

// sameBlockers reports whether two blocker accounts name the same cells at
// the same sequences.
func sameBlockers(a, b map[game.CellPos]uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// spawnPositionLocked is where a piece of type pt enters play on this
// engine's board: the standard spawn (game.SpawnPiece) offset, on a shared
// board, to the player's own spawn point among the seats PRESENT — coop
// seats by playerIdx, a team's by the slot within the team, the seats one
// extra-columns step apart (the same step the board's width is built from)
// and the group centred on the board (config.SharedSpawnOffsetAmong). An
// open game's roster changes at any time (SetRoster), so the point is read
// off the roster at every spawn: the piece in play stays where it is, the
// next one comes in where the company of the moment puts it — a player
// left alone spawns in the middle of the board, not at its left edge. No
// roster pushed (an invite game's engines, tests) is every seat: the
// layout the board was built for. Shared by the queue spawn and the hold.
// e.mu held.
func (e *Engine) spawnPositionLocked(pt game.PieceType) game.Piece {
	p := game.SpawnPiece(pt, config.StandardWidth)
	if e.sharedBoard() {
		p.Col += config.SharedSpawnOffsetAmong(e.seatSlot(), e.presentSlotsLocked(), e.seatsPerBoard, e.extraCols)
	}
	return p
}

// attemptHold is the Guideline hold (MoveHold, on runInput's goroutine like
// every move). The falling piece goes into the hold slot and the piece that
// comes out enters play at the spawn point in its spawn orientation: the
// slot's piece, or — the slot being empty — the next piece of the queue,
// which then advances (pieceIdx++, exactly as a lock-in would; the NEXT
// preview moves on with it). One hold per piece: the swapped-in piece
// cannot be held again until a piece spawns from the queue (holdUsed).
//
// On the wire the swap is an ordinary CAS move batch — the outgoing cells
// vacated, the incoming piece's cells placed, orderedCellKeys writing the new
// active cells first so the lock-in edge detector never sees the player's
// active-cell count hit zero — and, like every player move, it is simply
// dropped and flashed if it loses its CAS race; the slot changes only once
// the batch commits. A hold whose incoming piece cannot be placed — locked
// cells in the spawn rows (the stack has reached the top: the Guideline's
// block-out, left to the next spawn to call) or, on a shared board, another
// player's piece crossing the spawn cells (a transient obstacle: the player
// just tries again) — is a no-op.
func (e *Engine) attemptHold(ctx context.Context) error {
	// A barrier: the swap vacates the piece where it has been acked to be,
	// after every pipelined step landed — and after a repair's replay, to
	// which it yields (pipeline.go).
	if e.settleBarrier(ctx, MoveHold) {
		return nil
	}
	e.mu.Lock()
	if !e.hold || e.holdUsed || e.seqNow() == nil {
		e.mu.Unlock()
		return nil
	}
	p := e.playfield.ActivePieceForPlayer(e.playerIdx)
	if p == nil {
		e.mu.Unlock()
		return nil
	}
	fromQueue := !e.hasHeld
	incoming := e.heldPiece
	if fromQueue {
		incoming = e.seqNow().Piece(e.pieceIdx.Load() + 1)
	}
	np := e.spawnPositionLocked(incoming)
	var canPlace bool
	if e.sharedBoard() {
		canPlace = game.CanPlaceCoop(np, e.playfield, e.playerIdx)
	} else {
		canPlace = game.CanPlace(np, e.playfield)
	}
	if !canPlace {
		e.mu.Unlock()
		return nil
	}
	affected := e.sweepRowsLocked(e.playfield, affectedRowsUnion(p, &np))
	rows := e.playfield.ProjectMove(affected, &np, e.playerIdx)
	cells := diffCells(e.playfield.Rows, rows)
	seqs := e.decidedSeqsLocked(cells)
	flashCells := p.Cells()
	outgoing := p.Type
	e.mu.Unlock()

	if !e.publishProjectedCells(ctx, cells, seqs, flashCells, false) {
		return nil // lost its CAS race: dropped and flashed, the slot untouched
	}

	e.mu.Lock()
	e.heldPiece, e.hasHeld, e.holdUsed = outgoing, true, true
	e.spawnGen.Add(1)
	e.resetPieceScoring()
	e.mu.Unlock()
	e.dropQueuedGravity() // the rows queued were the swapped-out piece's
	if fromQueue {
		e.pieceIdx.Add(1)
		go e.publishPieceIdxUpdate(e.pieceIdx.Load())
	}
	e.emitUpdate(EngineUpdate{Kind: UpdateHold})
	return nil
}

// retrySpawnIfPending re-attempts a spawn that was deferred because another
// player's active piece covered the spawn cells (spawnPending), and doubles
// as the piece-less WATCHDOG. Called from runInput's housekeeping tick (a
// second apart) — the engine's single gameplay-write goroutine — so it never
// races the player's own input publishes; the consumer retries the deferred
// spawn on every board change besides, so this is the backstop.
//
// The watchdog covers the stalls the consumer's lock-in edge detector cannot:
// that edge only fires when a message arrives on the board's consumer, so a
// player whose spawn publish was dropped wholesale (merge-retry exhausted
// under contention), or whose edge was missed, stays piece-less FOREVER once
// the board goes silent (e.g. the last teammate was eliminated and nobody
// writes the shared board anymore). Two consecutive piece-less housekeeping
// ticks (1–2 s) is far beyond the normal lock→echo→respawn window, and the
// ActivePieceForPlayer guard under e.mu keeps the forced spawn idempotent.
// The watchdog does not advance pieceIdx — it respawns the piece that never
// materialized.
func (e *Engine) retrySpawnIfPending(ctx context.Context) {
	if !e.gameStarted.Load() {
		return // pre-game (countdown): nothing may spawn yet
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.getMode() != ModePlayer {
		return
	}
	if e.playfield.ActivePieceForPlayer(e.playerIdx) != nil {
		e.endSpawnDeferralLocked() // another path already spawned meanwhile
		e.pieceLessTicks = 0
		return
	}
	if e.spawning || (e.lockInFlight && time.Since(e.lockSentAt) < lockEchoGrace) {
		// Not a stall: the engine's own lock is on its way back on the
		// echo (the tick fired during its publish and runs the instant
		// the ack wrote it through, before the consumer has seen a thing),
		// or the lock-in is spawning the next piece right now, its publish
		// round-tripping off the lock (handleLockIn). A forced spawn here
		// would be a second piece — and the real lock-in, finding a piece
		// on the board, would never fire.
		e.pieceLessTicks = 0
		return
	}
	if e.spawnPending {
		e.pieceLessTicks = 0
		e.spawnPiece(ctx, true)
		return
	}
	e.pieceLessTicks++
	if e.pieceLessTicks >= 2 {
		e.pieceLessTicks = 0
		log.Printf("engine %s: piece-less watchdog forcing a spawn", e.playerID)
		e.watchdogSpawns.Add(1)
		e.spawnPiece(ctx, true)
	}
}

func (e *Engine) PlayerIdx() int { return e.playerIdx }
func (e *Engine) TeamIdx() int   { return e.teamIdx }
func (e *Engine) TeamSlot() int  { return e.teamSlot }
func (e *Engine) TeamSize() int  { return e.teamSize }

// TeamCount is how many teams this game is played between (teams mode; 0 in
// every other mode). Captured from the meta at Start and immutable after.
func (e *Engine) TeamCount() int {
	if e.gameMode != config.ModeTeams {
		return 0
	}
	return config.NormalizeTeamCount(e.teamCount)
}

func (e *Engine) ExtraColumns() int { return e.extraCols }
func (e *Engine) ExtraRows() int    { return e.extraRows }
func (e *Engine) LineGoal() int     { return e.lineGoal }

// TeamNames is what the game's teams are called, by index (nil = the
// letters); TeamName one of them (config.TeamName).
func (e *Engine) TeamNames() []string   { return e.teamNames }
func (e *Engine) TeamName(t int) string { return config.TeamName(e.teamNames, t) }
func (e *Engine) VisibleRowStart() int  { return e.visibleRowStart }
func (e *Engine) PlayfieldHeight() int  { return e.playfield.Height }
func (e *Engine) IsEliminated(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.eliminatedPlayers[id]
}

// PlayerScores reports every player's cumulative line-clear score as this
// engine folded it from their line_clear events (the sender's own-clear
// total, which in competitive IS the player's score — the number the archive
// record carries). A spectator's screen ranks a just-decided game by these
// before the archive record arrives.
func (e *Engine) PlayerScores() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]int, len(e.eventTotals))
	for id, t := range e.eventTotals {
		out[id] = t.score
	}
	return out
}

func (e *Engine) PieceIdx() uint64 { return e.pieceIdx.Load() }

// SplitPieces reports whether this game deals its piece types out between
// the seats of a playfield (GameMeta.SplitsPieces): each seat draws only from
// its own ration, the seven types between them (rng.PieceSets).
func (e *Engine) SplitPieces() bool { return e.splitPieces }

// PieceSetForSlot returns the ration the given slot of this engine's
// playfield holds — a coop seat's, a team slot's: the piece types that
// seat's sequence draws from, in piece order. Nil in a game that does not
// split the pieces (every seat draws the whole bag there), and for a slot
// nobody holds in the current deal, so the HUD can ask for any seat's ration
// and show what comes back.
func (e *Engine) PieceSetForSlot(slot int) []game.PieceType {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pieceSetForSlotLocked(slot)
}

func (e *Engine) pieceSetForSlotLocked(slot int) []game.PieceType {
	if slot < 0 || slot >= len(e.pieceSets) {
		return nil
	}
	return e.pieceSets[slot]
}

// PieceSet returns this seat's own ration (PieceSetForSlot at the seat's slot
// of its playfield: the seat itself on the crew's board, the team slot on a
// team's).
func (e *Engine) PieceSet() []game.PieceType { return e.PieceSetForSlot(e.seatSlot()) }

// seatSlot is this seat's slot on its playfield: the seat index on the
// crew's shared board, the slot within the team on a team's.
func (e *Engine) seatSlot() int {
	if e.gameMode == config.ModeTeams {
		return e.teamSlot
	}
	return e.playerIdx
}

// seqNow is this seat's current piece sequence.
func (e *Engine) seqNow() *rng.Sequence { return e.seq.Load() }

// NextCount reports how many upcoming pieces this game reveals
// (GameMeta.NextCount, fixed at game creation; 0 = no preview).
func (e *Engine) NextCount() int { return e.nextCount }

// HoldEnabled reports whether this game has the Guideline hold queue
// (GameMeta.Hold — a creation-time rule shared by every seat).
func (e *Engine) HoldEnabled() bool { return e.hold }

// HeldPiece returns the piece in this player's hold slot, and whether the
// slot holds one at all (it is empty until the first hold of the game).
func (e *Engine) HeldPiece() (game.PieceType, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.heldPiece, e.hasHeld
}

// HoldUsed reports whether the piece in play already came out of a hold —
// the slot is locked until the next piece spawns from the queue (the UI dims
// the HOLD box while it is).
func (e *Engine) HoldUsed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.holdUsed
}

// ShowGhost reports whether this game renders the hard-drop ghost preview
// (GameMeta.NoGhost inverted — a creation-time rule shared by every player,
// like the piece preview).
func (e *Engine) ShowGhost() bool { return !e.noGhost }

// ShowHeadroom reports whether this game draws the hidden headroom rows
// above the playfield — behind smoked glass — on every board
// (GameMeta.ShowHeadroom, a creation-time setting shared by every seat and
// spectator; off by default, the Guideline way). Presentation only: the
// visible region the engine plays by (VisibleRowStart) is the same either
// way.
func (e *Engine) ShowHeadroom() bool { return e.showHeadroom }

// GarbageHoles reports how many holes every garbage row this game raises is
// punched with (GameMeta.GarbageHoles, fixed at creation; 0 = solid rows
// that never clear).
func (e *Engine) GarbageHoles() int { return e.garbageHoles }

// RandomGarbageHoles reports whether every garbage row of a raise draws its
// own hole columns (GameMeta.RandomGarbageHoles; false = the rows of one
// raise share a draw and their holes line up).
func (e *Engine) RandomGarbageHoles() bool { return e.randomGarbageHoles }

// GuidelineGarbage reports whether this game's clears attack by the
// Guideline table — a single sends nothing, a double 1 row, a triple 2, a
// quad 4 (GameMeta.GuidelineGarbage; false = one row per cleared line).
func (e *Engine) GuidelineGarbage() bool { return e.guidelineGarbage }

// Bag reports the piece randomizer this game's sequences are dealt with
// (GameMeta.Bag, normalized): the standard 7-bag, the double bag, or no bag.
func (e *Engine) Bag() config.Bag { return e.bag }

// NextPieces returns the upcoming piece types this game reveals, in play
// order: element 0 is the piece that will spawn after the current one. The
// slice is empty when the game was created with no preview. The sequence is
// seekable (rng.Sequence.Piece), so this is a pure read with no queue state.
func (e *Engine) NextPieces() []game.PieceType {
	seq := e.seqNow()
	if e.nextCount <= 0 || seq == nil {
		return nil
	}
	idx := e.pieceIdx.Load()
	out := make([]game.PieceType, e.nextCount)
	for i := range out {
		out[i] = seq.Piece(idx + 1 + uint64(i))
	}
	return out
}

// handleTopOut handles this player topping out. locked reports whether the
// caller already holds e.mu (spawnPiece always does at its top-out branch;
// applyOpponentShrink calls with the lock released).
func (e *Engine) handleTopOut(ctx context.Context, locked bool) {
	if e.gameMode == config.ModeTeams {
		e.handleTeamTopOut(ctx, locked)
		return
	}

	// Publish game over event with score, achieved level and piece count. The
	// per-player subject means a player's one game_over can never be trimmed
	// by other events — verdict ordering survives any consumer lag. It
	// carries our cumulative own totals too, like a line_clear: the points
	// of our last locks may not have been announced yet (drop points are
	// only carried by the next event), and a shared score converges on them.
	ev := GameEvent{Kind: EventGameOver, PlayerID: e.playerID, Score: int(e.score.Load()), Level: e.AchievedLevel(), PieceCount: e.pieceIdx.Load(),
		TotalScore: int(e.ownScore.Load()), TotalLines: int(e.ownClearLines.Load())}
	data, _ := json.Marshal(ev)

	switch {
	case e.individual:
		// A shared board scored per seat: our top-out ends the game, but
		// the verdict — who scored most — is decided from the ordered event
		// stream when our own game_over echoes back (handleGameEvent), the
		// same way every other engine decides it. Until then, play stops.
		e.setMode(ModeGameOver)
	case e.gameMode == config.ModeCooperative && e.lineGoal > 0:
		// The crew set out to clear the goal and fell short: a loss, with
		// nobody a winner — decided here, as every peer decides it from
		// our game_over (handleGameEvent). Under the lock we were handed
		// when the spawn found its cells taken: the decision must not
		// take e.mu a second time.
		e.decideOutcome(map[string]bool{}, -1, locked)
	default:
		e.transitionToSpectator(false) // we topped out → we lost
	}

	// The announcement is what the rest of the game runs on — every peer's
	// game over in cooperative, the elimination count in competitive — so
	// it is retried past a connection blip rather than dropped (a lost
	// game_over left an open co-op game running for hours after its crew's
	// top-out). Cooperative: the topper then moves the meta to finished;
	// every peer does the same on consuming the game_over, so the finish
	// never depends on this one client staying connected. Competitive: the
	// finish is the last player standing's (handleGameEvent).
	go func() {
		e.publishWithRetry(ctx, config.EventKindSubject(e.gameID, string(EventGameOver), e.playerID), data)
		if e.gameMode == config.ModeCooperative {
			e.transitionGameToFinished(ctx)
		}
	}()
}

// publishWithRetry publishes one message to the game stream, retrying with a
// growing pause (a quarter second doubling to five) for up to a minute or
// until the engine stops; reports whether it landed. For the announcements
// nothing else can stand in for: a player's game_over.
func (e *Engine) publishWithRetry(ctx context.Context, subject string, data []byte) bool {
	deadline := time.Now().Add(publishRetryFor)
	pause := 250 * time.Millisecond
	for attempt := 1; ; attempt++ {
		if _, err := e.js.Publish(ctx, subject, data); err == nil {
			return true
		} else if time.Now().After(deadline) {
			log.Printf("engine %s: publish %s: giving up after %d attempts: %v", e.playerID, subject, attempt, err)
			return false
		} else {
			log.Printf("engine %s: publish %s: attempt %d failed, retrying: %v", e.playerID, subject, attempt, err)
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return false
		}
		pause = min(pause*2, 5*time.Second)
	}
}

// publishRetryFor bounds publishWithRetry: a minute of retries outlasts a
// reconnect, and a player gone for longer has left the game.
const publishRetryFor = time.Minute

// handleTeamTopOut implements teams-mode per-player elimination: the topped-out
// player vacates any of their active cells from the shared team board and
// becomes a spectator, but the TEAM plays on. The team only loses when all its
// members have topped out (evaluated by every engine in handleGameEvent as the
// elimination events arrive); this engine therefore never transitions the game
// to finished here.
func (e *Engine) handleTeamTopOut(ctx context.Context, locked bool) {
	if !locked {
		e.mu.Lock()
	}
	// Clear hadActivePiece BEFORE publishing the vacate: the vacate drives our
	// active-cell count to zero and must not read as a lock-in (which would
	// spawn a next piece for an eliminated player).
	e.hadActivePiece = false
	hadPiece := e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
	e.eliminatedPlayers[e.playerID] = true
	e.eliminatedTeam[e.playerID] = e.teamIdx
	if !locked {
		e.mu.Unlock()
	}

	// Vacate our piece so teammates don't play around a dead piece: the
	// gated transform of roster.go's vacatePiece — racing bulk transforms
	// (a garbage application projecting our piece from a stale snapshot
	// would resurrect it) are serialized by the board's txn gate, and the
	// loser recomputes from converged state.
	if hadPiece {
		e.vacatePiece(ctx, e.playerIdx, locked)
	}

	ev := GameEvent{
		Kind:       EventGameOver,
		PlayerID:   e.playerID,
		Team:       e.teamIdx,
		Score:      int(e.score.Load()),
		Level:      e.AchievedLevel(),
		PieceCount: e.pieceIdx.Load(),
		TotalScore: int(e.ownScore.Load()), // our own totals, like a line_clear's: the last locks' points converge everywhere (see handleTopOut)
		TotalLines: int(e.ownClearLines.Load()),
	}

	data, _ := json.Marshal(ev)
	_, _ = e.js.Publish(ctx, config.EventKindSubject(e.gameID, string(EventGameOver), e.playerID), data)
	e.transitionToSpectator(false) // out for now; flips to won if our team prevails
	e.emitUpdate(EngineUpdate{
		Kind:               UpdatePlayerEliminated,
		EliminatedPlayerID: e.playerID,
		Team:               e.teamIdx,
	})
}

func (e *Engine) transitionGameToFinished(ctx context.Context) {
	// Retry: racing publishers (a join's starting transition, another
	// engine's finish) can bump the meta sequence between our fetch and
	// publish, and a connection blip can fail either round trip. Without a
	// retry the game stays in_progress forever and never archives; the
	// attempts pause a little longer each time (a quarter second more, two
	// seconds at most) so a reconnect has time to land.
	const maxAttempts = 10
	succeeded := false
	alreadyFinished := false
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(min(time.Duration(attempt)*250*time.Millisecond, 2*time.Second)):
			case <-ctx.Done():
				return
			}
		}
		meta, metaSeq, err := natspkg.FetchGameMeta(context.Background(), e.js, e.gameID)
		if err != nil {
			log.Printf("transition to finished: fetch meta (attempt %d): %v", attempt, err)
			continue
		}
		if meta.Status == config.GameStatusFinished || meta.Status == config.GameStatusArchived {
			alreadyFinished = true
			break
		}
		meta.Status = config.GameStatusFinished
		meta.FinishedAt = time.Now()
		data, _ := json.Marshal(meta)
		if err := natspkg.PublishMeta(context.Background(), e.js, e.gameID, data, metaSeq); err != nil {
			log.Printf("transition to finished: CAS retry (attempt %d): %v", attempt, err)
			continue
		}
		succeeded = true
		break
	}
	if !succeeded && !alreadyFinished {
		log.Printf("transition to finished: gave up after %d attempts", maxAttempts)
		return
	}
	// Trigger the archive callback right away (off this goroutine: archiving
	// is a long NATS conversation). The archiver publishes the history record
	// immediately and applies its own grace period before the destructive
	// steps, so peers still get time to receive the final events.
	// ArchiveAndCleanup is CAS-protected (finished→archived), so duplicate
	// calls are safe.
	if e.OnGameFinished != nil {
		go e.OnGameFinished()
	}
}

// publishProjectedCells publishes pre-computed cell payloads as a SINGLE atomic
// batch with per-subject CAS expectations sourced from e.playfield's per-cell
// LastSeq (Nats-Expected-Last-Subject-Sequence). Either every cell in the move
// commits or none does; consumers never see a torn intermediate state. Batch
// order follows orderedCellKeys (active, locked, empty) so the consumer never
// observes the piece with zero active cells mid-batch.
//
// On success the committed cells are written through into e.playfield via
// applyPublishedCells (content + the inferred per-subject sequences) so the next
// step is projected from up-to-date state; pf.Apply's strictly-higher-sequence
// rule makes the later consumer echo a no-op. On CAS failure the move is DROPPED
// in both competitive and cooperative modes; the player is signalled with a local-only
// rainbow flash on flashCells (the dropped step's cells, precomputed by the
// caller under e.mu) so they know the step was lost. This fires for every dropped
// CAS write — player moves, gravity ticks, and spawns alike. Pass nil flashCells
// to suppress the flash. Reports whether the batch committed (an empty batch
// trivially did).
//
// seqs is the sequences the batch's cells had when it was computed
// (decidedSeqsLocked; nil: the ones the replica holds when the batch is
// built): what it expects.
func (e *Engine) publishProjectedCells(ctx context.Context, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, flashCells [][2]int, locked bool) bool {
	return e.publishProjectedCellsFlash(ctx, cells, seqs, flashCells, nil, locked)
}

// decidedSeqsLocked is the sequence the acked replica holds for every cell
// of a batch just computed off it — but the cells a step still in flight has
// written, whose sequences only that step's ack will tell (buildStepUpdates
// sees to those). Taken in the same hold of the replica as the projection,
// it is what the batch must expect: the replica is let go between the
// projection and the batch being built, and a crewmate's write the consumer
// applies in that gap — a raise that brought the stack up into the cells a
// step is going to — would hand the batch a fresh sequence for a cell it
// was not computed on. Fresh, it matches, and the batch commits over what
// is there. Call with e.mu held.
func (e *Engine) decidedSeqsLocked(cells map[game.CellPos]game.Cell) map[game.CellPos]uint64 {
	seqs := make(map[game.CellPos]uint64, len(cells))
	for k := range cells {
		if e.inflightCells[k] == 0 {
			seqs[k] = e.playfield.CellLastSeq(k.Row, k.Col)
		}
	}
	return seqs
}

// expectDecided gives a batch's own-subject expectations the sequences its
// cells had when it was computed (seqs; a cell it does not hold keeps the
// one the batch was built with). keys and updates run in step.
func expectDecided(keys []game.CellPos, updates []natspkg.CellUpdate, seqs map[game.CellPos]uint64) {
	for i, k := range keys {
		if seq, ok := seqs[k]; ok && updates[i].Expect == natspkg.ExpectOwnSubject {
			updates[i].ExpectLastSeq = seq
		}
	}
}

// publishProjectedCellsFlash is publishProjectedCells for a STEP of the
// piece: targetCells is where the piece wanted to be, carried on the flash
// (EngineUpdate.FlashTargetCells) so a UI that pre-rendered the move can
// flash that outline rather than the piece where it stood.
func (e *Engine) publishProjectedCellsFlash(ctx context.Context, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, flashCells, targetCells [][2]int, locked bool) bool {
	if len(cells) == 0 {
		return true
	}
	if e.solo() {
		// The only writer: nothing to guard, nothing to lose (solo.go).
		e.publishLocal(ctx, cells, locked)
		return true
	}
	keys := orderedCellKeys(cells)
	updates, err := e.buildBatchUpdates(keys, cells, locked)
	if err != nil {
		log.Printf("build batch: %v", err)
		return false
	}
	expectDecided(keys, updates, seqs)

	t0 := time.Now()
	seq, err := natspkg.PublishMoveAtomically(ctx, e.js, updates)
	if err == nil {
		// Write the committed cells straight into e.playfield (content + the
		// inferred per-subject sequences) so the next move/gravity tick is
		// projected from — and CAS-checked against — up-to-date state without
		// waiting for the consumer echo. keys is in the same order as updates.
		e.trackRTT(t0, seq, len(updates))
		e.applyPublishedCells(keys, func(k game.CellPos) game.Cell { return cells[k] }, seq, locked)
		return true
	} else if !errors.Is(err, natspkg.ErrCASFailure) {
		log.Printf("publish batch: %v", err)
		return false
	}

	// CAS failure: drop the step. Signal the local player with a rainbow flash
	// on the dropped cells. We do NOT publish anything to the other players —
	// a CAS failure is information for the local player only.
	e.emitCASFlash(flashCells, targetCells)
	return false
}

// applyPublishedCells write-throughs a successfully committed batch into
// e.playfield: it advances both the board content (pf.Rows) AND the per-subject
// CAS expectation (pf.LastSeq) for the affected cells immediately, using the
// stream sequences inferred from the batch commit ack rather than waiting for
// the consumer to echo our own write back.
//
// orderedKeys lists the cell positions in the exact order the messages were
// added to the batch (commit message last); get returns each cell's committed
// content; commitSeq is the commit ack's stream sequence. The batch's N messages
// got consecutive stream sequences, so message i got commitSeq-(N-1-i).
// pf.Apply's stale-guard then makes the later consumer echo of the same sequence
// a no-op.
//
// This is what keeps a player from losing a per-subject CAS race against their
// OWN just-committed write (gravity vs. input, a write right after a NoCAS
// line-clear/shrink, etc.). locked reports whether the caller already holds
// e.mu: spawnPiece and the line-clear publish run under the consumer's lock;
// every other publish path runs with the lock released.
func (e *Engine) applyPublishedCells(orderedKeys []game.CellPos, get func(game.CellPos) game.Cell, commitSeq uint64, locked bool) {
	if commitSeq == 0 || len(orderedKeys) == 0 {
		return
	}
	if !locked {
		e.mu.Lock()
		defer e.mu.Unlock()
	}
	n := len(orderedKeys)
	for i, k := range orderedKeys {
		e.playfield.Apply(k.Row, k.Col, get(k), commitSeq-uint64(n-1-i))
	}
}

// publishProjectedCellsNoCAS publishes pre-computed cells as an atomic batch
// without CAS expectations. Used for authoritative state changes (lock,
// hard-drop landing, line-clear, shrink) where the publisher's view is the
// new ground truth.
//
// Batch order follows orderedCellKeys: landing/locked cells are applied before
// the vacated old-position cells, so when lock-in fires (at the message that
// removes the player's last active cell) the landed cells are already in place
// and a line completed by the drop is detected at this lock, not one piece
// later.
//
// A batch larger than the server's atomic-batch limit (1000 messages — only
// reachable on degenerate many-player boards) is split into sequential atomic
// chunks along the already-ordered key list; the category order remains a
// correct total order across chunk boundaries, at the cost of a briefly
// visible intermediate board between chunks.
func (e *Engine) publishProjectedCellsNoCAS(ctx context.Context, cells map[game.CellPos]game.Cell, locked bool) {
	if len(cells) == 0 {
		return
	}
	if e.solo() {
		e.publishLocal(ctx, cells, locked) // the journal (solo.go)
		return
	}
	keys := orderedCellKeys(cells)
	const maxBatchMsgs = 1000
	for start := 0; start < len(keys); start += maxBatchMsgs {
		chunk := keys[start:min(start+maxBatchMsgs, len(keys))]
		updates := make([]natspkg.CellUpdate, 0, len(chunk))
		for _, k := range chunk {
			data, err := cells[k].Marshal()
			if err != nil {
				log.Printf("marshal cell (%d,%d): %v", k.Row, k.Col, err)
				return
			}
			updates = append(updates, natspkg.CellUpdate{
				Subject: e.cellSubject(k.Row, k.Col),
				Payload: data,
			})
		}
		t0 := time.Now()
		seq, err := natspkg.PublishCellsAtomicallyNoCAS(ctx, e.js, updates)
		if err != nil {
			log.Printf("publish batch (no-cas): %v", err)
			return
		}
		e.trackRTT(t0, seq, len(updates))
		e.applyPublishedCells(chunk, func(k game.CellPos) game.Cell { return cells[k] }, seq, locked)
	}
}

// buildBatchUpdates converts a cell projection map into a CellUpdate slice in
// the given key order (computed by the caller via orderedCellKeys) with
// per-subject CAS expectations sourced from e.playfield's per-cell LastSeq.
// Each cell's subject is built with the engine's mode-appropriate scheme.
//
// LastSeq is mutated by the consumer (and the publish write-through) under e.mu,
// so it is snapshotted under the lock — unless the caller already holds it
// (locked) — to give a race-free CAS expectation. The publish helpers run with
// e.mu released except spawn/clear (which pass locked=true).
func (e *Engine) buildBatchUpdates(keys []game.CellPos, cells map[game.CellPos]game.Cell, locked bool) ([]natspkg.CellUpdate, error) {
	if !locked {
		e.mu.Lock()
		defer e.mu.Unlock()
	}
	return e.buildBatchUpdatesFrom(e.playfield, keys, cells)
}

// buildBatchUpdatesFrom is buildBatchUpdates off any board: the live replica
// (with e.mu held), or a detached server-side snapshot (fetchBoardSnapshot),
// which needs no lock — every expectation is the board's own sequence for
// the cell.
func (e *Engine) buildBatchUpdatesFrom(pf *game.Playfield, keys []game.CellPos, cells map[game.CellPos]game.Cell) ([]natspkg.CellUpdate, error) {
	updates := make([]natspkg.CellUpdate, 0, len(keys))
	for _, k := range keys {
		data, err := cells[k].Marshal()
		if err != nil {
			return nil, err
		}
		updates = append(updates, natspkg.CellUpdate{
			Subject:       e.cellSubject(k.Row, k.Col),
			Payload:       data,
			ExpectLastSeq: pf.CellLastSeq(k.Row, k.Col),
		})
	}
	return updates, nil
}

// publishProjectedCellsWithMergeRetry publishes a projection that MUST succeed
// even under concurrent writers — used by the coop paths where both players
// write the same shared cell subjects. On CAS failure, refetches the latest
// stream state of every affected cell and retries with our content kept where
// allowed and refreshed per-subject CAS expectations.
//
// This is the CAS path that retries. Player moves use publishProjectedCells
// (no retry, drop+rainbow flash on failure). If every retry is exhausted the step
// is effectively dropped, so we flash flashCells (precomputed by the caller under
// e.mu) — same feedback the player gets for any other dropped CAS write.
//
// In coop this path is used for the engine-driven writes of the SEAT'S OWN
// cells (spawn, gravity, lock, hard-drop, the pipeline's repair) so a stale
// local snapshot can never clobber the other player's mid-flight piece: CAS
// rejects a stale batch, and the merge keeps our cells except where the
// latest stream state holds the other player's active piece — and drops
// the whole step when that is where our PIECE was going (never a piece
// published in part). Per-cell CAS makes contention much rarer than the old
// per-row scheme (two pieces in the same row no longer conflict — only
// writes to the SAME cell do), but the retry still guards spawn races. The
// crew's line-clear collapse, which carries the OTHER seats' pieces, is not
// merged this way: it is projected again off a server snapshot
// (publishCoopTransform). Nor is anything merged over the stack: a cell
// that holds a settled cell by the time of the retry is never written
// through and never vacated (refetchAndMerge). Reports whether the batch
// committed.
func (e *Engine) publishProjectedCellsWithMergeRetry(ctx context.Context, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, flashCells [][2]int, locked bool) bool {
	committed, _ := e.publishMergeRetry(ctx, cells, seqs, flashCells, locked, nil)
	return committed
}

// lockFoot is the footing a shared-board lock asserts beside the cells it
// writes: a settled cell right under the landing, as the replica held it
// when the landing was decided — its content, and its sequence.
type lockFoot struct {
	pos  game.CellPos
	cell game.Cell
	seq  uint64
}

// pieceIntent is what a merge-retried write of the player's piece on a
// shared board was decided on — a lock, or a step that moves it: the piece
// where it stood, and where the write puts it (landing: the lock's landing,
// a step's target). When the batch is rejected, it is made again only if
// the stream still holds what it was decided on (stale): a write merged
// onto a board a crewmate's transform has since moved is a write somewhere
// it was never decided for.
//
// A lock's intent is taken in the same hold of the replica as its landing
// (intentLocked) and carries more: the landing's footing (nil: none — it
// stands on the floor, or the write settles nothing), and the sequence the
// replica held for every cell the batch writes. The lock's batch expects
// THOSE sequences — not the ones the replica holds by the time the batch is
// built, which the consumer may have moved on from: an expectation read
// after a crewmate's transform was applied is fresh, matches, and guards
// nothing.
//
// On a board behind the gate (a team's, a crew's whose floor rises) a lock
// that stands on the stack asserts one thing more: that NO transform
// committed since its landing was decided (gated, txnSeq — the txn
// register's sequence of then, which every transform moves). The cells a
// lock names do not see every transform: a raise changes none of them when
// the cells it brings up into the landing's rows are holes and the cell it
// brings into the footing's place is the footing's image — the lock then
// committed where it was decided, standing on the stack and clear of it,
// and past the cells that had risen into the piece's way down.
type pieceIntent struct {
	piece   game.Piece
	landing game.Piece
	foot    *lockFoot
	seqs    map[game.CellPos]uint64
	gated   bool
	txnSeq  uint64
}

// movedCell is a cell the stream no longer holds as a lock was decided on
// it, with the sequence the replica had for it then — or (txn) the board's
// txn register, which a transform has moved on: what a hard drop waits for
// the replica to move on from before it is made again (awaitMoved).
type movedCell struct {
	pos game.CellPos
	seq uint64
	txn bool
}

// intentLocked is the intent of the write that takes piece to landing by
// writing cells — settling it there (settles: a lock, with its footing) or
// leaving it active (a drop onto a crewmate's falling piece). Nil on a board
// of the player's own and on a journal (a crew of one): nobody else writes
// those. Call with e.mu held, in the hold the landing was computed in.
func (e *Engine) intentLocked(piece, landing game.Piece, cells map[game.CellPos]game.Cell, settles bool) *pieceIntent {
	if !e.sharedBoard() || e.solo() {
		return nil
	}
	in := &pieceIntent{piece: piece, landing: landing, seqs: make(map[game.CellPos]uint64, len(cells)+4)}
	if settles {
		in.foot = e.lockFootingLocked(landing)
		in.gated, in.txnSeq = in.foot != nil && e.gatedBoard(), e.txnSeq
	}
	for k := range cells {
		in.seqs[k] = e.playfield.CellLastSeq(k.Row, k.Col)
	}
	for _, c := range piece.Cells() {
		in.seqs[game.CellPos{Row: c[0], Col: c[1]}] = e.playfield.CellLastSeq(c[0], c[1])
	}
	for _, c := range landing.Cells() {
		in.seqs[game.CellPos{Row: c[0], Col: c[1]}] = e.playfield.CellLastSeq(c[0], c[1])
	}
	return in
}

// stale reports, off the stream's latest account of the write's cells, the
// first cell that is no longer what the write was decided on — nil when it
// still stands and may be made again:
//
//   - the board's txn register (a gated lock; txnSeq is the stream's): a
//     transform committed since the landing was decided, and the landing is
//     decided again on the board it left, whatever the lock's cells read;
//   - the footing, by content AND by sequence. Content alone is no witness:
//     a raise brings up, and a collapse brings down, a cell that can be the
//     image of the one that was there (garbage on garbage, two cells of one
//     piece, a matching overhang) — the stack moved, and the cell reads the
//     same;
//   - a cell of the piece that is not the piece's any more: a transform
//     moved the piece (a collapse carries it down with the stack, a raise
//     lifts it off the stack that rose into it) or took it off the board.
//     A lock made again where it was decided would settle a copy of the
//     piece there, and leave the piece itself falling; a step made again
//     would put a second piece on the wire beside it;
//   - a cell of the landing that holds a settled cell: the stack is there
//     now — it rose into the landing — and the write would go through it.
//
// Another seat's active cell in the landing is not this function's: the
// merge reports the step blocked (refetchAndMerge).
func (in *pieceIntent) stale(latest map[game.CellPos]game.Cell, latestSeq map[game.CellPos]uint64, txnSeq uint64, playerIdx int) *movedCell {
	if in.gated && txnSeq != in.txnSeq {
		return &movedCell{seq: in.txnSeq, txn: true}
	}
	if f := in.foot; f != nil && (latest[f.pos] != f.cell || latestSeq[f.pos] != f.seq) {
		return &movedCell{pos: f.pos, seq: f.seq}
	}
	own := game.Cell{
		Active:      true,
		PieceType:   in.piece.Type,
		Orientation: in.piece.Orientation,
		AnchorRow:   in.piece.Row,
		AnchorCol:   in.piece.Col,
		PlayerIdx:   playerIdx,
	}
	for _, c := range in.piece.Cells() {
		pos := game.CellPos{Row: c[0], Col: c[1]}
		if latest[pos] != own {
			return &movedCell{pos: pos, seq: in.seqs[pos]}
		}
	}
	for _, c := range in.landing.Cells() {
		pos := game.CellPos{Row: c[0], Col: c[1]}
		if lc := latest[pos]; lc.Occupied && !lc.Active {
			return &movedCell{pos: pos, seq: in.seqs[pos]}
		}
	}
	return nil
}

// expectFooting sets what the footing's message of a lock asserts: its own
// sequence (seq), or — for a lock behind the gate — the board's txn register
// at the sequence it had when the landing was decided. The message carries
// one expectation, and a transform is the only thing that ever changes a
// settled cell: asserting that none committed asserts the footing too.
func (e *Engine) expectFooting(u *natspkg.CellUpdate, lock *pieceIntent, seq uint64) {
	if lock != nil && lock.gated {
		u.Expect, u.ExpectSubject, u.ExpectLastSeq = natspkg.ExpectForSubject, e.txnSubject(), lock.txnSeq
		return
	}
	u.Expect, u.ExpectSubject, u.ExpectLastSeq = natspkg.ExpectOwnSubject, "", seq
}

// gatedBoard reports a shared board whose transforms go through the txn
// gate: a team's, and a crew's whose floor rises. (A plain crew's board has
// no raise, and its collapse moves every piece it matters to.)
func (e *Engine) gatedBoard() bool {
	return !e.solo() && (e.gameMode == config.ModeTeams || e.survivalRegisters())
}

// transformOpenFor bounds how long a transform's batch is taken to be still
// arriving (transformOpen): its messages are consecutive on the stream, a
// consumer delivery apart — past this the mark is a consumer that restarted
// inside the batch, and is let go.
const transformOpenFor = 2 * time.Second

// transformOpenLocked reports a crewmate's transform the replica has taken
// in only in part: its txn register has been delivered — the batch's first
// message — and its last message has not. The board is neither the one
// before the transform nor the one after it, and a landing decided on it
// would be asserted against the transform's own register, already seen:
// the lock waits for the batch's end. Call with e.mu held.
func (e *Engine) transformOpenLocked() bool {
	return e.transformOpen != "" && time.Since(e.transformOpenAt) < transformOpenFor
}

// lockFootingLocked picks the footing of a piece locking at landing: the
// lowest settled cell right under one of its cells. A landing is where it
// is because of what is under it, and the cells a lock writes say nothing
// of that: a crewmate's clear takes the rows the piece was to stand on,
// leaves the landing's own cells as empty as they were, and the lock — its
// expectations met, or refreshed by the merge-retry — commits behind it:
// the piece settled in the air over the rows that came down, where the
// rule is that a piece still falling when a line under it clears goes on
// down to the new landing (gameplays §3). A clear of any row at or under
// the footing moves the footing's cell — what comes down into it is the
// landing's own column, empty — so one footing cell sees every clear that
// matters; and the other way about, a collapse made on a snapshot older
// than the lock meets the footing's new sequence and is made again, with
// the piece in it. Nil on a board of the player's own, on a journal (a crew
// of one), and for a landing on the floor: nothing clears under that. Call
// with e.mu held.
func (e *Engine) lockFootingLocked(landing game.Piece) *lockFoot {
	if !e.sharedBoard() || e.solo() {
		return nil
	}
	pf := e.playfield
	cells := landing.Cells()
	own := make(map[[2]int]bool, len(cells))
	for _, c := range cells {
		own[c] = true
	}
	var best *lockFoot
	for _, c := range cells {
		r, col := c[0]+1, c[1]
		if r >= len(pf.Rows) {
			return nil
		}
		if r < 0 || col < 0 || col >= len(pf.Rows[r].Cells) || own[[2]int{r, col}] {
			continue
		}
		under := pf.Rows[r].Cells[col]
		if under.Occupied && !under.Active && (best == nil || r > best.pos.Row) {
			best = &lockFoot{pos: game.CellPos{Row: r, Col: col}, cell: under, seq: pf.CellLastSeq(r, col)}
		}
	}
	return best
}

// publishLockCells is publishProjectedCellsWithMergeRetry for a lock on a
// shared board, published as it was decided (intentLocked; nil: a plain
// merge-retry): every cell expecting the sequence it had when the landing
// was computed, with the landing's footing riding the batch — its cell
// written again as it is, expecting its sequence of then. moved reports that
// the stream no longer holds what the lock was decided on — a crewmate's
// clear took the rows under the landing, a raise brought the stack up into
// it, a transform moved the piece — and that nothing was written: the piece
// is still falling, on the board as it is now. It names the cell that told.
func (e *Engine) publishLockCells(ctx context.Context, cells map[game.CellPos]game.Cell, flashCells [][2]int, lock *pieceIntent) (committed bool, moved *movedCell) {
	return e.publishMergeRetry(ctx, cells, nil, flashCells, false, lock)
}

// publishMergeRetry is the merge-retry itself: publishProjectedCellsWithMergeRetry,
// publishLockCells with a lock's intent, and a step of the piece with its
// own (publishStep). in is nil for a write that is not the piece's — a
// spawn, a repair, a vacate.
//
// seqs is the sequences the batch's cells had when it was computed (nil:
// the intent's, or with neither the ones the replica holds when the batch
// is built): what the first attempt expects.
func (e *Engine) publishMergeRetry(ctx context.Context, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, flashCells [][2]int, locked bool, lock *pieceIntent) (committed bool, moved *movedCell) {
	if len(cells) == 0 {
		return true, nil
	}
	if seqs == nil && lock != nil {
		seqs = lock.seqs
	}
	if e.solo() {
		// A crew of one shares its board with nobody: the journal (solo.go).
		e.publishLocal(ctx, cells, locked)
		return true, nil
	}
	var foot *lockFoot
	if lock != nil {
		foot = lock.foot
	}
	if foot != nil {
		if _, written := cells[foot.pos]; written {
			foot = nil // the batch writes that cell itself: its own expectation covers it
		} else {
			cells[foot.pos] = foot.cell
		}
	}

	// First attempt expects the sequences the cells had when the batch was
	// computed, and a lock's footing the one it had when the landing was
	// decided: the replica may have taken a transform in since, and its
	// sequences for the cells with it. Behind the gate the footing's message
	// carries the lock's assertion of the txn register instead — every
	// transform moves that, and so covers what the footing's own sequence
	// did.
	keys := orderedCellKeys(cells)
	updates, err := e.buildBatchUpdates(keys, cells, locked)
	if err != nil {
		log.Printf("build batch: %v", err)
		return false, nil
	}
	expectDecided(keys, updates, seqs)
	if foot != nil {
		for i, k := range keys {
			if k == foot.pos {
				e.expectFooting(&updates[i], lock, foot.seq)
			}
		}
	}
	t0 := time.Now()
	seq, err := natspkg.PublishMoveAtomically(ctx, e.js, updates)
	if err == nil {
		// First-attempt commit: write through the cells we published.
		e.trackRTT(t0, seq, len(updates))
		e.applyPublishedCells(keys, func(k game.CellPos) game.Cell { return cells[k] }, seq, locked)
		return true, nil
	} else if !errors.Is(err, natspkg.ErrCASFailure) {
		log.Printf("publish batch: %v", err)
		return false, nil
	}

	const maxRetries = 16
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			// Escalating, per-player-offset backoff before re-fetching: it breaks
			// lockstep with the OTHER player's retry loop (so one wins each round
			// instead of both losing the CAS race repeatedly) and lets a contention
			// burst on the shared cells settle. Paid only while actually retrying —
			// the common case commits on the first attempt above. Without this, two
			// players hammering the same cells can exhaust the retries and drop the
			// step (a dropped spawn would leave a player stuck).
			backoff := time.Duration(attempt+e.playerIdx) * 200 * time.Microsecond
			if backoff > 2*time.Millisecond {
				backoff = 2 * time.Millisecond
			}
			time.Sleep(backoff)
		}
		merged, mergedCells, mergedKeys, blocked, moved, ok := e.refetchAndMerge(ctx, keys, cells, lock, foot)
		if !ok {
			return false, nil
		}
		if moved != nil {
			// The stream no longer holds what the lock was decided on: a
			// crewmate's transform moved the stack under the landing, or into
			// it, or the piece itself. The lock is not merged onto the board
			// that is there — it would settle in the air, or through the
			// stack, or beside the piece — and the piece falls on (the
			// caller's to see to).
			return false, moved
		}
		if blocked {
			// A cell our piece was going to is under the other player's
			// mid-flight piece, or holds a settled cell now: a piece is
			// published whole or not at all (three cells of a four-cell
			// piece on the wire is a piece no engine can follow), so the
			// step is dropped — a move or a lock for the player to make
			// again, a spawn for its retry.
			log.Printf("engine %s: publish batch: our cells are taken on the stream (another player's piece, or the stack), step dropped", e.playerID)
			e.emitCASFlash(flashCells, nil)
			return false, nil
		}
		if len(merged) == 0 || (foot != nil && len(merged) == 1 && mergedKeys[0] == foot.pos) {
			return true, nil // the stream holds every cell as we wanted it already
		}
		t0 := time.Now()
		seq, err := natspkg.PublishMoveAtomically(ctx, e.js, merged)
		if err == nil {
			// Retry commit: write through the cells that actually committed.
			e.trackRTT(t0, seq, len(merged))
			e.applyPublishedCells(mergedKeys, func(k game.CellPos) game.Cell { return mergedCells[k] }, seq, locked)
			return true, nil
		}
		if !errors.Is(err, natspkg.ErrCASFailure) {
			log.Printf("publish batch retry: %v", err)
			return false, nil
		}
	}
	log.Printf("publish batch: gave up after %d retries", maxRetries)
	// Step dropped after exhausting retries — flash the local player.
	e.emitCASFlash(flashCells, nil)
	return false, nil
}

// refetchAndMerge fetches the latest stream message for every cell in keys (one
// batched round trip) and rebuilds the publish batch with refreshed per-subject
// CAS expectations. Used by the merge-retry path.
//
// The merge is per cell and therefore much simpler than the old per-row
// overlay: a cell's new content is wholly ours, EXCEPT
//
//   - where the latest stream state holds the OTHER player's mid-flight
//     (active) cell: the cell is skipped — we neither overwrite nor vacate
//     their piece — and if it is a cell of OUR piece (or its lock) that was
//     going there, the step is reported blocked, for the caller to drop
//     whole rather than publish a piece in part;
//   - where the batch would write another seat's ACTIVE cell — a copy of
//     their piece carried over from the projection the batch was built
//     on: their piece is wherever the stream has it now, and a copy beside
//     it duplicated the piece on the wire (the crewmate adopted the copy,
//     its real cells stayed behind as a ghost nobody vacated — jetris-eu,
//     2026-09-12, game 0ca68b24). Such a cell is dropped from the batch;
//   - where the latest stream state holds a SETTLED cell that is not what
//     we would write: the stack is there now — a raise brought it up, a
//     crewmate locked there — and nothing this path publishes is meant to
//     go over the stack. The cell is skipped: an empty write there would
//     vacate a cell of the stack (a hole nobody dug), and any other write
//     would go through it, so the step is reported blocked like one under
//     another player's piece;
//   - where the stream already holds what we would write: a no-op write
//     would only bump the subject under a crewmate's expectations.
//
// A cell with no stream message yet is an empty cell with CAS expectation
// 0. The returned key order preserves the caller's category order minus the
// skipped cells.
//
// A write of the piece (lock: its intent; nil: any other write) is not
// merged at all unless the stream still holds what it was decided on — its
// footing as it was, its piece where it stood, no settled cell in its
// landing (pieceIntent.stale): where it does not, moved names the cell that
// told and nothing is built, for the caller to drop the write whole. Where
// it does, its cells are merged like any step's, and a lock's footing (foot; nil: none, or a cell the batch
// writes itself) stays in the batch as it is — asserted, not written — with
// its refreshed expectation: the guard holds for the retry too.
func (e *Engine) refetchAndMerge(ctx context.Context, keys []game.CellPos, cells map[game.CellPos]game.Cell, lock *pieceIntent, foot *lockFoot) (merged []natspkg.CellUpdate, mergedCells map[game.CellPos]game.Cell, mergedKeys []game.CellPos, blocked bool, moved *movedCell, ok bool) {
	fetch := keys
	if lock != nil {
		// Every cell the write was decided on is fetched, in the batch or not.
		fetch = append([]game.CellPos(nil), keys...)
		seen := make(map[game.CellPos]bool, 8)
		for _, c := range append(lock.piece.Cells(), lock.landing.Cells()...) {
			pos := game.CellPos{Row: c[0], Col: c[1]}
			if _, inBatch := cells[pos]; !inBatch && !seen[pos] {
				seen[pos] = true
				fetch = append(fetch, pos)
			}
		}
	}
	subjects := make([]string, len(fetch))
	for i, k := range fetch {
		subjects[i] = e.cellSubject(k.Row, k.Col)
	}
	if lock != nil && lock.gated {
		subjects = append(subjects, e.txnSubject()) // the transforms the lock asserts none of
	}
	msgs, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, subjects)
	if err != nil {
		return nil, nil, nil, false, nil, false
	}
	latest := make(map[game.CellPos]game.Cell, len(msgs))
	latestSeq := make(map[game.CellPos]uint64, len(msgs))
	var txnSeq uint64
	for _, m := range msgs {
		if m.Row < 0 {
			if config.IsTxnSubject(m.Subject) {
				txnSeq = m.Seq
			}
			continue
		}
		c, uErr := game.UnmarshalCell(m.Payload)
		if uErr != nil {
			return nil, nil, nil, false, nil, false
		}
		pos := game.CellPos{Row: m.Row, Col: m.Col}
		latest[pos] = c
		latestSeq[pos] = m.Seq
	}
	if lock != nil {
		if moved = lock.stale(latest, latestSeq, txnSeq, e.playerIdx); moved != nil {
			return nil, nil, nil, false, moved, true
		}
	}

	merged = make([]natspkg.CellUpdate, 0, len(keys))
	mergedCells = make(map[game.CellPos]game.Cell, len(keys))
	mergedKeys = make([]game.CellPos, 0, len(keys))
	for _, k := range keys {
		lc, want := latest[k], cells[k]
		if foot != nil && k == foot.pos {
			data, mErr := want.Marshal()
			if mErr != nil {
				return nil, nil, nil, false, nil, false
			}
			u := natspkg.CellUpdate{Subject: e.cellSubject(k.Row, k.Col), Payload: data}
			e.expectFooting(&u, lock, latestSeq[k])
			merged = append(merged, u)
			mergedCells[k] = want
			mergedKeys = append(mergedKeys, k)
			continue
		}
		if lc.Active && lc.PlayerIdx != e.playerIdx {
			// never overwrite (or vacate) the other player's mid-flight piece
			if want != (game.Cell{}) {
				blocked = true
			}
			continue
		}
		if want.Active && want.PlayerIdx != e.playerIdx {
			log.Printf("engine %s: merge dropped a copy of seat %d's piece at (%d,%d)", e.playerID, want.PlayerIdx, k.Row, k.Col)
			continue
		}
		if want == lc {
			continue
		}
		if lc.Occupied && !lc.Active {
			// never write through (or vacate) a cell of the stack
			if want != (game.Cell{}) {
				blocked = true
			}
			continue
		}
		data, mErr := want.Marshal()
		if mErr != nil {
			return nil, nil, nil, false, nil, false
		}
		merged = append(merged, natspkg.CellUpdate{
			Subject:       e.cellSubject(k.Row, k.Col),
			Payload:       data,
			ExpectLastSeq: latestSeq[k],
		})
		mergedCells[k] = want
		mergedKeys = append(mergedKeys, k)
	}
	return merged, mergedCells, mergedKeys, blocked, nil, true
}

// coopTransformMaxAttempts bounds a crew-board transform's recomputes after
// a lost CAS race — each one a full-board fetch and a projection off it,
// paced by gatedRetryBackoff: a crewmate moving every few milliseconds (a
// hard agent) keeps bumping the cells the collapse carries their piece
// through, and the transform must ride the burst out. Giving up is not
// free: an abandoned collapse leaves the rows full — for the next lock-in,
// anyone's, to find — and this lock scores nothing.
const coopTransformMaxAttempts = 12

// coopProjection projects a bulk transform of the crew's board off a board
// — the live replica, or a server-side snapshot — and returns the rows as
// the transform leaves them, or ok=false when there is nothing left to do
// (the rows are no longer complete: another seat's lock-in collapsed them
// first).
type coopProjection func(pf *game.Playfield) (rows []game.Row, ok bool)

// publishCoopTransform publishes a bulk transform of the crew's board — the
// collapse of its complete rows — as one CAS batch: projected off the live
// replica first and, when a crewmate's write beats it to a cell, projected
// AGAIN off a full server-side snapshot (fetchBoardSnapshot) with every
// expectation taken from that snapshot, up to coopTransformMaxAttempts
// times. It is never merged cell by cell from the projection the race was
// lost on: a collapse carries the other seats' falling pieces down with the
// stack, and the stale copy of a piece that had moved meanwhile, merged in
// beside the piece's live cells, duplicated the piece on the wire — the
// crewmate adopted the copy, its real cells stayed behind as a ghost nobody
// vacated, and the ghost held the spawn box for the rest of the game
// (jetris-eu, 2026-09-12, game 0ca68b24). Off a snapshot every cell of the
// batch — a crewmate's piece shifted with the stack, the locked cell that
// lands under it — is projected from where things stand NOW, in one atomic
// batch; a crewmate who moves between the fetch and the commit fails the
// exact expectations on their cells, and the next attempt projects again.
//
// Reports whether a batch committed, with the rows it left; a solo crew
// journals the first projection (solo.go). flashCells flash the local
// player if every attempt is lost. locked reports whether the caller holds
// e.mu; the round trips run off it either way.
func (e *Engine) publishCoopTransform(ctx context.Context, project coopProjection, flashCells [][2]int, locked bool) (bool, []game.Row) {
	if !locked {
		e.mu.Lock()
	}
	rows, ok := project(e.playfield)
	if !ok {
		if !locked {
			e.mu.Unlock()
		}
		return false, nil
	}
	cells := changedCells(e.playfield.Rows, rows, 0, e.playfield.Height)
	if e.solo() {
		if !locked {
			e.mu.Unlock()
		}
		e.publishLocal(ctx, cells, locked)
		return true, rows
	}
	keys := orderedCellKeys(cells)
	updates, err := e.buildBatchUpdatesFrom(e.playfield, keys, cells)
	if !locked {
		e.mu.Unlock()
	}
	if err != nil {
		log.Printf("engine %s: coop transform: build batch: %v", e.playerID, err)
		return false, nil
	}
	if hook := e.testHookBeforeCoopClearPublish; hook != nil {
		hook()
	}
	for attempt := 0; attempt < coopTransformMaxAttempts; attempt++ {
		if attempt > 0 {
			// Let the winning write's echo settle before projecting again.
			select {
			case <-time.After(gatedRetryBackoff(attempt)):
			case <-ctx.Done():
				return false, nil
			}
			snap, _, _, _, fErr := e.fetchBoardSnapshot(ctx)
			if fErr != nil {
				log.Printf("engine %s: coop transform: refetch: %v", e.playerID, fErr)
				return false, nil
			}
			if rows, ok = project(snap); !ok {
				return false, nil
			}
			cells = changedCells(snap.Rows, rows, 0, snap.Height)
			if len(cells) == 0 {
				return false, nil
			}
			keys = orderedCellKeys(cells)
			if updates, err = e.buildBatchUpdatesFrom(snap, keys, cells); err != nil {
				log.Printf("engine %s: coop transform: build batch: %v", e.playerID, err)
				return false, nil
			}
		}
		t0 := time.Now()
		seq, pErr := natspkg.PublishMoveAtomically(ctx, e.js, updates)
		if pErr == nil {
			e.trackRTT(t0, seq, len(updates))
			committed := cells
			e.applyPublishedCells(keys, func(k game.CellPos) game.Cell { return committed[k] }, seq, locked)
			return true, rows
		}
		if !errors.Is(pErr, natspkg.ErrCASFailure) {
			log.Printf("engine %s: coop transform: %v", e.playerID, pErr)
			return false, nil
		}
	}
	log.Printf("engine %s: coop transform: gave up after %d attempts", e.playerID, coopTransformMaxAttempts)
	e.emitCASFlash(flashCells, nil)
	return false, nil
}

// emitCASFlash signals the LOCAL player that a write was rejected by per-subject
// CAS and the affected move/spawn/gravity step was dropped — typically because
// another writer (in coop mode) updated one of the rows it touched. It fires for
// ANY dropped CAS write during gameplay, not only player-initiated moves, so the
// player gets consistent feedback whenever contention causes a step to be lost.
//
// flashCells are the cells to highlight; the caller computes them while holding
// e.mu (the publish helpers run with the lock released, and spawnPiece may invoke
// them while the consumer already holds e.mu — so this method must NOT take the
// lock). targetCells, for a lost step, is where the piece wanted to be — the
// outline a UI that pre-renders moves flashes instead (nil otherwise). It
// pushes an EngineUpdate directly to e.Updates without publishing to NATS: a
// CAS failure is information for the local player, not the others.
// Spectators never flash.
func (e *Engine) emitCASFlash(flashCells, targetCells [][2]int) {
	if e.getMode() != ModePlayer || len(flashCells) == 0 {
		return
	}
	// Local feedback: the player sees their OWN dropped-write flash instantly.
	e.emitUpdate(EngineUpdate{
		Kind:             UpdateCASFlash,
		FlashCells:       flashCells,
		FlashTargetCells: targetCells,
		FlashPlayerIdx:   e.playerIdx,
	})
	// Broadcast it to spectators (who show every player's flashes). This is a
	// CORE NATS publish — transient, not persisted in the game stream — so
	// other PLAYERS, who don't subscribe, never see it: a player sees only
	// their own CAS flashes, a spectator sees all.
	e.publishFlash(flashCells)
}

// FlashMessage is the core-NATS payload broadcast on a CAS-failure flash so
// spectators can render it on the flashing player's board.
type FlashMessage struct {
	PlayerIdx int      `json:"pi"`
	Team      int      `json:"tm,omitempty"`
	Cells     [][2]int `json:"c"`
}

// publishFlash broadcasts this player's dropped-write flash to spectators over
// core NATS (fire-and-forget; a lost flash just isn't shown). Safe to call
// with or without e.mu held — nc.Publish does its own synchronization.
func (e *Engine) publishFlash(cells [][2]int) {
	if e.js == nil {
		return // a transport-less engine (UI tests, previews): nobody to tell
	}
	nc := e.js.Conn()
	if nc == nil {
		return
	}
	data, err := json.Marshal(FlashMessage{PlayerIdx: e.playerIdx, Team: e.teamIdx, Cells: cells})
	if err != nil {
		return
	}
	_ = nc.Publish(config.FlashSubject(e.gameID, e.playerID), data)
}

// runFlashConsumer (spectators only) subscribes to every player's flash
// subject and re-emits each as an UpdateCASFlash so the UI can render it on
// the sender's board. Core NATS, so the subscription is torn down on ctx
// cancellation.
func (e *Engine) runFlashConsumer(ctx context.Context) {
	nc := e.js.Conn()
	if nc == nil {
		return
	}
	ch := make(chan *nats.Msg, 64)
	sub, err := nc.ChanSubscribe(config.FlashSubjectFilter(e.gameID), ch)
	if err != nil {
		log.Printf("flash consumer subscribe: %v", err)
		return
	}
	defer func() { _ = sub.Unsubscribe() }()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-ch:
			var fm FlashMessage
			if json.Unmarshal(msg.Data, &fm) != nil {
				continue
			}
			e.emitUpdate(EngineUpdate{
				Kind:           UpdateCASFlash,
				FlashCells:     fm.Cells,
				FlashPlayerIdx: fm.PlayerIdx,
				Team:           fm.Team,
			})
		}
	}
}

func (e *Engine) publishPieceIdxUpdate(pieceIdx uint64) {
	// On shared boards (coop, teams), each player has independent piece tracking
	if e.sharedBoard() {
		return
	}
	meta, metaSeq, err := natspkg.FetchGameMeta(e.ctx, e.js, e.gameID)
	if err != nil {
		return
	}
	meta.PieceIdx = pieceIdx
	data, _ := json.Marshal(meta)
	_ = natspkg.PublishMeta(e.ctx, e.js, e.gameID, data, metaSeq)
}

// runRosterConsumer watches for the opponent's roster entry when the creator
// starts the engine before the joiner has joined.
// runRosterConsumer watches for roster entries and starts opponent consumers
// for each new player discovered. Keeps running to discover late joiners.
func (e *Engine) runRosterConsumer(ctx context.Context) {
	filterSubject := "jetris.game." + e.gameID + ".roster.*"

	ch, cancel, err := natspkg.NewOrderedConsumer(ctx, e.js, natspkg.OrderedConsumerConfig{
		Stream:        config.GameStream(e.gameID),
		FilterSubject: filterSubject,
	})
	if err != nil {
		log.Printf("roster consumer error: %v", err)
		return
	}
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			e.tapMsg(msg)
			parts := strings.Split(msg.Subject(), ".")
			rosterPlayerID := parts[len(parts)-1]
			if rosterPlayerID == e.playerID {
				continue
			}

			// Start opponent consumer if not already tracking
			e.startOpponentConsumer(ctx, rosterPlayerID)
		}
	}
}
