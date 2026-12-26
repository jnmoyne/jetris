package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"math"
	"slices"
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

// Mode is what this engine is doing in the game.
type Mode int

const (
	ModePlayer Mode = iota
	ModeSpectator
	ModeGameOver
)

// batchIDHeader is on every message of an atomic batch; the UI groups a move's cells by it.
const batchIDHeader = "Nats-Batch-Id"

// batchCommitHeader is only on the last message of an atomic batch (transformOpen).
const batchCommitHeader = "Nats-Batch-Commit"

// Engine runs one seat, or one spectator, of one game.
type Engine struct {
	gameID      string
	playerID    string
	gameMode    config.GameMode
	initialMode Mode
	playerIdx   int // Cell.PlayerIdx on shared boards
	playerCount int
	nextCount   int // pieces shown in the NEXT well
	noGhost     bool
	// Presentation only: visibleRowStart is the same either way.
	showHeadroom bool
	// The hold slot, local to this engine. holdUsed: the piece in play came
	// out of a hold and cannot be held again. Guarded by e.mu.
	hold      bool
	heldPiece game.PieceType
	hasHeld   bool
	holdUsed  bool
	// Counts pieces entering play, hold swaps included (pieceIdx does not move
	// on those), so the lock delay can tell a fresh piece.
	spawnGen atomic.Uint64
	// Holes per raised garbage row (0: solid, never clears), and whether every
	// row of a raise draws its own. Tests replace garbageRaiseHoles.
	garbageHoles       int
	randomGarbageHoles bool
	garbageRaiseHoles  func(width, holes, rows int, random bool) [][]int
	// Clears attack by the Guideline table instead of one row per line.
	guidelineGarbage bool
	bag              config.Bag
	teamIdx          int // teams: 0 = A, 1 = B, …
	teamSlot         int // teams: spawn section on the team board
	teamSize         int // teams: seats per team
	teamCount        int
	// Which opposing team the next attack hits (nextGarbageTarget). Guarded by e.mu.
	attackRotor int
	// Columns each shared-board seat past the first adds, also the step between
	// spawn points. 0 (older metas): config.ExtraColumnsPerPlayer.
	extraCols int
	// Rows each shared-board seat past the first adds at the bottom; the
	// headroom stays the top config.HeadroomRows.
	extraRows int
	// nil: the letters
	teamNames []string
	// A shared board scored per seat: the top score wins.
	individual bool
	// 0: until top out
	lineGoal    int
	goalReached bool // guarded by e.mu
	// The decided outcome (outcome.go); winTeam is -1 when no team won.
	// Guarded by e.mu.
	winners        map[string]bool
	winTeam        int
	outcomeDecided bool
	// Who is seated, as last pushed by SetRoster; nil until then. Guarded by e.mu.
	roster []Seat
	// The other seats' active cells on the own shared board, each with its idle
	// clock (roster.go); unwritten for idleVacateAfter, they are vacated.
	// peerCells is guarded by e.mu.
	peerCells       map[game.CellPos]peerCell
	idleVacateAfter time.Duration
	// A spawn deferred behind another seat's active cells: since when, and
	// behind which cells. Blockers unchanged for spawnBlockedAfter are vacated;
	// after spawnHoldRelease the moves held for the piece are let go
	// (deferSpawnLocked). Guarded by e.mu.
	spawnDeferredSince time.Time
	spawnBlock         spawnBlocker
	spawnBlockedAfter  time.Duration
	spawnHoldRelease   time.Duration

	// The game is in progress. The piece-less watchdog waits for it: runInput
	// ticks through the countdown already.
	gameStarted atomic.Bool
	started     atomic.Bool
	// Diagnostic: spawns the piece-less watchdog had to force.
	watchdogSpawns atomic.Int64
	// Diagnostic: spawn boxes cleared of a stale piece.
	spawnUnblocks atomic.Int64

	// This player's verdict: 0 not over, 1 won, 2 lost. An eliminated team
	// member's loss flips to a win when the team prevails.
	wonGame atomic.Int32

	// Atomic, not under e.mu: read and written from many goroutines, and
	// transitionToSpectator runs both with and without the lock.
	mode atomic.Int32 // a Mode

	mu        sync.Mutex
	playfield *game.Playfield
	// What the stream has committed. The same pointer as playfield, except for
	// a solo engine (solo.go), which plays on playfield while ackedField trails
	// a round trip behind. soloLost: a solo batch did not commit and the board
	// must be journaled again (resyncLocal). Guarded by e.mu.
	ackedField *game.Playfield
	soloLost   bool

	opponentPlayfields map[string]*game.Playfield // by player ID, or TeamBoardKey
	opponentPlayerID   string                     // the opponent known at creation, if any

	// Swapped whole by a re-deal (redealLocked), hence atomic.
	seq      atomic.Pointer[rng.Sequence]
	pieceIdx atomic.Uint64

	// The stream's last sequence when this engine joined. Events up to it are
	// history: eventReplay is true while they are read, and nothing is flashed
	// or named for them.
	joinSeq     uint64
	eventReplay atomic.Bool

	// The piece split: one ration per slot of this playfield, dealt off the
	// seed among the slots present (redealLocked), nil for an absent slot. Nil
	// in a game that does not split. Guarded by e.mu.
	pieceSets     [][]game.PieceType
	splitPieces   bool
	seed          uint64
	seatsPerBoard int
	presentSlots  []int // slots of the last deal, sorted; nil: all

	score         atomic.Int64
	totalLines    atomic.Int64
	level         atomic.Int64
	ownScore      atomic.Int64 // this player's own points: line_clear's TotalScore
	ownClearLines atomic.Int64 // this player's own lines: line_clear's TotalLines
	// The scoring of the falling piece and of this player's run of locks
	// (award.go), guarded by e.mu. lockAward is what the lock just published is
	// worth, consumed by handleLockIn. comboRun counts consecutive clearing
	// locks (the Guideline's combo is one less); b2bChain: the last clear was a
	// quad or a T-spin.
	spin          game.SpinState
	softDropCells int
	lockAward     lockAward
	comboRun      int
	b2bChain      bool

	teamScores [config.MaxTeamCount]atomic.Int64 // folded from events on every engine; only the first teamCount entries count
	teamLines  [config.MaxTeamCount]atomic.Int64

	// Guarded by e.mu, down to teamOutcomeDone.
	hadActivePiece    bool // the lock-in edge: had a piece, now none
	spawnPending      bool // shared boards: the spawn waits behind another seat's active cells
	awaitSpawn        bool // own hard drop made, next piece not yet on the board: queued moves wait for it
	spawning          bool // handleLockIn is publishing the spawn off the lock: not a piece-less stall
	lockInFlight      bool // own lock written through, its echo not back yet: no stall before lockEchoGrace
	lockSentAt        time.Time
	pieceLessTicks    int             // housekeeping ticks alive with no piece and no pending spawn; the watchdog acts at 2
	eliminatedPlayers map[string]bool // competitive, teams
	eliminatedTeam    map[string]int  // eliminated player to team
	teamOutcomeDone   bool            // teams: verdict reached, winTeam set
	visibleRowStart   int

	// Mirrors of the board registers (ledger.go), guarded by e.mu: rows owed by
	// the garbage register, rows applied by the txn register. toppedByShrink: a
	// txn echo named this player topped, so the piece vanishing next is a top
	// out, not a lock-in. opponentGarbage caches the opponents' registers, the
	// starting point of an attacker's CAS add.
	garbageOwed    int
	garbageOwedSeq uint64
	garbageOwedBy  int
	txnApplied     int
	txnSeq         uint64
	// A peer's transform delivered only in part: its batch, and when its txn
	// register arrived (transformOpenLocked). Guarded by e.mu.
	transformOpen   string
	transformOpenAt time.Time
	toppedByShrink  bool
	opponentGarbage map[string]opponentLedger

	// The rising floor of a survival game. survivalRaises mirrors the register's
	// count, guarded by e.mu. survivalKick re-arms runInput's raise clock, on the
	// game's start and every register echo, so it keeps phase with the stream.
	// soloRaises and soloRaised (rows) are the solo journal's, runInput only.
	// startedAt and survivalEnd are unix nanoseconds, 0 until known.
	survival       config.Survival
	survivalRaises int
	survivalKick   chan struct{}
	soloRaises     int
	soloRaised     int
	startedAt      atomic.Int64
	survivalEnd    atomic.Int64

	// Per sender, the cumulative totals last folded: events are folded as deltas,
	// so a replay or a missed event converges. Guarded by e.mu.
	eventTotals map[string]struct{ score, lines, team int }
	// Per sender, what their locks did (stats.go). Guarded by e.mu.
	eventStats map[string]config.PlayerStats

	Updates        chan EngineUpdate
	OnGameFinished func() // archives the game
	// OnStreamMsg, when set before Start, gets every message this engine's
	// game-stream consumers deliver; batchID is "" for a plain publish. Called
	// from the consumer goroutines: it must not block.
	OnStreamMsg func(ts time.Time, subject string, payload []byte, batchID string)

	js       jetstream.JetStream
	ctx      context.Context
	cancelFn context.CancelFunc
	// Wake-ups for runInput, all cap 1: moves queued, board changed, level
	// changed (new gravity interval), garbage owed.
	moveReady    chan struct{}
	cellUpdated  chan struct{}
	levelChanged chan struct{}
	applyGarbage chan struct{}

	// Test seams, nil in production. Between a gated transform's projection and its
	// publish.
	testHookBeforeGatedCommit func(op string)
	// Between a crew collapse's projection and its first publish, off the lock.
	testHookBeforeCoopClearPublish func()
	// Between a shared-board lock's landing being decided and its publish.
	testHookBeforeLockPublish func()

	// runInput only; tests shorten lockDelay before Start.
	lockDelay time.Duration
	lockState lockDelayState

	// The player's moves, oldest first; unbounded, nothing is dropped.
	bufferedMu    sync.Mutex
	bufferedMoves []MoveType

	// Publish to echo round trips (rtt.go).
	rttMu       sync.Mutex
	rttPending  map[uint64]time.Time // batch's first sequence to publish time
	lastEchoSeq uint64               // highest own-board sequence delivered
	rttNanos    atomic.Int64         // latest measurement

	// The step pipeline (pipeline.go), guarded by e.mu. echoField holds the
	// consumer's deliveries only (nil before Start). inflight is oldest first;
	// inflightCells counts the in-flight writes per cell. pipeTouched is every
	// cell written since the pipeline was last idle, for the repair to project
	// again. pipeBroken: a step was lost, with the piece before it in
	// pipeRollback. pipeChanged (cap 1) signals a resolved step, pipeRepair
	// (cap 1) a drained broken pipeline.
	publishMode   atomic.Int32
	inflightLimit atomic.Int32 // batches in flight before queued moves wait and coalesce
	echoField     *game.Playfield
	inflight      []*inflightStep
	inflightCells map[game.CellPos]int
	pipeTouched   map[game.CellPos]bool
	pipeBroken    bool
	pipeRollback  game.Piece
	pipeHeld      bool     // moves are held behind a full pipeline and go out together
	pieceFrozen   MoveType // the barrier being committed (MoveHardDrop, MoveHold), else a step value
	lastReplayLen int      // moves the last repair replayed: a barrier it deferred goes behind them
	batchesTaken  atomic.Int64
	pipeReplay    []MoveType // player moves of the steps behind a lost one, for the repair to replay
	pipeChanged   chan struct{}
	pipeRepair    chan struct{}
	// The optimistic mode's sequence prediction: the highest stream sequence
	// delivered to any consumer, the predicted sequence per in-flight cell, and
	// that of the last in-flight message. The last two are guarded by e.mu.
	streamSeqSeen    atomic.Uint64
	inflightSeq      map[game.CellPos]uint64
	pipePredictedEnd uint64
	// Test seams, nil in production: before an async step's batch is sent (on
	// runInput), and before its ack is folded in (on the ack goroutine).
	testHookBeforeStepSend    func(updates []natspkg.CellUpdate)
	testHookBeforeStepResolve func()
}

// New creates an engine; Start begins the game. teamIdx and teamSlot matter in
// teams mode only.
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
	e.level.Store(game.MinLevel)
	e.setMode(mode)
	e.inflightLimit.Store(DefaultInflightLimit)
	return e
}

// Start reads the game's meta and board and starts the engine's goroutines.
func (e *Engine) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	e.ctx = ctx
	e.cancelFn = cancel
	e.started.Store(true)

	meta, _, joinSeq, err := natspkg.FetchGameMetaAndLastSeq(ctx, e.js, e.gameID)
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
		// A raised row must be clearable.
		e.garbageHoles = max(e.garbageHoles, config.MinSurvivalHoles)
	}
	e.randomGarbageHoles = meta.RandomGarbageHoles && e.garbageHoles > 0
	e.guidelineGarbage = meta.GuidelineGarbage
	e.bag = meta.Bag.Normalized()
	e.visibleRowStart = config.VisibleRowStart
	e.seed = meta.Seed
	e.seatsPerBoard = meta.SeatsPerPlayfield()
	e.splitPieces = meta.SplitsPieces()
	e.redealLocked(nil)
	if e.gameMode == config.ModeCompetitive {
		e.pieceIdx.Store(meta.PieceIdx) // a shared board's seats each start their own
	}
	e.playfield = game.NewPlayfieldWithHeight(meta.BoardWidth(), meta.BoardHeight())
	e.echoField = game.NewPlayfieldWithHeight(e.playfield.Width, e.playfield.Height)
	e.ackedField = e.playfield
	if e.solo() {
		e.ackedField = game.NewPlayfieldWithHeight(e.playfield.Width, e.playfield.Height)
	}

	// A player snapshots the board, which seeds the CAS expectations and the
	// garbage owed, and consumes from just past it. A spectator consumes from the
	// start: the replay animates the game so far, then follows it live.
	var startSeq uint64
	if e.initialMode != ModeSpectator {
		// With the board, this player's last line_clear: the totals of a rejoin.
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
			maxSeq = max(maxSeq, c.Seq)
			if c.Row < 0 {
				// Garbage owed here waits on applyGarbage until runInput starts.
				e.captureRegisterSnapshot(ctx, "", c.Subject, c.Payload, c.Seq)
				continue
			}
			data, _ := game.UnmarshalCell(c.Payload)
			for _, pf := range []*game.Playfield{e.playfield, e.echoField, e.ackedField} {
				pf.Apply(c.Row, c.Col, data, c.Seq)
			}
			// Starts the idle clock of pieces left behind by players now gone.
			e.notePeerCell(game.CellPos{Row: c.Row, Col: c.Col}, data, c.Seq, time.Now())
		}

		e.hadActivePiece = e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
		startSeq = maxSeq + 1
	}

	go e.runConsumer(ctx, e.ackedField, e.cellFilterSubject(), "", startSeq)

	if e.gameMode == config.ModeCompetitive {
		if e.opponentPlayerID != "" {
			e.startOpponentConsumer(ctx, e.opponentPlayerID)
		}
		go e.runRosterConsumer(ctx)
	}

	// The other teams' boards. A spectator's own board is team 0's.
	if e.gameMode == config.ModeTeams {
		for t := range e.teamCount {
			if t != e.teamIdx {
				e.startTeamBoardConsumer(ctx, t)
			}
		}
	}

	go e.runEventsConsumer(ctx)
	go e.runMetaConsumer(ctx)
	go e.runCountdownConsumer(ctx)

	// Only spectators watch the others' lost writes.
	if e.initialMode == ModeSpectator {
		go e.runFlashConsumer(ctx)
	}

	if meta.Status == config.GameStatusInProgress {
		e.noteGameStarted(meta)
	}
	if e.getMode() == ModePlayer {
		if meta.Status == config.GameStatusInProgress && !e.HasActivePiece() {
			e.spawnPiece(ctx, false)
		}
		go e.runInput(ctx)
	}

	return nil
}

// Stop ends every goroutine of the engine.
func (e *Engine) Stop() {
	if e.cancelFn != nil {
		e.cancelFn()
	}
}

// Playfield returns a deep copy of the board.
func (e *Engine) Playfield() *game.Playfield {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.playfield.Clone()
}

func (e *Engine) Started() bool { return e.started.Load() }

// WatchdogSpawns counts the pieces the piece-less watchdog had to force.
func (e *Engine) WatchdogSpawns() int64 { return e.watchdogSpawns.Load() }

// SpawnUnblocks counts the times a stale piece was cleared out of the spawn box.
func (e *Engine) SpawnUnblocks() int64 { return e.spawnUnblocks.Load() }

// AwaitingSpawn reports the gap between the player's own hard drop and the next
// piece. Moves made in it are held in order for that piece, so the UI may
// dispatch them at once.
func (e *Engine) AwaitingSpawn() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.awaitSpawn
}

// lockEchoGrace is how long an own lock's echo is waited for before the
// watchdog may respawn.
const lockEchoGrace = 3 * time.Second

// noteLockSent runs after the engine's own lock publishes. If the piece is off
// the board, its lock-in is on its way back on the echo: the watchdog stands
// down, and after an own drop the queued moves wait for the next piece.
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

// HasActivePiece reports whether the player's piece is on the board; it is not
// between a lock and the next spawn.
func (e *Engine) HasActivePiece() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
}

// BoardSnapshot is a deep copy of a board with what a UI needs to draw it.
type BoardSnapshot struct {
	Width        int
	Height       int
	VisibleStart int
	Rows         []game.Row
}

// snapshotLocked copies a board. e.mu held.
func (e *Engine) snapshotLocked(pf *game.Playfield) BoardSnapshot {
	return BoardSnapshot{
		Width:        pf.Width,
		Height:       pf.Height,
		VisibleStart: e.visibleRowStart,
		Rows:         game.CloneRows(pf.Rows),
	}
}

// Snapshot returns the own board.
func (e *Engine) Snapshot() BoardSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(e.playfield)
}

// OpponentSnapshots returns the opponents' boards by player ID, or TeamBoardKey.
func (e *Engine) OpponentSnapshots() map[string]BoardSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]BoardSnapshot, len(e.opponentPlayfields))
	for k, pf := range e.opponentPlayfields {
		out[k] = e.snapshotLocked(pf)
	}
	return out
}

// TeamBoardKey is the key of a team's board in OpponentSnapshots.
func TeamBoardKey(team int) string { return "team-" + strconv.Itoa(team) }

// startTeamBoardConsumer follows another team's board.
func (e *Engine) startTeamBoardConsumer(ctx context.Context, team int) {
	e.followBoard(ctx, TeamBoardKey(team),
		game.NewPlayfieldWithHeight(config.TeamBoardWidth(e.teamSize, e.extraCols), config.TeamBoardHeight(e.teamSize, e.extraRows)),
		config.TeamPlayfieldFilter(e.gameID, team),
		func(row, col int) string { return config.TeamCellSubject(e.gameID, team, row, col) },
		config.TeamGarbageSubject(e.gameID, team), config.TeamTxnSubject(e.gameID, team))
}

// startOpponentConsumer follows an opponent's board.
func (e *Engine) startOpponentConsumer(ctx context.Context, oppID string) {
	e.followBoard(ctx, oppID,
		game.NewPlayfieldWithHeight(config.StandardWidth, config.StandardHeight),
		config.CompetitivePlayfieldFilter(e.gameID, oppID),
		func(row, col int) string { return config.CompetitiveCellSubject(e.gameID, oppID, row, col) },
		config.CompetitiveGarbageSubject(e.gameID, oppID), config.CompetitiveTxnSubject(e.gameID, oppID))
}

// followBoard registers another board under key, once, and consumes it: from a
// snapshot, or from the start for a spectator (see Start) or when the snapshot
// cannot be had.
func (e *Engine) followBoard(ctx context.Context, key string, pf *game.Playfield, filter string, cellSubject func(row, col int) string, registers ...string) {
	e.mu.Lock()
	_, exists := e.opponentPlayfields[key]
	if !exists {
		e.opponentPlayfields[key] = pf
	}
	e.mu.Unlock()
	if exists {
		return
	}

	var startSeq uint64
	if e.initialMode != ModeSpectator {
		cells, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, append(boardCellSubjects(pf, cellSubject), registers...))
		if err != nil {
			log.Printf("fetch board state of %s: %v", key, err)
		} else {
			var maxSeq uint64
			for _, c := range cells {
				maxSeq = max(maxSeq, c.Seq)
				if c.Row < 0 {
					e.captureRegisterSnapshot(ctx, key, c.Subject, c.Payload, c.Seq)
					continue
				}
				data, _ := game.UnmarshalCell(c.Payload)
				e.mu.Lock()
				pf.Apply(c.Row, c.Col, data, c.Seq)
				e.mu.Unlock()
			}
			startSeq = maxSeq + 1
		}
	}
	go e.runConsumer(ctx, pf, filter, key, startSeq)
}

// boardCellSubjects lists the subjects of a board's cells.
func boardCellSubjects(pf *game.Playfield, cellSubject func(row, col int) string) []string {
	subjects := make([]string, 0, pf.Height*pf.Width+3)
	for r := range pf.Height {
		for c := range pf.Width {
			subjects = append(subjects, cellSubject(r, c))
		}
	}
	return subjects
}

func (e *Engine) GameID() string   { return e.gameID }
func (e *Engine) PlayerID() string { return e.playerID }
func (e *Engine) Score() int       { return int(e.score.Load()) }
func (e *Engine) Level() int       { return int(e.level.Load()) }

func (e *Engine) PlayerCount() int { return e.playerCount }

// TeamScores returns every team's score, by team index.
func (e *Engine) TeamScores() []int {
	ts := make([]int, e.TeamCount())
	for i := range ts {
		ts[i] = int(e.teamScores[i].Load())
	}
	return ts
}

// TeamLevels returns every team's level, by team index.
func (e *Engine) TeamLevels() []int {
	tl := make([]int, e.TeamCount())
	for i := range tl {
		tl[i] = game.Level(int(e.teamLines[i].Load()))
	}
	return tl
}

// OwnLines is the lines this player's own pieces cleared.
func (e *Engine) OwnLines() int { return int(e.ownClearLines.Load()) }

// OwnScore is the points this player's own locks earned.
func (e *Engine) OwnScore() int { return int(e.ownScore.Load()) }

// AchievedLevel is the level of this engine's line total.
func (e *Engine) AchievedLevel() int {
	return game.Level(int(e.totalLines.Load()))
}

// refreshLevel recomputes the level from the line total and, when it changed,
// tells the UI and the gravity clock.
func (e *Engine) refreshLevel() {
	newLevel := e.AchievedLevel()
	if int64(newLevel) != e.level.Load() {
		e.level.Store(int64(newLevel))
		e.emitUpdate(EngineUpdate{Kind: UpdateLevel, Level: newLevel})
		signal(e.levelChanged)
	}
}

func (e *Engine) emitTeamStats() {
	e.emitUpdate(EngineUpdate{Kind: UpdateTeamStats, TeamScores: e.TeamScores(), TeamLevels: e.TeamLevels()})
}

func (e *Engine) Mode() Mode                { return e.getMode() }
func (e *Engine) GameMode() config.GameMode { return e.gameMode }

// InitialMode is the mode the engine was created with: a player who topped out
// still joined as one.
func (e *Engine) InitialMode() Mode { return e.initialMode }

func (e *Engine) getMode() Mode  { return Mode(e.mode.Load()) }
func (e *Engine) setMode(m Mode) { e.mode.Store(int32(m)) }

func (e *Engine) MoveLeft()  { e.dispatch(MoveLeft) }
func (e *Engine) MoveRight() { e.dispatch(MoveRight) }
func (e *Engine) MoveDown()  { e.dispatch(MoveDown) }
func (e *Engine) RotateCW()  { e.dispatch(RotateCW) }
func (e *Engine) RotateCCW() { e.dispatch(RotateCCW) }
func (e *Engine) Rotate180() { e.dispatch(Rotate180) }
func (e *Engine) HardDrop()  { e.dispatch(MoveHardDrop) }

// Hold swaps the falling piece with the hold slot (attemptHold).
func (e *Engine) Hold() { e.dispatch(MoveHold) }

// dispatch queues a player's move for runInput. Never blocks, never drops one.
func (e *Engine) dispatch(m MoveType) {
	if e.getMode() == ModePlayer {
		e.queueMoves(math.MaxInt, m)
	}
}

// queueMoves puts moves into the queue at index at, the end if it is shorter, and
// wakes runInput. Safe under e.mu.
func (e *Engine) queueMoves(at int, moves ...MoveType) {
	e.bufferedMu.Lock()
	e.bufferedMoves = slices.Insert(e.bufferedMoves, min(at, len(e.bufferedMoves)), moves...)
	e.bufferedMu.Unlock()
	signal(e.moveReady)
	e.emitUpdate(EngineUpdate{Kind: UpdateBufferedMoves})
}

// signal wakes the reader of a cap-1 channel; one pending wake-up is enough, and
// one sent before the reader starts is kept.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// lockUnless and unlockUnless take and release e.mu for a function whose caller
// may hold it already.
func (e *Engine) lockUnless(held bool) {
	if !held {
		e.mu.Lock()
	}
}

func (e *Engine) unlockUnless(held bool) {
	if !held {
		e.mu.Unlock()
	}
}

// BufferedMoves returns the moves not yet taken, oldest first.
func (e *Engine) BufferedMoves() []MoveType {
	e.bufferedMu.Lock()
	defer e.bufferedMu.Unlock()
	return slices.Clone(e.bufferedMoves)
}

// sharedBoard reports whether the board belongs to a crew or a team: cells are
// owned by Cell.PlayerIdx, collisions are CanPlaceCoop's.
func (e *Engine) sharedBoard() bool {
	return e.gameMode == config.ModeCooperative || e.gameMode == config.ModeTeams
}

// canPlace is the board's collision rule for this seat's piece.
func (e *Engine) canPlace(p game.Piece, pf *game.Playfield) bool {
	if e.sharedBoard() {
		return game.CanPlaceCoop(p, pf, e.playerIdx)
	}
	return game.CanPlace(p, pf)
}

func (e *Engine) cellSubject(row, col int) string {
	switch e.gameMode {
	case config.ModeCooperative:
		return config.CoopCellSubject(e.gameID, row, col)
	case config.ModeTeams:
		return config.TeamCellSubject(e.gameID, e.teamIdx, row, col)
	}
	return config.CompetitiveCellSubject(e.gameID, e.playerID, row, col)
}

// cellFilterSubject covers the board's cells, and its registers where it has any.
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

// boardRegisterSubjects returns the garbage and txn registers, nil on a board
// that has none.
func (e *Engine) boardRegisterSubjects() []string {
	if e.gameMode == config.ModeCooperative && !e.survivalRegisters() {
		return nil
	}
	return []string{e.garbageSubject(), e.txnSubject()}
}

func (e *Engine) garbageSubject() string {
	switch e.gameMode {
	case config.ModeCooperative:
		return config.CoopGarbageSubject(e.gameID)
	case config.ModeTeams:
		return config.TeamGarbageSubject(e.gameID, e.teamIdx)
	}
	return config.CompetitiveGarbageSubject(e.gameID, e.playerID)
}

// survivalRegisters reports a crew's board with a rising floor: raised through
// the garbage register and applied through the gate, once among the crew, and
// its clears and vacates take the gate too. A crew of one raises on its journal
// (solo.go); its spectators decide by the seat count as well.
func (e *Engine) survivalRegisters() bool {
	return e.survival != config.SurvivalNone && e.gameMode == config.ModeCooperative && e.playerCount > 1
}

// noteGameStarted records the game's start, once, and starts the rising floor's
// clock. Called on every in-progress meta.
func (e *Engine) noteGameStarted(meta config.GameMeta) {
	first := e.gameStarted.CompareAndSwap(false, true)
	at := meta.StartedAt
	if at.IsZero() {
		at = time.Now()
	}
	e.startedAt.CompareAndSwap(0, at.UnixNano())
	if first && e.survival != config.SurvivalNone {
		signal(e.survivalKick)
	}
}

func (e *Engine) Survival() config.Survival { return e.survival }

// SurvivalRaises is how many times the floor has risen.
func (e *Engine) SurvivalRaises() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.solo() {
		return e.soloRaises
	}
	return e.survivalRaises
}

// Survived is how long the game has run, up to its end for this engine.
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

// snapshotSubjects lists the own board's cells and registers.
func (e *Engine) snapshotSubjects() []string {
	return append(boardCellSubjects(e.playfield, e.cellSubject), e.boardRegisterSubjects()...)
}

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

// orderedCellKeys returns a batch's cells in publish order: active, then locked,
// then empty, each by (row, col).
//
// A batch commits at once but is delivered message by message, and lock-in fires
// when a player's active-cell count hits zero. So:
//   - a moving piece never has zero active cells, and no false lock-in fires;
//   - a lock fires lock-in once, on its last vacate, with every landed cell in
//     place: a line it completes is found at that lock.
//
// The same holds for the pieces a collapse or a raise carries.
func orderedCellKeys(m map[game.CellPos]game.Cell) []game.CellPos {
	return slices.SortedFunc(maps.Keys(m), func(a, b game.CellPos) int {
		return cmp.Or(
			cmp.Compare(cellCategory(m[a]), cellCategory(m[b])),
			cmp.Compare(a.Row, b.Row),
			cmp.Compare(a.Col, b.Col))
	})
}

// diffCells returns the projected cells that differ from the board. e.mu held.
func diffCells(cur []game.Row, projected map[int]game.Row) map[game.CellPos]game.Cell {
	out := make(map[game.CellPos]game.Cell)
	for r, row := range projected {
		for c, cell := range row.Cells {
			if cell != cur[r].Cells[c] {
				out[game.CellPos{Row: r, Col: c}] = cell
			}
		}
	}
	return out
}

// changedCells is diffCells for a whole board, headroom included. Pass a
// snapshot, or hold e.mu.
func changedCells(cur, projected []game.Row) map[game.CellPos]game.Cell {
	return diffCells(cur, maps.Collect(slices.All(projected)))
}

func (e *Engine) emitUpdate(u EngineUpdate) {
	select {
	case e.Updates <- u:
	default:
	}
}

// tapMsg hands a delivered message to OnStreamMsg. Call it without e.mu.
func (e *Engine) tapMsg(msg jetstream.Msg) {
	var ts time.Time
	if md, err := msg.Metadata(); err == nil {
		ts = md.Timestamp
		e.noteStreamSeq(md.Sequence.Stream)
	}
	if e.OnStreamMsg != nil {
		e.OnStreamMsg(ts, msg.Subject(), msg.Data(), msg.Headers().Get(batchIDHeader))
	}
}

// emitFullBoardRerender repaints every visible row after a bulk change, which
// also covers row updates the lossy channel dropped.
func (e *Engine) emitFullBoardRerender() {
	rows := make([]int, 0, e.playfield.Height-e.visibleRowStart)
	for r := e.visibleRowStart; r < e.playfield.Height; r++ {
		rows = append(rows, r)
	}
	e.emitUpdate(EngineUpdate{Kind: UpdateLineClear, ChangedRows: rows})
}

// transitionToSpectator ends the game for this engine. A win already decided
// stands: a top-out can still be in progress when the last opponent goes first.
func (e *Engine) transitionToSpectator(won bool) {
	if won {
		e.wonGame.Store(1)
	} else if !e.wonGame.CompareAndSwap(0, 2) && e.wonGame.Load() == 1 {
		return
	}
	e.survivalEnd.CompareAndSwap(0, time.Now().UnixNano()) // stops Survived's clock
	e.setMode(ModeGameOver)
	e.emitUpdate(EngineUpdate{Kind: UpdateGameOver, Won: won})
}

// GameOutcome is this player's verdict; over is false while the game runs for
// them. An eliminated team member's loss may still turn into a win.
func (e *Engine) GameOutcome() (won, over bool) {
	switch e.wonGame.Load() {
	case 1:
		return true, true
	case 2:
		return false, true
	}
	return false, false
}

// spawnPiece publishes the next piece of the queue. locked: the caller holds e.mu.
func (e *Engine) spawnPiece(ctx context.Context, locked bool) {
	e.lockUnless(locked)
	if e.eliminatedPlayers[e.playerID] {
		e.unlockUnless(locked) // out: no path may spawn for us again
		return
	}
	p := e.spawnPositionLocked(e.seqNow().Piece(e.pieceIdx.Load()))
	if !e.canPlace(p, e.playfield) {
		if !game.CanPlace(p, e.playfield) {
			e.endSpawnDeferralLocked()
			e.handleTopOut(ctx, true)
			e.unlockUnless(locked)
			return
		}
		// Only another player's falling piece is in the way: wait for it to pass
		// rather than top out.
		if e.deferSpawnLocked(ctx, p) {
			e.unlockUnless(locked)
			return
		}
	}
	e.endSpawnDeferralLocked()
	e.holdUsed = false
	e.spawnGen.Add(1)
	e.resetPieceScoring()

	affected := e.sweepRowsLocked(e.playfield, affectedRowsUnion(nil, &p)) // cells of ours left behind go with the spawn
	cells := diffCells(e.playfield.Rows, e.playfield.ProjectMove(affected, &p, e.playerIdx))
	seqs := e.decidedSeqsLocked(cells)
	e.unlockUnless(locked)
	if e.sharedBoard() {
		// A spawn must land, or the player has no piece: seats spawning at once
		// race for the headroom, so it is merge-retried, unlike a player's move.
		if committed, _ := e.publishMergeRetry(ctx, cells, seqs, p.Cells(), locked, nil); !committed {
			// Not landed: retry it like a deferred spawn, and leave hadActivePiece
			// false, or the next echo would lock in a piece that never was.
			e.lockUnless(locked)
			if !e.spawnPending {
				log.Printf("engine %s: spawn deferred (its publish did not land)", e.playerID)
				e.spawnPending, e.spawnDeferredSince = true, time.Now()
			}
			e.unlockUnless(locked)
			return
		}
	} else {
		e.publishProjectedCells(ctx, cells, seqs, p.Cells(), nil, locked)
	}

	// Set after the publish wrote the piece through: before it, an echo could see
	// "had a piece, none now" and fire a false lock-in. Not setting it here would
	// miss the lock-in of a piece dropped before its own echo.
	e.lockUnless(locked)
	e.hadActivePiece = true
	e.awaitSpawn = false
	e.unlockUnless(locked)
	// Release the moves held for this piece. Queued gravity was the last piece's.
	e.dropQueuedGravity()
	signal(e.moveReady)
}

// spawnBlocker is the other seats' cells under a deferred spawn, at the
// sequences they were last written, and since when they are unchanged.
type spawnBlocker struct {
	cells map[game.CellPos]uint64
	since time.Time
}

// deferSpawnLocked keeps a spawn waiting behind another player's falling piece;
// false means the way is clear. Blockers not rewritten for spawnBlockedAfter are
// nobody's live piece (falling, shifting and locking all rewrite) and are
// vacated at those sequences, so a cell written meanwhile fails the batch. After
// spawnHoldRelease the moves held for this piece are dropped with a flash. e.mu
// is held, through the vacate's round trip too.
func (e *Engine) deferSpawnLocked(ctx context.Context, p game.Piece) bool {
	now := time.Now()
	if !e.spawnPending {
		log.Printf("engine %s: spawn deferred (cells covered by another player's active piece)", e.playerID)
		e.spawnPending, e.spawnDeferredSince = true, now
	}
	blockers := e.foreignActiveUnderLocked(p)
	if !maps.Equal(e.spawnBlock.cells, blockers) {
		e.spawnBlock = spawnBlocker{cells: blockers, since: now}
	} else if held := now.Sub(e.spawnBlock.since); held >= e.spawnBlockedAfter {
		vac := e.stalePieceCellsLocked(blockers)
		log.Printf("engine %s: spawn box held %s by %d cell(s) nobody has moved: vacating their piece, %d cell(s)", e.playerID, held.Round(time.Millisecond), len(blockers), len(vac))
		e.spawnUnblocks.Add(1)
		e.spawnBlock = spawnBlocker{}
		if e.vacateCells(ctx, vac, true) && game.CanPlaceCoop(p, e.playfield, e.playerIdx) {
			return false
		}
	}
	if e.awaitSpawn && now.Sub(e.spawnDeferredSince) >= e.spawnHoldRelease {
		e.awaitSpawn = false
		if n := e.dropQueued(func(m MoveType) bool { return m != MoveGravity }); n > 0 {
			log.Printf("engine %s: spawn deferred for %s: %d held move(s) let go", e.playerID, now.Sub(e.spawnDeferredSince).Round(time.Millisecond), n)
			e.emitCASFlash(p.Cells(), nil)
		}
	}
	return true
}

// endSpawnDeferralLocked forgets a deferral. e.mu held.
func (e *Engine) endSpawnDeferralLocked() {
	e.spawnPending = false
	e.spawnDeferredSince = time.Time{}
	e.spawnBlock = spawnBlocker{}
}

// stalePieceCellsLocked returns every cell of the pieces the blockers belong to,
// emptied, so a stale piece is vacated whole. e.mu held.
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

// pieceKey is the piece an active cell says it is part of.
func pieceKey(c game.Cell) game.Cell {
	return game.Cell{Active: true, PieceType: c.PieceType, Orientation: c.Orientation, AnchorRow: c.AnchorRow, AnchorCol: c.AnchorCol, PlayerIdx: c.PlayerIdx}
}

// foreignActiveUnderLocked returns the other seats' active cells under p, which
// is on the board, with their sequences. e.mu held.
func (e *Engine) foreignActiveUnderLocked(p game.Piece) map[game.CellPos]uint64 {
	out := make(map[game.CellPos]uint64, 4)
	for _, c := range p.Cells() {
		if cell := e.playfield.Rows[c[0]].Cells[c[1]]; cell.Active && cell.PlayerIdx != e.playerIdx {
			out[cellPos(c)] = e.playfield.CellLastSeq(c[0], c[1])
		}
	}
	return out
}

func cellPos(c [2]int) game.CellPos { return game.CellPos{Row: c[0], Col: c[1]} }

// spawnPositionLocked is where a piece enters play: on a shared board, the
// seat's own spawn point among the seats present now, the group centred. No
// roster pushed counts every seat. e.mu held.
func (e *Engine) spawnPositionLocked(pt game.PieceType) game.Piece {
	p := game.SpawnPiece(pt, config.StandardWidth)
	if e.sharedBoard() {
		p.Col += config.SharedSpawnOffsetAmong(e.seatSlot(), e.presentSlotsLocked(), e.seatsPerBoard, e.extraCols)
	}
	return p
}

// attemptHold swaps the falling piece with the one in the slot, or with the next
// of the queue when it is empty (pieceIdx then advances). One hold per piece
// from the queue. The swap is one CAS batch like any move: lost, it is dropped
// and flashed and the slot is unchanged. No-op when the incoming piece has no
// room.
func (e *Engine) attemptHold(ctx context.Context) {
	if e.settleBarrier(ctx, MoveHold) {
		return
	}
	e.mu.Lock()
	p := e.playfield.ActivePieceForPlayer(e.playerIdx)
	if !e.hold || e.holdUsed || e.seqNow() == nil || p == nil {
		e.mu.Unlock()
		return
	}
	fromQueue := !e.hasHeld
	incoming := e.heldPiece
	if fromQueue {
		incoming = e.seqNow().Piece(e.pieceIdx.Load() + 1)
	}
	np := e.spawnPositionLocked(incoming)
	if !e.canPlace(np, e.playfield) {
		e.mu.Unlock()
		return
	}
	affected := e.sweepRowsLocked(e.playfield, affectedRowsUnion(p, &np))
	cells := diffCells(e.playfield.Rows, e.playfield.ProjectMove(affected, &np, e.playerIdx))
	seqs := e.decidedSeqsLocked(cells)
	e.mu.Unlock()

	if !e.publishProjectedCells(ctx, cells, seqs, p.Cells(), nil, false) {
		return
	}

	e.mu.Lock()
	e.heldPiece, e.hasHeld, e.holdUsed = p.Type, true, true
	e.spawnGen.Add(1)
	e.resetPieceScoring()
	e.mu.Unlock()
	e.dropQueuedGravity() // the queued rows were the swapped-out piece's
	if fromQueue {
		e.pieceIdx.Add(1)
		go e.publishPieceIdxUpdate(e.pieceIdx.Load())
	}
	e.emitUpdate(EngineUpdate{Kind: UpdateHold})
}

// retrySpawnIfPending retries a deferred spawn, and is the piece-less watchdog:
// the lock-in edge needs a message to fire, so a player whose spawn was lost, or
// whose edge was missed, would wait forever on a silent board. Two housekeeping
// ticks without a piece force the spawn of the same pieceIdx. Runs on runInput.
func (e *Engine) retrySpawnIfPending(ctx context.Context) {
	if !e.gameStarted.Load() {
		return // still counting down
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.getMode() != ModePlayer {
		return
	}
	if e.playfield.ActivePieceForPlayer(e.playerIdx) != nil {
		e.endSpawnDeferralLocked()
		e.pieceLessTicks = 0
		return
	}
	if e.spawning || (e.lockInFlight && time.Since(e.lockSentAt) < lockEchoGrace) {
		// The next piece is already on its way: spawning here would make a second
		// one, and the real lock-in would never fire.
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
func (e *Engine) TeamSize() int  { return e.teamSize }

// TeamCount is 0 outside teams mode.
func (e *Engine) TeamCount() int {
	if e.gameMode != config.ModeTeams {
		return 0
	}
	return config.NormalizeTeamCount(e.teamCount)
}

func (e *Engine) ExtraColumns() int { return e.extraCols }
func (e *Engine) ExtraRows() int    { return e.extraRows }
func (e *Engine) LineGoal() int     { return e.lineGoal }

// TeamNames is nil when the teams go by their letters.
func (e *Engine) TeamNames() []string   { return e.teamNames }
func (e *Engine) TeamName(t int) string { return config.TeamName(e.teamNames, t) }
func (e *Engine) VisibleRowStart() int  { return e.visibleRowStart }

func (e *Engine) IsEliminated(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.eliminatedPlayers[id]
}

// PlayerScores is every player's cumulative own score, folded from the events.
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

// SplitPieces reports whether the piece types are dealt out between the seats.
func (e *Engine) SplitPieces() bool { return e.splitPieces }

// PieceSetForSlot returns the piece types a slot of this playfield draws from,
// nil without a split or for an absent slot.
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

// seatSlot is this seat's slot on its playfield.
func (e *Engine) seatSlot() int {
	if e.gameMode == config.ModeTeams {
		return e.teamSlot
	}
	return e.playerIdx
}

func (e *Engine) seqNow() *rng.Sequence { return e.seq.Load() }

func (e *Engine) HoldEnabled() bool { return e.hold }

// HeldPiece returns the piece in the hold slot, if any.
func (e *Engine) HeldPiece() (game.PieceType, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.heldPiece, e.hasHeld
}

// HoldUsed reports whether the hold is spent until the next piece of the queue.
func (e *Engine) HoldUsed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.holdUsed
}

func (e *Engine) ShowGhost() bool { return !e.noGhost }

// ShowHeadroom reports whether the rows above the playfield are drawn.
func (e *Engine) ShowHeadroom() bool { return e.showHeadroom }

// GarbageHoles is the number of holes per garbage row (0: solid).
func (e *Engine) GarbageHoles() int { return e.garbageHoles }

// RandomGarbageHoles reports whether each row of a raise draws its own holes.
func (e *Engine) RandomGarbageHoles() bool { return e.randomGarbageHoles }

// GuidelineGarbage reports whether clears attack by the Guideline table.
func (e *Engine) GuidelineGarbage() bool { return e.guidelineGarbage }

func (e *Engine) Bag() config.Bag { return e.bag }

// NextPieces returns the pieces after the current one, in play order.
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

// handleTopOut ends the game for this player. locked: the caller holds e.mu.
func (e *Engine) handleTopOut(ctx context.Context, locked bool) {
	if e.gameMode == config.ModeTeams {
		e.handleTeamTopOut(ctx, locked)
		return
	}
	subject, data := e.gameOverEvent()
	switch {
	case e.individual:
		// Every engine decides the winner when this event comes back in stream
		// order (handleGameEvent). Until then play stops.
		e.setMode(ModeGameOver)
	case e.gameMode == config.ModeCooperative && e.lineGoal > 0:
		// The crew fell short of its goal: nobody wins.
		e.decideOutcome(nil, -1, locked)
	default:
		e.transitionToSpectator(false)
	}

	// Retried: every peer's ending depends on this event. The crew's topper also
	// finishes the game, as does every peer that sees the event; in competitive
	// the last player standing does.
	go func() {
		e.publishWithRetry(ctx, subject, data)
		if e.gameMode == config.ModeCooperative {
			e.transitionGameToFinished(ctx)
		}
	}()
}

// gameOverEvent is this player's game_over. Its totals carry the points of the
// last locks, which no other event has announced.
func (e *Engine) gameOverEvent() (subject string, data []byte) {
	data, _ = json.Marshal(GameEvent{
		Kind:       EventGameOver,
		PlayerID:   e.playerID,
		Team:       e.teamIdx,
		Score:      int(e.score.Load()),
		Level:      e.AchievedLevel(),
		PieceCount: e.pieceIdx.Load(),
		TotalScore: int(e.ownScore.Load()),
		TotalLines: int(e.ownClearLines.Load()),
	})
	return config.EventKindSubject(e.gameID, string(EventGameOver), e.playerID), data
}

// publishWithRetry publishes one message, retrying for publishRetryFor or until
// the engine stops.
func (e *Engine) publishWithRetry(ctx context.Context, subject string, data []byte) {
	deadline := time.Now().Add(publishRetryFor)
	pause := 250 * time.Millisecond
	for attempt := 1; ; attempt++ {
		_, err := e.js.Publish(ctx, subject, data)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			log.Printf("engine %s: publish %s: giving up after %d attempts: %v", e.playerID, subject, attempt, err)
			return
		}
		log.Printf("engine %s: publish %s: attempt %d failed, retrying: %v", e.playerID, subject, attempt, err)
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
		pause = min(pause*2, 5*time.Second)
	}
}

const publishRetryFor = time.Minute

// handleTeamTopOut takes this player out while the team plays on: the piece is
// vacated and the event sent. Every engine decides the game from those events.
func (e *Engine) handleTeamTopOut(ctx context.Context, locked bool) {
	e.lockUnless(locked)
	// Before the vacate, whose zero active cells must not read as a lock-in.
	e.hadActivePiece = false
	hadPiece := e.playfield.ActivePieceForPlayer(e.playerIdx) != nil
	e.eliminatedPlayers[e.playerID] = true
	e.eliminatedTeam[e.playerID] = e.teamIdx
	e.unlockUnless(locked)
	if hadPiece {
		e.vacateOwnTeamPiece(ctx, locked)
	}

	subject, data := e.gameOverEvent()
	if _, err := e.js.Publish(ctx, subject, data); err != nil {
		go e.publishWithRetry(ctx, subject, data) // no engine can end the game without it
	}
	e.transitionToSpectator(false) // flips to won if the team prevails
	e.emitUpdate(EngineUpdate{
		Kind:               UpdatePlayerEliminated,
		EliminatedPlayerID: e.playerID,
		Team:               e.teamIdx,
	})
}

// transitionGameToFinished marks the game finished in its meta and has it
// archived. Retried: another writer can move the meta between fetch and publish,
// and a game left in_progress is never archived.
func (e *Engine) transitionGameToFinished(ctx context.Context) {
	const maxAttempts = 10
	for attempt := range maxAttempts {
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
		if meta.Status != config.GameStatusFinished && meta.Status != config.GameStatusArchived {
			meta.Status = config.GameStatusFinished
			meta.FinishedAt = time.Now()
			data, _ := json.Marshal(meta)
			if err := natspkg.PublishMeta(context.Background(), e.js, e.gameID, data, metaSeq); err != nil {
				log.Printf("transition to finished: CAS retry (attempt %d): %v", attempt, err)
				continue
			}
		}
		// Archiving is CAS-protected, so duplicate calls are safe.
		if e.OnGameFinished != nil {
			go e.OnGameFinished()
		}
		return
	}
	log.Printf("transition to finished: gave up after %d attempts", maxAttempts)
}

// finishGame finishes the game's meta from a seated engine: whoever decided the
// game may be gone, and the meta's CAS lets one through.
func (e *Engine) finishGame(ctx context.Context) {
	if e.initialMode == ModePlayer && e.js != nil {
		go e.transitionGameToFinished(ctx)
	}
}

// publishProjectedCells publishes cells as one atomic batch, each expecting its
// sequence in seqs (decidedSeqsLocked; nil: the replica's now), and writes it
// through on commit. A lost race drops the batch and flashes flashCells (nil: no
// flash); targetCells is where a lost step of the piece wanted to be. Reports
// whether it committed.
func (e *Engine) publishProjectedCells(ctx context.Context, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, flashCells, targetCells [][2]int, locked bool) bool {
	if len(cells) == 0 {
		return true
	}
	if e.solo() {
		e.publishLocal(ctx, cells, locked)
		return true
	}
	keys := orderedCellKeys(cells)
	err := e.commitBatch(ctx, e.buildBatch(keys, cells, seqs, locked), keys, cells, locked)
	if errors.Is(err, natspkg.ErrCASFailure) {
		e.emitCASFlash(flashCells, targetCells)
	} else if err != nil {
		log.Printf("publish batch: %v", err)
	}
	return err == nil
}

// commitBatch publishes the batch of keys and writes it through on commit.
func (e *Engine) commitBatch(ctx context.Context, updates []natspkg.CellUpdate, keys []game.CellPos, cells map[game.CellPos]game.Cell, locked bool) error {
	t0 := time.Now()
	seq, err := natspkg.PublishMoveAtomically(ctx, e.js, updates)
	if err == nil {
		e.trackRTT(t0, seq, len(updates))
		e.applyPublishedCells(keys, cells, seq, locked)
	}
	return err
}

// decidedSeqsLocked is what a batch computed off the acked replica must expect.
// Taken in the same hold as the projection: a peer's write applied between the
// two would give a fresh sequence, and the batch would commit over it. Cells a
// step in flight has written are left to buildStepUpdates. e.mu held.
func (e *Engine) decidedSeqsLocked(cells map[game.CellPos]game.Cell) map[game.CellPos]uint64 {
	seqs := make(map[game.CellPos]uint64, len(cells))
	for k := range cells {
		if e.inflightCells[k] == 0 {
			seqs[k] = e.playfield.CellLastSeq(k.Row, k.Col)
		}
	}
	return seqs
}

// applyPublishedCells writes a committed batch through into the replica without
// waiting for its echo, so the next write never races our own last one. locked:
// the caller holds e.mu.
func (e *Engine) applyPublishedCells(keys []game.CellPos, cells map[game.CellPos]game.Cell, commitSeq uint64, locked bool) {
	if commitSeq == 0 {
		return
	}
	e.lockUnless(locked)
	applyBatch(e.playfield, keys, cells, commitSeq)
	e.unlockUnless(locked)
}

// applyBatch applies a committed batch to pf. A batch's messages have consecutive
// sequences, up to commitSeq. The echo is then a no-op (Playfield.Apply).
func applyBatch(pf *game.Playfield, keys []game.CellPos, cells map[game.CellPos]game.Cell, commitSeq uint64) {
	for i, k := range keys {
		pf.Apply(k.Row, k.Col, cells[k], commitSeq-uint64(len(keys)-1-i))
	}
}

// publishProjectedCellsNoCAS publishes cells without expectations, for writes
// that are the new truth. Past the server's batch limit it goes out as several
// batches, still in orderedCellKeys order.
func (e *Engine) publishProjectedCellsNoCAS(ctx context.Context, cells map[game.CellPos]game.Cell) {
	if e.solo() {
		e.publishLocal(ctx, cells, false)
		return
	}
	for keys := range slices.Chunk(orderedCellKeys(cells), gatedBatchLimit) {
		updates := make([]natspkg.CellUpdate, len(keys))
		for i, k := range keys {
			updates[i] = e.cellUpdate(k, cells[k])
		}
		t0 := time.Now()
		seq, err := natspkg.PublishCellsAtomicallyNoCAS(ctx, e.js, updates)
		if err != nil {
			log.Printf("publish batch (no-cas): %v", err)
			return
		}
		e.trackRTT(t0, seq, len(updates))
		e.applyPublishedCells(keys, cells, seq, false)
	}
}

// buildBatch builds the batch of keys, each expecting its sequence in seqs, or
// else the replica's. locked: the caller holds e.mu.
func (e *Engine) buildBatch(keys []game.CellPos, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, locked bool) []natspkg.CellUpdate {
	e.lockUnless(locked)
	defer e.unlockUnless(locked)
	updates := make([]natspkg.CellUpdate, len(keys))
	for i, k := range keys {
		updates[i] = e.cellUpdate(k, cells[k])
		updates[i].ExpectLastSeq = e.expectedSeqLocked(k, seqs)
	}
	return updates
}

// cellUpdate is the message writing c at k, its expectation left to the caller.
func (e *Engine) cellUpdate(k game.CellPos, c game.Cell) natspkg.CellUpdate {
	data, _ := c.Marshal()
	return natspkg.CellUpdate{Subject: e.cellSubject(k.Row, k.Col), Payload: data}
}

// expectedSeqLocked is k's sequence in seqs, or else the replica's. e.mu held.
func (e *Engine) expectedSeqLocked(k game.CellPos, seqs map[game.CellPos]uint64) uint64 {
	if seq, ok := seqs[k]; ok {
		return seq
	}
	return e.playfield.CellLastSeq(k.Row, k.Col)
}

// lockFoot is the settled cell right under a lock's landing, as it was when the
// landing was decided.
type lockFoot struct {
	pos  game.CellPos
	cell game.Cell
	seq  uint64
}

// pieceIntent is what a write of the piece on a shared board was decided on. A
// rejected write is made again only while the stream still holds it (stale).
//
// seqs are the sequences of then, not of when the batch is built: a peer's
// transform applied in between would match and guard nothing.
//
// gated: behind the txn gate, a lock standing on the stack also asserts that no
// transform committed since (txnSeq). Its own cells may not show a raise, when
// holes come up into the landing and a look-alike cell under it.
type pieceIntent struct {
	piece   game.Piece
	landing game.Piece
	foot    *lockFoot
	seqs    map[game.CellPos]uint64
	gated   bool
	txnSeq  uint64
}

// movedCell is what told that a write's board has moved: a cell and its sequence
// of then, or the txn register (txn). A hard drop waits for the replica to pass
// it (awaitMoved).
type movedCell struct {
	pos game.CellPos
	seq uint64
	txn bool
}

// intentLocked is the intent of the write taking piece to landing; settles: it
// locks there. Nil on a board nobody else writes. e.mu held, in the hold the
// landing was computed in.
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
	for _, c := range append(piece.Cells(), landing.Cells()...) {
		in.seqs[cellPos(c)] = e.playfield.CellLastSeq(c[0], c[1])
	}
	return in
}

// stale returns the first thing the stream no longer holds as the write was
// decided on, nil if it may be made again:
//   - the txn register: a transform committed since;
//   - the footing, by content and sequence: the stack can move and leave a cell
//     that looks the same;
//   - a cell of the piece: it was moved or taken off, and writing it again would
//     put a second copy on the board;
//   - a settled cell in the landing.
//
// Another seat's active cell in the landing is refetchAndMerge's to report.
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
		if pos := cellPos(c); latest[pos] != own {
			return &movedCell{pos: pos, seq: in.seqs[pos]}
		}
	}
	for _, c := range in.landing.Cells() {
		if pos := cellPos(c); latest[pos].Occupied && !latest[pos].Active {
			return &movedCell{pos: pos, seq: in.seqs[pos]}
		}
	}
	return nil
}

// expectFooting sets the footing's one expectation: its own sequence or, behind
// the gate, the txn register's, which covers it (only transforms change settled
// cells).
func (e *Engine) expectFooting(u *natspkg.CellUpdate, lock *pieceIntent, seq uint64) {
	if lock != nil && lock.gated {
		u.Expect, u.ExpectSubject, u.ExpectLastSeq = natspkg.ExpectForSubject, e.txnSubject(), lock.txnSeq
		return
	}
	u.Expect, u.ExpectSubject, u.ExpectLastSeq = natspkg.ExpectOwnSubject, "", seq
}

// gatedBoard reports a shared board whose transforms take the txn gate.
func (e *Engine) gatedBoard() bool {
	return !e.solo() && (e.gameMode == config.ModeTeams || e.survivalRegisters())
}

// transformOpenFor bounds transformOpen, in case the consumer restarted inside
// the batch.
const transformOpenFor = 2 * time.Second

// transformOpenLocked reports a peer's transform delivered only in part: the
// board is neither the old one nor the new, and no lock may be decided on it.
// e.mu held.
func (e *Engine) transformOpenLocked() bool {
	return e.transformOpen != "" && time.Since(e.transformOpenAt) < transformOpenFor
}

// lockFootingLocked picks the lowest settled cell right under the landing. The
// cells a lock writes do not show a clear beneath them, and the piece would
// settle in the air; any clear at or below the footing changes its cell. Nil on
// the floor. e.mu held.
func (e *Engine) lockFootingLocked(landing game.Piece) *lockFoot {
	pf := e.playfield
	cells := landing.Cells()
	var best *lockFoot
	for _, c := range cells {
		r, col := c[0]+1, c[1]
		if r >= pf.Height {
			return nil
		}
		under := pf.Rows[r].Cells[col]
		if under.Occupied && !under.Active && !slices.Contains(cells, [2]int{r, col}) && (best == nil || r > best.pos.Row) {
			best = &lockFoot{pos: game.CellPos{Row: r, Col: col}, cell: under, seq: pf.CellLastSeq(r, col)}
		}
	}
	return best
}

// publishMergeRetry publishes the seat's own cells on a shared board where the
// write should land in spite of the others: a lost race refetches the cells and
// tries again (refetchAndMerge). Given up, it flashes flashCells.
//
// lock is the intent of a write of the piece, nil for any other; a lock's footing
// is asserted in the batch. seqs is what the first attempt expects (nil: the
// intent's, else the replica's). moved: the board has changed under the piece,
// nothing was written and it is still falling.
func (e *Engine) publishMergeRetry(ctx context.Context, cells map[game.CellPos]game.Cell, seqs map[game.CellPos]uint64, flashCells [][2]int, locked bool, lock *pieceIntent) (committed bool, moved *movedCell) {
	if len(cells) == 0 {
		return true, nil
	}
	if e.solo() {
		e.publishLocal(ctx, cells, locked)
		return true, nil
	}
	var foot *lockFoot
	if lock != nil {
		foot = lock.foot
		if seqs == nil {
			seqs = lock.seqs
		}
	}
	if foot != nil {
		if _, written := cells[foot.pos]; written {
			foot = nil // the batch writes it, which guards it already
		} else {
			cells[foot.pos] = foot.cell
		}
	}
	keys := orderedCellKeys(cells)
	updates, sent := e.buildBatch(keys, cells, seqs, locked), keys
	if foot != nil {
		e.expectFooting(&updates[slices.Index(keys, foot.pos)], lock, foot.seq)
	}

	const maxRetries = 16
	for attempt := 0; ; attempt++ {
		err := e.commitBatch(ctx, updates, sent, cells, locked)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, natspkg.ErrCASFailure) {
			log.Printf("publish batch: %v", err)
			return false, nil
		}
		if attempt == maxRetries {
			log.Printf("publish batch: gave up after %d retries", maxRetries)
			e.emitCASFlash(flashCells, nil)
			return false, nil
		}
		if attempt > 0 {
			// Offset per player, so two retry loops do not stay in lockstep.
			time.Sleep(min(time.Duration(attempt+e.playerIdx)*200*time.Microsecond, 2*time.Millisecond))
		}
		var blocked, ok bool
		updates, sent, blocked, moved, ok = e.refetchAndMerge(ctx, keys, cells, lock, foot)
		if !ok || moved != nil {
			return false, moved
		}
		if blocked {
			// A piece is published whole or not at all.
			log.Printf("engine %s: publish batch: our cells are taken on the stream (another player's piece, or the stack), step dropped", e.playerID)
			e.emitCASFlash(flashCells, nil)
			return false, nil
		}
		if len(sent) == 0 || (foot != nil && len(sent) == 1 && sent[0] == foot.pos) {
			return true, nil // the stream already has it all
		}
	}
}

// refetchAndMerge rebuilds a rejected batch on the stream's latest cells, with
// their sequences as expectations. moved: the write's intent is stale and nothing
// is built. Otherwise a cell is ours, except:
//   - another seat's active cell is never written or vacated; blocked, if ours
//     was going there;
//   - a copy of another seat's piece is dropped: their live one is elsewhere;
//   - a cell already as we want it is skipped, not to bump its sequence;
//   - a settled cell is never written through or vacated; blocked likewise.
//
// blocked is for the caller to drop the write whole. foot stays in the batch as
// it is, its expectation refreshed. ok is false when the fetch failed.
func (e *Engine) refetchAndMerge(ctx context.Context, keys []game.CellPos, cells map[game.CellPos]game.Cell, lock *pieceIntent, foot *lockFoot) (merged []natspkg.CellUpdate, mergedKeys []game.CellPos, blocked bool, moved *movedCell, ok bool) {
	fetch := slices.Clone(keys)
	if lock != nil {
		// Every cell the write was decided on.
		for _, c := range append(lock.piece.Cells(), lock.landing.Cells()...) {
			if pos := cellPos(c); !slices.Contains(fetch, pos) {
				fetch = append(fetch, pos)
			}
		}
	}
	subjects := make([]string, len(fetch))
	for i, k := range fetch {
		subjects[i] = e.cellSubject(k.Row, k.Col)
	}
	if lock != nil && lock.gated {
		subjects = append(subjects, e.txnSubject())
	}
	msgs, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, subjects)
	if err != nil {
		return nil, nil, false, nil, false
	}
	latest := make(map[game.CellPos]game.Cell, len(msgs))
	latestSeq := make(map[game.CellPos]uint64, len(msgs))
	var txnSeq uint64
	for _, m := range msgs {
		if m.Row < 0 {
			txnSeq = m.Seq
			continue
		}
		c, err := game.UnmarshalCell(m.Payload)
		if err != nil {
			return nil, nil, false, nil, false
		}
		pos := game.CellPos{Row: m.Row, Col: m.Col}
		latest[pos], latestSeq[pos] = c, m.Seq
	}
	if lock != nil {
		if moved = lock.stale(latest, latestSeq, txnSeq, e.playerIdx); moved != nil {
			return nil, nil, false, moved, true
		}
	}

	for _, k := range keys {
		lc, want := latest[k], cells[k]
		u := e.cellUpdate(k, want)
		u.ExpectLastSeq = latestSeq[k]
		switch {
		case foot != nil && k == foot.pos:
			e.expectFooting(&u, lock, latestSeq[k])
		case lc.Active && lc.PlayerIdx != e.playerIdx:
			blocked = blocked || want != (game.Cell{})
			continue
		case want.Active && want.PlayerIdx != e.playerIdx:
			log.Printf("engine %s: merge dropped a copy of seat %d's piece at (%d,%d)", e.playerID, want.PlayerIdx, k.Row, k.Col)
			continue
		case want == lc:
			continue
		case lc.Occupied && !lc.Active:
			blocked = blocked || want != (game.Cell{})
			continue
		}
		merged = append(merged, u)
		mergedKeys = append(mergedKeys, k)
	}
	return merged, mergedKeys, blocked, nil, true
}

// coopTransformMaxAttempts bounds a collapse's recomputes. A fast crewmate keeps
// moving the cells it carries, and giving up leaves full rows and scores nothing.
const coopTransformMaxAttempts = 12

// publishCoopTransform publishes the crew board's collapse as one CAS batch.
// project returns the rows it leaves, false when nothing is left to do. A lost
// race projects again off a fresh snapshot, never merges: the collapse carries the
// other seats' pieces, and a stale copy beside the live one would duplicate it.
// Reports whether it committed.
func (e *Engine) publishCoopTransform(ctx context.Context, project func(pf *game.Playfield) (rows []game.Row, ok bool)) bool {
	for attempt := range coopTransformMaxAttempts {
		var pf *game.Playfield
		if attempt == 0 {
			pf = e.Playfield()
		} else {
			select {
			case <-time.After(gatedRetryBackoff(attempt)):
			case <-ctx.Done():
				return false
			}
			var err error
			if pf, _, _, _, err = e.fetchBoardSnapshot(ctx); err != nil {
				log.Printf("engine %s: coop transform: refetch: %v", e.playerID, err)
				return false
			}
		}
		rows, ok := project(pf)
		if !ok {
			return false
		}
		cells := changedCells(pf.Rows, rows)
		if e.solo() {
			e.publishLocal(ctx, cells, false)
			return true
		}
		if hook := e.testHookBeforeCoopClearPublish; hook != nil && attempt == 0 {
			hook()
		}
		keys := orderedCellKeys(cells)
		seqs := make(map[game.CellPos]uint64, len(keys))
		for _, k := range keys {
			seqs[k] = pf.CellLastSeq(k.Row, k.Col)
		}
		err := e.commitBatch(ctx, e.buildBatch(keys, cells, seqs, false), keys, cells, false)
		if err == nil {
			return true
		}
		if !errors.Is(err, natspkg.ErrCASFailure) {
			log.Printf("engine %s: coop transform: %v", e.playerID, err)
			return false
		}
	}
	log.Printf("engine %s: coop transform: gave up after %d attempts", e.playerID, coopTransformMaxAttempts)
	return false
}

// emitCASFlash tells the local player, and the spectators, that a write of theirs
// was dropped. flashCells are the cells to flash, targetCells where a lost step
// was going. Does not take e.mu: some callers hold it.
func (e *Engine) emitCASFlash(flashCells, targetCells [][2]int) {
	if e.getMode() != ModePlayer || len(flashCells) == 0 {
		return
	}
	e.emitUpdate(EngineUpdate{
		Kind:             UpdateCASFlash,
		FlashCells:       flashCells,
		FlashTargetCells: targetCells,
		FlashPlayerIdx:   e.playerIdx,
	})
	e.publishFlash(flashCells)
}

// FlashMessage is a lost write's flash as broadcast to spectators.
type FlashMessage struct {
	PlayerIdx int      `json:"pi"`
	Team      int      `json:"tm,omitempty"`
	Cells     [][2]int `json:"c"`
}

// publishFlash broadcasts over core NATS: transient, and only spectators listen.
func (e *Engine) publishFlash(cells [][2]int) {
	if e.js == nil {
		return // transport-less (tests, previews)
	}
	nc := e.js.Conn()
	if nc == nil {
		return
	}
	data, _ := json.Marshal(FlashMessage{PlayerIdx: e.playerIdx, Team: e.teamIdx, Cells: cells})
	_ = nc.Publish(config.FlashSubject(e.gameID, e.playerID), data)
}

// runFlashConsumer (spectators only) shows every player's flashes.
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
	// a shared board's seats each have their own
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

// runRosterConsumer starts following every opponent as they join.
func (e *Engine) runRosterConsumer(ctx context.Context) {
	e.consume(ctx, config.RosterSubject(e.gameID, "*"), 0, func(msg jetstream.Msg) {
		subject := msg.Subject()
		if id := subject[strings.LastIndexByte(subject, '.')+1:]; id != e.playerID {
			e.startOpponentConsumer(ctx, id)
		}
	})
}

// consume hands handle every message of filter from startSeq on (0: the start),
// until ctx is done.
func (e *Engine) consume(ctx context.Context, filter string, startSeq uint64, handle func(jetstream.Msg)) {
	ch, cancel, err := natspkg.NewOrderedConsumer(ctx, e.js, natspkg.OrderedConsumerConfig{
		Stream:        config.GameStream(e.gameID),
		FilterSubject: filter,
		StartSeq:      startSeq,
	})
	if err != nil {
		log.Printf("consumer of %s: %v", filter, err)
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
			handle(msg)
		}
	}
}
