# Jetris — Implementation Plan

This document is the authoritative implementation guide for Claude Code. It contains
everything needed to implement Jetris from scratch. The full design specification is
in `jetris-project-structure.md` (same directory); refer to it for rationale and
extended explanations. Gameplay mechanics (cooperative/competitive/teams modes, scoring,
gravity, line clears, game lifecycle) are defined in [`jetris-gameplays.md`](jetris-gameplays.md);
this plan defers to that document for gameplay behavior. This plan is structured to be
executed in strict phase order — each phase's packages are prerequisites for the next.

---

## Project Bootstrap

```bash
mkdir jetris && cd jetris
go mod init jetris
go get github.com/nats-io/nats.go
go get github.com/nats-io/nats.go/jetstream
go get github.com/synadia-io/orbit.go/natscontext
go get github.com/synadia-io/orbit.go/jetstreamext
go get github.com/google/uuid
go get gioui.org                                    # native UI
go get github.com/nats-io/nats-server/v2/server   # embedded server for tests only
```

> The native (Gio) UI in `internal/nativeui` is the sole front end. Gio is pure-Go
> (no external C libs) on macOS/Windows; Linux builds need X11/Wayland/EGL/Vulkan
> dev headers.

Create the full directory tree from Section 1 of the spec.

---

## Phase 1 — Leaf Packages (no NATS, no goroutines)

Implement these first. They have zero internal dependencies and are fully unit-testable
without any infrastructure.

### 1.1 `internal/config`

**File:** `internal/config/config.go`

Everything in one file. Implement in this order:

**Types:**
```go
type Config struct {
    NATSContext  string
    NATSURL      string // --server (overrides context)
    NATSUser     string
    NATSPassword string
}

type GameMode int
const (
    ModeCooperative GameMode = iota
    ModeCompetitive
    ModeTeams // String() == "teams"
)

// TeamCount is the number of teams in a teams-mode game. Team indices are
// 0 ("A") and 1 ("B").
const TeamCount = 2

type GameStatus string
const (
    GameStatusCreated    GameStatus = "created"
    GameStatusStarting   GameStatus = "starting"
    GameStatusInProgress GameStatus = "in_progress"
    GameStatusFinished   GameStatus = "finished"
    GameStatusArchived   GameStatus = "archived"
    GameStatusCancelled  GameStatus = "cancelled"
)

type GameMeta struct {
    GameID      string     `json:"game_id"`
    Mode        GameMode   `json:"mode"`
    PlayerCount int        `json:"player_count"`
    TeamSize    int        `json:"team_size,omitempty"` // teams mode: players per team (PlayerCount = TeamCount*TeamSize)
    ExtraColumns int       `json:"extra_columns,omitempty"` // shared boards: columns every seat beyond the first adds to the standard 10 (MinExtraColumns..MaxExtraColumns); absent = MaxExtraColumns, the historical full section per seat
    NextCount   int        `json:"next_count"`          // piece-preview size 0..MaxNextCount (see Phase 14); NOT omitempty — 0 is meaningful, pre-field metas unmarshal to 0
    Seed        uint64     `json:"seed"`
    Status      GameStatus `json:"status"`
    CreatorID   string     `json:"creator_id"`
    CreatedAt   time.Time  `json:"created_at"`
    StartedAt   time.Time  `json:"started_at,omitempty"`
    FinishedAt  time.Time  `json:"finished_at,omitempty"`
    Abandoned   bool       `json:"abandoned,omitempty"`
    PieceIdx    uint64     `json:"piece_idx"`
}
```

**Constants:**
```go
const (
    TotalRows              = 48   // max rows (supports competitive with many players: 24 + playerCount visible + 4 headroom)
    HeadroomRows           = 4
    VisibleRows            = 24   // base visible rows (cooperative default)
    VisibleRowStart        = 4    // base visible row start (cooperative; competitive adjusts per game)
    StandardWidth          = 10
    LobbyKVBucket          = "JETRIS_LOBBY"
    ChatStream             = "JETRIS_CHAT"
    LobbyChatGameID        = "lobby"                // reserved chat "game ID" for the lobby chat
    LobbyChatSubject       = "jetris.chat.lobby"  // = GameChatSubject(LobbyChatGameID)
    ChatMaxAge             = 7 * 24 * time.Hour
    ArchiveStream          = "JETRIS_ARCHIVE"
    ArchiveSubject         = "jetris.archive"
    LobbyEventsFilter      = "jetris.lobby.event.>" // core NATS lobby events (no stream); LobbyEventSubject(kind)
    InviteTTL              = 2 * time.Minute          // invitations at invites.<invitee>.<gameID> (LobbyInviteKey)

    PresenceHeartbeat      = 30 * time.Second
    PresenceTTL            = 5 * time.Minute          // per-key TTL on presence entries (KV LimitMarkerTTL); a client that stops beating self-expires

    // Abandoned-game detection (lobby.runAbandonedChecker)
    AbandonedCheckInterval    = 1 * time.Minute   // how often each client re-checks
    AbandonedIdleTimeout      = 1 * time.Minute   // in_progress: max stream silence
    AbandonedUnstartedTimeout = 15 * time.Minute  // created/starting: max age since CreatedAt
)

// CompetitiveVisibleRows returns the number of visible rows for a competitive
// game with the given player count: VisibleRows + playerCount (each extra player
// makes the board one row taller).
func CompetitiveVisibleRows(playerCount int) int {
    return VisibleRows + playerCount
}

// CompetitiveTotalRows returns the total rows (headroom + visible) for a
// competitive game with the given player count.
func CompetitiveTotalRows(playerCount int) int {
    return HeadroomRows + CompetitiveVisibleRows(playerCount)
}

// CompetitiveVisibleRowStart returns the first visible row index for a competitive
// game. Headroom is a constant, so this always equals HeadroomRows (4); the board
// grows taller per player rather than shifting the visible window down.
func CompetitiveVisibleRowStart(playerCount int) int {
    return HeadroomRows
}

// ExtraColumnsPerPlayer clamps a game's extra-columns setting to its legal
// range (MinExtraColumns..MaxExtraColumns). Zero — every meta, listing and
// archive record written before the setting — means the historical board: a
// full StandardWidth section per player, i.e. MaxExtraColumns.
func ExtraColumnsPerPlayer(extraCols int) int {
    if extraCols <= 0 {
        return MaxExtraColumns
    }
    return min(max(extraCols, MinExtraColumns), MaxExtraColumns)
}

// SharedBoardWidth returns the width of a board shared by players seats — the
// cooperative board (players = PlayerCount) or one team's (players =
// TeamSize): the standard 10 columns the first seat needs plus extraCols for
// every seat after it.
func SharedBoardWidth(players, extraCols int) int {
    return StandardWidth + max(players-1, 0)*ExtraColumnsPerPlayer(extraCols)
}

// SharedSpawnOffset returns the column a shared board's section'th seat spawns
// at, relative to the standard spawn column: the seats are one extraCols step
// apart, so every spawn box lands wholly on the board.
func SharedSpawnOffset(section, extraCols int) int {
    return max(section, 0) * ExtraColumnsPerPlayer(extraCols)
}

// TeamBoardWidth returns the width of one team's shared board: the standard 10
// columns plus extraCols per teammate beyond the first, like the cooperative
// board.
func TeamBoardWidth(teamSize, extraCols int) int {
    return SharedBoardWidth(teamSize, extraCols)
}

// TeamVisibleRows returns the visible rows for a team board. Like competitive,
// the board grows one row per garbage-producing player on the opposing team
// (which has teamSize players), leaving room for adversarial rows.
func TeamVisibleRows(teamSize int) int {
    return VisibleRows + teamSize
}

// TeamTotalRows returns the total rows (headroom + visible) for a team board.
func TeamTotalRows(teamSize int) int {
    return HeadroomRows + TeamVisibleRows(teamSize)
}

// TeamVisibleRowStart returns the first visible row index for a team board.
func TeamVisibleRowStart(teamSize int) int {
    return HeadroomRows
}
```

**Archive types:**
```go
type PlayerResult struct {
    PlayerID   string `json:"player_id"`
    Score      int    `json:"score"`
    Level      int    `json:"level,omitempty"` // level achieved at game end
    PieceCount uint64 `json:"piece_count"`
    Winner     bool   `json:"winner,omitempty"`
    Team       int    `json:"team,omitempty"` // teams mode: 0 = A, 1 = B
}

type ArchiveRecord struct {
    GameID      string         `json:"game_id"`
    Mode        GameMode       `json:"mode"`
    PlayerCount int            `json:"player_count"`
    Players     []PlayerResult `json:"players"`
    StartedAt   time.Time      `json:"started_at"`
    FinishedAt  time.Time      `json:"finished_at"`
    TotalScore  int            `json:"total_score,omitempty"` // cooperative mode only
    FinalLevel  int            `json:"final_level,omitempty"` // cooperative: shared level at game end
    TeamSize    int            `json:"team_size,omitempty"`   // teams mode
    ExtraColumns int           `json:"extra_columns,omitempty"` // shared boards: columns per seat beyond the first (GameMeta.ExtraColumns)
    WinningTeam int            `json:"winning_team"`          // teams mode: 0 or 1; -1 = draw or not a team game
    TeamScores  []int          `json:"team_scores,omitempty"` // teams mode: final score per team
    TeamLevels  []int          `json:"team_levels,omitempty"` // teams mode: final level per team
    Boards      []BoardPicture `json:"boards,omitempty"`      // end-of-game playfield snapshot(s)
    Chat        []ChatLine     `json:"chat,omitempty"`        // the game's chat history (last ArchiveChatCap = 200 lines), copied from the archiver's chat log before PurgeGameChat
}

// BoardPicture is the saved end-of-game state of one board (latest cell message
// per cell of the visible region). One per cooperative game, one per player for
// competitive, one per team for teams. BoardCell.Data is the raw cell message.
type BoardPicture struct {
    Label  string      `json:"label,omitempty"` // player ID, "Team A"/"Team B", or "" (cooperative)
    Idx    int         `json:"idx"`             // player/team index for coloring; -1 if n/a
    Width  int         `json:"w"`
    Height int         `json:"h"` // visible row count (row 0 = first visible row)
    Cells  []BoardCell `json:"cells,omitempty"`
}

type BoardCell struct {
    Row  int             `json:"r"`
    Col  int             `json:"c"`
    Data json.RawMessage `json:"d"`
}
```

**Subject builders** — implement all of these, producing the exact strings shown:
```go
func GameStream(gameID string) string
// → "JETRIS_GAME_" + gameID

func GameSubjectFilter(gameID string) string
// → "jetris.game." + gameID + ".>"

// The playfield is stored in NATS as ONE MESSAGE PER CELL (x/y position) —
// each cell of the board is its own subject, and the last message on that
// subject is the cell's current content.
//
// Cooperative, competitive and teams modes use ENTIRELY SEPARATE cell subject
// schemes — not one builder parameterised by playerID. A game is exactly one mode.
//
// Cooperative — single shared board, no player token (ownership in the payload
// via Cell.PlayerIdx; coop never filters cells by player):
func CoopCellSubject(gameID string, row, col int) string
// → "jetris.game." + gameID + ".playfield.cell." + strconv.Itoa(row) + "." + strconv.Itoa(col)
func CoopCellSubjectFilter(gameID string) string
// → "jetris.game." + gameID + ".playfield.cell.>"

// Competitive — per-player board scoped by player UUID:
func CompetitiveCellSubject(gameID, playerID string, row, col int) string
// → "jetris.game." + gameID + ".player." + playerID + ".playfield.cell." + strconv.Itoa(row) + "." + strconv.Itoa(col)
func CompetitiveCellSubjectFilter(gameID, playerID string) string
// → "jetris.game." + gameID + ".player." + playerID + ".playfield.cell.>"

// Teams — one shared board PER TEAM. Like the cooperative scheme the subject
// carries no player token (all teammates publish to and consume from the same
// cell subjects; per-cell ownership lives in the payload via Cell.PlayerIdx,
// which holds the GLOBAL roster index), but the board is scoped by team index
// so the two teams' boards are disjoint:
func TeamCellSubject(gameID string, team, row, col int) string
// → "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.cell." + strconv.Itoa(row) + "." + strconv.Itoa(col)
func TeamCellSubjectFilter(gameID string, team int) string
// → "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.cell.>"

// Per-board REGISTERS — every competitive/team board carries two single-subject
// registers under its playfield prefix, so board consumers and snapshot fetches
// cover cells AND registers with one widened "…playfield.>" filter. The GARBAGE
// register holds the cumulative garbage rows OWED to the board (CAS-added by
// attackers; payload {"total":N,"by":idx}); the TXN register holds the
// cumulative rows APPLIED plus the exactly-once gate for every bulk board
// transform (payload {"applied":N,"op":…,"topped":[…],"full":bool,"by":idx}).
// Cooperative boards have neither — coop has no garbage.
func CompetitiveGarbageSubject(gameID, playerID string) string
// → "jetris.game." + gameID + ".player." + playerID + ".playfield.garbage"
func CompetitiveTxnSubject(gameID, playerID string) string
// → "jetris.game." + gameID + ".player." + playerID + ".playfield.txn"
func CompetitivePlayfieldFilter(gameID, playerID string) string
// → "jetris.game." + gameID + ".player." + playerID + ".playfield.>"
func TeamGarbageSubject(gameID string, team int) string
// → "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.garbage"
func TeamTxnSubject(gameID string, team int) string
// → "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.txn"
func TeamPlayfieldFilter(gameID string, team int) string
// → "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.>"
func IsGarbageSubject(subject string) bool // suffix match on ".playfield.garbage"
func IsTxnSubject(subject string) bool     // suffix match on ".playfield.txn"
// Consumers branch on IsGarbageSubject/IsTxnSubject BEFORE the cell parse.

func MetaSubject(gameID string) string
// → "jetris.game." + gameID + ".meta"

func RosterSubject(gameID, playerID string) string
// → "jetris.game." + gameID + ".roster." + playerID

// Game events live on PER-KIND, PER-PLAYER subjects, so no event can ever
// overwrite an unrelated one — near-simultaneous events from different
// players, or a game_over followed by later events, each keep their own
// subject. Scoping the subject by kind AND
// sender bounds any loss to "an older event of the same kind from the same
// player", which the payloads are designed to tolerate: line_clear carries the
// sender's CUMULATIVE totals (a newer total subsumes a trimmed older one) and
// each player publishes at most one game_over. Stream order across subjects is
// still total, so every engine sees the same verdict order.
func EventKindSubject(gameID, kind, playerID string) string
// → "jetris.game." + gameID + ".events." + kind + "." + playerID
func EventsSubjectFilter(gameID string) string
// → "jetris.game." + gameID + ".events.>"

func CountdownSubject(gameID string) string
// → "jetris.game." + gameID + ".countdown"

func GameChatSubject(gameID string) string
// → "jetris.chat." + gameID (on the CHAT stream, not the game stream).
//   Lobby and game chat share one stream, distinguished purely by the
//   game-ID subject token
//   (the lobby uses the reserved ID LobbyChatGameID, "lobby"); the consumer
//   derives the scope via GameIDFromChatSubject(subject) ("" = lobby).

func LobbyPlayerKey(playerID string) string
// → "players." + playerID

func LobbyGameKey(gameID string) string
// → "games." + gameID
```

The archive subject is the `ArchiveSubject` const (`"jetris.archive"`), not a
builder function.

**Tests** (`internal/config/config_test.go`):
- Verify every subject builder returns the exact expected string for a known gameID/playerID/(row, col).
- Verify `CompetitiveCellSubject` produces the correct per-player subject, `CoopCellSubject` produces the shared subject with no player token, and `TeamCellSubject` produces the team-scoped subject (also with no player token); likewise for the `*CellSubjectFilter` builders, the register builders (`Competitive`/`TeamGarbageSubject`, `Competitive`/`TeamTxnSubject`, the `*PlayfieldFilter`s that cover cells + registers) with `IsGarbageSubject`/`IsTxnSubject` matching them, and the per-kind event builders (`EventKindSubject`, `EventsSubjectFilter`).
- Verify the team board-dimension helpers: `TeamBoardWidth(teamSize) == teamSize×10`, `TeamVisibleRows(teamSize) == 24+teamSize`, `TeamTotalRows`, `TeamVisibleRowStart == 4`.
- Verify `GameStream` produces a valid NATS stream name (alphanumeric + dash + underscore only, `strings.ContainsAny` check).

---

### 1.2 Player Name Validation (in `internal/config`)

Player identity is handled at runtime through the UI — no persistent identity file.
The player name entered in the UI is used as both the player ID and display name.
Add the following validation function to `internal/config/config.go`:

```go
// ValidatePlayerName checks that a player name is valid for use as a
// NATS subject token (and thus as a player ID).
func ValidatePlayerName(name string) error
```

Rules:
- Must be 1–32 characters
- Cannot contain `.`, ` ` (space), `*`, `>`, tab, newline, carriage return, or null

**Tests:** valid names pass, names with dots/spaces/wildcards are rejected, empty and
overly long names are rejected.

#### Lobby name-collision check (in `internal/lobby/presence.go`)

Login (`nativeui.App.doLogin`) calls `lobby.IsNameInUse(ctx, kv, name) (bool, error)`
after the shape validation. The function lists `players.*` keys in the lobby KV bucket
and returns true if any presence entry has a matching `Name`
(case-insensitive, whitespace-trimmed). A present key IS an active player —
stale entries self-expire via the presence TTL (below), so mere existence is the
liveness test and there is no `LastSeen` comparison. An empty bucket
(`jetstream.ErrNoKeysFound`) is treated as "no one in the lobby".

If `IsNameInUse` returns true (and the login was not forced), the login screen
shows a confirmation prompt. Its **Yes, join** button re-runs `doLogin` with
`force=true`, which skips the collision check and proceeds with `initLobby`.
**Cancel** clears the prompt so the player can pick a different name.

---

### 1.3 `internal/game`

Pure game logic. Six files. No imports from other internal packages.

#### `internal/game/piece.go`

The 7 standard piece types. Each piece is defined by a 4x4 bitmask for each of its
4 orientations. Store these as `[4][4][4]bool` tables or as `[][2]int` cell offset
tables — whichever you prefer. The `Cells()` method must return the (row, col) offsets
occupied by the piece at a given orientation relative to its anchor (top-left of
bounding box).

```go
type PieceType int
const (
    PieceI PieceType = iota
    PieceO
    PieceT
    PieceS
    PieceZ
    PieceJ
    PieceL
)

type Piece struct {
    Type        PieceType
    Orientation int    // 0–3, clockwise from spawn
    Row         int    // anchor row in playfield (0 = top of headroom)
    Col         int    // anchor column
}

// Cells returns (row, col) pairs of cells occupied by this piece.
// Each pair is relative to the playfield origin, not the anchor.
func (p Piece) Cells() [][2]int
```

Use the standard piece shapes:
- I: horizontal line of 4
- O: 2x2 square
- T: T-shape
- S, Z: S and Z skews
- J, L: J and L hooks

Spawn orientation 0 is the standard "spawn state" per Guideline.

#### `internal/game/row.go`

```go
type Cell struct {
    Occupied    bool      `json:"o,omitempty"`
    PieceType   PieceType `json:"t,omitempty"`
    Active      bool      `json:"a,omitempty"`
    Orientation int       `json:"r,omitempty"`
    AnchorRow   int       `json:"ar,omitempty"`
    AnchorCol   int       `json:"ac,omitempty"`
    PlayerIdx   int       `json:"pi,omitempty"` // which player's active piece (cooperative mode)
    Adversarial bool      `json:"g,omitempty"`  // permanent adversarial cell (competitive shrink); row can never be completed
}

// Marshal encodes the cell as JSON. An empty cell encodes as "{}" (every
// field is omitempty), which is the payload published to VACATE a cell.
func (c Cell) Marshal() ([]byte, error)        // json.Marshal
func UnmarshalCell(data []byte) (Cell, error)  // json.Unmarshal

// CellPos identifies one cell of the playfield by position. Used as the key
// of per-cell projection diffs and publish batches.
type CellPos struct {
    Row int
    Col int
}

// Row is the IN-MEMORY representation only — the playfield is stored in NATS
// as one message per cell, so Row never marshals to a NATS payload. (There is
// no Row.Marshal/UnmarshalRow.)
type Row struct {
    Cells []Cell `json:"cells"`
}

func NewRow(width int) Row        // empty row of the given width
func (r Row) Clone() Row          // deep copy (Cell is all scalars)
func (r Row) Equal(other Row) bool
func CloneRows(rows []Row) []Row  // deep copies, safe for concurrent reads
func (r Row) IsFull() bool        // all occupied, none active, no adversarial
func (r Row) IsEmpty() bool
```

The wire payload of a playfield message is a single `Cell` JSON. Key invariant:
**all Active cells belonging to the same piece carry identical Orientation,
AnchorRow, AnchorCol values**. This allows the piece to be reconstructed from
any single active cell. An empty (zero-value) cell marshals to `{}` — that is
the exact payload published to a cell's subject to vacate it.

#### `internal/game/playfield.go`

```go
type Playfield struct {
    Width   int
    Height  int        // total rows (headroom + visible); set at construction
    Rows    []Row      // length == Height
    LastSeq []uint64   // length == Width × Height, flat row-major (row*Width + col)
}

// seqIdx returns the flat LastSeq index of cell (row, col): row*pf.Width + col.
func (pf *Playfield) seqIdx(row, col int) int

// CellLastSeq returns the stream sequence of the last message applied to cell
// (row, col) — the per-subject CAS expectation for that cell.
func (pf *Playfield) CellLastSeq(row, col int) uint64

// NewPlayfield creates an empty playfield with the default TotalRows height.
func NewPlayfield(width int) *Playfield

// NewPlayfieldWithHeight creates an empty playfield with a specific height. The
// engine sizes playfields at runtime via this constructor: cooperative boards are
// width = playerCount × StandardWidth and height = HeadroomRows + VisibleRows;
// competitive boards are width = StandardWidth and height =
// CompetitiveTotalRows(playerCount).
func NewPlayfieldWithHeight(width, height int) *Playfield

// Apply updates the cell at (row, col) from a decoded cell message and records
// its stream sequence. It is the single reconciliation point for both the
// consumer echo and the engine's publish write-through: the message is applied
// only if its sequence is STRICTLY HIGHER than the cell's current LastSeq —
// a same-or-lower sequence (e.g. the consumer echo of a write the engine
// already wrote through) is a harmless no-op. Out-of-bounds positions are
// ignored.
func (pf *Playfield) Apply(row, col int, cell Cell, seq uint64)

// ActivePieceForPlayer returns the active piece belonging to the given playerIdx
// (matching Cell.PlayerIdx). Used in cooperative mode where two players' active
// pieces coexist on the same shared playfield. Returns nil if no active piece
// with that playerIdx is present.
func (pf *Playfield) ActivePieceForPlayer(playerIdx int) *Piece

// SetActivePieceForPlayer / ClearActiveCellsForPlayer mutate the playfield in
// place (SetActivePieceForPlayer clears the player's old active cells first).
// They are used by ProjectShrinkCascade (to probe candidate piece placements)
// and by unit-test setup; the engine itself still mutates e.playfield only via
// Apply. See the "State mutation invariant" note at the start of Phase 3.
func (pf *Playfield) SetActivePieceForPlayer(p Piece, playerIdx int)
func (pf *Playfield) ClearActiveCellsForPlayer(playerIdx int)

// Projection helpers compute the would-be NEW ROWS of a state change WITHOUT
// mutating pf. They stay row-oriented (the natural unit of game logic); the
// engine then DIFFS their output against the live board (diffCells /
// changedCells) and publishes only the per-cell messages that changed. pf is
// mutated only via Apply() — by the consumer on echo and by the publish
// write-through on commit.
func (pf *Playfield) ProjectMove(affectedRows []int, newPiece *Piece, playerIdx int) map[int]Row
func (pf *Playfield) ProjectLock(affectedRows []int, playerIdx int) map[int]Row
func (pf *Playfield) ProjectHardDrop(affectedRows []int, dest Piece, playerIdx int, lockOnLand bool) map[int]Row
func (pf *Playfield) ProjectClearRows(completed []int, shiftAnchors bool) []Row

// ProjectShrinkCascade is THE garbage-raise projection for every board shape —
// competitive private boards and shared team boards run the SAME semantics
// (competitive is simply the one-piece case): the locked stack shifts up by
// rowsToAdd and rowsToAdd permanent adversarial rows tagged causerIdx fill the
// bottom. Every falling piece on the board — whoever owns it — holds its
// on-screen position ("dropped into place") unless the risen stack, the new
// garbage, or another falling piece would overlap it, and then lifts by the
// MINIMUM rows that clear the conflict. Lifts CASCADE: pieces are resolved
// bottom-most first (ties broken by playerIdx for determinism), and a piece
// already lifted is an obstacle for the pieces above it, so a rising stack can
// push a whole column of stacked falling pieces upward — a piece is never
// merged ("crushed") into the risen stack. topped lists the players whose
// pieces could not be kept on the board (the only conflict-free lift would
// push a cell above row 0); their pieces are left unstamped and the engine
// eliminates them. boardFull is true when the shift pushed a LOCKED cell past
// the top of the board (the stack itself no longer fits): the engine
// eliminates the board's owner (competitive) or every remaining player on it
// (teams).
func (pf *Playfield) ProjectShrinkCascade(rowsToAdd, causerIdx int) ([]Row, []int, bool)

// AdversarialRowCount returns the number of contiguous bottom rows containing
// at least one adversarial cell. Garbage rows are permanent and bottom-anchored,
// so this count is monotonically non-decreasing ("≥1 adversarial cell" rather
// than "all cells" because a garbage row can permanently keep the holes a
// skipped shared-board overlay leaves behind). It is no longer a publish-path
// idempotency guard — exactly-once now comes from the txn register gate — but
// the agent uses it to detect a mid-placement garbage raise, and tests assert
// raise outcomes with it.
func (pf *Playfield) AdversarialRowCount() int
```

`ActivePieceForPlayer(playerIdx)` implementation: iterate rows `0..Height-1`, for each
row iterate cells. The first cell with `Active == true` and matching `PlayerIdx` gives
you the anchor, orientation, and type. Return immediately — don't scan further. The
piece type comes from PieceType if Active (note: the Cell.PieceType field is reused for
active pieces; it holds the type of the falling piece, not a locked piece). If
Occupied==true and Active==false, it's a locked cell, skip. If Active==true, it's a
falling piece cell.

#### `internal/game/rotation.go`

Implement SRS (Super Rotation System) wall kick tables. The standard SRS defines
5 kick positions to try for each rotation transition:

For J, L, S, T, Z pieces:
```
0→1: (0,0), (-1,0), (-1,+1), (0,-2), (-1,-2)
1→0: (0,0), (+1,0), (+1,-1), (0,+2), (+1,+2)
1→2: (0,0), (+1,0), (+1,-1), (0,+2), (+1,+2)
2→1: (0,0), (-1,0), (-1,+1), (0,-2), (-1,-2)
2→3: (0,0), (+1,0), (+1,+1), (0,-2), (+1,-2)
3→2: (0,0), (-1,0), (-1,-1), (0,+2), (-1,+2)
3→0: (0,0), (-1,0), (-1,-1), (0,+2), (-1,+2)
0→3: (0,0), (+1,0), (+1,+1), (0,-2), (+1,-2)
```

For I piece, separate kick table (see Guideline SRS).

```go
// Rotate applies a CW (clockwise==true) or CCW rotation to the piece,
// trying SRS wall kick offsets in order. Returns the rotated piece and
// true on success, or the original piece and false if all kicks fail.
func Rotate(p Piece, clockwise bool, pf *Playfield) (Piece, bool)
```

Kick offsets are (dRow, dCol). Try each: newPiece = piece with new orientation and
position adjusted by kick. Call CanPlace(newPiece, pf) — if true, return it.

#### `internal/game/collision.go`

```go
// CanPlace returns true if all cells of p are within bounds and not
// occupied by a locked cell in pf.
func CanPlace(p Piece, pf *Playfield) bool

// CanPlaceCoop returns true if all cells of p are within bounds and not
// occupied by a locked cell or by the OTHER player's active cells.
// Used in cooperative mode where both players' pieces coexist on the
// same playfield. ownPlayerIdx identifies the moving player so their
// own active cells are excluded from the collision check.
func CanPlaceCoop(p Piece, pf *Playfield, ownPlayerIdx int) bool

// HardDropDestination returns the lowest valid position for p by
// repeatedly attempting dRow=+1 until collision.
func HardDropDestination(p Piece, pf *Playfield) Piece

// HardDropDestinationCoop is like HardDropDestination but uses CanPlaceCoop so
// the other player's active cells are treated as obstacles.
func HardDropDestinationCoop(p Piece, pf *Playfield, ownPlayerIdx int) Piece
```

Bounds: row in [0, pf.Height), col in [0, pf.Width).
Collision: any cell at that (row, col) has Occupied==true and Active==false.

`HardDropDestination`: start from p's current position. Move down one row at a time,
checking `CanPlace` on the piece moved down one row. When the moved-down piece cannot
be placed, return the current p.

#### `internal/game/lineclear.go`

```go
// CompletedRows returns indices of rows where all cells have Occupied==true
// and Active==false (fully locked, no active piece cells).
func CompletedRows(pf *Playfield) []int

// Mode scoring is computed inline in the lock-in handler (consumer.go
// handleLockIn): cooperative adds playerCount×lines, competitive adds the line
// count. There is no separate guideline-score helper. See jetris-gameplays.md.

// Level: 1 at the start, one more every 10 lines cleared, 15 at most —
// the Tetris Worlds rule (game.MinLevel, MaxLevel, LinesPerLevel), the
// same in every mode.
//   level = min(1 + totalLinesCleared / 10, 15)
func Level(totalLinesCleared int) int

// GravityInterval: the Tetris Worlds speed curve at the (1-based) level,
// exactly — neither rounded nor floored; the top two levels are faster
// than a 60 Hz frame and the engine moves several rows per batch there.
//   seconds per row = (0.8 − (L − 1) × 0.007)^(L − 1)
//   Level 1: 1000ms, level 2: 793ms, ... level 13: 18.2ms, level 14: 11.4ms,
//   level 15: 7.06ms.
func GravityInterval(level int) time.Duration
```

Gravity intervals (the Tetris Worlds curve, harddrop.com/wiki/Tetris_Worlds, exact — shown to the tenth of a millisecond):
```
1:1000ms 2:793ms 3:617.8ms 4:472.7ms 5:355.2ms 6:262.0ms 7:189.7ms 8:134.7ms
9:93.9ms 10:64.2ms 11:43.0ms 12:28.2ms 13:18.2ms 14:11.4ms 15:7.06ms
```

**Tests for `internal/game`:**
- `Cells()` for every piece type and orientation returns the correct cell coordinates.
- `CanPlace` rejects pieces out of bounds or overlapping locked cells.
- `CanPlaceCoop` rejects pieces overlapping locked cells or the other player's active cells, but allows overlapping own active cells.
- `HardDropDestination` lands on the correct row with a tower of occupied cells.
- `Rotate` applies SRS kicks correctly — every kick of both tables re-derived from the Guideline's published (x, y) table, plus a T-spin triple and an I floor kick as behavioural checks (the 4th/5th kicks).
- `CompletedRows` correctly identifies full rows. (Mode scoring is not a `game` function; it is computed inline in `handleLockIn` — competitive adds the line count, cooperative adds `playerCount` per line. See `jetris-gameplays.md`.)
- `GravityInterval(1)==1000ms`, `GravityInterval(2)==793ms`, … `GravityInterval(15)==7.059ms` (to the microsecond); a level outside 1..15 reads as the nearer bound; `Level(0)==1`, `Level(10)==2`, `Level(200)==15`.
- `Cell.Marshal()` and `UnmarshalCell()` round-trip correctly for occupied and active cells, and the empty cell encodes as exactly `{}` (the vacate payload) and decodes back to the zero `Cell`.
- `ActivePieceForPlayer()` returns only the piece matching the given playerIdx on a shared playfield with two active pieces (and nil when no active piece for that player is present).
- `SetActivePieceForPlayer()` clears only the matching player's active cells before placing new ones, leaving the other player's active cells intact.
- `Playfield.Apply()` updates the cell content and `CellLastSeq(row, col)`; a same-sequence re-apply is a no-op and a strictly higher sequence overwrites (the per-cell seq rules the write-through/echo convergence relies on).
- `ProjectShrinkCascade()` (`cascadeshrink_test.go`) — table-driven over the cascade-lift semantics: a piece with no conflict holds its row while the locked stack shifts up and the causer-tagged garbage fills the bottom; a conflicting piece is pushed up by exactly the minimum (1-row and multi-row rises); a lifted piece cascades the piece above it upward; a piece squeezed off the top comes back in `topped` (and is left unstamped) with `boardFull` false; locked rows pushed past the top set `boardFull`.
- `AdversarialRowCount()` (`teamshrink_test.go`) counts only the contiguous bottom garbage rows, including rows hollowed by the shared-board skip artifact and rows sitting under a locked stack.

---

### 1.4 `internal/rng`

**File:** `internal/rng/rng.go`

```go
import "math/rand/v2"

type Sequence struct {
    seed uint64
}

func New(seed uint64) *Sequence {
    return &Sequence{seed: seed}
}

// Piece returns the piece type at the given index using a seekable PCG.
// This must be deterministic: New(seed).Piece(N) == New(seed).Piece(N) always.
// Use a 7-bag randomiser: index/7 gives the bag number, index%7 gives position in bag.
// Shuffle each bag using the PCG seeded with (seed ^ bagNumber).
func (s *Sequence) Piece(index uint64) game.PieceType
```

**7-bag implementation:**
```go
func (s *Sequence) Piece(index uint64) game.PieceType {
    bag := index / 7
    pos := index % 7
    // Seed the bag's RNG with a deterministic value derived from seed and bag number
    src := rand.NewPCG(s.seed, bag)
    r := rand.New(src)
    pieces := [7]game.PieceType{game.PieceI, game.PieceO, game.PieceT,
        game.PieceS, game.PieceZ, game.PieceJ, game.PieceL}
    r.Shuffle(7, func(i, j int) { pieces[i], pieces[j] = pieces[j], pieces[i] })
    return pieces[pos]
}
```

This is seekable because any index can be computed independently — no sequential RNG
state. Two clients with the same seed always produce the same sequence.

**Tests:**
- Two `New(42)` sequences produce identical output for indices 0–49.
- `Piece(N)` == sequential calls pattern for N in 0..20.
- Each bag of 7 contains all 7 piece types exactly once.
- Different seeds produce different sequences.

---

## Phase 2 — NATS Plumbing

Requires a running NATS server for integration tests. Add a `testutil` package.

### 2.0 `internal/testutil` (test-only helper)

**File:** `internal/testutil/nats.go` (build tag `//go:build !production`)

```go
// StartServer starts an embedded NATS server with JetStream enabled.
// Returns the server and a context file path pointing at it.
// The server is shut down when t.Cleanup fires.
func StartServer(t *testing.T) (serverURL string, contextFile string)
```

Use `github.com/nats-io/nats-server/v2/server` to start an in-process NATS server:
```go
opts := &server.Options{
    Port:      -1,  // random port
    JetStream: true,
    StoreDir:  t.TempDir(),
}
s, err := server.NewServer(opts)
s.Start()
t.Cleanup(s.Shutdown)
```

Write a minimal NATS context JSON file to `t.TempDir()` pointing at the server URL.
The context file format:
```json
{"url": "nats://127.0.0.1:<port>"}
```

Return both the URL and the path to the context file. Tests pass the context file path
to `natscontext.Connect`.

---

### 2.1 `internal/nats`

Seven files. Implement in order: `connection.go` → `streams.go` → `kv.go` →
`consumer.go` → `publish.go` → `fetch.go` → `subjects.go`.

#### `connection.go`

```go
func Connect(contextName string, opts ...nats.Option) (*nats.Conn, jetstream.JetStream, natscontext.Settings, error) {
    nc, settings, err := natscontext.Connect(contextName, opts...)
    if err != nil { return nil, nil, settings, err }
    var js jetstream.JetStream
    if settings.JSDomain != "" {
        js, err = jetstream.NewWithDomain(nc, settings.JSDomain)
    } else {
        js, err = jetstream.New(nc)
    }
    return nc, js, settings, err
}
```

Both `Connect` and `ConnectURL` prepend `linkOptions()` — the flaky-link tuning
every app connection carries (a tablet's WiFi): `ReconnectWait` 500 ms (nats.go's
default is 2 s), `MaxReconnects(-1)` (default 60 tries), `PingInterval` 5 s with
`MaxPingsOutstanding` 3 (default 2 min / 2, i.e. minutes before a silently dead
socket is noticed). A caller's own options come after and win. The UI installs
the connection's disconnect / reconnect / close callbacks when it adopts the
connection (`nativeui/link.go`, `watchLink`) and shows the outage as the game
HUD's `LINK LOST 2.3s` stat: every move waits behind the stalled publish
(jetstream's 5 s ack timeout), then lands.

#### `streams.go`

`EnsureGameStream` creates a stream with these **required** config fields:
```go
jetstream.StreamConfig{
    Name:               config.GameStream(gameID),
    Subjects:           []string{config.GameSubjectFilter(gameID)},
    AllowAtomicPublish: true,  // required for jetstreamext batch publish
    AllowDirect:        true,  // direct get for fast last-message-per-subject fetches
    // no per-subject cap: full history so ordered consumers never miss a
    // trimmed write and spectators replay the game from the start
    Storage:            jetstream.MemoryStorage,
    Retention:          jetstream.LimitsPolicy,
}
```

Use `js.CreateOrUpdateStream(ctx, cfg)` — idempotent if stream already exists with
compatible config.

`EnsureChatStream` (carries the lobby chat AND every game's chat,
distinguished by the game-ID subject token):
```go
jetstream.StreamConfig{
    Name:     config.ChatStream,
    Subjects: []string{config.ChatSubjectFilter},
    MaxAge:   config.ChatMaxAge,
    Storage:  jetstream.FileStorage,
}
```

`EnsureArchiveStream`:
```go
jetstream.StreamConfig{
    Name:     config.ArchiveStream,
    Subjects: []string{config.ArchiveSubject},
    Storage:  jetstream.FileStorage,
}
```

`SealGameStream`: use `js.UpdateStream(ctx, cfg)` with the existing config plus
`Sealed: true`. Fetch the current config first with `js.Stream(ctx, name)`.

`DeleteGameStream`: `js.DeleteStream(ctx, config.GameStream(gameID))`.

`ListGameStreams`: use `js.StreamNames(ctx)` with a filter prefix `JETRIS_GAME_`.
The API accepts a `jetstream.StreamNamesFilter` or iterate the names channel/slice
and filter by prefix.

#### `kv.go`

```go
func EnsureLobbyKV(ctx context.Context, js jetstream.JetStream) (jetstream.KeyValue, error) {
    // No bucket-wide TTL — game/invite keys must persist. Instead enable
    // PER-KEY TTL (LimitMarkerTTL): presence keys are written with a
    // per-message TTL so they self-expire, while game/invite keys (written
    // without a TTL) live on. LimitMarkerTTL also makes the server emit a
    // watchable delete marker on TTL expiry, so watchers learn a player left.
    return js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
        Bucket:         config.LobbyKVBucket,
        Storage:        jetstream.FileStorage,
        LimitMarkerTTL: config.PresenceTTL,
    })
}

// PutLobbyPresence writes a presence value with a per-message TTL. The KV
// client's Put/Update drop the TTL header (only Create carries one, once), so
// this publishes straight to the key's KV subject ("$KV.<bucket>.<key>") with
// jetstream.WithMsgTTL(config.PresenceTTL). Semantically a plain KV put.
func PutLobbyPresence(ctx context.Context, js jetstream.JetStream, key string, data []byte) error
```

Presence liveness is now enforced by the **KV layer**, not application logic:
each heartbeat write carries a fresh `config.PresenceTTL` (5 min), so the entry
self-expires ~5 min after the last beat and the server emits a delete marker
every watcher sees — no `LastSeen` bookkeeping, no `pruneStalePresence`. On a
clean quit the client also deletes its own key (`Lobby.Leave`) for an immediate
delete event. `LastSeen` remains on the presence value as informational data
only. (Enabling per-key TTL sets `AllowMsgTTL`/`SubjectDeleteMarkerTTL` on the
underlying `KV_JETRIS_LOBBY` stream.)

#### `consumer.go`

```go
type OrderedConsumerConfig struct {
    Stream         string
    FilterSubject  string
    StartSeq       uint64   // 0 = DeliverAllPolicy (from beginning)
    ReplayOriginal bool
}

func NewOrderedConsumer(
    ctx context.Context,
    js jetstream.JetStream,
    cfg OrderedConsumerConfig,
) (<-chan jetstream.Msg, context.CancelFunc, error)
```

Implementation:
```go
consumerCfg := jetstream.OrderedConsumerConfig{
    FilterSubjects: []string{cfg.FilterSubject},
}
if cfg.StartSeq > 0 {
    consumerCfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
    consumerCfg.OptStartSeq = cfg.StartSeq
} else {
    consumerCfg.DeliverPolicy = jetstream.DeliverAllPolicy
}
if cfg.ReplayOriginal {
    consumerCfg.ReplayPolicy = jetstream.ReplayOriginalPolicy
}
cons, err := js.OrderedConsumer(ctx, cfg.Stream, consumerCfg)
// Use cons.Messages() to get a MessageIterator, then pump into channel in goroutine.
```

The channel should be buffered (size 64). The goroutine pumps messages from the
iterator into the channel. The returned `context.CancelFunc` cancels the consumer
context, which terminates the goroutine.

#### `publish.go`

```go
// ExpectMode selects which CAS expectation (if any) a batch message carries.
// A message can carry at most ONE expectation: about its own subject or about
// another subject (a "carrier" guard for state the batch doesn't rewrite).
type ExpectMode int
const (
    // ExpectOwnSubject asserts ExpectLastSeq against the message's own subject
    // (Nats-Expected-Last-Subject-Sequence). The ZERO VALUE, so existing
    // callers that fill only Subject/Payload/ExpectLastSeq keep per-cell CAS.
    ExpectOwnSubject ExpectMode = iota
    // ExpectNone carries no expectation — an authoritative overwrite inside a
    // batch whose consistency is guarded by another (gated) message.
    ExpectNone
    // ExpectForSubject asserts ExpectLastSeq against ExpectSubject instead of
    // the message's own subject — used to guard other players' piece cells
    // without rewriting them. The server rejects an expectation about a
    // subject the SAME batch already wrote earlier, so carriers must precede
    // any write to their asserted subject.
    ExpectForSubject
)

// The caller supplies the fully-built cell Subject, so this package is
// subject-agnostic — it knows nothing about game modes or players. The engine
// builds Subject with the mode-appropriate scheme (Coop*/Competitive*CellSubject)
// and orders the slice for the desired consumer apply order.
type CellUpdate struct {
    Subject       string
    Payload       []byte
    ExpectLastSeq uint64
    Expect        ExpectMode
    ExpectSubject string // required when Expect == ExpectForSubject
}

// Sentinel errors for batch publish outcomes, matched with errors.Is.
var (
    ErrCASFailure    = errors.New("CAS sequence expectation not met")     // whole batch atomically rejected, nothing stored
    ErrBatchTransient = errors.New("transient batch publish failure")     // server-side pressure; recompute and retry
    ErrBatchTooLarge = errors.New("atomic batch exceeds server limit")    // a bug — batches must be pre-chunked
)

// batchNoAckFirst disables the extra first-message ack round trip. Per-message
// acks carry no error information (all expectation checks happen at commit),
// so AckFirst only costs a full RTT per batch. Commit waits on the context.
var batchNoAckFirst = jetstreamext.BatchFlowControl{AckFirst: false}

// PublishMoveAtomically publishes a set of cell updates as a SINGLE atomic
// batch, each message carrying the CAS expectation selected by its ExpectMode
// (per-subject CAS by default). Either every cell commits or none does;
// consumers never observe a torn state — every expectation is checked at
// commit time and a single failure rejects the whole batch (ErrCASFailure).
// On success it returns the commit ack's stream sequence (the last message's
// sequence) so the caller can write through the committed cells into its
// playfield without waiting for the echo.
func PublishMoveAtomically(ctx context.Context, js jetstream.JetStream, updates []CellUpdate) (uint64, error)

// PublishCellsAtomicallyNoCAS publishes a set of cell updates as a SINGLE
// atomic batch WITHOUT CAS expectations. Used for authoritative state changes
// (lock, hard-drop landing, and the NoCAS tail of an oversized gated
// transform) where the publisher's view is the new ground truth. Also returns
// the commit ack's stream sequence.
func PublishCellsAtomicallyNoCAS(ctx context.Context, js jetstream.JetStream, updates []CellUpdate) (uint64, error)
```

Use `jetstreamext.NewBatchPublisher(js, batchNoAckFirst)` and map each
update's `ExpectMode` to batch message options (`batchMsgOpts`):
`ExpectOwnSubject` → `jetstreamext.WithBatchExpectLastSequencePerSubject(seq)`
(the `Nats-Expected-Last-Subject-Sequence` header — **the per-subject form,
not `WithBatchExpectLastSequence` (stream-level CAS)**); `ExpectForSubject` →
`jetstreamext.WithBatchExpectLastSequenceForSubject(seq, subject)`;
`ExpectNone` → no options. Each cell has its own subject; per-subject CAS lets
concurrent writes to other cells succeed and only rejects when our specific
cell has been overwritten since we last saw it — in coop, two pieces moving in
the same ROW no longer conflict; only writes to the SAME cell do.

**Batch size limit:** the server caps an atomic batch at its `max_batch_size`
(default **1000 messages**). Both functions assume the caller stays within the
limit; the engine chunks larger writes (only reachable on the largest boards —
see `publishProjectedCellsNoCAS` and `splitGatedItems` in Phase 3).

```go
batch, err := jetstreamext.NewBatchPublisher(js, batchNoAckFirst)
for i, u := range updates {
    msg := &nats.Msg{Subject: u.Subject, Data: u.Payload, Header: nats.Header{}}
    if i < len(updates)-1 {
        err = batch.AddMsg(msg, batchMsgOpts(u)...)
    } else {
        _, err = batch.CommitMsg(ctx, msg, batchMsgOpts(u)...)
    }
}
```

The engine sources `ExpectLastSeq` for each cell from
`e.playfield.CellLastSeq(row, col)`, which is updated by the cell consumer's
`pf.Apply(row, col, cell, seq)` call when the ordered consumer delivers each
cell's last message (and by the publish write-through on commit). Because every
cell is its own subject, the CAS expectation is per-cell and won't be
invalidated by other concurrent cell writes.

Every publish error funnels through `classifyPublishErr`, which maps JetStream
API error codes onto the package's sentinel errors (via `errors.As` on
`*jetstream.APIError`, with a string-match fallback for the wrong-sequence
message) so callers branch with `errors.Is`:

- **10071** ("wrong last msg seq for subject") and **10164** (the
  batch/in-process variant of the same check) → `ErrCASFailure`: an
  expectation lost the race, the batch was atomically rejected, recompute from
  converged state.
- **10176** (batch incomplete/abandoned) and **10210**/**10211** (too many
  inflight batches) → `ErrBatchTransient`: server-side pressure, retry.
- **10199** (batch too large) → `ErrBatchTooLarge`: a bug — batches are
  chunked client-side and must never exceed the server limit.
- Anything else is returned unchanged.

`PublishMeta`:
```go
func PublishMeta(ctx context.Context, js jetstream.JetStream, gameID string, payload []byte, expectLastSeq uint64) error {
    _, err := js.Publish(ctx, config.MetaSubject(gameID), payload,
        jetstream.WithExpectLastSequencePerSubject(expectLastSeq))
    if err != nil {
        return classifyPublishErr(err)
    }
    return nil
}
```

#### `fetch.go`

```go
// PlayfieldCellMsg holds the fetched state for a single playfield subject.
// Cell subjects carry their parsed (Row, Col); non-cell playfield subjects
// (the per-board garbage/txn registers) come back with Row = Col = -1 and the
// caller branches on Subject.
type PlayfieldCellMsg struct {
    Row     int
    Col     int
    Subject string
    Payload []byte
    Seq     uint64
}

// fetchChunkSize bounds the number of subjects per multi-last direct get. The
// server caps a single request at 1024 responses (413 Too Many Results, no
// pagination), so large boards are fetched in chunks bounded to a common
// stream sequence for a consistent snapshot.
const fetchChunkSize = 512

// The caller builds subjects with the mode-appropriate scheme (coop or
// competitive), so this stays subject-agnostic. Cell subjects come back keyed
// by the (row, col) parsed from each subject; non-cell subjects (the
// garbage/txn registers) come back with Row = Col = -1 and their Subject set.
// Subjects that have never been written have no last message and are simply
// ABSENT from the result (empty cell / zero register).
func FetchPlayfieldState(ctx context.Context, js jetstream.JetStream, gameID string, subjects []string) ([]PlayfieldCellMsg, error) {
    var opts []jetstreamext.GetLastForOpt
    if len(subjects) > fetchChunkSize {
        // Bound every chunk to the stream's current last sequence so the
        // combined snapshot is consistent at one point in the stream; anything
        // newer is replayed by the caller's consumer (startSeq = maxSeq+1).
        stream, err := js.Stream(ctx, config.GameStream(gameID))
        if err != nil { return nil, err }
        opts = append(opts, jetstreamext.GetLastMsgsUpToSeq(stream.CachedInfo().State.LastSeq))
    }

    var result []PlayfieldCellMsg
    for start := 0; start < len(subjects); start += fetchChunkSize {
        end := min(start+fetchChunkSize, len(subjects))
        msgs, err := jetstreamext.GetLastMsgsFor(ctx, js, config.GameStream(gameID), subjects[start:end], opts...)
        if err != nil {
            if errors.Is(err, jetstreamext.ErrNoMessages) { continue } // board empty so far
            return nil, err
        }
        for msg, err := range msgs {
            if err != nil {
                if errors.Is(err, jetstreamext.ErrNoMessages) { continue }
                return nil, err
            }
            row, col := ParseCellFromSubject(msg.Subject) // (-1, -1) for registers
            result = append(result, PlayfieldCellMsg{
                Row: row, Col: col, Subject: msg.Subject,
                Payload: msg.Data, Seq: msg.Sequence,
            })
        }
    }
    return result, nil
}

func FetchGameMeta(ctx context.Context, js jetstream.JetStream, gameID string) (config.GameMeta, uint64, error) {
    stream, err := js.Stream(ctx, config.GameStream(gameID))
    if err != nil { return config.GameMeta{}, 0, err }
    msg, err := stream.GetLastMsgForSubject(ctx, config.MetaSubject(gameID))
    if err != nil { return config.GameMeta{}, 0, err }
    var meta config.GameMeta
    if err := json.Unmarshal(msg.Data, &meta); err != nil { return config.GameMeta{}, 0, err }
    return meta, msg.Sequence, nil
}
```

Boards stay within one round trip for the common sizes (a 28×10 competitive
board is 280 subjects plus its 2 registers; a 2-player coop board is 28×20 =
560, just over one chunk); only the chunked path needs the
`GetLastMsgsUpToSeq` bound, since a single `GetLastMsgsFor` call is already a
point-in-time read. The 512 chunk size keeps each request comfortably under
the server's 1024-response cap.

`ParseCellFromSubject(subject) (row, col int)`: the subject ends in
`.cell.<row>.<col>` — split on "." and parse the LAST TWO tokens. Returns
`(-1, -1)` if the subject doesn't end in two numeric tokens.

#### `subjects.go`

Re-export the config builders for convenience:
```go
var (
    GameStream                   = config.GameStream
    GameSubjectFilter            = config.GameSubjectFilter
    CoopCellSubject              = config.CoopCellSubject
    CoopCellSubjectFilter        = config.CoopCellSubjectFilter
    CompetitiveCellSubject       = config.CompetitiveCellSubject
    CompetitiveCellSubjectFilter = config.CompetitiveCellSubjectFilter
    TeamCellSubject              = config.TeamCellSubject
    TeamCellSubjectFilter        = config.TeamCellSubjectFilter
    // ... all others
)
```

**Integration tests** (`internal/nats/nats_test.go`):
- `EnsureGameStream` creates a stream that accepts atomic batch publishes.
- `EnsureChatStream` creates a stream with correct MaxAge.
- `EnsureLobbyKV` creates a bucket; a `Put` value is readable back via `Get`.
- `PublishMeta` succeeds on first publish, returns `ErrCASFailure` on a stale
  expectation.
- `SealGameStream` prevents further publishes.
- `TestPublishAndFetchCells`: published cells come back from
  `FetchPlayfieldState` with their (row, col) and non-zero sequences, and a
  never-written subject is absent from the result.
- `TestFetchPlayfieldStateChunked`: a 600-subject fetch (20×30 board, above
  `fetchChunkSize`) is split into bounded chunks and still returns exactly the
  written cells.
- `TestParseCellFromSubject`: round-trips (row, col) through both subject
  schemes and rejects malformed subjects.
- `FetchGameMeta` returns the latest meta.
- `NewOrderedConsumer` delivers messages in sequence order.

**Gated-batch tests** (`internal/nats/publish_test.go`, against an embedded
server) — the batch semantics the Phase 3 gated transform relies on:
- `TestGatedBatchMixedExpectations` — the gated-transform batch shape: one
  register message with per-subject CAS (the gate) plus NoCAS cell overwrites.
  A stale gate rejects the WHOLE batch atomically (nothing stored,
  `ErrCASFailure`), and a committed batch assigns contiguous sequences so the
  write-through math (`message i of N → commitSeq−(N−1−i)`) holds.
- `TestForSubjectExpectationGuardsForeignCell` — an `ExpectForSubject` carrier
  guards a subject the batch never writes: the batch commits while the
  asserted subject is unchanged and is atomically rejected once it moves.
- `TestExpectationAfterInBatchWriteRejected` — the in-batch ordering rule: the
  server rejects an expectation about a subject the SAME batch already wrote
  earlier, which is why carriers must precede any write to their asserted
  subject (and why `splitGatedItems` keeps every expectation in the gate head).
- `TestClassifyPublishErr` — the error-code mapping ({10071, 10164} →
  `ErrCASFailure`, {10176, 10210, 10211} → `ErrBatchTransient`, 10199 →
  `ErrBatchTooLarge`, everything else passed through).

---

## Phase 3 — Engine

The hardest package. Implement in file order.

### State mutation invariant (read this first)

The in-memory `*game.Playfield` is mutated only via `pf.Apply(row, col, cell,
seq)`, from exactly two places: the cell consumer (`runConsumer`) on an
ordered-consumer echo, and the **publish write-through** (`applyPublishedCells`)
the instant a batch commits. Every other code path — local moves, hard drops,
locks, line clears, garbage raises, piece spawns — must compute its result as a
set of *projected* rows (using `ProjectMove`, `ProjectLock`, `ProjectHardDrop`,
`ProjectClearRows`, `ProjectShrinkCascade` in `internal/game/playfield.go`),
diff them against the live board into per-cell payloads (`diffCells` /
`changedCells`), and publish those cells; it does not mutate `e.playfield`
directly.

The write-through is what lets a successful publish advance `e.playfield`
(content **and** the per-cell `LastSeq`) without waiting for its own echo: the
batch commit ack returns the last message's stream sequence, and the engine
infers each cell's sequence from the consecutive batch ordering (`message i of
N → commitSeq − (N−1−i)`). `pf.Apply` only accepts a **strictly higher**
sequence per cell, so the later echo of our own write (same sequence) is a
harmless no-op, while a higher sequence — the other player's write in coop, or
a NoCAS write we didn't originate — still updates memory.

The UI renders from `e.playfield` exclusively. There is no separate "pending"
buffer; the write-through and the echo converge on the same content.

**Concurrency model.** `e.mu` guards the structured state — `e.playfield`
(`Rows`/`LastSeq`, via `pf.Apply`), `e.opponentPlayfields`, and
`e.eliminatedPlayers`. Every read of `LastSeq` that feeds a CAS expectation
(`buildBatchUpdates`) and every write-through takes `e.mu` (or relies on the
caller's lock via the `locked` flag the publish helpers thread through). The
scalar fields that several goroutines touch with no single covering lock —
`mode`, `score`, `level`, `totalLines`, `pieceIdx` — are `sync/atomic` values
rather than `e.mu`-guarded, because `transitionToSpectator` (which sets `mode`)
runs both under and without the lock and locking it would deadlock. The
accessors that hand playfield state to the UI/tests (`Playfield`,
`OpponentPlayfields`, `Snapshot`, `OpponentSnapshots`) return **deep copies**
(`Playfield.Clone` / `CloneRows`) taken under `e.mu`, so a caller can read the
result without the lock while the consumer and write-through keep mutating the
live playfield. Player input is serialized and buffered on the engine's move
queue, the `bufferedMu`-guarded FIFO `bufferedMoves` — **unbounded, never
dropping a move** (a burst of gestures on a high-RTT server just makes it
longer): `dispatch` appends and wakes `runInput` through the 1-slot `moveReady`
channel; `runInput` takes one move per wake-up (`takeBufferedMove`, which
re-arms the wake-up while more are queued, so the lock timer, echoes and
gravity interleave between moves) and each publish blocks on its commit ack
before the next is taken, so a player never has two input batches in flight.
A move leaves the queue the moment its batch publish starts, and
`Engine.BufferedMoves()` returns a copy for the UI, which draws the queued moves
as the animated MOVE BUFFER chip strip under the player's board
(`bufferedMovesStrip` in `internal/nativeui/controls.go`: eight big slots that
fill with gold pixel-glyph chips — pop-in on enqueue, chase glow while queued,
`+N` overflow) — chips appear only when a high RTT makes inputs queue behind
the in-flight publish. `UpdateBufferedMoves` on the `Updates` channel triggers
the redraw.

Validation (e.g. `CanPlace`) reads from `e.playfield`, which the write-through
keeps current the moment each publish commits. Two rapid inputs (or a gravity tick
and a move) therefore validate against up-to-date state and the second no longer
loses per-subject CAS to the engine's own earlier write. A CAS rejection now means
a *genuine* conflict — in coop, the other player wrote the same shared **cell** —
and is surfaced as a `CASFlash` event for visual feedback.

### Atomic batch publish + per-subject CAS

Every multi-cell publication from the engine goes through a SINGLE atomic batch
— `natspkg.PublishMoveAtomically` (per-message CAS expectations, selected per
message via `CellUpdate.Expect`) or `natspkg.PublishCellsAtomicallyNoCAS` (no
expectations at all) — never cell-by-cell publishes. Atomicity matters because
a player's move typically touches ~4–8 cells (the new footprint plus the
vacated old positions); if those cells arrived at the consumer one at a time
and the batch could tear, every other player would briefly see a half-erased /
half-placed piece.

The CAS expectation is **per subject** (`Nats-Expected-Last-Subject-Sequence`,
applied via `jetstreamext.WithBatchExpectLastSequencePerSubject(seq)`), not
per stream. The expected sequence for each cell comes from
`e.playfield.CellLastSeq(row, col)`, kept current via `pf.Apply(row, col, cell,
seq)` — both by the cell consumer on echo and by the publish write-through
(which advances it from the commit ack the instant a batch commits, so a later
write doesn't carry a stale expectation). Per-subject CAS means a write to a
cell is only rejected if that cell specifically has been written by someone
else since we last saw it — concurrent writes to other cells (e.g. another
player's piece moving, even through the same row) are not in conflict. Cell
granularity makes coop contention far rarer than the old per-row scheme: only
writes to the **same cell** collide.

Mapping from engine action to publish path (every path takes a `diffCells`/
`changedCells` map; batch order always comes from `orderedCellKeys`):

| Action | Path | CAS? |
| ----- | ---- | ---- |
| Move left/right/rotate/down (player input, all modes) | `publishProjectedCells` → `PublishMoveAtomically` | yes, per-subject at the sequences of the projection (drop on fail) |
| Gravity tick (competitive) | `publishProjectedCells` | yes, per-subject (drop on fail) |
| Gravity tick (coop/teams) | `publishMergeRetry` with the step's intent (`publishStep`) | yes, per-subject; merge-retried only while the stream still holds the piece where the step was computed from and no settled cell where it goes (dropped otherwise — the next tick falls from where the transform left the piece) |
| Spawn (competitive) | `publishProjectedCells` | yes, per-subject (drop on fail) |
| Spawn (coop/teams) | `publishProjectedCellsWithMergeRetry` | yes, per-subject (merge-retry; never over a settled cell — the spawn is deferred and tried again) |
| Lock-on-blocked-down (coop/teams) | `publishLockCells` | yes, per-subject at the sequences of the decision **+ the landing's footing** (behind the gate: the txn register, asserted on the footing's message; not made while a transform is delivered in part); merge-retried only while the stream still holds the footing, the piece and a free landing (dropped otherwise) |
| Lock-on-blocked-down (competitive) | `publishProjectedCellsNoCAS` | no |
| Hard drop (coop/teams) | `publishLockCells` | yes, per-subject at the sequences of the decision **+ the landing's footing** (behind the gate: the txn register, asserted on the footing's message; waits out a transform delivered in part); merge-retried only while the stream still holds the footing, the piece and a free landing (the drop made again on the board as it is otherwise) |
| Hard drop (competitive) | `publishProjectedCellsNoCAS` | no |
| Line clear (coop) | `publishProjectedCellsWithMergeRetry`, **changed cells only** | yes, per-subject (merge-retry — coop has no registers) |
| Line clear (competitive/teams) | `publishGatedTransform` (op `clear`), **changed cells only, full 0..H−1 row range** | txn gate: register CAS; cells NoCAS on a competitive board, **every cell per-subject CAS at the snapshot sequence on a team board** (**recompute from a fresh server snapshot on any rejection**) |
| Garbage attack (attacker bumps every victim board's garbage register) | `bumpVictimLedgers` → `bumpLedger` → `PublishMoveAtomically` (one register message) | yes, per-subject CAS-add (read `total`, publish `total+lines` expecting the read seq; refresh-and-re-add on a lost race, ≤ 20 attempts) |
| Garbage application (victim applies owed−applied on its own board, competitive/teams) | `applyOwedGarbage` → `publishGatedTransform` (op `shrink`), **changed cells only, full row range** | txn gate; cells NoCAS on a competitive board — the raise overrides in-flight moves — and **every cell per-subject CAS at the snapshot sequence on a shared board** (the teammates' pieces, the headroom, and the stack: a lock the snapshot did not see) |
| Elimination vacate (teams — topped-out player erases own active piece) | `handleTeamTopOut` → `publishGatedTransform` (op `vacate`) | txn gate — a racing garbage application can never resurrect the dead piece from a stale snapshot — and, the board being shared, per-subject CAS on every cell. From the moment it is out the engine runs no lock-in and spawns nothing (`eliminatedPlayers`): it is still in `ModePlayer` while the vacate is made, and the vacate's echo — its zero-active edge — otherwise read as a lock and spawned a next piece |

**A shared-board lock asserts its footing** (`lockFootingLocked`,
`publishLockCells`, `internal/engine/engine.go`; the callers are
`publishHardDropCoop` in `move.go` and `lockPieceIfGrounded` in
`lockdelay.go`). Per-subject CAS guards the cells a batch WRITES; a landing
is decided from the cells UNDER it. A crewmate's clear that takes the rows a
piece was to stand on leaves the landing's own cells as empty as they were,
so a lock decided before the clear and published after it met every
expectation — on the first attempt, or after `refetchAndMerge` had refreshed
them — and settled the piece in the air over the rows that came down. So the
lock's batch carries one more message: the lowest settled cell right under
the landing, written again with its own content, expecting the sequence the
replica held for it **when the landing was computed** (taken under the same
`e.mu` hold — `buildBatchUpdates` re-reads sequences when the batch is built,
by which time the consumer may have applied the clear, and would hand the
footing a fresh one). The same holds for every cell the lock writes: the
whole **intent** of the lock is taken with the landing (`intentLocked` —
the piece where it stood, the landing, the footing, the sequence of every
cell of the batch), and the first attempt expects those sequences, not the
ones `buildBatchUpdates` reads. A lock is never merged onto a board it was
not decided on: on a CAS rejection `refetchAndMerge` hands the stream's
account of the lock's cells to `pieceIntent.stale`, which reports `moved` —
nothing is published, the piece is still the player's — unless (1) the
footing is the cell that was taken, by content AND by sequence, (2) every
cell of the piece still holds the piece as it stood, and (3) no cell of the
landing is settled. The footing's content alone is no witness: a transform
writes only the cells it changes, and the cell that comes into the footing's
place can be its image — garbage on garbage or two cells of one piece under
a raise, a matching overhang over a tucked piece under a collapse — so it
reads as it did and was never written. Judged by content, a hard drop onto
like cells with a teammate's raise in its round trip was merged through the
risen stack (three of the stack's cells gone), and a tucked piece with a
two-row clear under it was locked a second time where the lock had been
decided, the piece itself falling on two rows down. The lock delay's lock
simply is not made (gravity resumes, `updateLockDelay` re-times); a hard
drop waits for the replica to move on from what told (`awaitMoved`,
at most `footingCatchUp`) and is made again from where the piece stands,
`hardDropFootingRetries` times at most, then lost and flashed like any other
step. Where the stream still holds all of it, the lock is merged like any
step and the footing stays in the retried batch with its refreshed
expectation, so the guard holds across retries.

**Behind the gate the lock asserts the txn register** (`gatedBoard`,
`expectFooting`, `pieceIntent.gated`/`txnSeq`). The cells a lock names do
not see every transform: a raise brings up into the landing what was under
it and into the footing's place what was under that, and when those are
holes and the footing's image (a cell, a hole, a like cell, raised two rows)
every cell of the batch reads and is sequenced as it was decided — the lock
committed where it was decided, past the cell that had risen into the
piece's way down (`TestHardDropNotMadePastARisenStack`). On a team's board,
and a crew's whose floor rises, the footing's message therefore carries
`ExpectForSubject` on the board's txn register at the sequence the mirror
held when the landing was decided, in place of the footing's own sequence
(nothing but a transform changes a settled cell: the one covers the other).
`refetchAndMerge` fetches the register with the lock's cells and
`pieceIntent.stale` reports `moved` (`movedCell.txn`) when it has moved;
`awaitMoved` then waits for the mirror to move on from it. The mirror is
only half the story of a transform that is still arriving: the consumer
applies a batch a message at a time, the register first, so the board
consumer marks the batch open on a newer register that is not its batch's
last message and closed on the message that carries `Nats-Batch-Commit`
(`transformOpen`, `transformOpenLocked`, bounded by `transformOpenFor`).
While it is open the lock delay's lock is not made (re-timed by `runInput`),
a hard drop waits (`awaitTransformWhole`), and `awaitMoved` does not return.

**A batch expects the board it was computed on** (`decidedSeqsLocked`,
`expectDecided`). Every write is projected under `e.mu` and published with
it released, and `buildBatchUpdates` used to read the expectations when the
batch was built: the consumer could apply a crewmate's write in the gap and
hand the batch a fresh sequence for a cell it was not computed on. The
sequences are now taken with the projection, in the same hold — at the step
sites of `move.go`, the spawn, the hold, the pipeline's repair — and
threaded through `publishStep` to all three ways a step goes out:
`publishProjectedCellsFlash` (a player's move), `publishMergeRetry` (a
gravity step on a shared board, where they are also its intent's), and
`buildStepUpdates` (a pipelined step: a cell that was in flight then has no
sequence of then and keeps the pipeline's rule). Tests:
`TestStepExpectsTheBoardItWasComputedOn`.

The footing also turns a
stale transform away — one projected off a snapshot the piece was not yet in
writes the footing's cell at its old sequence and is projected again —
**because every cell a shared board's transform writes carries its
expectation**: the crew's collapse (`publishCoopTransform`) and the gated
transform (`buildGatedItems`, below) alike. The gate does not do it: a lock
is no transform.
No footing on a competitive board, on a journal (a crew of one), or for a
landing on the floor (its intent still carries the piece and the landing,
and is judged by them). Tests: `lockfooting_test.go`, which through
`testHookBeforeLockPublish` takes the stack from under a landing, has a
teammate's engine raise it into one (`TestHardDropNotMergedIntoARisenStack`),
and collapses two rows under a piece tucked beneath its footing's image
(`TestLockNotMadeBesideAPieceAClearMoved`).

**The txn-gated transform** (`publishGatedTransform`, `internal/engine/transform.go`)
is the single publish path for every whole-board state change on a
competitive/team board — line-clear collapse, garbage application, and the
teams elimination vacate. A transform is ONE atomic batch of the shape
**[txn register | changed cells]**: the board's txn register
(`…playfield.txn`) rides FIRST with a per-subject CAS expectation at the
register's last sequence — the exactly-once **gate** — and the cells follow
NoCAS over the FULL `0..Height-1` row range (there is no visible-range
truncation: a truncated diff used to strand duplicated or orphaned cells in
the headroom rows). When two transforms race — teammates applying the same
garbage, or a clear racing a raise on the same board — the server atomically
rejects the loser's ENTIRE batch (nothing stored; every expectation is checked
at commit), and the loser recomputes from a freshly fetched consistent
snapshot (`fetchBoardSnapshot`: all cells + both registers, sequences
included), up to `gatedTransformMaxAttempts` (6) tries. A recompute that finds
nothing left to do (deficit already zero, rows already cleared) ends the
transform as a no-op — no merge-retry, no double-shift. On SHARED boards (a
team's, a crew's whose floor rises) the gate is not enough — it orders
transforms against each other, and a teammate's move, spawn or lock is no
transform — so there **every cell the batch writes carries per-subject CAS at
the snapshot sequence** (`buildGatedItems`): the batch is what the snapshot
says, or it is nothing. A write to a cell of another player's snapshot piece,
or to a headroom row a teammate's fresh spawn could claim, fails on that
teammate's move. A write to a cell of the stack fails on **a lock the
snapshot did not see**: a teammate's piece that spawned and locked between
the snapshot and the batch is in no snapshot piece to guard, and until the
stack's cells carried expectations the transform committed behind it — a
collapse took the rows from under the piece and left it in the air, a raise
wrote the risen stack through its bottom rows (the window is the transform's
round trip against the teammate's spawn-to-lock time: a far seat's collapse,
a near seat's hard agent). The lock wrote its landing's cells and rewrote its
footing; the transform's write of either meets a sequence the snapshot did
not have. Every foreign piece the transform leaves completely untouched
contributes one `ExpectForSubject` **carrier** (a batch message asserting
that piece's first cell is still at its snapshot sequence; the batch never
writes that subject, so the assertion is legal at any batch position). A
message carries one expectation, so a carrier takes the place of the own
expectation of an INTERIOR cell's write (`interiorCell`: a settled cell with
a settled cell right above it in the snapshot, which no spawn or lock made
since can have written — a landing is not settled, a footing has its landing
over it), with a fallback that re-writes one unchanged snapshot cell of the
piece under per-subject CAS if there are more held pieces than interior
writes to ride on. Any teammate move/lock/spawn committed since the snapshot
rejects the whole batch. Batches above the 1000-message server limit are
split (`splitGatedItems`) into a gate head — the txn register, every guard of
a piece or of the headroom (`gatedKeep`: a guard in a NoCAS tail would be no
guard at all), then as many of the stack's expectations as fit, the cells a
spawn or lock can have written (`gatedStack`) ahead of the interior ones
(`gatedInterior`), then the leading plain cells of a competitive board — plus
tail chunks with no expectation; winning the gate has already excluded every
concurrent bulk transform, and on such a board the stack's guard is as wide
as the limit lets it be. Tests: `sharedtransformguard_test.go` (a teammate's
spawn and lock inside a collapse's, and a raise's, window, through
`testHookBeforeGatedCommit`; the batch's expectations; the split). Committed batches write through via `applyGatedItems` (the txn
register occupies `commitSeq−(N−1)`; the cells follow at consecutive
sequences), so the applier's own echoes are no-ops.

Every path publishes only the cells that **actually changed**: `diffCells`
diffs a `Project*` row map against the live board (moves, spawns, locks, hard
drops — ~4–8 messages per move), and `changedCells` diffs a full projected row
slice over a row range (line clears, shrinks — a low stack changes only a
handful of cells, not the whole visible range). On the shared coop board this
keeps the clear's per-subject CAS merge-retry from exhausting against the other
player's moving piece — the contention that otherwise dropped the clear
(uncleared line) and the follow-up spawn (stuck player).

**Why coop authoritative writes use CAS+merge-retry, not NoCAS.** In coop both
players write the **same** shared cell subjects. A lock or line clear is
projected from the writer's **local snapshot** — if that snapshot lags, a plain
NoCAS write can overwrite a cell the other player's mid-flight piece has since
moved into (or vacate one it now occupies), corrupting their piece (ghosts /
mixed-type pieces). Per-subject CAS prevents this: a stale batch is rejected,
and the merge-retry refetches the latest state of the affected cells and
**keeps our content everywhere except cells currently holding the other
player's active piece, which it skips entirely** — it neither overwrites nor
vacates their piece — then republishes. Competitive mode owns per-player
subjects (no shared writer), so NoCAS is safe there. The teams-mode shared
team board has the same multi-writer shape as coop (engine code gates on
`sharedBoard()`, true for coop **and** teams), so every argument in this
paragraph applies to it unchanged — except the bulk transforms (line-clear
collapse, garbage application, elimination vacate), which run as txn-gated
batches with their own discipline: gate rejection → recompute from a fresh
snapshot, never merge (a blind merge would double-shift), with the teammate
guards above protecting mid-flight pieces (see Phase 8).

**Batch ordering (`orderedCellKeys`):** the ordered consumer applies a batch
one cell at a time and detects lock-in (firing the completed-line check) the
instant the player's last `Active` cell disappears — so the order *within* a
batch matters even though the batch commits atomically. A single rule covers
every write path: **the txn register first when the batch is a gated
transform** (so the gate rides the batch head and the register echo — which
carries the in-band `Topped`/`Full` elimination signal — is delivered before
any vacating cell), then the cells by **category of each cell's NEW content**
— **active cells first, locked/occupied cells second, empty (vacate) cells
last** — with an ascending (row, col) tie-break for determinism. Two
invariants follow:
(1) a **relocating piece** (gravity, lateral move, rotation, spawn, hard drop
that stays active) never transiently has zero active cells: all its new active
cells are applied before its old positions are vacated, so no **spurious
lock-in** fires — this covers the single-row horizontal I, whose old and new
footprints don't overlap; (2) a **lock** (in-place or hard-drop landing) fires
lock-in exactly once, at the LAST message that removes the player's final
active cell (the final vacate for a hard drop; the last active→occupied
conversion for an in-place lock) — by which point all locked/landing cells are
already applied, so a line completed by a hard drop is detected at *that* lock,
not one piece later. The same argument covers a coop line clear (the other
player's shifted active piece is applied before its old cells are vacated, so
their engine never sees it vanish) and a garbage raise (txn register first,
the re-stamped lifted pieces next, the risen stack second, vacates last — and
a victim whose piece the raise removed sees the register's `Topped` listing
before the vacates, so the zero-active edge reads as an elimination, not a
lock-in). There are no `bottomFirst`/`applyBottomFirst` parameters anywhere —
the category rule subsumes them.

CAS failure handling for **player moves** — same in both modes: **drop the
move, no retry**. The engine signals the local player with an `UpdateCASFlash`
directly on its own `Updates` channel. There is **no NATS publish** for
CAS-failure feedback — other players don't need to know that one player's
input was rejected. The player whose move failed is responsible for retrying
the input themselves.

This is especially important in cooperative mode where the shared playfield
has two writers and CAS rejections are an expected, regular occurrence: a
silent server-side retry would mask the conflict from the player and make
the timing of their own moves feel non-deterministic. Surfacing the failure
loudly (rainbow flash, see below) gives the player full agency over how to
recover.

The UI renders `UpdateCASFlash` as a **rainbow flash on the outline of the
player's own piece** — cells of `FlashCells` get a border that cycles
through the 7 spectrum colors over ~600ms. This is unmistakable visual
feedback that the move was rejected.

In the native UI, `bridge.go` records each `FlashCells` coordinate with its
arrival timestamp in the app's `flash` map; `board.go` overlays a border on
any cell whose entry is younger than `flashDur` (600ms), stepping through the
7-stop spectrum palette by elapsed time, and the frame loop keeps invalidating
while a flash is active. Expired entries are pruned each frame.

CAS failure handling for **engine-driven (internal) writes** — the two such
writes that use CAS are **piece spawn** and **gravity ticks** (the gravity arm
of `runInput` calls `attemptMove(MoveDown, internal=true)`). In cooperative mode both writes
share the same cell subjects with the other player and may race, and both
**must succeed** — the spawn loser must not be left pieceless, and a gravity
tick that silently drops would make the piece appear stuck for one tick
interval, then snap down. So both use `publishProjectedCellsWithMergeRetry` in
coop mode: on CAS failure, refetch the latest state of every affected cell in
ONE batched round trip (`refetchAndMerge` via `FetchPlayfieldState`), keep our
cells except where the latest stream content is the other player's active
piece, and retry the batch with refreshed per-subject CAS expectations (up to
16 attempts, with a short per-player-offset backoff between tries that breaks
lockstep with the other player).

In competitive mode each player owns their cell subjects, so neither spawn nor
gravity contends with another player; they go through the regular
`publishProjectedCells`. Crucially, **gravity and player input share one goroutine
(`runInput`)**, so a player's own gravity tick and move are serialized and cannot
lose the per-subject CAS race against each other — this is the fix for the
spurious rainbow flashes that were otherwise visible during competitive play.

**The rainbow flash fires for every CAS-dropped step, not only player input.**
Whenever a write is ultimately rejected by CAS and the step is dropped, the
local player is flashed — player moves, gravity ticks, and spawns alike. The
flash cells are precomputed by the caller while holding `e.mu` (the dropped
step's cells) and passed into the publish helper, which calls the lock-free
`emitCASFlash` on failure (it must not take `e.mu`, because `spawnPiece` can be
invoked while the consumer already holds the lock). For the merge-retry path
the flash fires only when **all** retries are exhausted (a transient CAS
failure that merges and commits is not a dropped step, so it does not flash —
otherwise coop gravity, which contends every tick, would strobe constantly).
Spectators never flash (`e.mode != ModePlayer`).

The mode→path mapping for CAS publishes is:

| Path | Mode | On CAS failure |
| ---- | ---- | -------------- |
| Player moves (`runInput` moves arm → `attemptMove(internal=false)`) | all | drop + local rainbow flash, no retry |
| Gravity (`runInput` gravity arm → `attemptMove(MoveDown, internal=true)`) | competitive | drop + flash (serialized with input on `runInput`, so it cannot self-race) |
| Gravity (`runInput` gravity arm → `attemptMove(MoveDown, internal=true)`) | cooperative/teams | merge-retry; flash only if all retries exhausted |
| Spawn (`spawnPiece`) | competitive | drop + flash (cannot race in practice) |
| Spawn (`spawnPiece`) | cooperative/teams | merge-retry; flash only if all retries exhausted. Placement first: spawn cells blocked ONLY by another player's active piece → deferred (`spawnPending`) and retried on the gravity tick, not a top-out |
| Gated transform (`publishGatedTransform`: clear / garbage application / vacate) | competitive/teams | gate (or teammate-guard) rejection = the WHOLE batch atomically rejected → recompute from a fresh `fetchBoardSnapshot`, retry (≤ 6 attempts, tiny settle backoff); a recompute with nothing left to do no-ops. Never flashes — a transform is engine-driven, and losing the gate means the work was (or is being) done by someone else |
| Garbage ledger bump (`bumpLedger` CAS-add) | competitive/teams | refresh the register from the stream and re-add (≤ 20 attempts, per-player-offset backoff ≤ 10 ms) — a lost race only means another attacker's add landed first; the totals still sum |

### 3.1 `internal/engine`

#### `events.go` — implement first (pure types, no logic)

```go
type UpdateKind int
const (
    UpdatePlayfield UpdateKind = iota
    UpdatePieceLocked
    UpdateLineClear
    UpdateGameOver
    UpdateOpponentField
    UpdateOpponentShrink
    UpdateScore
    UpdateLevel
    UpdateGameStatus
    UpdateCountdown
    UpdatePlayerEliminated // competitive: a player was eliminated
    UpdateCASFlash         // a CAS failure flash should be rendered
    UpdateRTT             // a new publish→echo round-trip measurement
    UpdateBufferedMoves    // the buffered-input queue changed
    UpdateTeamStats        // teams: a team's score or level changed (totals in TeamScores/TeamLevels)
)

type EngineUpdate struct {
    Kind               UpdateKind
    ChangedRows        []int
    Score              int
    Level              int
    GameStatus         string
    Countdown          int      // seconds remaining (0 = GO!)
    Won                bool     // competitive: true if this player won
    EliminatedPlayerID string   // competitive: which player was eliminated
    OpponentID         string   // for UpdateOpponentField: which opponent's board changed
    FlashCells         [][2]int // cells to flash (UpdateCASFlash)
    FlashPlayerIdx     int      // player index for flash color
    Team               int      // teams: team of the eliminated player (UpdatePlayerEliminated)
    RTT               time.Duration // latest publish→echo round trip (UpdateRTT)
    TeamScores        [config.TeamCount]int // teams: both teams' scores (UpdateTeamStats)
    TeamLevels        [config.TeamCount]int // teams: both teams' levels (UpdateTeamStats)
}

type EventKind string
const (
    EventLineClear EventKind = "line_clear"
    EventGameOver  EventKind = "game_over"
)

// GameEvent is the JSON payload published to the per-kind, per-player event
// subjects (config.EventKindSubject(gameID, kind, playerID)). There is NO
// shrink event: garbage attacks are recorded durably in the victim board's
// garbage register (a cumulative CAS-added total that trimming cannot lose),
// never as events. CAS-failure feedback is not an event either — it stays
// local (UpdateCASFlash) and never round-trips through NATS.
type GameEvent struct {
    Kind         EventKind `json:"kind"`
    PlayerID     string    `json:"player_id"`
    LinesCleared int       `json:"lines_cleared,omitempty"`
    ClearedRows  []int     `json:"cleared_rows,omitempty"`
    Score        int       `json:"score,omitempty"`          // line_clear: this clear's delta; game_over: player's final score
    Level        int       `json:"level,omitempty"`          // for EventGameOver: level achieved at game end
    PieceCount   uint64    `json:"piece_count,omitempty"`    // for EventGameOver: total pieces placed
    PlayerIdx    int       `json:"player_idx,omitempty"`
    Team         int       `json:"team"`                     // teams: sender's team (0 = A, 1 = B)

    // line_clear only: the sender's CUMULATIVE totals from its OWN clears
    // (Engine.ownClearScore/ownClearLines). Receivers fold the DELTA against
    // the last total they saw from that sender (Engine.eventTotals), so a
    // trimmed intermediate event (per-subject retention keeps only the last)
    // is subsumed by the next — and a late joiner replaying each sender's
    // last event reconstructs the full scoreboard.
    TotalScore int `json:"total_score,omitempty"`
    TotalLines int `json:"total_lines,omitempty"`
}

type MoveType int
const (
    MoveLeft MoveType = iota
    MoveRight
    MoveDown
    RotateCW
    RotateCCW
    MoveHardDrop
)
```

#### `engine.go`

```go
type Mode int
const (
    ModePlayer    Mode = iota
    ModeSpectator
    ModeGameOver
)

type Engine struct {
    gameID      string
    playerID    string
    gameMode    config.GameMode
    mode        atomic.Int32 // current Mode; atomic — see the concurrency note below
    initialMode Mode         // original mode at creation (ModePlayer or ModeSpectator)
    playerIdx   int  // 0 for creator, 1 for joiner; used on shared boards for Cell.PlayerIdx (GLOBAL roster index)
    playerCount int  // number of players in the game
    teamIdx     int  // teams mode: which team this player is on (0 = A, 1 = B)
    teamSlot    int  // teams mode: section index within the team board (spawn column offset)
    teamSize    int  // teams mode: players per team (from meta at Start)

    mu        sync.Mutex
    playfield *game.Playfield // cooperative: single shared wide playfield (playerCount × StandardWidth)

    opponentPlayfields map[string]*game.Playfield // keyed by opponent playerID (competitive)
    opponentPlayerID   string                     // single known opponent (2-player join); others discovered via roster

    seq      *rng.Sequence
    pieceIdx atomic.Uint64
    metaSeq  uint64 // last known sequence of meta message

    // mode/score/level/totalLines/pieceIdx are sync/atomic: they are read and
    // written across the consumer, runInput, events and UI goroutines with no
    // single covering lock (transitionToSpectator sets mode both under and without
    // e.mu, so locking it would deadlock). e.mu still guards the structured state.
    score             atomic.Int64
    totalLines        atomic.Int64
    level             atomic.Int64
    ownClearScore     atomic.Int64    // cumulative score from OWN clears only — the line_clear event's TotalScore
    ownClearLines     atomic.Int64    // cumulative lines from OWN clears only — the line_clear event's TotalLines
    hadActivePiece    bool            // guarded by e.mu (plus one pre-goroutine write in Start); written by the own-rows consumer, spawnPiece, and handleTeamTopOut
    eliminatedPlayers map[string]bool // players who have topped out (competitive/teams); guarded by e.mu
    eliminatedTeam    map[string]int  // teams: eliminated player → team; guarded by e.mu
    teamOutcomeDone   bool            // teams: win/loss/draw already decided; guarded by e.mu
    visibleRowStart   int             // first visible row index; cooperative: 4, competitive: CompetitiveVisibleRowStart(playerCount), teams: TeamVisibleRowStart(teamSize)

    // Garbage ledger + txn gate mirrors (competitive/teams; guarded by e.mu).
    // garbageOwed/garbageOwedSeq/garbageOwedBy mirror the own board's garbage
    // register (rows OWED, written by attackers); txnApplied/txnSeq mirror its
    // txn register (rows APPLIED, advanced by gated transforms) — the deficit
    // is garbageOwed − txnApplied. toppedByShrink is set when a txn echo lists
    // THIS player as topped, so the imminent zero-active edge in runConsumer
    // routes to handleTopOut instead of handleLockIn. opponentGarbage caches
    // each opponent/opposing-team board's garbage register (keyed like
    // opponentPlayfields) so the attacker-side CAS-add bump starts from the
    // replica instead of a read round trip.
    garbageOwed     int
    garbageOwedSeq  uint64
    garbageOwedBy   int
    txnApplied      int
    txnSeq          uint64
    toppedByShrink  bool
    opponentGarbage map[string]opponentLedger

    // eventTotals tracks, per sender, the last cumulative line_clear totals
    // folded from the events stream, so handleGameEvent folds deltas even when
    // per-subject retention trimmed intermediate events. Touched only by the
    // events-consumer goroutine — no lock needed.
    eventTotals map[string]struct{ score, lines int }

    Updates        chan EngineUpdate
    OnGameFinished func() // called after game transitions to finished (for archiving)

    js          jetstream.JetStream
    ctx         context.Context
    cancelFn    context.CancelFunc
    moves       chan MoveType // internal move dispatch channel (buf 8)
    cellUpdated chan struct{} // CAS notification channel (buf 1)

    // applyGarbage (cap 1) signals runInput to run one garbage-application
    // attempt against the own board (competitive/teams). Signaled by the
    // register echo handlers whenever owed > applied.
    applyGarbage chan struct{}

    // testHookBeforeGatedCommit, when set by a test, runs between a gated
    // transform's projection and its batch publish — the seam deterministic
    // race tests use to interleave a competing write and assert the gate
    // rejects and the recompute converges. Nil in production.
    testHookBeforeGatedCommit func(op string)
}

// New initialises fields and channels; it does NOT take a context — Start()
// creates the context. opponentPlayerID is a single known opponent (for a
// 2-player join); additional competitive opponents are discovered dynamically
// via the roster consumer. playerIdx/teamIdx/teamSlot come from
// lobby.JoinGame's JoinResult; teamIdx and teamSlot are only meaningful in
// teams mode (spectators and other modes pass 0, 0).
// New returns *Engine only (no error); Start() does the fetching and can fail.
func New(
    js jetstream.JetStream,
    gameID, playerID, opponentPlayerID string,
    gameMode config.GameMode,
    mode Mode,
    playerIdx, teamIdx, teamSlot int,
) *Engine
```

`New()` does NOT call `FetchGameMeta` or `FetchPlayfieldState` — that happens in
`Start()`. `New()` just initialises fields and creates channels.

```go
func (e *Engine) Start() error  // see consumer.go for startup sequence
func (e *Engine) Stop()         // cancel context
func (e *Engine) MoveLeft()     { e.dispatch(MoveLeft) }
func (e *Engine) MoveRight()    { e.dispatch(MoveRight) }
func (e *Engine) MoveDown()     { e.dispatch(MoveDown) }
func (e *Engine) RotateCW()     { e.dispatch(RotateCW) }
func (e *Engine) RotateCCW()    { e.dispatch(RotateCCW) }
func (e *Engine) HardDrop()     { e.dispatch(MoveHardDrop) }

func (e *Engine) dispatch(m MoveType) {
    if e.mode != ModePlayer { return }
    e.bufferedMu.Lock()
    e.bufferedMoves = append(e.bufferedMoves, m) // unbounded: never dropped
    e.bufferedMu.Unlock()
    e.signalMoves() // non-blocking send on the 1-slot moveReady wake-up
    e.emitUpdate(EngineUpdate{Kind: UpdateBufferedMoves})
}

func (e *Engine) transitionToSpectator(won bool) {
    e.mode = ModeGameOver
    e.emitUpdate(EngineUpdate{Kind: UpdateGameOver, Won: won})
    // It does NOT stop gravity/moves itself: those goroutines self-exit when
    // e.mode != ModePlayer. The consumers (rows/events/meta/countdown/roster)
    // keep running so the now-spectating player still sees the board update.
}
```

#### `consumer.go`

`Start()` implementation:

```go
func (e *Engine) Start() error {
    ctx, cancel := context.WithCancel(context.Background())
    e.ctx = ctx
    e.cancelFn = cancel

    // 1. Fetch meta to get seed and pieceIdx
    meta, metaSeq, err := natspkg.FetchGameMeta(ctx, e.js, e.gameID)
    if err != nil { cancel(); return err }
    e.playerCount = meta.PlayerCount
    // Set visibleRowStart based on game mode
    if e.gameMode == config.ModeCompetitive {
        e.visibleRowStart = config.CompetitiveVisibleRowStart(meta.PlayerCount)
    } else {
        e.visibleRowStart = config.VisibleRowStart // 4
    }

    // BOTH modes seed the RNG with meta.Seed — there is no seed+1. playerIdx was
    // supplied by the caller (lobby.JoinGame's return value) at construction, so
    // no creator/joiner discovery is needed here.
    if e.gameMode == config.ModeCooperative {
        e.seq = rng.New(meta.Seed)
        e.pieceIdx.Store(0)
        // Single shared wide playfield with the standard visible height. Both
        // players draw from the SAME sequence; their pieces differ only because
        // spawnPiece offsets the spawn column by playerIdx*StandardWidth.
        e.playfield = game.NewPlayfieldWithHeight(
            meta.PlayerCount*config.StandardWidth,
            config.HeadroomRows+config.VisibleRows,
        )
    } else {
        e.seq = rng.New(meta.Seed)
        e.pieceIdx.Store(meta.PieceIdx)
        // Competitive: taller board (extra rows per player).
        e.playfield = game.NewPlayfieldWithHeight(
            config.StandardWidth,
            config.CompetitiveTotalRows(meta.PlayerCount),
        )
    }
    e.metaSeq = metaSeq

    // 2. Fetch the board snapshot — one message per cell PLUS the board
    // registers (snapshotSubjects = cellSubjects + boardRegisterSubjects;
    // never-written subjects are absent and stay empty/zero). The engine
    // builds its own cell subjects (row-major, via cellSubjects) with the
    // mode-appropriate scheme — coop: CoopCellSubject (shared board, no player
    // token); competitive: CompetitiveCellSubject (scoped by own UUID).
    cells, err := natspkg.FetchPlayfieldState(ctx, e.js, e.gameID, e.snapshotSubjects())
    if err != nil { cancel(); return err }
    var maxSeq uint64
    for _, c := range cells {
        if c.Seq > maxSeq { maxSeq = c.Seq }
        if c.Row < 0 {
            // A board register: fold it through the same paths the live
            // consumer uses (captureRegisterSnapshot → the register echo
            // handlers). A positive deficit (owed > applied) is retained on
            // the applyGarbage channel until runInput starts — THE late-join/
            // reconnect reconcile: a (re)joining engine applies everything
            // still owed before playing, and a Full txn register tells a late
            // joiner its board was already lost.
            e.captureRegisterSnapshot(ctx, "", false, c.Subject, c.Payload, c.Seq)
            continue
        }
        data, _ := game.UnmarshalCell(c.Payload)
        e.playfield.Apply(c.Row, c.Col, data, c.Seq)
    }
    e.hadActivePiece = e.playfield.ActivePieceForPlayer(e.playerIdx) != nil

    // 3. Start own cell consumer from maxSeq+1. The 3rd arg of runConsumer is a
    // FILTER SUBJECT (coop: shared cells; competitive: own player-scoped cells);
    // the 4th is the opponentID ("" for our own board); the last is isOpponent.
    go e.runConsumer(ctx, e.playfield, e.cellFilterSubject(), "", maxSeq+1, false)

    // 4. Competitive: start a consumer for the known opponent (if any) and run a
    // roster consumer that DISCOVERS the rest dynamically (one consumer per
    // opponent is started lazily by startOpponentConsumer). Cooperative has no
    // opponent consumers — both players share the same cell subjects.
    if e.gameMode == config.ModeCompetitive {
        if e.opponentPlayerID != "" {
            e.startOpponentConsumer(ctx, e.opponentPlayerID)
        }
        go e.runRosterConsumer(ctx)
    }

    // 5. Start the per-concern consumers (events, meta, countdown).
    go e.runEventsConsumer(ctx)
    go e.runMetaConsumer(ctx)
    go e.runCountdownConsumer(ctx)

    // 6. Start the combined input+gravity goroutine if playing. If the game is
    // already in progress and we have no active piece yet, spawn one immediately.
    // Gravity and input share one goroutine (runInput) so a player's own gravity
    // drop and move never publish to their cell subjects concurrently and lose the
    // per-subject CAS race (in either mode).
    if e.getMode() == ModePlayer {
        if e.playfield.ActivePieceForPlayer(e.playerIdx) == nil &&
            meta.Status == config.GameStatusInProgress {
            e.spawnPiece(ctx, false) // Start holds no lock
        }
        go e.runInput(ctx)
    }
    return nil
}
```

(The snippet shows the coop/competitive branches; the mode switch gained a
teams arm — team-sized shared board, coop-style RNG, one opposing-team board
consumer instead of the roster/opponent consumers — specified in Phase 8.)

The engine runs ONE ordered consumer per concern, not a single wildcard consumer:

- **Own board consumer** (`runConsumer`): filter `cellFilterSubject()` — coop's
  shared `…playfield.cell.>` (cells only; coop has no registers) or the widened
  competitive/teams playfield filter `…playfield.>`
  (`CompetitivePlayfieldFilter` / `TeamPlayfieldFilter`), which delivers the
  cells AND the board's garbage/txn registers. The consumer branches on
  `IsGarbageSubject`/`IsTxnSubject` BEFORE the cell parse and folds registers
  through `handleGarbageRegisterEcho`/`handleTxnRegisterEcho`.
- **Opponent cell consumers** (competitive only): one `runConsumer` per discovered
  opponent, filter `CompetitivePlayfieldFilter(gameID, oppID)`, started by
  `startOpponentConsumer` (which first fetches the opponent's board snapshot via
  `FetchPlayfieldState` over the opponent's cell subjects plus their two register
  subjects — the register capture keeps the attacker-side ledger cache warm).
- **Roster consumer** (competitive only, `runRosterConsumer`): filter
  `…roster.*` — discovers opponents (including late joiners) and spins up their
  cell consumers.
- **Opposing-team board consumer** (teams only): ONE extra `runConsumer` over the
  opposing team's shared board (filter `TeamPlayfieldFilter(gameID, 1-teamIdx)` —
  cells + registers, keeping the attacker-side ledger cache warm), started by
  `startTeamBoardConsumer(ctx, 1-e.teamIdx)`
  and stored in `opponentPlayfields` under `TeamBoardKey(team)` (`"team-<idx>"`),
  so `OpponentSnapshots` flows to the UI unchanged. Teams runs NO roster consumer
  and no per-player opponent consumers (the roster is fixed before the game
  starts; elimination events carry the player's team). See Phase 8.
- **Events consumer** (`runEventsConsumer`): filter `…events.>`
  (`EventsSubjectFilter` — events live on per-kind, per-player subjects) —
  handles `EventLineClear` and `EventGameOver`.
- **Meta consumer** (`runMetaConsumer`): filter `…meta` — spawns the first piece
  when the game transitions to `in_progress`.
- **Countdown consumer** (`runCountdownConsumer`): filter `…countdown`.

`runConsumer(ctx, pf, filterSubject, opponentID string, startSeq uint64, isOpponent bool)`:
the 3rd argument is a FILTER SUBJECT (not a playerID), the 4th tags emitted
`UpdateOpponentField` events, and `isOpponent` selects whether this consumer runs
lock-in detection (own board) or just re-renders the opponent's board. Each
delivered message is one cell: parse the position with
`natspkg.ParseCellFromSubject(subject)`, decode with `game.UnmarshalCell`, and
apply with `pf.Apply(row, col, cell, seq)` (stream sequence from
`msg.Metadata()`). The consumer emits `ChangedRows: []int{row}` derived from the
cell's row, so the UI's row-oriented render contract is unchanged.

**Lock-in detection logic** lives in the own cell consumer, run after each
`pf.Apply` call (under `e.mu`): it compares "had an active piece" against "has an
active piece for our `playerIdx`", and when the piece's last active cell
disappears it calls `handleLockIn(ctx)`. The check is gated on
`e.getMode() == ModePlayer` — an eliminated teams player's vacate batch (the
elimination erases their own active cells) echoes back through this same
consumer, and without the gate that echo would fire a spurious lock-in. A
zero-active edge flagged by `toppedByShrink` (a remote gated shrink's txn
register listed us in `Topped` — delivered before its vacates, since the
register is the batch's first message) routes to `handleTopOut` instead: that
edge is an elimination, not a lock-in. The `orderedCellKeys` publish order
guarantees the edge fires at the batch's LAST vacate, with the landing/locked
cells already applied. `handleLockIn` detects completed rows on the live
replica and publishes the collapse — cooperative with merge-retry (no
registers in coop), competitive and teams as a GATED transform (op `clear`)
whose recompute re-detects the completed rows from converged state if the gate
is lost (a shrink landed first and shifted them, or a teammate's clear already
took them); score, the line-clear event, and the attack are derived from the
rows the COMMITTED transform actually cleared, never the pre-race detection.
It then updates score/level, publishes the cumulative-totals `line_clear`
event (coop/teams), bumps every victim board's garbage register on a goroutine
(`go e.bumpVictimLedgers(ctx, clearedLines)` — handleLockIn holds `e.mu`,
which the bump needs briefly, and the bump's publishes must not extend the
lock-in critical section), increments `pieceIdx`, fires
`publishPieceIdxUpdate`, and (if
we are a player) spawns the next piece via `spawnPiece(ctx, true)` (locked=true:
handleLockIn runs under the consumer's e.mu), which calls `handleTopOut` if the
new piece cannot be placed on locked cells. On shared boards a spawn blocked
ONLY by another player's active piece is NOT a top-out: `spawnPiece` sets
`spawnPending`; the own-board consumer retries on every incoming cell change
(the blocker moving away IS a cell change — at agent speeds waiting for the
800ms gravity tick starved deferred players), with `runInput`'s gravity tick
via `retrySpawnIfPending` as the backstop, until the blocker falls clear or
the cells become locked (then a genuine top-out) — the same locked-vs-active
distinction `attemptMoveCoop` makes.
`spawnPiece` also sets `hadActivePiece = true` after its publish so the
consumer's lock-in edge detector cannot miss a piece hard-dropped before its
spawn echo is processed. `retrySpawnIfPending` doubles as the piece-less
watchdog (2 piece-less gravity ticks → forced spawn), gated on `gameStarted`
so it can never start the game mid-countdown; and
`lobby.transitionGameStatus` never regresses finished/archived/cancelled —
the countdown's final StartGame is a detached write that a fast game can beat
to the finish line.

`handleTopOut(ctx, locked bool)` (`locked` reports whether the caller already
holds `e.mu`) only publishes an `EventGameOver` (with `Score`, `Level` and
`PieceCount`, to the player's own per-kind event subject — one game_over per
player, which per-kind/per-player retention can never trim) and transitions
this engine to spectator (`transitionToSpectator(false)`); in
COOPERATIVE mode it also kicks off `transitionGameToFinished`. In TEAMS mode it
routes to `handleTeamTopOut` instead — per-player elimination while the team
plays on; no `transitionGameToFinished` (see Phase 8). It does NOT publish
the archive record, delete the stream, or remove the KV entry — that happens in
`archive.ArchiveAndCleanup`, wired via `engine.OnGameFinished` and fired right at
the finish transition: it publishes the record immediately (the lobby history
shows the game at once), then archives the replay, and only deletes the stream
and listing once 5 s (`streamDeleteGrace`) have passed since the finish, so
every peer has received the final events. ArchiveAndCleanup takes its VERDICTS from the archiving
engine's live record (competitive winners = `!eng.IsEliminated(id)`; the teams
winning team = `eng.GameOutcome()` + `eng.TeamIdx()`), never from replaying the
events: with events on per-kind, per-player subjects every player's single
game_over survives retention, so the archiver's post-game event drain now
recovers EVERY player's final score/level/piece-count — but a
who-sent-an-event set still cannot pick the winner (near-simultaneous final
top-outs put both sides' events on the stream and would mis-score as a draw);
only the engine that lived through the ordered stream holds the verdict.
Competitive finishing is decided by the last player standing
in `handleGameEvent` (which also handles the all-eliminated draw); teams finishing
by `handleTeamGameOverEvent` when a whole team is eliminated (Phase 8).

```go
hasActive := pf.ActivePieceForPlayer(e.playerIdx) != nil
if e.hadActivePiece && !hasActive && e.getMode() == ModePlayer {
    if e.toppedByShrink {
        // The zero-active edge was caused by a remote gated shrink whose txn
        // register (delivered before these vacates — it's the batch's first
        // message) listed us as pushed off the top: an elimination, not a
        // lock-in.
        e.toppedByShrink = false
        e.handleTopOut(ctx, true)
    } else {
        e.handleLockIn(ctx) // completed-row check, scoring, pieceIdx++, spawn next
        hasActive = pf.ActivePieceForPlayer(e.playerIdx) != nil // RE-READ — see below
    }
}
e.hadActivePiece = hasActive
```

The **re-read after `handleLockIn`** is required by the write-through:
`handleLockIn` spawns the next piece, and the publish write-through makes that
piece active in `pf` immediately (the whole block runs under `e.mu`). Without the
re-read, `hadActivePiece` would be set to the pre-spawn `false` even though a piece
is active — and if that piece then locks before the consumer processes another
echo (runInput races ahead on fast drops), its lock-in transition is missed and
the player stops spawning entirely. Re-reading captures the just-spawned piece, so
`hadActivePiece` stays correct.

`publishPieceIdxUpdate`: in cooperative mode this is a no-op (each player tracks
its own `pieceIdx` locally and never writes it to meta). In competitive mode it
does a read-then-CAS update of `meta.PieceIdx`. This is fire-and-forget (called
via `go`); errors are ignored rather than blocking the consumer goroutine.

**Garbage handling** (`internal/engine/ledger.go` + `registers.go`) — an attack
is never an event. Fire-and-forget events from near-simultaneous clears race
each other — exactly the high-RTT case that matters most. Instead the
protocol is register-based, attacker side and victim side:

- **Attacker** (`bumpVictimLedgers`, called from `handleLockIn` on a
  goroutine): advances the garbage register of every victim board by the
  cleared line count — competitive: every surviving opponent; teams: the
  opposing team's board — one goroutine per victim, each an independent
  CAS-add (`bumpLedger`): start from the cached register (`opponentGarbage`,
  kept fresh by that board's consumer), publish
  `GarbageRegister{Total: total+lines, By: e.playerIdx}` expecting the read
  sequence; on a lost race refresh straight from the stream and re-add
  (≤ `ledgerBumpMaxAttempts` = 20, per-player-offset backoff capped at 10 ms).
  Simultaneous attackers serialize on the register's per-subject CAS and the
  total converges to the exact SUM — nothing trimmed, nothing double-counted.
- **Victim signal** (`handleGarbageRegisterEcho` / `handleTxnRegisterEcho`, fed
  by the own-board consumer AND `captureRegisterSnapshot` on snapshot fetches):
  fold the register into the `e.mu`-guarded mirrors
  (`garbageOwed`/`garbageOwedSeq`/`garbageOwedBy`; `txnApplied`/`txnSeq`, each
  behind a strictly-higher sequence guard), and whenever
  `garbageOwed − txnApplied > 0` nudge `signalGarbageApply()` (non-blocking
  send into the cap-1 `applyGarbage` channel; a signal sent before `runInput`
  starts is retained — the late-join reconcile). The txn echo also carries the
  remote elimination signals: `Topped` listing this player sets
  `toppedByShrink` (the imminent zero-active edge is an elimination), and
  `Full` — locked rows pushed past the top, our piece may still be stamped so
  no zero-active edge would come — tops out directly from the echo. The
  APPLIER never takes these paths off its own echo: its write-through already
  advanced `txnSeq` to the commit sequence, so the echo fails the
  strictly-higher guard — it handles its own elimination inline.
- **Application** (`applyOwedGarbage`, run on `runInput` via the
  `case <-e.applyGarbage` arm — the single gameplay-write goroutine, so a
  raise never races the victim's own move/gravity publishes): one gated
  transform (op `shrink`) whose projection computes
  `deficit = owed.Total − txn.Applied`, no-ops if ≤ 0, and otherwise projects
  `pf.ProjectShrinkCascade(deficit, owed.By)` with
  `TxnRegister{Applied: owed.Total, Topped, Full}`. If the projection removes
  our own piece (`Full` or `Topped` contains us) it clears `hadActivePiece`
  BEFORE the publish so the batch's own vacate echoes cannot fire a spurious
  lock-in (a rejected gate restores the flag on the next echo). After a
  committed batch: full-board re-render, and `handleTopOut` if we were
  squeezed off (or the board is full). Exactly-once across duplicate signals,
  replays, teams applier races, and reconnects comes from the txn gate plus
  the cumulative registers — a loser's recompute sees deficit 0 and no-ops. A
  gravity-tick **backstop** in `runInput` re-signals whenever a deficit is
  still outstanding (a signal was consumed by an attempt that lost its gate,
  or arrived before `runInput` started). Application is structurally
  impossible for spectators and eliminated players — they don't run
  `runInput`.

#### `rtt.go` — continuous publish→echo latency measurement

While playing, the HUD shows a continuously updating **RTT**: the time from initiating
a batch publish commit to the own-board ordered consumer delivering that batch's **first
message** back (the loop every visible board change travels). Implementation:

- `trackRTT(t0, commitSeq, n)` — called by all three publish helpers after a successful
  commit, with `t0` captured immediately before the publish call (each merge-retry
  attempt and each NoCAS chunk measures independently). The batch's first message has
  sequence `commitSeq-(N-1)`; `t0` is registered under it in `rttPending`.
- `noteRTTEcho(seq)` — called by the own-board consumer for every delivered message;
  a match completes the measurement, stores it (exposed via `RTT() time.Duration`) and
  emits `UpdateRTT` on the `Updates` channel.
- Race closure: the echo can arrive before `trackRTT` runs (ack and delivery race on
  the same connection). `lastEchoSeq` — the consumer's high-water mark, valid because
  the ordered consumer delivers strictly by stream sequence, maintained under `rttMu` —
  lets `trackRTT` complete the measurement immediately in that case. Stale pending
  entries are pruned after 10 s.
- UI: the HUD adds a `RTT` stat (`formatRTT`: em dash before the first
  measurement, one decimal under 10 ms, whole ms above; reset on game enter/leave).
  The value is color-coded by `rttColor`: normal text color ≤ 75 ms, a yellow→orange
  blend from 75 ms to 150 ms (`colWarn`→`colOrange` via `lerpColor`), red above 150 ms.
  Spectators never publish, so their readout stays an em dash.
- Tests: `rtt_test.go` — a live engine measures a positive RTT after a move and drains
  `rttPending`; the echo-beats-ack race path is covered directly.

#### `move.go` — input + gravity loop

`runInput` is the engine's single gameplay-write goroutine: it processes player
input **and** drives the gravity ticker. Running both on one goroutine is
deliberate — a player's own gravity drop and a player move can never publish to
their cell subjects concurrently, so they can never lose the per-subject CAS race
against each other (in either mode). This is the fix for the spurious rainbow
flashes that were otherwise visible during competitive play.

```go
func (e *Engine) runInput(ctx context.Context) {
    // Gravity is a clock: a row falls due every GravityInterval of the level
    // (e.Level(): the same rule in every mode), on a fixed schedule.
    interval := game.GravityInterval(e.Level())
    next := time.Now().Add(interval)
    gravity := time.NewTimer(interval)
    housekeeping := time.NewTicker(housekeepingInterval) // 1 s: the chores that used to ride the tick
    for {
        select {
        case <-ctx.Done():
            return
        case <-e.moveReady:
            // The queue's next group: the run of steps at its head — the
            // player's moves AND the rows of gravity queued among them, in
            // order — as ONE batch (takeMoveGroup, attemptMoves), held
            // while the pipeline is full (the rows keep piling up).
            ...
        case <-e.levelChanged:
            // A clear moved the level: the new interval applies at once.
            interval = game.GravityInterval(e.Level())
            next = time.Now().Add(interval)
            gravity.Reset(interval) // after stop-and-drain
        case now := <-gravity.C:
            if e.getMode() != ModePlayer { return } // became a spectator
            // The rows the schedule owes: this one, plus one per interval
            // the wake-up is late by; the phase is kept.
            owed := 1 + int(now.Sub(next)/interval)
            next = next.Add(time.Duration(owed) * interval)
            gravity.Reset(next.Sub(now))
            // Queued as MoveGravity steps — as many as the piece can fall
            // (never into the stack, never into another player's falling
            // piece), none behind a drop or a hold, none while the next
            // piece is on its way. A lost batch replays them (pipeline.go).
            if e.queueGravity(owed) == 0 {
                e.updateLockDelay(pieceSnapshot{})
            }
        case <-housekeeping.C:
            if e.getMode() != ModePlayer { return }
            e.retrySpawnIfPending(ctx) // the deferred-spawn backstop (the consumer retries on every board change)
            e.vacateIdlePeers(ctx)
            // Garbage backstop: rows still owed re-arm the application.
            if e.gameMode != config.ModeCooperative {
                if deficit := e.garbageOwed - e.txnApplied; deficit > 0 { // under e.mu
                    e.signalGarbageApply()
                }
            }
        }
    }
}
```

`attemptMoveStandard` / `attemptMoveCoop` (both enter holding `e.mu` and release
it before publishing):

- Read the active piece via `e.playfield.ActivePieceForPlayer(e.playerIdx)`;
  return if nil.
- `MoveHardDrop` delegates to `publishHardDrop` / `publishHardDropCoop`.
- For directional moves, compute `newPiece` and validate with `CanPlace`
  (standard) / `CanPlaceCoop` (coop); rotations use `Rotate` / `RotateCoop`.
- If a `MoveDown` is invalid, the piece locks: project the lock with
  `ProjectLock(affected, e.playerIdx)`, diff it to cells (`diffCells`) and
  publish them. Competitive publishes NoCAS; coop uses merge-retry. (Coop
  additionally distinguishes "blocked by the other player's active piece" —
  `CanPlace` would still succeed — and in that case does NOT lock; it waits
  for the next gravity tick.)
- A valid move projects with `ProjectMove(affected, &newPiece, e.playerIdx)`,
  diffs to cells with `diffCells(e.playfield.Rows, rows)` (still under `e.mu`)
  and publishes via `publishProjectedCells` (competitive / coop player input,
  drop+flash) or `publishProjectedCellsWithMergeRetry` (coop gravity). The
  `orderedCellKeys` batch order (new active cells before vacates) means a
  single-row horizontal-I never transiently vanishes mid-relocate.

There is no `buildMoveUpdates` or `lockIn` helper; the projected rows come from
the `Project*` methods, `diffCells` reduces them to the changed cells, and
`buildBatchUpdates` turns the ordered keys + cell map into a
`[]natspkg.CellUpdate` with per-subject CAS expectations sourced from
`e.playfield.CellLastSeq(row, col)`. Line-clear detection and the cleared-row shift live in
`consumer.go`'s `handleLockIn` (fired by the cell consumer's lock-in detector),
not on the move side. In competitive mode `handleLockIn` publishes the collapse
as a gated transform and then CAS-adds `lines` to EVERY surviving opponent's
garbage register (`go e.bumpVictimLedgers` — one row owed per cleared line;
the victims apply their deficit themselves, see the garbage-handling section
above). In teams mode `handleLockIn` scores `teamSize × lines`, publishes an
`EventLineClear{Team, Score, LinesCleared, TotalScore, TotalLines}` on its
per-kind subject (every engine folds the DELTA of the cumulative totals,
keeping the per-team scoreboard and every teammate's level/gravity in sync)
and bumps the OPPOSING team board's garbage register the same way (see
Phase 8). See `jetris-gameplays.md` for the attack rules.

Hard drops compute the destination ONCE (`HardDropDestination` /
`HardDropDestinationCoop`) and project it with `ProjectHardDrop(...,
lockOnLand=true)`; there is no recompute-and-retry-until-it-lands loop.
Competitive publishes the landing's changed cells NoCAS; coop uses merge-retry.
Either way `orderedCellKeys` applies the landing cells before the vacated old
positions, so a line completed by the drop is detected at this lock, not one
piece later. In coop, if the destination is only blocked by the OTHER player's
active piece (not locked cells/bounds), the drop lands as an active piece
(`lockOnLand=false`) and gravity retries.

In **cooperative** mode the board is shared, so a line clear must repaint every
player's board. The clearing engine emits a full-board re-render itself; every
other engine, on receiving the `EventLineClear` game event, also emits a
full-board re-render (`emitFullBoardRerender`) in addition to folding in the shared
score delta. A *full* re-render (the UI repaints all visible rows in one update) is
required because the bounded, non-blocking `Updates` channel can drop
individual per-row triggers, which would otherwise leave stale rows on the other
player's board. The same full-board re-render is emitted after every gated
transform commits (a clear or a garbage raise shifts most of the board), and
teammates re-render off the `line_clear` event the same way coop does.

Note the distinction between the **re-render** (whole board, UI only) and the
**publish**: the clear/raise publish only the cells that *actually changed*
(`changedCells(cur, projected, fromRow, toRow)` diffs the projection against
the live rows), not whole rows. Every bulk transform — and the coop clear —
diffs the FULL `0..Height-1` row range, headroom included: there is no
`visibleRowStart` truncation anywhere (a truncated diff used to strand
duplicated or orphaned cells in rows 0-3). A low stack still changes only a
handful of cells, so on the shared coop board this sharply cuts
the per-subject CAS contention that was otherwise failing the clear's
merge-retry against the other player's moving piece — exhausting the retries
and dropping the clear (uncleared line) and the follow-up spawn (stuck player).
Competitive/teams clears and raises publish their changed cells behind the
txn gate, which serializes bulk transforms against each other: NoCAS on a
competitive board (the cells override the player's in-flight move by design),
each with its per-subject CAS at the snapshot sequence on a team board — a
NoCAS shared-cell write from a stale snapshot clobbers what a teammate did
since, a mid-flight piece or a lock the snapshot did not see. The coop clear
has no registers and is one CAS batch, projected again off a server snapshot
when it loses (`publishCoopTransform`).

#### Publish & CAS helpers (`engine.go` / `move.go` / `transform.go` / `ledger.go`)

There is no separate CAS source file. There is no `Publish`, `PublishHardDrop`,
`ErrMoveDropped`, or `ErrLockIn`, and there is no wait-on-`cellUpdated`-then-retry
loop. All CAS logic lives in the publish helpers in `engine.go`, the hard-drop
helpers in `move.go`, the gated bulk transform in `transform.go`, and the
garbage ledger in `ledger.go` (register types + echo folding in
`registers.go`). Every helper takes a `map[game.CellPos]game.Cell` (the
output of `diffCells`/`changedCells`) and orders the batch with
`orderedCellKeys`:

- `publishProjectedCells(ctx, cells, flashCells, locked)` — single atomic batch
  with per-subject CAS from `e.playfield.CellLastSeq`. On success it
  write-throughs the committed cells (`applyPublishedCells`); on CAS failure it
  DROPS the step (no retry) and calls `emitCASFlash(flashCells)` so the local
  player gets a rainbow flash. Used for player moves in both modes and for
  competitive spawn/gravity.
- `publishProjectedCellsWithMergeRetry(ctx, cells, flashCells, locked)` — the
  ONLY retrying CAS path. On failure it refetches the latest state of every
  affected cell in ONE batched round trip (`refetchAndMerge` via
  `FetchPlayfieldState`), keeps our content for each cell UNLESS the latest
  stream content is the OTHER player's active cell — those cells are skipped
  entirely (neither overwritten nor vacated) — and retries with refreshed
  per-subject expectations (up to 16 attempts, escalating per-player-offset
  backoff of `(attempt+playerIdx)×200µs` capped at 2ms to break lockstep)
  before dropping + flashing. If the merge skips EVERY cell (all covered by
  the other player's mid-flight piece), the step is dropped with a flash.
  The merge never goes over the stack either: a cell that holds a SETTLED
  cell by the time of the retry (a raise brought the stack up, a crewmate
  locked there) is skipped — a non-empty write of ours there drops the step
  whole, an empty one would have vacated a cell of the stack. And a write of
  the player's own piece carries its **intent** (`pieceIntent`: the piece
  where it stood, where the write puts it; for a lock also the footing and
  the sequences of the decision — `publishMergeRetry`, called by
  `publishStep` for a gravity step and by `publishLockCells`): it is merged
  only while the stream still holds what it was decided on
  (`pieceIntent.stale`), and dropped otherwise — a step merged from where
  the piece WAS, after a collapse carried it down or a raise brought the
  stack up under it, put a second piece on the wire or walked the piece into
  the stack.
  Write-throughs the committed (first-attempt or merged) cells on success.
  Used for the shared-cell writes that must land (spawn, gravity, lock, hard
  drop, the pipeline's repair); the line clear is a transform. Tests:
  `mergeretrystale_test.go`.
- `publishProjectedCellsNoCAS(ctx, cells, locked)` — atomic batch with no CAS,
  for authoritative competitive writes (lock, hard-drop landing) where the
  publisher owns the per-player subjects. Write-throughs on
  success. A batch above the server's atomic-batch limit (1000 messages — only
  reachable on degenerate many-player boards) is split into sequential atomic
  chunks along the already-ordered key list; the category order remains a
  correct total order across chunk boundaries, at the cost of a briefly visible
  intermediate board between chunks.
- `publishGatedTransform(ctx, op, locked, project)` (`transform.go`) — the
  bulk-transform driver: project (against the live replica on the first
  attempt, against a fetched snapshot on retries) → `buildGatedItems` (the txn
  register first with per-subject CAS at `txnSeq` — the gate — then the
  changed cells in `orderedCellKeys` order — NoCAS on a competitive board; on
  a shared one every cell with per-subject CAS at its snapshot sequence, an
  interior cell's message carrying a held piece's `ExpectForSubject` carrier
  instead) → `publishGatedItems`
  (splitting oversized batches via `splitGatedItems`: the gate head keeps the
  txn register, every piece and headroom guard, and as many of the stack's
  expectations as fit) → on `ErrCASFailure`/
  `ErrBatchTransient`, `fetchBoardSnapshot` and recompute (≤ 6 attempts).
  Committed items write through via `applyGatedItems` (register mirror + cells
  at the inferred consecutive sequences). Callers: `handleLockIn` (op
  `clear`), `applyOwedGarbage` (op `shrink`), `handleTeamTopOut` (op
  `vacate`).
- `bumpVictimLedgers(ctx, lines)` / `bumpLedger(ctx, cacheKey, subject,
  lines)` (`ledger.go`) — the attacker-side CAS-add on each victim board's
  garbage register (one goroutine per victim, ≤ 20 refresh-and-re-add
  attempts, warm-started from the `opponentGarbage` cache); and
  `applyOwedGarbage(ctx)` — the victim-side application described in the
  garbage-handling section above.
- `applyPublishedCells(orderedKeys, get, commitSeq, locked)` — write-throughs a
  committed batch into `e.playfield`: each cell's content + the per-subject
  stream sequence inferred from the commit ack (`message i of N →
  commitSeq−(N−1−i)`), advancing the board and the CAS expectation without
  waiting for the echo. Takes `e.mu` unless `locked` (spawn/clear publish under
  the consumer's lock).
- `buildBatchUpdates(keys, cells, locked)` builds the `[]natspkg.CellUpdate`
  (per-subject CAS) from the ordered keys + cell map; it snapshots
  `CellLastSeq` under `e.mu` (unless `locked`) before marshalling the payloads.
- `orderedCellKeys(m map[game.CellPos]game.Cell) []game.CellPos` — the batch
  ordering rule (active → locked → empty, ascending (row, col) tie-break; see
  the "Batch ordering" discussion above). `cellCategory(c)` ranks a cell's new
  content.
- `diffCells(cur []game.Row, projected map[int]game.Row)` — the changed cells
  of a `ProjectMove`/`ProjectLock`/`ProjectHardDrop` projection (moves, spawn,
  lock, drop; ~4-8 messages per move). Call with `e.mu` held.
- `changedCells(cur, projected []game.Row, fromRow, toRow)` — the changed cells
  of a full-board projection over a row range (`ProjectClearRows` /
  `ProjectShrinkCascade`; every caller passes the full `0, Height` range).
  Call with `e.mu` held.
- Hard drops: `publishHardDrop` (competitive, NoCAS) and `publishHardDropCoop`
  (coop, merge-retry of the lock as it was decided, its footing asserted —
  made again on the board as it is when a crewmate's transform took the
  footing, rose into the landing or moved the piece) in `move.go`.

The consumer still signals `e.cellUpdated` (non-blocking) after each `pf.Apply`
so other paths can observe progress, but no CAS path blocks on it:
```go
select {
case e.cellUpdated <- struct{}{}:
default:
}
```

**Unit tests** (`internal/engine/cellorder_test.go`, no NATS server):
- `TestOrderedCellKeys` — the category publish order (active → locked → empty,
  ascending (row, col) tie-break) on a horizontal-I downward relocate.
- `TestDiffCells` — a move projection diffs to exactly the changed cells.
- `TestChangedCells` — a row-range projection diffs to exactly the changed cells.

**Integration tests** (`internal/engine`, against a real embedded NATS server via
`internal/testutil.StartServer`). Coop tests that need a pre-filled stack use the
`publishCoopRowCells` helper (`cleartiming_test.go`), which publishes one message
per occupied cell of a row. The current suite is:
- `TestEngineStart` — engine start fetches meta and playfield state and spawns a piece.
- `TestEngineMoveLeftRight` — directional moves produce the expected cell updates.
- `TestEngineHardDrop` — hard drop places the piece at the correct destination and locks it.
- `TestEngineUpdatesChannel` — updates are emitted on the `Updates` channel.
- `TestCoopLineClearRerendersOtherPlayer` / `TestCoopLineClearKeepsOtherPlayersPiece`
  — a coop line clear repaints the shared board without corrupting the other player's piece.
- `TestCoopHardDropClearsCompletingLineImmediately` — a hard drop that completes a
  line clears it at this lock (the `orderedCellKeys` landing-before-vacate order),
  not one piece later.
- `TestCoopConcurrentPlayNoPieceCorruption` — concurrent coop play keeps both pieces intact.
- `TestCoopHorizontalIFallsWithoutSpuriousLock` — the single-row horizontal I falls
  without firing a spurious lock-in.
- Gated clears (`gatedclear_test.go`): `TestCompetitiveClearCollapsesHeadroom`
  — a competitive hard-drop clear runs as a gated transform whose full-range
  diff collapses the headroom correctly (txn register advanced, no stranded
  cells); `TestGatedClearRejectsStaleGateAndRecomputes` — the
  `testHookBeforeGatedCommit` seam interleaves a competing txn write between
  projection and publish, asserting the stale gate atomically rejects the
  whole batch and the recompute (from `fetchBoardSnapshot`) converges.
- Garbage ledger (`garbage_test.go`): `TestCompetitiveRaiseLedgerFlow` — a
  clear bumps the victim's garbage register and the victim's board rises by
  the deficit (the competitive A→B row-shift path end to end);
  `TestCompetitiveSimultaneousAttacksSum` — two attackers' near-simultaneous
  CAS-adds serialize and the victim applies the exact sum;
  `TestShrinkCascadeTopsOutSqueezedPlayer` — a raise whose cascade lift runs
  the falling piece off the top eliminates its owner;
  `TestLateJoinAppliesOwedGarbage` — an engine that starts against a board
  with an outstanding deficit reconciles everything owed from the Start
  snapshot; `TestSpectatorNeverAppliesGarbage` — spectators (no `runInput`)
  structurally never apply.

TODO (not yet implemented): a "CAS failure on MoveDown → lock-in" test and a
two-engine move-visibility test.

---

## Phase 4 — Lobby

### 4.1 `internal/lobby`

#### `events.go` (types only, implement first)

As specified in Section 10 of the project structure doc.

#### `listing.go` (types only)

As specified in Section 10, plus the teams-mode fields: `GameListing.TeamSize`
(players per team), `PlayerSummary.Team` and `PlayerSummary.TeamSlot` (the
player's team 0/1 and their section index within the team board, assigned in
join order), and `GameListing.TeamMemberCount(team int) int` (how many roster
members belong to the given team). Later phases add `MaxAgents`/`InviteOnly`/
`CreatorID` (Phases 12.7/13) and `NextCount` (Phase 15).

#### `presence.go`

`runHeartbeat`: every `config.PresenceHeartbeat` (30 s), write the JSON-encoded
`PlayerPresence` via `natspkg.PutLobbyPresence(ctx, l.js, key, value)` — a KV put
carrying a fresh `config.PresenceTTL` (5 min), so if this client stops beating
the server deletes the key ~5 min later and every watcher is notified. No
`pruneStalePresence`, no `LastSeen` comparison. On context cancellation it still
best-effort-deletes the key; `Lobby.Leave(ctx)` (called synchronously from the
UI's quit/teardown while the connection is up) deletes it explicitly so other
clients get the delete event at once rather than after the TTL.

#### `lobby.go`

```go
type Lobby struct {
    playerID        string
    name            string
    kv              jetstream.KeyValue
    js              jetstream.JetStream
    Updates         chan LobbyUpdate // 256-buffered; emitUpdate drops on full (pings only, state lives below)
    mu              sync.RWMutex
    players         map[string]PlayerPresence
    games           map[string]GameListing
    abandoned       map[string]bool
    archives        []config.ArchiveRecord
    chatLog         []ChatMessage // capped at chatLogCap (200); snapshot via ChatLog()
    status          PresenceStatus
    currentGameID   string
    cancelFn        context.CancelFunc
    initialLoadDone chan struct{}
}

// New constructs the lobby (no ctx, no error); Start(ctx) launches the goroutines.
func New(js jetstream.JetStream, kv jetstream.KeyValue, playerID, name string) *Lobby
func (l *Lobby) Start(ctx context.Context) error

func (l *Lobby) Players() map[string]PlayerPresence {
    l.mu.RLock()
    defer l.mu.RUnlock()
    out := make(map[string]PlayerPresence, len(l.players))
    for k, v := range l.players { out[k] = v }
    return out
}

func (l *Lobby) Games() map[string]GameListing  // same pattern
```

`Start()` starts five goroutines: KV watcher, lobby chat consumer, archive
consumer, heartbeat, and the abandoned-game checker.

All lobby state consumed by the UI — players, games, archives, and the chat
log — lives in the Lobby under `l.mu`; a `LobbyUpdate` is only a
"re-read the snapshot" ping, because `emitUpdate` is a non-blocking send that
drops when `Updates` is full (routine during login, where the consumers
replay their backlogs before the UI pump attaches). The chat consumer appends
each message to `chatLog` before emitting; the UI re-reads `ChatLog()` on
each chat ping and `initLobby` seeds its copy from it when the pump attaches,
so replayed chat survives dropped pings (`lobby_test.go`
`TestChatBacklogSurvivesUndrainedUpdates` pins this).

**KV watcher**: `kv.WatchAll(ctx)` — on each update, decode the key prefix to
determine if it's a player or game entry, update the appropriate map under `l.mu.Lock()`,
and send a `LobbyUpdate` to `l.Updates`.

`CreateGame(ctx, mode, playerCount, teamSize)` — `playerCount` is 2–4, selected
by the user in the create game form (no longer hardcoded to 2). For
`ModeTeams` the UI passes the per-team size and `playerCount =
config.TeamCount × teamSize`; other modes pass `teamSize = 0`:
1. Generate `gameID = uuid.New().String()`
2. Call `natspkg.EnsureGameStream(ctx, l.js, gameID)`
3. Create `config.GameMeta` with the new ID, mode, player count, team size, seed, status=created, creatorID
4. Publish to `config.MetaSubject(gameID)` with `ExpectLastSeq: 0`
5. Update own roster entry
6. Update `games.<id>` KV entry (listing carries `TeamSize` for teams games,
   and — from later phases — the agent policy, invite-only flag, and
   `NextCount` piece-preview size, the last also written to meta; see Phase 15)
7. Return `gameID`

```go
// ErrTeamFull is returned by JoinGame when the requested team already has
// TeamSize members.
var ErrTeamFull = errors.New("team is full")

// JoinResult is the roster position assigned to a player by JoinGame.
type JoinResult struct {
    PlayerIdx int // GLOBAL roster index (join order across both teams)
    Team      int // teams mode: 0 = A, 1 = B
    TeamSlot  int // teams mode: section index within the team board
}
```

`JoinGame(ctx, gameID, team) (JoinResult, error)` — `team` is the team the
player picked (0 or 1; teams mode only, other modes ignore it; may fail with
`ErrTeamFull`). The caller passes `JoinResult`'s fields to `engine.New` as
`playerIdx`/`teamIdx`/`teamSlot`. The listing update is a **CAS loop** — team
capacity validation and `TeamSlot` assignment must be atomic with the roster
append, or two concurrent joiners could both land in the last slot of a team:
1. If already in the game's roster, update presence and return the existing
   `JoinResult` (rejoin is idempotent).
2. CAS loop on the `games.<id>` KV entry: `Get` the listing, validate the team
   has capacity (`TeamMemberCount(team) < TeamSize`, else `ErrTeamFull`),
   assign `TeamSlot = TeamMemberCount(team)`, append self, then
   `kv.Update(..., revision)` — on revision conflict, retry from the `Get`.
3. Publish own roster entry to `config.RosterSubject(gameID, l.playerID)` —
   only AFTER the CAS commit, so the roster never announces a join the listing
   rejected.
4. If the listing is now full (`len(Players) >= PlayerCount` — for teams this
   is exactly "both teams full", since per-team capacity is enforced above),
   set the listing to `starting` in the same CAS write and transition meta
   status to `starting`.
5. Update KV presence to `StatusInGame` with this gameID and return the
   assigned `JoinResult`.

`ToggleReady(ctx, gameID) (ToggleReadyResult, error)` — there is no `MarkReady`;
ready state is a toggle. It CAS-updates the player's `Ready` flag on the game-listing
KV entry (retrying on revision conflict) and reports whether all players are now
ready via `ToggleReadyResult{AllReady, Players, MyReady}`. Advancing to
`in_progress` is done separately by `StartGame(ctx, gameID)`, which transitions
meta to `in_progress` (setting `StartedAt`). The native UI renders each
player's state in the pre-game checklist as a filled pill badge (green
"READY" / red "NOT READY" — `readyBadge` in `nativeui/game.go`); the player's
own toggle button (`readyArea`) reads "CLICK WHEN READY TO PLAY" when not yet
ready — rendered as an `attractButton` (bas-relief bevel plus a periodic
diagonal glint sweep, the same attract chrome as the lobby's "Create a new
game" button) — and "CLICK IF NOT READY ANYMORE" (a plain `primaryButton`)
when ready (click to stand down). The pre-game countdown numeral that follows
is stacked over the player's own playfield (inside `boardCol` in
`gameBoardArea`), so it centers on the board itself rather than on the whole
board area with its NEXT well and centering whitespace.

**Abandoned-game detection & deletion.** `runAbandonedChecker` (goroutine,
started by `Start`) re-evaluates every listed game once per
`config.AbandonedCheckInterval` (1 min) via `checkAbandoned`:

- `created`/`starting` games are abandoned once
  `now - CreatedAt > config.AbandonedUnstartedTimeout` (15 min) — the creator
  never joined, or the players never readied up.
- `in_progress` games are abandoned once the game stream's `State.LastTime` is
  older than `config.AbandonedIdleTimeout` (1 min) — a live game publishes
  constantly, so a silent stream means everyone left. An `in_progress` listing
  whose stream returns `ErrStreamNotFound` is flagged immediately; other stream
  lookup errors do NOT flag (can't tell — transient failure).

The rules live in `isAbandoned(ctx, g, now)`; `now` is a parameter so tests
inject a future time rather than waiting out the timeouts. Each pass rebuilds
the `abandoned` set from scratch (resumed activity un-flags a game) and emits
`LobbyUpdateGames` when the set changes; the UI reads it via
`AbandonedGames()`. `DeleteGame(ctx, gameID)` is the user-confirmed teardown:
`natspkg.DeleteGameStream` (tolerating `ErrStreamNotFound`), then
`natspkg.PurgeGameChat` (the game's messages in the shared chat stream), then
the `games.<id>` KV delete, whose watcher event removes the listing — and its
abandoned flag — on every client.

**Integration tests**: create/join flow, presence heartbeat renewal, KV watcher
delivers updates to Maps. `abandoned_test.go`: the abandonment rules with an
injected future `now` (fresh/stale created game, active/idle started game,
deleted-stream case, `checkAbandoned` end-to-end) and `DeleteGame`'s full
teardown (stream + KV listing gone, game chat purged, lobby chat untouched,
idempotent re-delete).

---

## Phase 5 — Cleanup

### 5.1 `internal/cleanup`

`Run(ctx, js, kv, lobby) error` (there is no system-account `*nats.Conn` client —
cleanup works entirely through JetStream and the lobby maps):

1. List game streams with `natspkg.ListGameStreams(ctx, js)` (which filters
   `js.StreamNames` by the `jetris.game.>` subject). There is no
   `natssysclient`/`Jsz` fast path.
2. For each stream name matching `JETRIS_GAME_`, look up its game ID in the
   lobby's Games and Players maps.
3. Apply cleanup rules: streams with no KV entry are deleted unless their meta is
   still `starting`/`in_progress` (in which case the KV entry is re-created);
   `finished` games are archived; `created`/`starting`/`in_progress` games whose
   players are all absent are cancelled or finished-as-abandoned.
4. All state transitions go through `natspkg.PublishMeta` with CAS.

---

## Phase 6 — UI

**Later additions (see the project-structure §12 notes):** spectator screens
draw the pre-game countdown, per-board OUT markers for eliminated players
(competitive) / teams (teams), and a WINNER/WINNERS marker on the deciding
board; the lobby's GAME HISTORY header gained a score/date sort selector and
three crew filter checkboxes — Players only / Agents and players / Agents
only, one per `ArchiveRecord.AgentClass` — backed by `PlayerResult.Agent`
(stamped from the roster by `ArchiveAndCleanup`), each row a HUMANS / WITH AGENTS crew line,
and — when teams games are listed — a TEAMS OVERALL standings line
(`teamStandingsLine`: per-team wins and summed points, leader in gold); the
game screen gained the mouse control pad, the animated MOVE BUFFER strip, and
window-reactive sizing (`controls.go`, `fitCellPx`); and a window larger than the default 1280×820 is more room rather than bigger chrome — the frame keeps the display's metric, the type and the columns keep their dp size, and the playfields grow into what opens up (`boardCellMaxDp`, `opponentPlan`).

### 6.1 `internal/nativeui`

A Gio (`gioui.org`) desktop window — the sole front end. It reuses `engine`, `lobby`,
`game`, `nats`, `config`, `cleanup` unchanged and provides the presentation + input layer:

- `app.go` — `App` struct, `New`, `Run` (the `app.Window.Event()` frame loop), and the
  `screen` state machine (login → lobby → game). `app.Main()` runs on the OS main thread
  (from `main.go`); `App.Run` runs on a goroutine.
- `bridge.go` — `pumpEngine` / `pumpLobby`: drain `engine.Updates` / `lobby.Updates`, fold
  scalar state under a mutex, and call `window.Invalidate()`. No polling.
- `login.go` / `lobby.go` / `game.go` — the three screens. The lobby's game rows
  read `lb.AbandonedGames()`: an abandoned game shows a red `· abandoned` tag and
  a red `dangerButton` **Delete** whose click swaps the row's action buttons for
  an "Are you sure you want to delete this game?" confirmation on its own line
  under the game info, so it never squeezes the info text
  (`confirmDeleteID` on the App, `del`/`delYes`/`delNo` in `gameRowBtns`);
  confirming dispatches `deleteGame` (`lifecycle.go`) → `lobby.DeleteGame`.
- `controls.go` — the on-screen arcade control pad, laid out like a handheld's
  controls: a D-pad (`dpad`, one cross-shaped plate whose four arms are the arrow
  keys — ▲ rotates clockwise like ↑) and the face buttons (`faceButtons`: ↺/↻ —
  rotations as blocky circular-arrow bitmaps, `glyphCW`/`glyphCCW` — over the wide
  DROP bar and, with the hold rule, the HOLD bar), at mouse or thumb size
  (`padMouse`/`padTouch`, chosen by `App.touchUI`), flanking the playfield or under
  it as `fitBoardAndPad` plans per frame; `handlePadClicks` dispatches clicks to the
  engine only while the game is playable, draining them otherwise) and the animated
  MOVE BUFFER chip strip
  (`bufferedMovesStrip`), both drawn as blocky `fillRect` bitmap glyphs in the 8-bit
  chrome. The game screen sizes itself to the window via `fitCellPx` (`board.go`):
  player-board cells clamp to 14–56 dp after reserving room for the strip/pad,
  spectator strips fit all boards (scrolling below their minimum), the HUD column is
  ~19% of the width, the countdown scales to the window's short side; the window
  enforces `app.MinSize(760, 720)` dp so it can't shrink below what the playfield,
  strip, and pad need.
- `board.go` — board drawing via `internal/render.CellStyle` (RGBA). `drawCell` splits
  filled cells into the four panels of the NATS mark, in tints of the cell's colour
  (`CellAppearance.Panels` gates it so empty squares stay flat), `drawBoard` surrounds every playfield with a chunky `colBorder` arcade-well
  frame, `scanlines` is the subtle full-window CRT overlay painted last in
  `App.layout`, and `hardShadow` is the offset "sticker" drop shadow under
  buttons and dialogs.
- `fonts.go` — the embedded "Press Start 2P" pixel face (`PressStart2P-Regular.ttf`,
  SIL OFL 1.1 — license in `PressStart2P-OFL.txt`): `uiFontCollection()` (the Go faces
  plus the pixel face under the `pixelTypeface` name, shared by `newUITheme` and the
  layout tests) and the `a.pixel(size, txt, col)` label helper. The pixel face is the
  display font — title, headers, buttons, HUD stats, badges, countdown, banner — while
  body text (chat, lists, editors) stays in the Go faces for readability.
- `input.go` — keyboard → engine moves. The board tag registers `key.FocusFilter` +
  `key.Filter{Focus: tag, …}` each frame and is focused with `key.FocusCmd`; ←/→ move,
  ↓ soft drop, ↑/X rotate CW, Z rotate CCW, Space hard drop, C hold.
- `gesture.go` — touch gestures on the playfield, the phone versions' scheme: swipe
  left/right shifts a column per cell of travel, a tap on the left/right half rotates
  CCW/CW, a drag down soft-drops a row per cell (still steerable), a flick down
  hard-drops, a swipe up holds. `gestureArea` registers the playfield (and only it —
  never a press a pad button, the HOLD box or the chat took) as the `fieldTag` pointer
  area with a `playfield` semantic label; `boardGesture` is the router-free recognizer
  (`feed` per pointer event, touch presses only, every finger its own
  `fingerGesture`; `step`/`flush` emit toward targets set by the finger's whole
  travel, never more than `gestureBufferCap` moves ahead of the engine — so the
  piece tracks where the finger is, not where it has been — and not at all while a
  flick is in progress, `fast`, so the release is a clean `HardDrop`; the flick rule
  holds only for a gesture's first `flickWindow` (200 ms), past which a fast finger is
  a fast drag that steps like any other, and a fast finger that stops is stopped after
  `gestureStill`); `handleGestures` drains the area
  every frame and dispatches (`moveFor`) only while the game is playable. In the
  browser, `web/index.html` wraps the canvas's touch listeners and answers Gio's
  per-event `canvas.getBoundingClientRect()` from a cache while one runs — the
  synchronous layout it forces mid-gesture made iPad WebKit stop delivering touch
  events for seconds after a fast flick, and holds the frames Gio requests in the
  first 60 ms of a touch until then, so a flick's events are delivered before a frame
  can hold them up (`?nocacherect=1` disables the cache, `?delayframe=0` the hold;
  `?touchdebug=1` shows the touch/handler/frame diagnostic badge; `touchtest.html`
  is the plain-page control). Between a lock and the next spawn the board has no
  piece and a dispatched move is a no-op, so `handleGestures` holds the moves a
  gesture resolves to in that gap (`heldMoves`, `Engine.HasActivePiece`/`Started`)
  and dispatches them the moment the piece appears — a hard drop excepted, so a late
  flick never drops the next piece. `frameBegin`/`frameEnd` (`view_js.go`) mark each
  frame's span as `window.jetrisInFrame` for the page's input shim: a frame that parks
  mid-way on the engine lock (the consumer spawns the next piece with it held across
  the spawn's round trip) hands the wasm event loop back to the browser, and input
  delivered then would land in the router after the handlers drained and be discarded
  by `Router.Frame` — so the page holds it until the frame has ended.
- `lifecycle.go` — `initLobby`, create/join/spectate engine wiring, `runCountdown`,
  `returnToLobby`, `teardown` (wires `engine.OnGameFinished` → `archive.ArchiveAndCleanup`,
  and `engine.OnStreamMsg` → `recordStreamMsg` for the NATS message panel).
- `natslog.go` — the "Show NATS messages" panel: `recordStreamMsg` (the `OnStreamMsg`
  hook, capped `msgLogCap` = 5000-entry log under `a.mu`, gated on the checkbox mirror
  `msgShow`, assigning each atomic batch a tint ordinal via `msgGroup`), `natsMsgSection`
  (`msgPanelDivider` — the `gesture.Drag` resize handle — over `natsMsgPanel`, the
  scroll-to-end strip whose height `msgPanelHeightPx` resolves and clamps each frame),
  `msgRow` (per-transaction background tint, left bracket, and the `shortBatchID`
  gutter), and `jsonSpans`,
  a display-only JSON syntax colorizer rendered in the Go Mono face.
- `version.go` — `SetVersion` (called from `cmd/jetris` with the `-X main.version`
  build stamp, "dev" otherwise) and `versionBadge`, the pixel-face "VER <x>" plate
  drawn on its own chip in the window's top-right corner over every screen.
- `brand.go` — the nats.io "N" logo (`nats-icon.png`, embedded via `go:embed`,
  decoded once), `lobbyBanner` (the branding strip across the top of the lobby and
  archive screens), and `natsTag` (the inline "N"-logo + "NATS.io" chip reused on the
  login screen's tagline and at the foot of the game HUD). NATS branding is deliberately
  liberal: the chrome accent is the NATS brand blue and `colNATSGreen` is the logo's
  green, so the brand colors run through headers, buttons, and borders everywhere.
- `fireworks.go` — the victory fireworks overlay: `newFireworksShow` (rolled once in
  `pumpEngine` when `UpdateGameOver{Won: true}` arrives for a competitive/teams win,
  or when a cooperative game ends having strictly beaten the best archived co-op
  `TotalScore` for the same seat count — `beatsCoopBest` over `lobby.Archives()`,
  pure predicate `coopScoreIsRecord` in `bridge.go`: own `GameID` excluded since the
  game's archive may already have round-tripped, zero scores never count, and the
  check runs BEFORE `a.mu` is taken because `getLobby` locks it; every coop member's
  engine emits the shared game over, so the whole crew celebrates),
  `fireworksOverlay` (a paint-only full-screen `layout.Stack` layer over the game
  screen; each frame is a pure function of `gtx.Now` in the countdown/CAS-flash
  idiom, drawn at elapsed time modulo the ~8 s `cycle` and kept animating via
  `invalidate()` — the show loops until dropped), and
  `fwLogoPoints`/`fwSynadiaPoints` (via `sampleLogoPoints`), which sample the
  embedded `nats-icon.png`/`synadia-icon.png` on a 22×22 grid — with
  per-particle radial scatter velocities — so every rocket explodes into a
  small particle logo (the NATS "N"; one rocket in ten bursts into the
  Synadia "Symbol" instead — the official mark from synadia.com/about/brand,
  the white "S" swirl on the emerald rounded square — with a floor of one
  Synadia rocket forced per show since the looping choreography would
  otherwise never display one on a zero roll) that pops
  in, holds, then splits into its small squares and
  flies apart in all directions, the blocks shrinking away rather than fading
  in place and — per rocket, at random — either keeping the logo colors or
  recoloring toward one traditional fireworks color from `fwBurstPalette`
  (`drawLogoBurst`, phases split at `fwScatterStart`). Cleared in
  `startGameScreen`/`returnToLobby`, which is what ends the show.

**Lobby screen.** Player sidebar, game list (with a "Spectate" button on in-progress
games), chat (lobby-scoped lines plus a message editor — per-game messages are
filtered out here), a create game form (with a "Players"
number input 2–4), and a "Game History" section below the active games showing
archived games with mode, players, and scores — fetched from the
`JETRIS_ARCHIVE` stream on lobby load. It is drawn as an **arcade high-score
table**: a pixel-font column header (`archiveHistoryHeader` — **SCORE · TIME ·
MODE · PLAYERS**, aligned to shared `histScoreW`/`histTimeW`/`histModeW` widths
via `fixedCol`) over one `archiveHistoryRow` per game, each closed by an `hrule`
so a wrapping PLAYERS column stays visually separate from the next game. Per
row: `archiveScoreCell` (the headline `archiveScore` in gold pixel numerals —
the largest figure — over `archiveHeadlineLevel`), `archiveTimeCell`
(`archiveDuration` over the start date, `01-02 15:04`), `archiveModeCell` (mode
name over player count / `NvN`), and the flexed `archivePlayersCell`
(`archiveRosterLines`: the winner(s) first on a gold trophy line, everyone else
muted below). The list is ordered
by `sortedArchives`: headline score first (highest on top — `archiveScore`:
co-op total, best team total for teams, best player score for competitive),
then, between games with the same score, the one with the **shorter duration**
ranks higher (`archiveDuration`), with most-recently-finished breaking any
remaining tie. Each history row carries an accent-bordered
**"View board"** button (`viewBoardButton`) on the right that opens
the `screenArchive` viewer (`archive_view.go`), which rebuilds the saved
`ArchiveRecord.Boards` into `engine.BoardSnapshot`s (`boardSnapshotFromPicture`) and
redraws the playfield exactly as it stood when that game ended — the single wide board
for cooperative, one board per player (labeled by ID in player color) for competitive,
and both team boards for teams. The multi-board strip is laid by `scrollableBoards`
(shared with the spectator views): it stays centered while the boards fit, and
becomes a horizontally scrollable `material.List` (with a scrollbar) once they
are together wider than the window, so an overflowing board can be scrolled to
instead of spilling off the edge. To the LEFT of the boards a player roster
(`archiveRoster`) lists everyone in their board color with the winner(s)
highlighted — a trophy and a gold name: competitive names are colored by the
same sorted-by-PlayerID index the boards use (survivors flagged winners), teams
are grouped under color-matched TEAM A / TEAM B headers (the winning team's
header and members in gold), and cooperative players list plainly (one shared
board — no per-player color, no winner). A "Back to Lobby" `secondaryButton` returns. A centered
branding banner spans the top of both the lobby and the archive screen: the nats.io "N"
logo flanking "JETRIS: peer to peer blackboard system made with NATS.io JetStream" in the pixel face (the
"NATS.io" text in the NATS-blue accent).

**NATS message panel.** The game screen HUD (player AND spectator) has a "Show NATS
messages" checkbox (a spectator's opens the transactions window of `natstxn.go` — the
last transactions over a NOW · LIVE line — and the replay screen's NATS MSGS key / N
opens the same window on the recording around the playhead, five transactions either
side, cut on the copy's `Jetris-Batch` ids or, for an older copy, on the recorded pace).
The player's: While checked, a monospace strip across the bottom of the window
(at least 170 dp, growing with the window height — like the in-game chat list, which
grows from its 96 dp minimum) lists the tail of the messages delivered by the engine's game-stream consumers
(cells, events, meta, countdown, roster — tapped via `engine.tapMsg` → `OnStreamMsg`):
per line, the message's JetStream stream timestamp (`msg.Metadata().Timestamp`,
formatted `15:04:05.000`), the subject (accent color), and the raw JSON payload
syntax-colored by `jsonSpans`. Collection happens only while the checkbox is checked
(the UI mirrors it each frame into the `a.mu`-guarded `msgShow` flag read by the
consumer-side hook); the log resets on game entry/exit.

*Transactions.* The tap also carries each message's `Nats-Batch-Id` (the server stores
the atomic-batch headers, so a stored message still names its batch). Rows of the same
batch — a move's 4–8 cells, committed indivisibly — get three cues in that transaction's
color: a background tint with no gap between rows, a bracket down the left edge (bar
across the batch, stub closing it at the top of the first row and the bottom of the last),
and the batch id's first 6 characters printed in a fixed-width left gutter on the first
row (blank elsewhere, so the timestamp and subject columns stay aligned). One bracketed
block on screen is one atomic publish; successive batches take successive palette slots
and un-batched publishes (meta, events, countdown, roster) stay plain. Ordinals are
assigned once, at record time, and survive another consumer's message interleaving
mid-batch.

*Resizing.* A grip divider sits between the chat panel and the strip; dragging it resizes
the strip (row-resize cursor, accent while dragged). Before the first drag the height is
window-reactive; after it, the chosen height is kept, clamped to `[56 dp, available −
120 dp]` so the board and chat above always keep room.

**Spectator mode.** The lobby's "Spectate" button creates an engine in `ModeSpectator`
(no gravity, no moves, no controls). The game screen hides controls and the ready
button, showing "Spectating" as the player status. The spectator's HUD keeps the
"Back to Lobby" button (the same `backBtn` → `returnToLobby` path as a player), so a
spectator can leave at any time.

**8-bit look and feel.** The whole UI is styled as "modern 8-bit": every label that
functions as display type (title, section headers, buttons, HUD stats, ready badges,
countdown, game-over dialog, branding banner) renders in the embedded "Press Start 2P"
pixel face while body text stays in the Go faces; chrome corners are square everywhere
(no rounded rects); panels and editors carry chunky 2 dp `colBorder` frames; buttons
and the game-over dialog sit on `hardShadow`'s offset solid shadow; filled board cells
are split into the four panels of the NATS mark in tints of their colour; each playfield is wrapped in
an arcade-well frame; and a subtle `scanlines` CRT overlay is painted over every frame.
The palette is a dark blue-black (`colBg` #0d0d16, `colPanel` #16161a-ish) with the
NATS brand blue (#27aae1) as the accent. The board's cell color math
(`internal/render` blends over #111111) is unchanged.

**Button styles.** Primary actions (Play, Join, Ready, Create, Send) render via
`primaryButton`: the filled-accent `material.Button` restyled by `pixelize` (square
corners, pixel face) over a hard shadow. Non-primary actions — the lobby "Spectate"
and "Quit" buttons, the in-game "Back to Lobby" button, and the login collision-dialog
"Cancel" button — render via the `secondaryButton` helper: an accent (`colAccent`)
pixel-face label and 2 dp accent border over the `colPanel` background, also on a hard
shadow. This makes them read as clearly clickable instead of blending into the dark
window background.

**Per-square rendering** (`internal/render`). Cell appearance is computed by a single
helper, `render.CellStyle(cell, localPlayerIdx, showOutline)`, which is the one source
of truth used by every render path (own board, spectator boards, compact opponent
boards). It returns a `CellAppearance` (fill, outline color, outline width, and a
`Panels` flag set for active/locked/adversarial cells); the
native drawer fills the cell with `Fill`, strokes a 1px-inset border of width
`OutlineW` in `Outline`, and — when `Panels` is set — splits the fill into the four
panels of the NATS mark, each a tint of it. Fill is the tetromino's base color composited over the board
background (`blendHex(fg, "#111111", alpha)`; active ≈0.9, locked ≈0.7, adversarial
≈0.8) so opacity layering becomes a concrete color. Outline rules: own active piece →
white 2px; spectator → per-player color on active/locked; other player's active
piece (player view) → grid line only; locked non-adversarial → per-player color 2px
when `showOutline`; empty / adversarial / compact opponent board → 1px grid line.

---

## Phase 7 — Entrypoint

### 7.1 `cmd/jetris/main.go`

Follow the bootstrap sequence from Section 14 of the spec exactly. Use `flag` package
for CLI flags. Use `os.Signal` channel with `signal.Notify` for graceful shutdown.

The lobby is **not** created at startup — it is created when the player enters their
name in the UI (`nativeui.App.initLobby`). No NATS connection is made at startup
either (see Phase 10 — Connection Picker): the window opens immediately and the
single combined login screen (name + CONNECT TO chooser) drives the connection.
`--server`/`--context` only seed the picker's defaults.

```go
func main() {
    cfg := parseFlags()
    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()

    // The App dials NATS itself when the player hits Play; the flags only
    // seed the picker's defaults.
    names, selected, _ := natspkg.ListContexts()
    runNative(ctx, cancel, nativeui.NewWithPicker(cfg, names, selected))
}

// Gio's app.Main() owns the OS main thread and blocks forever, so App.Run runs on a
// goroutine and the process exits when the window closes (or on Ctrl-C via a
// signal.Notify goroutine — the OS main loop has no signal hook). The App owns
// the connection it dials; shutdown calls a.DrainConn() (nil-safe).
func runNative(ctx context.Context, cancel context.CancelFunc, a *nativeui.App) {
    go func() {
        defer cancel()
        _ = a.Run(ctx)   // creates the window, runs the frame loop
        a.DrainConn()
        os.Exit(0)
    }()
    app.Main()
}
```

---

## Phase 8 — Teams Mode

Built on top of Phases 1–7: a third game mode that composes the cooperative
shared-board machinery (within a team) with the competitive garbage mechanic
(between teams). Gameplay rules are in `jetris-gameplays.md` §5 ("Teams
Mode"); this phase defers to it for behavior and specifies the implementation.

**Gameplay summary.** Two teams ("A" and "B") of equal size: `TeamSize`
players each, `PlayerCount = config.TeamCount × TeamSize`. Within a team play
is exactly cooperative — one shared board of width `teamSize × 10`, height
`HeadroomRows + VisibleRows + teamSize`, per-player sections keyed by team
slot, `CanPlaceCoop` collision, merge-retry on shared-cell CAS conflicts.
Between teams it is competitive: a team's line clears add unclearable
adversarial garbage rows to the OPPOSING team's shared board. Players pick
their team when joining ("Join A" / "Join B"). A topped-out player vacates
their piece and spectates while their team plays on; a team loses when ALL of
its members have topped out, and every member of the other team — eliminated
members included — wins.

**KEY design decision — one raise semantics for every board, made safe by the
txn gate.** A garbage raise on the shared team board behaves exactly like the
competitive one (`ProjectShrinkCascade` — teams "crush" is gone): every
falling piece, whoever owns it, holds its position unless the risen stack or
garbage overlaps it, lifts by the minimum, and lifts cascade bottom-most-first
— a piece is never merged into the stack. A piece pushed off the top
eliminates its owner (listed in the batch's txn record, delivered before the
vacating cells so the owner's zero-active edge reads as an elimination), and
locked rows pushed past the top (`Full`) take the whole board — every
remaining player on it. What makes the multi-writer application safe is no
longer "never touch pieces" but the txn-gated batch: the gate admits exactly
one applier (a loser's ENTIRE batch is atomically rejected and its recompute
finds the deficit closed), and the batch's own expectations — per-subject CAS
on every cell it writes, the stack's included, plus one `ExpectForSubject`
carrier per untouched foreign piece — reject any batch built from a snapshot
a teammate's move/lock/spawn has since overtaken, so a stale projection can
never bury or duplicate a mid-flight piece, nor move the stack without a
piece that locked on it since.

### 8.1 `internal/config`

All implemented in Phase 1's `config.go` (the updated specs above are
authoritative): `ModeTeams` (enum value 2, `String() == "teams"`), `const
TeamCount = 2`, `GameMeta.TeamSize` (`team_size,omitempty`),
`PlayerResult.Team`, `ArchiveRecord.TeamSize` + `WinningTeam`
(`winning_team`; `-1` = draw or not a teams game), the
`TeamBoardWidth`/`TeamVisibleRows`/`TeamTotalRows`/`TeamVisibleRowStart`
board-dimension helpers, and the `TeamCellSubject`/`TeamCellSubjectFilter`
builders — like coop the subjects carry no player token (per-cell ownership
lives in the payload via `Cell.PlayerIdx`, which holds the GLOBAL roster
index), scoped by team index so the two boards are disjoint.
`internal/nats/subjects.go` re-exports both builders.

### 8.2 `internal/game`

No teams-specific projection exists (and no collision or rotation changes):

- `ProjectShrinkCascade(rowsToAdd, causerIdx int) ([]Row, topped []int,
  boardFull bool)` (specified in §1.3 above) serves BOTH board shapes — the
  shared team board is just the many-piece case of the same cascade-lift
  transform (pieces hold unless overlapped, lift minimally, cascade
  bottom-most-first; off-top ⇒ `topped`, locked rows past row 0 ⇒
  `boardFull`). There is no separate shared projection and no "crush".
- `AdversarialRowCount() int` — contiguous bottom rows with **≥1** adversarial
  cell ("≥1" rather than "all cells" because a garbage row can permanently
  keep the holes a skipped shared-board overlay left behind). Still monotonic,
  but no longer a publish-path guard — exactly-once is the txn gate's job; the
  agent and the tests remain its users.

### 8.3 `internal/lobby`

Specified in the updated Phase 4 above: `GameListing.TeamSize`,
`PlayerSummary.Team`/`TeamSlot`, `GameListing.TeamMemberCount(team)`,
`CreateGame(ctx, mode, playerCount, teamSize)`, and
`JoinGame(ctx, gameID, team) → (JoinResult{PlayerIdx, Team, TeamSlot}, error)`
with the `ErrTeamFull` sentinel. The listing update was converted from a plain
`kv.Put` to a CAS loop (`Get` → validate team capacity + assign `TeamSlot` +
append → `kv.Update(rev)` → retry on conflict); the roster entry is published
only after the CAS commit. Both-teams-full reuses the existing roster-full →
`starting` transition unchanged.

### 8.4 `internal/engine`

**Fields and construction.** `Engine` gains `teamIdx`/`teamSlot`/`teamSize`,
`eliminatedTeam map[string]int`, `teamOutcomeDone bool`, and shares the
competitive garbage machinery — the register mirrors
(`garbageOwed`/`garbageOwedSeq`/`garbageOwedBy`, `txnApplied`/`txnSeq`),
`toppedByShrink`, the `opponentGarbage` ledger cache, and the `applyGarbage`
channel (all specified in §3.1 above). `New(..., playerIdx, teamIdx, teamSlot)`
takes the `JoinResult` fields. The `sharedBoard()` helper (`coop || teams`)
replaces most former `ModeCooperative` checks — move routing
(`attemptMove` → `attemptMoveCoop`), lock/hard-drop merge-retry,
anchor shifting on clears, shared level sync.

**`Start()` teams branch.** Board dims
`TeamBoardWidth(teamSize) × TeamTotalRows(teamSize)`; coop-style RNG
(`rng.New(meta.Seed)` with per-player local `pieceIdx` starting at 0 — every
player draws the full deterministic 7-bag, so both teams see the identical,
fair sequence); `cellSubject`/`cellFilterSubject` route to
`TeamCellSubject(gameID, e.teamIdx, …)`; `spawnPiece` offsets the spawn column
by `teamSlot × StandardWidth` (the within-team section, NOT the global
playerIdx). Instead of the competitive roster/opponent consumers, teams starts
exactly ONE extra consumer over the opposing team's shared board
(`startTeamBoardConsumer(ctx, 1-e.teamIdx)`), whose playfield lives in
`opponentPlayfields` under `TeamBoardKey(team)` (`"team-<idx>"`) so
`OpponentSnapshots` flows to the UI unchanged. The roster is fixed before the
game starts and elimination events carry the player's team, so no roster
consumer is needed; spectators (teamIdx 0 by default) consume team 0 as their
"own" board and team 1 via the team-board consumer.

**Elimination (`handleTeamTopOut`).** `handleTopOut(ctx, locked bool)` routes
teams to `handleTeamTopOut`, which implements per-player elimination while the
team plays on. A teams player tops out on a failed spawn (locked cells in the
spawn area — a spawn covered only by a teammate's falling piece is deferred,
not fatal), on being squeezed off the top by a raise (`Topped`), or with the
whole board when a raise pushes locked rows past the top (`Full`):

1. Under `e.mu`, set `hadActivePiece = false` BEFORE publishing the vacate —
   the vacate drives our active-cell count to zero and must not read as a
   lock-in (which would spawn a next piece for an eliminated player). The
   consumer-side guard (lock-in detection gated on `getMode() == ModePlayer`,
   §3.1) catches the echo for the same reason. Mark ourselves in
   `eliminatedPlayers` / `eliminatedTeam`.
2. If our piece is still on the board, vacate it as a GATED transform (op
   `vacate`, projection: clone → `ClearActiveCellsForPlayer`; no-op if the
   piece is already gone because a shrink topped us or a prior attempt
   landed). The gate matters: a racing garbage application projecting our
   piece from a stale snapshot would otherwise resurrect the dead piece —
   racing bulk transforms serialize on the board's txn register and the loser
   recomputes from converged state.
3. Publish `EventGameOver{PlayerID, Team, Score, Level, PieceCount}` on the
   player's per-kind event subject, transition to
   spectator with `Won=false` (interim — flips to won if the team prevails),
   and emit `UpdatePlayerEliminated{EliminatedPlayerID, Team}`. NO
   `transitionGameToFinished` here — the game only finishes when a whole team
   is dead.

**Outcome (`handleTeamGameOverEvent`).** Every engine processes every
elimination event (including the echo of its own): record the sender in the
elimination maps, recount per-team eliminations, and decide the outcome
exactly once (`teamOutcomeDone`, set under `e.mu`). Events live on per-kind,
per-player subjects, but the game stream still delivers them all in one total
order, so all engines see the same elimination order and reach the
same verdict. When the OTHER team is dead: every member of our team —
including already-eliminated members — transitions with `Won=true`, and each
winning `initialMode == ModePlayer` engine calls the CAS-deduped
`transitionGameToFinished` (idempotent: finished→archived CAS plus an
already-finished check). An `UpdateGameStatus` "finished" is emitted either
way so an eliminated loser's interim message resolves. A defensive draw branch
(both teams read as dead — shouldn't happen on an ordered stream) still makes
SOMEONE finish the game so it archives.

**Line clears (`handleLockIn` teams arm, `consumer.go`).** The collapse is a
GATED transform (op `clear`, `shiftAnchors=true` for the shared board) whose
recompute re-detects the completed rows if the gate is lost; score `teamSize ×
lines` (coop scoring within the team) from the rows the COMMITTED transform
actually cleared. Publish `EventLineClear{PlayerID, Team, Score, LinesCleared,
TotalScore, TotalLines}` on the sender's per-kind subject — every engine folds
the DELTA of the cumulative totals, keeping every teammate's level/gravity in
sync — then bump the OPPOSING team board's garbage register
(`go e.bumpVictimLedgers`: one CAS-added row owed per cleared line; there is
no shrink event). `handleGameEvent` branches on teams for both event kinds
(`events.go` carries `GameEvent.Team`, `LinesCleared`, and the cumulative
`TotalScore`/`TotalLines`; `EngineUpdate.Team`).

**Per-team scoreboard.** On top of the own-team `score`, every engine keeps
`teamScores` and `teamLines` (both `[config.TeamCount]atomic.Int64`): the
clearer folds its score delta and line count into its own team's slots in
`handleLockIn`, and every OTHER engine — teammates, opposing-team players,
eliminated players, and spectators — folds the DELTA between the event's
cumulative `TotalScore`/`TotalLines` and the last totals seen from that sender
(`eventTotals`) into `teamScores[ev.Team]`/`teamLines[ev.Team]` in
`handleGameEvent` regardless of team — so a trimmed intermediate event is
subsumed by the next, and a spectator joining mid-game reconstructs the full
scoreboard from each sender's last retained event. Each fold emits `UpdateTeamStats` (both
teams' scores and levels, per-team level = `game.Level(teamLines[t])`; also
`Engine.TeamScores()`/`TeamLevels()`), and the HUD replaces the single SCORE
stat with live TEAM A / TEAM B stats (own team accented; spectators see each
team's `score · lvl N` inline and no single SCORE/LEVEL stat) — without this,
opposing players and spectators never saw a clearing team's score move (a
spectator's default `teamIdx` 0 folded only team A's clears).

**Garbage application — THE publish-path novelty is the txn-gated transform +
garbage ledger.** There is no `applyTeamShrink` (nor a competitive
`applyOpponentShrink`): both modes share `applyOwedGarbage` (§3.1), and on a
team board every ALIVE member may react to the same garbage-register echo and
race to apply the identical deficit (eliminated players and spectators don't
run `runInput`, so they structurally can't). The mechanisms that make the race
safe:

- **Exactly-once = the txn gate.** Each applier publishes one gated batch (op
  `shrink`): the board's txn register first, with per-subject CAS at its last
  sequence, restating `Applied = owed.Total`. Of several racing appliers the
  server admits exactly one — a loser's ENTIRE batch is atomically rejected
  (nothing stored), and its recompute from `fetchBoardSnapshot` finds
  `owed.Total − txn.Applied == 0` and no-ops. No merge-retry, no double-shift;
  the cumulative registers make the same math idempotent across duplicate
  signals, replays, and reconnects.
- **Raises override moves.** The applier's own in-flight move cannot race the
  raise (both run on `runInput`, the raise a barrier); a teammate's move that
  commits AFTER the raise fails its own per-subject CAS against the risen
  board and is dropped + flashed — the established discipline for any lost
  move.
- **Every cell carries its expectation.** The batch CAS-guards every cell it
  writes at the snapshot sequence — the cells of another player's snapshot
  piece, the headroom rows a fresh spawn could claim, and the stack — and
  adds one `ExpectForSubject` carrier per foreign piece it leaves untouched
  (riding an interior cell's message). So a teammate move/lock/spawn
  committed since the snapshot rejects the whole batch and the recompute sees
  the board's new reality: a mid-flight piece is never buried or duplicated,
  and a piece that spawned and locked since — in no snapshot piece to guard —
  is never left behind by the stack (hung in the air by a collapse, written
  through by a raise).
- **Eliminations travel in-band.** `ProjectShrinkCascade` reports `topped`
  (pieces pushed off the top — each owner is out) and `boardFull` (locked rows
  past the top — the team board is lost, every remaining player on it is
  out); the txn record carries both, delivered before the vacating cells, so
  remote owners route the zero-active edge to `handleTopOut` (via
  `toppedByShrink`) and `Full` tops out directly from the echo. The applier
  handles its own elimination inline (its write-through already advanced the
  register mirror, so its own echo is a no-op).

Exactly one teammate's batch commits per deficit; the rest converge and stop
(bounded at 6 gate-rejection recomputes; the common case is one batch, zero
retries). A committed raise ends with a full-board re-render (the shift
touches most of the board).

### 8.5 `internal/archive`

`playerTeams` maps playerID → team from the roster listing snapshot (the
authoritative source), with `EventGameOver.Team` as the fallback for players
missing from it. Per-player results come from the archiver's own engine plus
an event drain over `EventsSubjectFilter`: events live on per-kind, per-player
subjects, so each player's single game_over can never be overwritten by other
traffic and the drain recovers EVERY player's final score/level/piece-count.
Verdicts still never come from the replay — near-simultaneous final top-outs
put BOTH teams' last events on the stream, so no set-of-eliminated computation
can pick the winner; `WinningTeam` comes from the archiving engine's own
verdict (`GameOutcome()` + `TeamIdx()`: a won verdict names the archiver's
team, a lost verdict here means a draw — `-1`). Every winning-team member gets
`Winner: true` (the eliminated ones included) and every `PlayerResult` carries
`Team`; the record
carries `TeamSize`, `WinningTeam`, and the final per-team totals
`TeamScores`/`TeamLevels` (from the archiving engine's converged per-team
scoreboard — rendered in the history line, which previously showed no score
at all for team games). `TotalScore` stays unset for teams
(it remains cooperative-only).

`buildBoardPictures` captures the end-of-game playfield into `record.Boards`
**before** the game stream is deleted: for each board it builds the cell
subjects of the visible region and calls `FetchPlayfieldState` (latest message
per cell), then stores the non-empty cells sparsely as a `BoardPicture` (raw
cell messages, rows renumbered from the first visible row). The board set is
mode-driven — cooperative one shared board (`CoopCellSubject`), competitive one
per player ordered by ID for stable coloring (`CompetitiveCellSubject`), teams
one per team (`TeamCellSubject`) — so the snapshot is complete for every mode.

### 8.6 `internal/nativeui`

- **Lobby:** the create-game form gains a "teams" radio and a per-team count
  editor (the count label flips to "Per team:"); `createGame` converts the
  per-team count to `playerCount = TeamCount × teamSize`. Teams listings show
  per-team join buttons (`gameRowBtns.joinA`/`joinB`, "Join A (n/size)"),
  each hidden when its team is full. The archive line renders teams results
  as "teams · A 🏆 alice, bob · B carol, dave".
- **Game screen:** roster line and legend grouped under TEAM A / TEAM B
  headers (swatch colors stay GLOBAL roster colors); HUD shows
  "Teams · TEAM A/B"; the opponent sidebar is the opposing team's shared
  board labelled "OPPOSING TEAM"; spectators get `spectatorTeamBoards` —
  both teams' boards side by side (centered in the board area, or
  horizontally scrollable via `scrollableBoards` when together wider than
  the window), each under its team's name and score and the team's members
  (`teamMembers`: name and own points in the member's piece colour, in
  team-slot order, `(out)` and muted once topped out; `rosterLines` wraps
  them to the board's width, and the cell is fitted again for the lines
  they take), plus
  `spectatorTeamResultBox` beside the boards once the game is decided
  (winning team or draw via `teamsOutcome`, both teams' final scores, Back
  to Lobby). The `gameOverBox` shows an interim
  "YOU'RE OUT / Your team plays on" while the game is still in progress
  (driven by `UpdatePlayerEliminated` + the engine's interim `Won=false`
  spectator transition), then "YOUR TEAM WON!" / "YOUR TEAM LOST" once the
  outcome lands. Below the verdict it shows the final score in gold
  (`Score: N (level L)` shared total for co-op, `Your score: N (level L)`
  for competitive, `TEAM A 42 (lvl 3) · TEAM B 17 (lvl 1)` — own team
  first, via the `eng.TeamIdx()` parameter — for teams) above the
  "Back to Lobby" button.
- **Lifecycle:** `joinGame(gameID, team)` threads `lobby.JoinGame`'s
  `JoinResult` into `engine.New(..., res.PlayerIdx, res.Team, res.TeamSlot)`;
  spectate passes `0, 0, 0`.

### 8.7 Tests

- `internal/config/config_test.go` — team subject builders and board-dimension
  helpers (see §1.1 test list).
- `internal/game/cascadeshrink_test.go` — `ProjectShrinkCascade` cascade-lift
  semantics (hold / minimum lift / chained cascade / topped / boardFull; see
  the §1.3 test list) — one projection shared by competitive and team boards.
- `internal/game/teamshrink_test.go` — `AdversarialRowCount`
  monotonic counting including holed and stack-covered garbage rows.
- `internal/lobby/teamjoin_test.go` — slot assignment in join order,
  `ErrTeamFull`, rejoin idempotence, both-teams-full → `starting`, and
  concurrent joins racing the CAS loop never over-fill a team.
- `internal/engine/teams_test.go` — 2v2 integration against an embedded
  server: a clear bumps the opposing board's garbage register and the garbage
  lands there EXACTLY once — the txn gate admits one of the racing teammate
  appliers — and never on the clearing team's
  board; teammates fold the score; ALL four engines (opposing team included)
  converge on the per-team scoreboard (`TeamScores()`) while the opposing
  team's own score stays untouched; an elimination leaves the team playing on,
  the second elimination ends the game with `Won=true` on every winner
  (eliminated winner included) and meta `finished`. (The competitive side of
  the ledger — simultaneous attacks summing, cascade top-outs, late-join
  reconcile, spectator gating, gate rejection/recompute — is covered by
  `garbage_test.go` and `gatedclear_test.go`, §3.1 test list.)

---

## Phase 9 — Release Automation

**File:** `.github/workflows/release.yml`

Tag-driven releases: pushing a tag matching `v*` runs a GitHub Actions workflow that
tests, builds, and publishes — no manual steps beyond `git tag vX.Y.Z && git push origin vX.Y.Z`.

1. **`test` job** (`ubuntu-latest`) — installs the Gio Linux build dependencies
   (X11/Wayland/EGL dev headers) and runs `go test ./...`. The build matrix only
   runs if tests pass.

2. **`build` matrix** — one native runner per OS, because Gio uses cgo against
   platform headers on Linux and macOS (Windows is pure Go, `CGO_ENABLED=0`):
   linux/amd64, linux/arm64 (on `ubuntu-24.04-arm`), darwin/arm64, darwin/amd64,
   windows/amd64, windows/arm64.
   Each target builds with `-trimpath -ldflags "-s -w -X main.version=<tag>"`
   and packages the binary as `jetris-<tag>-<os>-<arch>.tar.gz` (`.zip` on
   Windows), uploaded as a workflow artifact. linux/arm64 requires the repo to
   be public (GitHub's free arm64 runners are public-repo only).

3. **`release` job** — downloads all artifacts, writes `SHA256SUMS`, and creates
   the GitHub release with `softprops/action-gh-release` using auto-generated
   release notes.

Supporting code change: `cmd/jetris/main.go` declares `var version = "dev"` and a
`--version` flag that prints it and exits; the workflow stamps the tag into it via
`-X main.version`.

Dependency note: Gio is pinned at **v0.8.0 or later** because v0.7.x depends on
`gioui.org/cpu`, whose cgo type aliases fail to compile on Linux under Go 1.24+
("cannot define new methods on non-local type"). Gio v0.8.0 removed the compute
renderer and with it that dependency. The breakage only manifests on Linux cgo
builds — macOS/Windows compile the stub variant — so it surfaces in CI, not in
local macOS development.

---

## Phase 10 — Connection Picker (login-screen server selection)

Jetris never connects at startup: the window opens immediately and the ONE
login screen combines name entry with a CONNECT TO chooser (contexts + URL).
`--server`/`--context` only seed the chooser's defaults — `--server` selects
the URL option and replaces the default URL text with its value; `--context`
picks the context option with its pull-down preset to that context (appended
to the list if the lister didn't find it). Quitting the lobby disconnects and
returns to this same screen.

**internal/nats:**
- `contexts.go` — `ListContexts() (names, selected, err)`: enumerates
  `<XDG_CONFIG_HOME|~/.config>/nats/context/*.json` (sorted; skips non-`.json`
  and directories) and reads the selected name from `<parent>/nats/context.txt`
  (reported only if its context file exists). Hand-rolled because
  `orbit.go/natscontext` exposes no lister — path resolution mirrors it.
- `Bootstrap(ctx, cfg)` (`connection.go`) — the single connect+provision path
  (invoked from `doConnectAndLogin`): `ConnectURL` when `cfg.NATSURL` set
  (with a 5 s dial timeout), else context `Connect`; then the three `Ensure*`
  calls, closing `nc` on any post-connect failure.
- `CheckConnection(cfg)` (`connection.go`) — dial, `CoreNATSPing` RTT, close;
  provisions nothing (backs the "Check connection" button). Returns a
  `CheckResult{ServerURL, ServerID, RTT}`.
- `CoreNATSPing(nc, timeout)` (`connection.go`) — inbox subscribe, publish the
  send timestamp to it, wait for the message back; a real publish→subscribe
  round trip rather than the protocol PING/PONG of `(*nats.Conn).RTT`.

**cmd/jetris/main.go:** never connects — `ListContexts` +
`nativeui.NewWithPicker(cfg, names, selected)`; `runNative(ctx, cancel, a)`;
shutdown calls `App.DrainConn()` (nil-safe) for the app-owned connection.

**internal/nativeui:** `NewWithPicker` (app.go) starts the App disconnected
and seeds the chooser from the flags (precedence: `--server` → URL option
with that value; `--context` → the context option with the pull-down preset
to it, appended if undiscovered; CLI's selected context; else URL with
`DefaultNATSURL` = `nats://demo.nats.io:4222`; the pull-down's `connCtx`
falls back to the first known context). `connSection` (login.go) renders the
chooser (a "Context:" radio + pull-down button `connDropButton` that expands
`connDropList`, a scroll-capped clickable context list; a URL radio/editor
row — the constructor's `SetText` ChangeEvent is swallowed once via
`connURLSeeded` so it can't steal the default; a "LAN party mode (embedded NATS
server)" radio row — `connEnum` value "embedded" — followed by an indented
"IP:" editor `connHostEd` pre-filled with the detected `App.lanIP` and a
"Port:" digits-only editor `connPortEd` pre-filled with
`config.DefaultEmbeddedPort` = 4222 (editing either auto-selects the option;
seeded-ChangeEvent swallow via `connHostSeeded`/`connPortSeeded`), and —
while the option is selected — a `Your server's URL is nats://<ip>:<port>`
line (`pickerAddr`, from those two fields) plus a muted `data in
./jetstream-data` hint; and the Check connection row);
`pickerConfig` resolves the choice; `doConnectAndLogin` (lifecycle.go) first `disconnect()`s any
connection left from a previous attempt, then runs `Bootstrap` (15 s cap) off
the UI goroutine — failure lands on `loginErr` for retry, success stores
`a.nc/js/kv` (App-owned; `teardown`/`DrainConn` drain it) and falls into the
normal `doLogin` flow. `quit()` also `disconnect()`s, returning the player to
the same combined screen to pick another server. `doCheckConn`/`checkConn` run
`CheckConnection` and render `✓ <server> · Core NATS ping <rtt>` (green,
`formatRTT`) or `✗ <error>` (red) under the button; in LAN mode the button
reads "Check embedded server" and the check starts the embedded server
(`ensureEmbeddedServer`) before dialing and pinging it.

**Embedded server option** ("LAN party mode (embedded NATS server)").
`pickerConfig` maps the third radio to `cfg.RunEmbedded` plus the parsed
`cfg.EmbeddedHost` (`pickerHost`, login.go: empty field → "" = auto-detect at
connect time, otherwise an IP/host name — a pasted scheme or port errors) and
`cfg.EmbeddedPort` (`pickerPort`, login.go: empty field →
`config.DefaultEmbeddedPort`, otherwise a valid 1–65535 port or a login
error); `doConnectAndLogin` then calls
`ensureEmbeddedServer(cfg.EmbeddedHost, cfg.EmbeddedPort)`
(lifecycle.go), which starts
`nats.StartEmbeddedServer(config.EmbeddedStoreDir, port)` — an in-process
JetStream-enabled `nats-server` (default account, no auth) on
`0.0.0.0:<port>` storing its data in `./jetstream-data` — records the
shareable `<ip>:<port>` (the picker's IP, else `nats.LanIP`, an outbound-route
probe with an interface-scan fallback) in `embAddr`, and rewrites the config to
`nats://<ip>:<port>` so the normal Bootstrap path connects through the
same address other players dial. The IP override only picks the advertised and
dialed address — the bind stays every interface — so it needs no restart and
any address that really reaches the machine works. A running server is reused when the
requested port matches (`embeddedPortOrDefault` maps 0 to the default); a
different port shuts it down and restarts it there. NOT loopback: a foreign
nats-server holding a `127.0.0.1:<port>`-specific bind would intercept a
loopback dial even though our `0.0.0.0` bind succeeded (a real setup on NATS
developer machines) — and as belt and braces, after connecting the app
compares `nc.ConnectedServerId()` against the embedded server's `ID()` and
fails the login with a clear "port already in use by another NATS server"
error on a mismatch. `usingEmbedded` marks the CURRENT connection as being to
the embedded server; while it is set the lobby header shows `YOUR SERVER'S
URL IS nats://<ip>:<port> — share this address so others can join you`
(`embeddedAddr`, lobby.go), which is how the host invites other players (they
connect via the NATS URL option) — the login screen previews the same URL
while the option is selected. `disconnect` clears only the mark — the server
itself runs until `teardown` shuts it down, so friends stay connected across
the host's lobby exits and reconnects. `doCheckConn` with the embedded choice
dials nothing and reports `✓ will serve/serving on nats://<addr> · data in
./jetstream-data`. Tests: `internal/nats/embedded_test.go` (the server comes
up JetStream-enabled on a random port, accepts a client and a stream create;
`LanIP` yields a parseable IPv4) and `layout_test.go` subtests for the
embedded radio's `pickerConfig` resolution (default port, custom port,
out-of-range port error, empty-field fallback; IP override, empty-field
auto-detect, bracketed IPv6, pasted-URL error) and the lobby's YOUR SERVER'S
URL IS line.

**Tests:** `internal/nats/contexts_test.go` (XDG temp-dir lister cases:
missing dir, filtering/sorting, selected, stale selection),
`internal/nats/bootstrap_test.go` (Bootstrap provisions all three resources
against the embedded server; bad URL errors without leaking; CheckConnection
returns a positive RTT and errors on an unroutable URL; CoreNATSPing times a
real round trip and fails once the server is gone),
`internal/nativeui/checkconn_test.go` (the URL check reports a measured Core
NATS ping, an unroutable URL reports ✗, the LAN-mode check starts the
embedded server, pings it, and reuses it on a second check, and an overridden
IP is the one advertised and dialed — an unreachable one failing the check), and
`layout_test.go` picker render subtests (contexts + selected default, none →
URL default, `--server` seeds the URL field and choice, `--context`
preselects and appends an undiscovered context).

---

## Phase 13 — Game Invitations

Invite-only games and player invitations, layered on the existing lobby KV.

- **Data:** `GameListing.InviteOnly`/`CreatorID`; `CreateGame(..., inviteOnly bool)`.
  `Invitation{GameID, InviteeID, FromID, FromName, Mode, Team, Declined, CreatedAt}`
  at the PER-GAME KV key `config.LobbyInviteKey(invitee, gameID)` =
  `invites.<invitee>.<gameID>` (`config.LobbyInvitePrefix`; `config.InviteTTL` =
  2 min) — a player may hold invitations to several games at once, one key each.
- **State machine = the key's lifecycle:** written → pending; deleted by the
  invitee → accepted (`JoinGame` consumes it via `consumeInvite`); rewritten with
  `Declined: true` (`DeclineInvite`) → declined, KEPT so the inviter sees the
  refusal until dismissing it; deleted by the inviter (`Uninvite`) → retracted
  (also dismisses a declined marker); `DismissInvite` drops a stale invitation
  whose game is gone.
- **Lobby (`invite.go`):** `Invite(ctx, toPlayerID, gameID, team)` writes the
  mailbox key; the KV watcher's `invites.` branch (`handleInviteUpdate`) tracks
  EVERY invitation in the bucket (inviters watch the ones they sent), surfaced by
  `MyInvites` (own pending, oldest first), `InviteTo(gameID)`, and
  `SentInvites(gameID)` (pending + declined, for the creator's status view), all
  pinged via `LobbyUpdateInvite`. `JoinGame` guards invite-only games inside its
  CAS loop — creator or fresh-invitation holder only (`inviteFor` reads KV
  directly to beat watcher lag), the invitation exempting the joiner from
  `MaxAgents`; `ErrNotInvited` otherwise. Join consumes the invitation.
- **Agent:** invitations are the resident's DEFAULT (and, without
  `Config.AutoJoin`/`--auto-join`, only) join signal — accepted automatically,
  using the invited team in teams mode; the open-game scan runs only with
  `AutoJoin`, and `joinable` skips invite-only games so it never touches them.
  A stale invitation (game gone) is dropped via `DismissInvite`; if acting on an
  invitation fails to seat the agent (`ErrTeamFull`/`ErrGameFull`) it responds
  with `DeclineInvite` rather than re-accepting the same unsatisfiable one.
- **Fullness:** `JoinGame` caps the overall roster (`ErrGameFull`) in its CAS loop for
  every mode — the authoritative guard against overfilling (a 5th into a 4-player
  game); the invite picker's capacity guard additionally refuses selections beyond
  the free seats at click time (`inviteSeatUsage`: roster + pending invitations,
  per team for teams).
- **UI (`nativeui/invite.go`):** "Invite only" create choice (since Phase 16
  the create wizard's who-can-join step) → invitee-picker modal. NO send button — selection IS the action: `handleInvitePicker` diffs each
  row's widget against its last-applied intent every frame and immediately sends
  (`lobby.Invite`; a teams change re-invites to the new team) or retracts
  (`lobby.Uninvite`). The pinned first row is the CREATOR, UNSELECTED by default —
  `openInvitePicker` takes no seat, so the creator hosts as a spectator; selecting
  the row seats them (`selfSeat`/`JoinGame`) and deselecting frees it
  (`selfSeat`/`UnjoinGame`; teams moves re-seat). Rows show live status
  (`pickerRowStatus`): "✉ invited — waiting…", "✕ declined" (re-select to
  re-invite), "joined ✓"/"joined · ready ✓" (control hidden); each row is pinned
  to a fixed height (`inviteRowHeight`) so it doesn't shrink and shift the list up
  when the control disappears on join. A bold `unit.Sp(16)` header tallies seats
  as "k/size filled — j joined · p invited · o open" (per team in teams mode). The
  candidate list stays reactive with a `keep` set so roster
  members and invitees remain listed after their presence goes in-game. When the
  roster fills, the picker closes itself and hands the creator over — `joinGame`
  (ready screen) if they kept their seat, `spectateGame` if not. "Close" hides the
  overlay non-destructively; "Cancel game" retracts all invitations
  (`cancelInviteGame`) and deletes the game. A creator who closed the picker
  (or joined and went back to the lobby) can re-open it via an **Invite** button
  on the game's lobby row while it still has open seats (`reopenInvitePicker`):
  it seeds the picker from the existing listing without re-creating the game or
  forcing a seat, pre-checking the pending invitations and reflecting the
  creator's current seat. The incoming pop-up (driven by
  `MyInvites`, oldest first, next surfacing once answered) lists the game's
  current roster and offers Accept & Play / Decline. Lobby game rows tag
  invite-only games, gate Join to creator/invitee, mark roster names
  "(joined)"/"(joined · ready ✓)", and give the creator per-invitation status
  lines (`inviteStatusRows`) with Uninvite/Dismiss buttons.
- **Tests:** `lobby/invite_test.go` (accept/decline-with-marker, retract,
  multi-invite ordering, creator/uninvited/invited-agent paths, TTL,
  consume-on-join), `agent/invite_integration_test.go` (two invited residents play
  an agents-closed invite-only game; a third, uninvited `--auto-join` resident
  stays out), `agent/invite_teams_test.go` (teams invites fill without the
  creator; over-subscribed invitees decline), `nativeui` unit tests
  (`inviteSeatUsage`, `pickerRowStatus`, reconcile-with-keep) and layout subtests
  rendering both overlays.

---

## Phase 14 — Lobby Events, Rejoin, and the Agent Invite-Default

Real-time lobby signals over core NATS, seat-preserving leave/rejoin, and the
resident agent's wait-to-be-invited default.

- **Lobby events (core NATS — no stream):** every lobby action also publishes a
  transient `LobbyEvent{Kind, GameID, PlayerID, TargetID, Team, Time}` on
  `config.LobbyEventSubject(kind)` = `jetris.lobby.event.<kind>`
  (`config.LobbyEventsFilter` = `jetris.lobby.event.>`): `game.created`
  (`CreateGame`), `game.joined` (a roster seat taken), `game.left` (a seat freed —
  `UnjoinGame`), `invite.sent` / `invite.retracted` / `invite.declined`.
  `Lobby.Start` subscribes via `startEventListener` (`js.Conn()`; failure is
  non-fatal — the KV watcher remains the source of truth) and folds FOREIGN
  events into immediate `LobbyUpdate` pings (games+players / invite), closing the
  presence-heartbeat latency gap for "who is invitable right now"; `Stop`
  unsubscribes. Captured by no stream on purpose: signals, not state — nothing to
  replay or clean up (`scripts/cleanup.sh` documents this).
- **SetReady:** `lobby.SetReady(ctx, gameID, ready)` — `ToggleReady`'s idempotent
  sibling (same CAS loop, exact value, no-op once in progress) so leaving the
  game screen can CLEAR readiness without racing a toggle.
- **Leave & rejoin (UI):** "Back to Lobby" keeps the roster seat while the game
  is alive. Pre-start it clears the READY mark (`leaveCurrentGame` →
  `SetReady(false)`); in progress it first asks "Are you sure you want to
  leave?" (`App.confirmLeave`, `confirmLeaveOverlay`, Yes-leave/No-stay);
  presence returns to In Lobby only when the game is finished/gone or no seat is
  held (`gameAlive`/`rosterHas`). The lobby row renders the held game from the
  player's view — status token **joined** / **playing** in green — with a single
  **Rejoin** button (the already-seated `JoinGame` branch returns the same
  seat/team; the stream replays the live board). `startGameScreen` seeds
  `myReady` from the roster so the READY button is accurate on rejoin.
- **Agent default:** `Config.AutoJoin` / `--auto-join` (default OFF): a resident
  waits for invitations and only scans for open agent-allowed games when the
  flag is set. `--once` composes with either behavior. The Python example agent
  mirrors the flag; `jetris-agent-guide.md` documents the mailbox scheme, the
  decline-by-rewrite protocol, the lobby event subjects, and the invite-default
  expectation for third-party residents.
- **Tests:** `lobby/rejoin_test.go` — `TestSetReady` (exact + idempotent, visible
  to peers), `TestRejoinKeepsSeat` (leave keeps the seat; rejoin returns the
  same position without growing the roster), `TestLobbyEventsPublished` (a raw
  core-NATS subscriber sees all six kinds with correct payloads).

## Phase 11 — Per-Game Chat

Lobby chat and per-game chat share the `JETRIS_CHAT` stream, distinguished
purely by the game-ID token of the subject: a game's messages on
`jetris.chat.<gameID>` (`config.GameChatSubject`), the lobby's under the
reserved game ID `lobby` (`jetris.chat.lobby`; the stream config is the one
filter `ChatSubjectFilter`). Game chat lives on its own stream with
its own retention (`MaxAge`), separate from the game blackboard.

- **lobby:** `ChatMessage.GameID` (`json:"-"`, derived from the delivery
  subject via `config.GameIDFromChatSubject` — "" = lobby); `runChatConsumer`
  consumes the whole chat stream unfiltered and tags each message;
  `SendGameChat(ctx, gameID, text, spectator)` publishes to the game subject
  (shared `publishChat` helper with `SendChat`).
- **nativeui:** the game screen (player or spectator) shows a chat strip at
  the bottom (`gameChatPanel`): this game's messages plus lobby lines folded
  in — lobby lines prefixed `@lobby` in `colLobby`; spectator messages marked
  `(spec)` (`chatLine`). Everyone types at any time, playing players
  included: while the keys drive the piece (`playing` = seated player, game
  in progress, not eliminated) the board and the chat editor compete for
  them and `handleGameFocus` (called first in the frame — see its doc for
  the two Gio router ordering rules that force this) is the switch. The
  whole game screen is the board's pointer area (`a.boardTag`) and the chat
  panel is the chat's (`a.chatTag`), both registered with `pointerArea` as
  ancestors of their widgets: a press in the panel (the editor and the Send
  button included) hands the keys to the editor, any other press — or Escape
  while typing, or the moment the game becomes playable (start/rejoin,
  tracked per engine via `playingSeen`/`playingSeenEng`) — hands them back to
  the board, and Shift-Tab toggles either way (claimed by explicit filters so
  Gio's generic Tab traversal never cycles through the other widgets). `handleKeys` claims board focus only when neither the board nor
  the chat editor has it. The holder is shown in white (`colFocus`): the
  playfield's frame (`boardFX.frame`) or a 3 dp ring around the chat panel
  (`focusRing`), and the editor's hint says which way the keys go. Before
  the start, and for spectators/eliminated players, there is no contest (the
  editor is the only key consumer). Messages starting with `@lobby` route to
  the lobby chat (`sendGameChat`). The lobby screen's chat panel filters to
  `GameID == ""`.
- **archive:** archiving a game purges its chat subject from the shared chat
  stream — but first copies the conversation into the `ArchiveRecord`
  (`Chat []config.ChatLine`, last `ArchiveChatCap` = 200 lines, via
  `gameChatHistory` reading the archiver's `lobby.ChatLog()`): after the purge
  the record is the conversation's only home.
- **archive viewer:** the archived-game screen replays the preserved chat in a
  **GAME CHAT** panel beside the boards (`archiveChatPanel`/`archiveChatLine`:
  local wall-clock time, "(spec)" markers). The panel is always laid out —
  a record with no chat (a silent game, or one archived before the field
  existed) says "No chat was recorded for this game." instead of the panel
  disappearing.

**Tests:** `TestGameChatScoping` (lobby: game vs lobby message tagging off the
subject, spectator flag round-trip), `TestGameIDFromChatSubject` (config),
`TestChatLine` + a `game-with-chat` render subtest (nativeui: formatting,
cross-game filtering), `TestArchiveChatLine`/`TestArchiveViewRendersChat`
(nativeui: preserved-chat formatting and the viewer with chat and with the
empty-state panel).

---

## Phase 12 — Headless Agent (the `mk1` reference — since retired, see Phase 17)

> **Retired.** The in-repo `mk1` (`internal/agent` + `cmd/jetris-agent`) described in
> this phase has been **removed from the repository** and replaced by the
> self-contained **`agents/golang-mk1`** module (Phase 17), which carries forward its
> planner, difficulties, and resident behavior over the pure wire protocol. This
> section is kept as the historical record of the original design; the lobby-side
> machinery it introduced (agent policy, `UnjoinGame`, cleanup grace) is still live.

A headless computer player, `mk1`: `internal/agent` (logic) + `cmd/jetris-agent` (CLI).
The agent is an ordinary peer built entirely on the exported engine/lobby API — no engine
internals, no direct cell publishes, no UI imports. See `jetris-gameplays.md` §11 for
player-facing behavior and `jetris-project-structure.md` §21 for the package reference.

**Multi-agent model.** `mk1` is the *reference* agent, not a framework. Agents are
independent programs that play by speaking the game's NATS protocol; the only contract is
the wire protocol + fair-play rules in `jetris-agent-guide.md` (no plugin interface, no
shared SDK). Contributed agents — any language — live self-contained under `agents/<name>/`
(see `agents/README.md`). `mk1` is privileged only in that, living in the repo, it reuses
the game's Go engine instead of re-implementing the protocol. `agents/example-python/`
is the worked proof of that model: a from-scratch Python agent built from the guide alone
that plays full competitive games against `mk1` over the wire (verified both ways —
winning and archiving, and losing to garbage from the Go engine) with zero Go-side
changes required.

### 12.1 Difficulty (`difficulty.go`)

`Difficulty` (easy/medium/hard) → `Tuning{PieceDelay, MoveDelay, BlunderRate,
BlunderDepth, Lookahead, MoveTimeout, DropTimeout}`. Easy: 1.5 s think, 300 ms/move, 30%
blunders over 4 ranks, no lookahead. Medium: 600 ms, 150 ms, 10% over 2, lookahead 1.
Hard: 100 ms, 30 ms, no blunders, lookahead `config.MaxNextCount`. `Lookahead` is the
max preview pieces used in planning and is always further capped by the game's own
`next_count` (Phase 14) — agents decide only on UI-visible state, so in a no-preview
game every difficulty plans one piece at a time. MoveDelay also
keeps the engine's move queue (unbounded; nothing is ever dropped) short.

### 12.2 Planner + eval (`planner.go`, `eval.go`)

Pure functions over `game.Playfield` copies. Enumeration simulates the executor's
exact script — SRS `game.Rotate` (kicks included) at the current position, one-column
`CanPlace`-gated slides, `HardDropDestination` — so every returned `Placement` is
reachable; orientations with duplicate cell shapes (O ×4, I/S/Z pairs) are pruned.
`simulateLock` stamps the destination as locked stack and clears `Row.IsFull` rows
(adversarial garbage rows never complete, matching the engine). Scoring is
Dellacherie/El-Tetris: `-4.500158825·landingHeight + 3.4181268·erodedCells −
3.2178882·rowTransitions − 9.348695·colTransitions − 7.899265·holes −
3.3855972·wells`. Planning looks ahead exactly as far as the game's piece preview:
`PlanPlacements`' variadic `upcoming` tail is fed from `Engine.NextPieces()` (never
more — the fair-visibility contract) and truncated to `Tuning.Lookahead`; each
candidate's score adds `lookaheadScore`, a beam-pruned (width 3) recursive best
play-out of the revealed pieces on the simulated board, future spawns placed at the
section-offset spawn position (`Rules.SectionIdx`) and a blocked spawn scored as a
top-out penalty. Reading the seed past `next_count` would use information a human
cannot see — in a no-preview game planning is the CURRENT piece only.
`ChoosePlacement` implements the blunder model.

### 12.3 Executor (`executor.go`)

`Mover` interface (six moves + `Playfield`, `PieceIdx`, `PlayerIdx`, `Mode`;
`*engine.Engine` satisfies it, tests fake it synchronously). `Execute` is a strict
sense–act loop: derive ONE move from live state (orientation first, then column, then
hard drop — row is ignored, gravity may pull the piece down freely), dispatch it, poll
the committed playfield until the effect appears, repeat. There is no fire-and-forget:
CAS-dropped or collision-rejected moves are never retried by the engine, so the
executor counts ineffective dispatches (same intent, piece unchanged) and returns
`ErrStalled` after 3; `AdversarialRowCount` growth returns `ErrBoardChanged`; a mode
flip returns `ErrGameOver`. The hard drop is NoCAS (cannot be silently dropped) and
completion is `PieceIdx() > startIdx`.

### 12.4 Orchestration (`agent.go`)

`Run(ctx, Config) (Result, error)` mirrors `nativeui/lifecycle.go`'s responsibilities:

- `nats.Bootstrap` (15 s), `lobby.IsNameInUse` fail-fast, `lobby.New/Start/
  WaitForInitialLoad`, best-effort `cleanup.Run` — same order as the GUI's `initLobby`.
- Game selection: `--join` (validated), `--create` (`CreateGame(competitive, N, 0)`),
  or auto-join (oldest listing passing the joinability guard). The guard covers what
  `lobby.JoinGame` does not check for competitive: `Status ∈ {created, starting}` and
  `len(Players) < PlayerCount` — joining a full/started game would "succeed" and
  corrupt winner detection. (Two clients racing the last slot remains a pre-existing
  lobby-level gap.)
- Engine wiring exactly like the GUI's `joinGame`: `engine.New(js, gameID, name,
  firstOtherRosterMember, ModeCompetitive, ModePlayer, res.PlayerIdx, 0, 0)`,
  `OnGameFinished = archive.ArchiveAndCleanup(...)` — the winner's engine drives the
  finished transition, so a winning agent must archive or the game is stranded.
- Ready→countdown election: if `ToggleReady` returns `AllReady`, the agent runs the
  countdown (publish `{"seconds":5..0}` at 1 s intervals, hold 700 ms, `StartGame`) —
  the GUI's `runCountdown` is unexported, so the agent carries its own copy.
- Poll-not-events: `engine.Updates` is lossy, so the agent polls `Mode()`, `PieceIdx()`,
  `IsEliminated()` for control flow and uses the Updates pump only for logging and to
  capture `UpdateGameOver.Won` as the preferred win/loss signal. The RNG seed comes
  from `FetchGameMeta` (the engine does not expose it).
- Per-piece loop: plan → blunder-choose → think-pause → `Execute`; `ErrBoardChanged`/
  `ErrStalled` re-plan the same piece at most 3 times, then the agent bare-hard-drops so
  it can never deadlock. On winning it waits for the archive callback (fires ~5 s after
  the finished transition); on losing it exits after a short grace or lingers until the
  game finishes (`--linger`). Teardown: engine stop, `LeaveGame`, lobby stop, drain.

### 12.5 CLI (`cmd/jetris-agent/main.go`)

Flags `--server/--context/--user/--password` (as in `cmd/jetris`), `--name`
(the agent VERSION stem; default `mk1`, the reference `Codename`), `--difficulty`
(default hard), `--join`, `--create`,
`--mode` (cooperative/competitive/teams, with `--create`), `--players`, `--wait`,
`--linger`, `--seed`, `--version`. `Run` composes the full player
name `<version>-<instance>-<difficulty>` (`composeName`): the version stem is the
agent-code generation (`Codename`, bumped on behavior changes; `--name` overrides
it for third-party agents), the instance id is 4 random hex chars minted per
connection (several copies of one version can play at once, each connection
distinguishable), and the difficulty labels strength. Every component must be
valid in BOTH a NATS subject token and the presence KV key `players.<name>`
(charset `[-/_=.a-zA-Z0-9]`), and the whole is validated against the
32-character cap. SIGINT/SIGTERM →
`signal.NotifyContext` → graceful teardown. Prints `game <id> (<mode>): WON/LOST/OVER
— score S, level L, N pieces`.

### 12.6 Tests

- `planner_test.go`/`eval_test.go`: enumeration counts per piece type (O 9, I/S/Z 17,
  T/J/L 34 on an empty 10-wide board), move-by-move script replay against the game
  rules, clear-beats-hole ranking, garbage-rows-never-clear invariants, blunder
  distribution.
- `executor_test.go`: fake `Mover` applying moves synchronously — reaches every
  enumerated target, `ErrStalled` on rejected rotations, `ErrBoardChanged` on injected
  garbage, `ErrGameOver` on mode flip, gravity-lock counts as success.
- `bot_integration_test.go` (`TestAgentVsAgent`, skipped with `-short`): full game on
  `testutil.StartServer` — hard agent creates, rigged-bad agent (BlunderRate 1) auto-joins,
  zero delays; asserts exactly one winner, the `ArchiveRecord` (2 players, 1 winner),
  and that the game stream and KV listing are deleted.

### 12.7 Agent policy and resident mode

Games decide whether agents may join, and agents live in the lobby between games:

- **Listing fields:** `GameListing.MaxAgents` (`max_agents`, 0 = agents not allowed) +
  `GameListing.AgentCount()`; `PlayerSummary.Agent` (`agent`) tags agent roster seats;
  `PlayerPresence.Agent` tags agent peers in the lobby. `CreateGame` takes a `maxBots`
  parameter (clamped to `[0, playerCount]`).
- **Enforcement:** `Lobby.SetAgent(true)` marks the peer (the agent package always sets
  it); `JoinGame` checks the policy inside its CAS loop — `ErrAgentsNotAllowed` when
  `MaxAgents == 0`, `ErrAgentSlotsFull` when `AgentCount() >= MaxAgents` — so racing agent
  joins are serialized by the same `kv.Update` that guards team capacity.
- **Un-join:** `Lobby.UnjoinGame` (new) removes the caller from a not-yet-started
  game's roster via a CAS loop, reverts `starting`→`created` when the roster is no
  longer full, checks the game META for started-ness (the listing never reads
  `in_progress`), and purges the caller's roster announcement
  (`nats.PurgeRosterEntry`, new) so engines never discover a ghost opponent.
- **GUI:** the create UI shows, for competitive mode only, an "Allow agents" checkbox
  (`widget.Bool`, off by default) and a max-agents editor (digits-only, clamped to
  `[1, players]` when checked); `createGame`/`CreateGame` carry the value. (Since
  Phase 16 these controls live on the create wizard's agents step.) Game rows
  show `agents k/N`; agent players are tagged `[agent]` in the lobby player list, game
  rows, ready roster, and in-game legend (`agentName` helper).
- **Resident agents:** auto-join mode is resident by default — `Run` wraps a per-game
  `playOne` in a scan→play→return loop until ctx is cancelled; `--once` restores
  one-shot. The scan (`selectGame`) has no deadline when resident and requires a free
  agent seat (`joinable` pre-checks the policy JoinGame enforces atomically). A joined
  game that never starts within `WaitTimeout` is abandoned via `UnjoinGame` and the
  agent rescans. `--create` defaults `MaxAgents` to all seats (the host itself is an agent);
  `Result` gains `Games`/`Wins` run totals; interruption (SIGINT) is a clean exit.
- **Cleanup grace period:** `cleanup.Run` skips games younger than one minute
  (`creationGracePeriod`) in every branch — game creation is several separate writes
  and the creator's join is another, so a peer logging in mid-creation used to be
  able to cancel a brand-new game as "orphaned"/"creator absent"; resident agents made
  that pre-existing race likely (every agent login runs cleanup, and agent-allowed games
  legitimately sit at zero players until an agent's scan joins them).
- **Tests:** `botjoin_test.go` (policy accept/reject, agent-flag stamping, concurrent
  agent joins respect the cap, un-join frees the seat / reverts status / refuses after
  start); `resident_integration_test.go` (two resident agents skip a no-agents game, play
  two consecutive human-created games, exit cleanly with correct totals).

### 12.8 All game modes

The agent plays cooperative and teams as well as competitive:

- **Rules abstraction** (`rules.go`): `Rules{Shared, PlayerIdx, SectionIdx}` selects
  the planner's collision variant — `CanPlace`/`Rotate`/`HardDropDestination` on
  private boards, the `*Coop` variants on shared boards (another player's mid-flight
  piece blocks, exactly as the engine validates moves). The executor needs no changes: it is target-based, ignores rows (gravity,
  clears and shrinks may move the piece), and its stall→re-plan path absorbs
  CAS-dropped moves on contended shared boards.
- **Join**: `joinable` accepts any mode (teams additionally needs a team with room);
  teams joins pick the least-populated team and retry the other once on a lost
  `ErrTeamFull` race. `playOne` waits briefly for the listing (its own CreateGame
  write returns before the KV watcher echoes it back).
- **Outcomes**: competitive as before; cooperative has no winner — any top-out ends
  the game, the agent reports `OVER` with the shared score, and if the agent is the
  topper its engine finishes/archives; teams — the agent's own top-out is not the
  verdict, so it stays connected until the team outcome: the engine's authoritative
  Won update (an eliminated member's LOST flips to WON when the team prevails),
  backed by polling the roster's eliminations via `IsEliminated` (lossy-channel
  fallback). Team score/level come from `TeamScores`/`TeamLevels`.
- **Archive wait** (`waitArchived` + `archiveStarted`): every mode waits until the
  game is archived by whoever is responsible — with the critical rule that once OUR
  `OnGameFinished` has started, only its completion counts: `ArchiveAndCleanup`
  transitions the meta to archived BEFORE capturing boards and publishing the
  record, so leaving on the meta signal would drain the connection under our own
  in-flight archive. A competitive loser still leaves after a short grace (the game
  continues without it).
- **CLI/GUI**: `--mode cooperative|competitive|teams` for `--create` (`--players` is
  per team in teams, like the GUI count); `Config.Mode`'s zero value is
  `config.ModeCooperative` (the enum's zero) — library callers set it explicitly.
  The "Allow agents" checkbox now shows for every mode, with max-agents
  clamped to the total player count (`TeamCount × count` for teams). Invite-only
  games never see it (their agent policy is per-invitation — `createGame` gets
  maxAgents 0); since Phase 16 that split is structural — the wizard's agents
  step is only reached for open games.
- **Tests**: `modes_integration_test.go` — a full cooperative game (two agents on one
  shared board, both report `OVER`/no winner, the topper archives) and a 1v1 teams
  game (auto team selection, garbage between team boards, exactly one winner, the
  archive records the winning team); planner unit tests for shared-board collision
  (no placement overlaps a teammate's piece; drops rest on top of it).

**Known accepted quirks:** the auto-join guard cannot close the pre-existing last-slot join race (for agent
seats specifically, JoinGame's CAS-loop policy check does close it); UnjoinGame's
meta check and listing CAS are not atomic, so an un-join racing the exact start
instant can still slip through — accepted because the agent only un-joins after a long
start-timeout; an agent-only cooperative game has no natural end (coop ends on a
top-out, and decent agents avoid topping out) — bounded only by interruption.

---

## Phase 15 — Piece Preview (`next_count`)

A per-game attribute: how many upcoming pieces the game reveals, 0 (none) to
`config.MaxNextCount` (6), chosen at creation and fixed for the game's life. It
applies to the UI for humans AND to agents — one horizon for every eye — which
re-parameterizes the fair-visibility contract from "never look ahead" to "look
ahead at most `next_count` pieces".

**Data:** `GameMeta.NextCount` (`next_count`, deliberately NOT omitempty: 0 is a
meaningful value and metas written before the field unmarshal to 0, preserving
their no-preview behavior) — meta because it is the game-stream protocol record
every peer fetches; mirrored as `GameListing.NextCount` (omitempty) for the lobby
row. `config.MaxNextCount = 6`. `CreateGame(ctx, mode, playerCount, teamSize,
maxAgents, nextCount, inviteOnly)` clamps to 0..MaxNextCount and writes both
records; unlike `MaxAgents` (join policy, listing-only) this is gameplay and
lives in meta.

**Engine:** captures `meta.NextCount` at `Start` (`e.nextCount`); accessors
`NextCount() int` and `NextPieces() []game.PieceType` — the latter a pure read
of the seekable sequence (`seq.Piece(pieceIdx+1+i)`, i < NextCount), empty for
no-preview games. No queue state exists anywhere; the preview advances the
moment a lock-in bumps `pieceIdx`. Coop/teams correctness is by construction:
each seat runs its own `pieceIdx` over the shared sequence, so "next" is
per-seat.

**UI (`nativeui`):** the create UI gains a **next-pieces editor** (`nextCountEd`,
default "1", digit-filtered, parse+clamp in the create handler; since Phase 16
it is the wizard's own piece-preview step); gameplay-not-policy, so every game
gets asked (unlike the agent policy) and it threads through both create paths
(`createGame`, `openInvitePicker`). Game rows tag "· next N". The game screen
gains a **NEXT well** (`nextWell`, players only, rendered when
`eng.NextPieces()` is non-empty): a framed sub-division to the left of the
playfield (arcade-well frame over the panel background) stacking one tile
per revealed piece top-down in play order. Tiles use the same cell size as
the playfield, so the preview reads exactly like the pieces on the board and
scales with the window alongside it (`gameBoardArea`
reserves `previewCols` extra columns plus 18 dp in the `fitCellPx` call);
each tile is `previewCols` (4) cells wide (every spawn orientation fits)
and its piece's own rows tall (`drawMiniPiece` returns the drawn height, so
the 1-row I leaves no dead row), drawn with `render.CellStyle` locked-cell
styling, horizontally centered by whole cells.

**Agent (`mk1`):** `Tuning.Lookahead` (easy 0, medium 1, hard
`config.MaxNextCount`) is the max preview pieces used in planning.
`PlanPlacements(pf, r, active, tn, upcoming...)` takes the preview variadically
— callers pass `Engine.NextPieces()`, never more — truncates it to
`tn.Lookahead`, and adds `lookaheadScore` to each candidate: a recursive,
beam-pruned (width `lookaheadBeam` = 3) best play-out of the revealed pieces on
the simulated board, future pieces spawned at the section-offset spawn
(`Rules.SectionIdx`, mirroring `engine.spawnPiece`); a blocked future spawn
scores `lookaheadTopOutPenalty` (-1e4), steering plans away from placements
that top the agent out next. The wire contract (`jetris-agent-guide.md` §1,
`agents/README.md`) now reads: an agent may compute `seq.Piece(pieceIdx+1 ..
+next_count)` and no further; `agents/example-python` stays one-ply (using
less than the allowance is always legal). `cmd/jetris-agent` gains
`--next K` (default 1) for `--create`.

**Tests:** `lookahead_test.go` — Lookahead 0 ignores a passed preview entirely
(identical ranking and scores); with the preview, planning reserves a line the
revealed next piece can finish (O stays out of a 4-wide gap an upcoming I
fills); a spawn-blocked future scores exactly the top-out penalty. The README
screenshot capture sets `NextCount: 3` so the player-view shot exercises the
HUD panel.

---

## Phase 16 — Create-Game Wizard

Replaces the lobby's inline create-option row with a single **"Create a new
game"** button (`lobby.go:createRow` → `createBtn`) that opens a modal
**wizard** (`nativeui/createwizard.go`) walking the creator through the game's
attributes one step at a time. All the option widgets survive unchanged on
`App` (`modeEnum`, `countEd`, `nextCountEd`, `createJoinEnum` — replacing the
old `inviteOnlyCb` checkbox — `allowAgentsCb`, `maxAgentsEd`); only where they
render moved. Their values persist between runs, so the wizard's defaults are
the previous game's choices.

- **State:** `createWizStep` on `App` (0 = closed; `wizStep*` constants 1-4),
  plus `wizBackBtn`/`wizNextBtn`/`wizCancelBtn` clickables.
- **Steps** (each a renderer in `createwizard.go`):
  1. `wizardModeStep` — game-type radios with one-line descriptions
     (co-op/competitive/teams) + seat-count editor (labeled "Players per
     team:" in teams mode, with a total-seats hint).
  2. `wizardNextStep` — the piece-preview count (0..`config.MaxNextCount`).
  3. `wizardJoinStep` — "Open game" vs "Invite only" radios
     (`createJoinEnum`), with a hint line matching the selection.
  4. `wizardAgentsStep` — open games only: "Allow agents to join" checkbox +
     max-agents editor.
- **Flow:** `handleCreateWizard` (called from `layoutLobby` alongside the other
  modal handlers, before the createBtn click check) dispatches Cancel (close,
  create nothing), Back, and Next each frame. Next advances 1→2→3; at step 3
  "Invite only" finishes immediately (button label **"Choose players…"**),
  "Open game" continues to step 4 (**"Create game"**). The header advertises
  "STEP n OF total" with total 3/4 following the who-can-join selection.
- **Finish:** `finishCreateWizard` does the parse/clamp the old create-row
  handler did (count ≥2, per-team ≥1; next 0-6 default 6; max agents clamped
  to total seats) and launches: `openInvitePicker(mode, count, nextCount)` for
  invite-only (agent policy stays per-invite — maxAgents 0), else
  `createGame(mode, count, maxAgents, nextCount, false)`.
- **Rendering:** the wizard reuses the invite overlays' modal treatment
  (scrim + `layout.Stack` in `layoutLobby`; priority incoming-invite > picker >
  wizard) and chrome (`hardShadow`, 3dp accent border, 480dp max width).
- **Tests:** `layout_test.go` "create-wizard" renders every step and branch
  (teams labels, agents editor shown, invite-only relabel) plus the wizard as
  the lobby's live overlay.

## Phase 17 — The self-contained reference agent (`golang-mk1`), retiring `mk1`

The in-repo `mk1` agent (Phase 12) proved the agent model but was *privileged*: it
reused the game's own engine/lobby packages, so it never exercised the wire contract
third-party agents live by. **`agents/golang-mk1`** replaces it: an independent Go
module (own `go.mod`; depending only on `nats.go` + the orbit `natscontext` helper,
nothing from `internal/`) that
implements the whole protocol from `jetris-agent-guide.md` — lobby KV CAS flows,
presence, invitations, a bit-exact PCG + 7-bag RNG port, its own engine, atomic CAS
cell batches, the garbage ledger, events, flashes, finish→archive→cleanup — with the
`mk1` planner brain carried over (Dellacherie/El-Tetris evaluation, beam-pruned
preview lookahead, the easy/medium/hard tunings and blunder model). It plays all
three modes — the cooperative and teams shared boards were ported wire-level in a
follow-up (`shared.go`: the board consumer with own-piece adoption, deferred spawns,
merge-retry clears that shift other pieces with the stack, cascading garbage lifts
with teammate-piece guards, vacate-on-elimination, team verdicts); source citations
in every protocol interaction make it a worked reading of the guide. `cmd/jetris-agent` and `internal/agent` were **deleted**; the
lobby/GUI machinery Phase 12 added (agent policy + `[agent]` tagging, `UnjoinGame` +
`PurgeRosterEntry`, the cleanup grace period) survives unchanged, exercised by the GUI
and by agents over the wire.

Hosting and residency carried over at the wire level: `--create` writes the per-game
stream (full history, no per-subject limit, atomic publish, direct get), the initial meta (CAS
"subject empty"), the KV listing (agent-friendly `max_agents` by default), and the
`game.created` event, then joins its own game; residents accept invitations (declining
modes they can't play), scan open agent-allowed competitive games oldest-first with
`--auto-join`, and un-join a game that hasn't started within `--wait` (default 10m).
Offline conformance stays a first-class feature: `--selftest` replays RNG-parity
fixtures and a planner sanity check; `rng_test.go` runs them under `go test` in the
agent's own module (it is not part of the main module's `go build ./...` / `go test
./...`). Docs updated in the same stroke: `README.md`, `agents/README.md`,
`jetris-agent-guide.md` (§3 now describes `golang-mk1`), `jetris-gameplays.md` §11,
`jetris-project-structure.md` §21.

---

## Phase 18 — Garbage Holes (`garbage_holes`)

**Goal:** a create-time rule for the garbage-raising modes (competitive, teams):
how many empty cells every garbage row an attack lands is punched with, 0..4
(`config.MaxGarbageHoles`, default 0). At 0 the raise is the classic solid,
unclearable wall. With holes, garbage becomes playable: **a garbage row clears
like any other line** once a player's locked cells have filled its holes — it
scores, counts toward the level, and sends garbage back like a line built from
scratch.

**Data:** `GameMeta.GarbageHoles` (`garbage_holes`, omitempty — 0 is the
pre-field behavior, so every older meta and agent-hosted meta reads as solid),
mirrored as `GameListing.GarbageHoles` for the lobby row's `holes N` tag.
`lobby.CreateGame(ctx, mode, playerCount, teamSize, maxAgents, nextCount,
garbageHoles, ghost, inviteOnly)` clamps and writes both.

**Rule (`internal/game`):** `Row.IsFull` becomes "every cell locked AND at least
one of them non-adversarial" — the one-line change that keeps solid rows
permanent and makes filled holed rows complete, with no second clearing rule,
register, or transform: the existing completed-row scan at lock-in, the gated
clear transform, the score and the ledger bump all just see another cleared
line. `ProjectShrinkCascade(rowsToAdd, causerIdx, holes)` leaves the `holes`
columns empty on each row of the raise (`holes[k]` per row); `RaiseHoles(width,
holes, rows, random)` draws them via `RandomGarbageHoles(width, holes)` — one
random, sorted, distinct column set shared by every row of the raise
(modern "clean" garbage whose holes line up into a well), or one draw
per row under the companion **`random_garbage_holes`** rule (a checkbox, unset
by default, `GameMeta.RandomGarbageHoles`, mirrored on the listing, forced off
at 0 holes: "messy" garbage whose holes wander) — clamped below the width so a
garbage row always keeps adversarial cells (what `AdversarialRowCount`, the UI's
landed-garbage strobe, and `garbageAttacker` rely on; the count can now drop,
which the strobe reads as "nothing landed"). A falling piece hovering over the
holes when the stack rises keeps its position and finds itself sitting in them —
the existing minimum-lift cascade, no special case.

**Engine:** captures `meta.GarbageHoles` and `meta.RandomGarbageHoles` at `Start`
(`e.garbageHoles`/`e.randomGarbageHoles`, accessors `GarbageHoles()` /
`RandomGarbageHoles()`); `applyOwedGarbage` passes `e.garbageRaiseHoles(width,
holes, rows, random)` to the projection — `game.RaiseHoles` by default, pinned
by tests (the draw is per attempt, so a gate-losing recompute simply redraws).

**UI (`nativeui`):** the wizard's preview step grows a **garbage-holes editor**
(`holesEd`, seeded "0") and a "Random hole positions" checkbox (`randomHolesCb`,
off) for competitive/teams — retitled "PREVIEW, GHOST & GARBAGE" — and forces
both to off for a cooperative game (no garbage there, no misleading tag); both
create paths thread them to `lobby.CreateGame`; `gameRow` tags "· holes N" or
"· random holes N".

**Agents:** `golang-mk1` reads `garbage_holes` from the meta, punches the holes
in its own raise (`garbageHoleColumns`, one draw per raise or per row under
`random_garbage_holes`), and applies the new
completion rule on both its live board and the planner grid (which now
distinguishes garbage, value 2, from a foreign falling piece, value 3 — the
latter still never completes a row); `--holes` / `--random-holes` host such a game.
`agents/example-python` does the same in its `completed_rows` and
`apply_owed_garbage`. The agent guide documents the rule, the meta field, and
the raise shape (§4.2, §4.4, checklist).

**Tests:** `Row.IsFull`/`CompletedRows` rule and `RandomGarbageHoles` clamps
(`garbageholes_test.go`), the projection's hole punching and the
piece-over-the-holes case (`cascadeshrink_test.go`), the end-to-end raise →
fill → clear → counter-attack flow with a pinned draw
(`TestGarbageHolesClearLikeAnyLine`), `CreateGame` storing and clamping the
field on both records, the wizard step in every mode, and the agent's grid and
live-board rule.

## Phase 19 — Modern attack table (`guideline_garbage`)

**Goal:** a create-time rule (off by default) for the garbage-raising modes that
sizes an attack by the modern attack table instead of one row per cleared
line: a **single sends nothing**, a double 1 row, a triple 2, a quad 4.
Scoring and levels keep counting lines; only the rows owed change.

**Data:** `GameMeta.GuidelineGarbage` (`guideline_garbage`, omitempty — absent
and pre-field metas read as off), mirrored as `GameListing.GuidelineGarbage`
for the lobby row's `modern attacks` tag; `lobby.CreateGame` gains a
`guidelineGarbage` bool (after `randomHoles`).

**Rule (`internal/game/attack.go`):** `AttackRows(lines, guideline)` — `lines`
by default, else `{1: 0, 2: 1, 3: 2, ≥4: 4}`. **Engine:** captures the flag at
`Start` (`e.guidelineGarbage`, accessor `GuidelineGarbage()`); `handleLockIn`
bumps the victims' ledgers with `game.AttackRows(clearedLines, ...)`, and
`bumpVictimLedgers` already no-ops at 0 — the ledger, the gate, and every
consumer are untouched.

**UI:** a "Modern attack table" checkbox (`attackTableCb`) on the wizard's preview
step for competitive/teams, threaded through both create paths; `gameRow` tags
"· modern attacks". **Agents:** `golang-mk1` reads the meta flag and sizes
its bump with `attackRows` (`--guideline-garbage` hosts such a game);
`agents/example-python` does the same in `attack_rows`. The agent guide's §4.4
attacking bullet and checklist carry the rule.

**Tests:** the `AttackRows` table (`attack_test.go`, and the agent's
`TestAttackRows`), `CreateGame` storing the flag on both records, and two
end-to-end engine tests in a guideline game — a single leaves the victim's
register unwritten (`TestGuidelineGarbageSingleSendsNothing`), a double owes
exactly one row (`TestGuidelineGarbageDoubleSendsOne`).

## Phase 20 — The Bag (`bag`)

**Goal:** a create-time play rule (the 7-bag by default) choosing the piece
randomizer every seat's sequence is dealt with: the standard **7-bag** (one of
each type shuffled, seven at a time — modern play's), the **double bag** (two
of each shuffled together, fourteen at a time: fair over a longer stretch, two
of a kind possible, droughts up to twenty-four), or **no bag** (every piece an
independent uniform draw — the old-school randomizer). One rule for every seat;
a split-pieces ration is dealt the same way.

**Data:** `config.Bag` (`""` / `"double"` / `"none"`, `Normalized` folds anything
else into the 7-bag, `Label` names it), `GameMeta.Bag` (`bag`, omitempty — absent
and pre-field metas read as the 7-bag), `GameRules.Bag` (the preset leaves it at
the 7-bag, so a preset with any other bag is custom rules), mirrored as
`GameListing.Bag` for the lobby row's `double bag` / `no bag` tag.

**Randomizer (`internal/rng`):** `NewBag(seed, set, bag)` — the standard bag is
`New` / `NewSet` bit for bit; the double bag shuffles the set doubled with
PCG(seed, bag) as ever; no bag seeds PCG(seed, index) and takes one uniform
pick. **Engine:** captures the kind at `Start` (`e.bag`, accessor `Bag()`) and
hands it to `rng.NewBag` in every mode, ration included; the offline engine
does the same off its rules. Spawning, the preview, the hold queue, garbage
and scoring read the same `Sequence` and are untouched.

**UI:** a "Piece bag" radio (`bagEnum`, `wizardBag`, `bagHint`) in the wizard's
custom rules beside the preview count, a "Piece bag: the 7-bag" line in the
preset's read-only list, the tutorial's rules step mentions it; `gameRow` tags
"· double bag" / "· no bag". **Agents:** `golang-mk1` reads the meta's `bag`
into `pieceAtBag` (`--bag` hosts such a game; `--guideline` resets it);
`example-python`'s `piece_at` takes the kind; the agent guide's §1.3, meta
table and checklist carry the rule.

**Tests:** fixtures for both kinds pinned in `rng` (`TestBagFixtures`), the
agent (`TestBagParity`, `--selftest`) and the Python selftest — full bag and
rations; every double bag two of each (`TestDoubleBagDealsEachTypeTwice`); no
bag inside its set, repeating, seekable (`TestNoBagDrawsFromTheSet`); an unknown
kind dealt as the 7-bag; `CreateGame` storing and normalizing the rule on both
records; the engine dealing every seat of a split 2v2 the double bag of its
ration and an unsplit game no bag (`TestDoubleBagReachesEverySeat`,
`TestNoBagReachesEverySeat`, `TestOfflineBag`); the wizard radio
(`TestWizardBag`).

## Phase 21 — Hidden Rows (`show_headroom`)

**Goal:** a create-time setting (off by default, off in the Modern preset)
that draws the hidden headroom rows above the playfield — the four rows a piece
spawns in — on every board of the game, **behind smoked glass**: a dark
translucent pane with a diagonal sheen and a lit lower edge where it meets the
playfield, so a piece shows dimly the moment it spawns and a stack shows how
close it is to topping out. Presentation only: spawning, the top-out rule, the
engine's visible region and the protocol are untouched, and agents ignore it.

**Data:** `GameMeta.ShowHeadroom` (`show_headroom`, omitempty — absent and
pre-field metas hide the rows), `GameRules.ShowHeadroom` (the preset leaves it
off, so a preset with the rows shown is custom rules), mirrored as
`GameListing.ShowHeadroom` for the lobby row's `hidden rows` tag.

**Engine:** captures the setting at `Start` (`e.showHeadroom`, accessor
`ShowHeadroom()`); the offline engine does the same off its rules.
`visibleRowStart` and everything that reads it are as they were.

**UI:** `drawBoard` takes a `headroom` flag — it paints from row 0 and lays
`smokedGlass` over the headroom band last of all (cells, ghost, outlines and
strobes all behind it); `boardRows` is the row count every board layout sizes
its cell by (the player's board and pad plan, the opponents' sidebar and
thumbnails, the spectator strips, the archive/replay strip). The replay reads
the setting off the recorded meta (`replayTimeline.headroom`) and its boards
snapshot the whole board with the visible region marked. The wizard's custom
rules get a "Show hidden rows" checkbox (`headroomCb`) with its hint, the
preset's read-only list a "Hidden rows: hidden" line, the tutorial's rules step
mentions it; `gameRow` tags "· hidden rows". Docs: gameplays §1b, the agent
guide's meta table, the project structure.

**Custom defaults:** with this phase the wizard's custom rules open AT the
Modern preset (`setCustomRules(config.ModernRules())` in `App.New`: next 6,
ghost and hold on, the 7-bag, hidden rows off, 1 clean hole, Modern attack table)
and a blank editor reads as the preset's value, so switching the radio to custom
is a starting point rather than a step back to the classic game
(`TestWizardCustomDefaults`).

**Tests:** the rules bundle round-trips it and the preset with it on is not the
preset (`TestRulesShowHeadroom`); `CreateGame` stores it on both records
(`TestLobbyCreateGameShowHeadroom`); the wizard checkbox reaches the custom
rules and the preset's list names it (`TestWizardHiddenRows`); the engine and
the offline engine read it (`TestShowHeadroomReachesEngine`,
`TestOfflineShowHeadroom`); the board paints headroom rows only when asked, at
the taller size (`TestBoardRowsHeadroom`); an opt-in GPU snapshot of the
player's screen with the pane (`TestHeadroomSnapshot`, `FW_SNAPSHOT_DIR`).

## Cross-Cutting Implementation Rules

These rules apply throughout all phases:

1. **No hand-rolled subject strings.** Every subject or stream name is produced by a
   `config.*` builder. No `fmt.Sprintf("jetris.game.%s...")` anywhere except in
   `config/config.go`.

2. **Goroutine lifecycle.** Every goroutine receives a `ctx context.Context` and must
   exit when `ctx.Done()` is closed. Every goroutine started in a `Start()` method
   must be stopped by the corresponding `Stop()` method or by context cancellation.
   No goroutine leaks.

3. **Channel discipline.** Channels are never closed by the sender. Receivers always
   `select` on both the data channel and `ctx.Done()`. Sends to the `Updates` channel
   are non-blocking (`select { case ch <- v: default: }`) where appropriate to prevent
   a slow UI from blocking the engine or lobby.

4. **CAS is the only concurrency mechanism for shared stream state.** No mutexes
   protecting NATS-backed state. Only `sync.RWMutex` on the in-memory lobby maps
   (which are derived state from NATS, not the source of truth). This includes
   the bulk-transform layer: exactly-once for whole-board transforms is the txn
   register's per-subject CAS (the gate riding first in the atomic batch — a
   stale gate atomically rejects the loser's entire batch), and garbage
   attacks are per-subject CAS-adds on the victim board's cumulative garbage
   register — never events, never locks.

5. **Error handling.** Functions that can fail return errors. The entrypoint calls
   `log.Fatal` on startup errors. Running goroutines log errors and continue (or exit
   via context cancellation) — they do not panic.

6. **Cell updates carry a fully-built subject.** The `CellUpdate` struct in
   `internal/nats` carries `Subject string`, so the NATS layer is subject-agnostic
   (it knows nothing about modes or players). The engine builds each subject with the
   mode-appropriate scheme via its `cellSubject(row, col)` helper — cooperative uses
   `config.CoopCellSubject` (shared board, no player token), competitive uses
   `config.CompetitiveCellSubject` (scoped by the moving player's UUID), teams uses
   `config.TeamCellSubject` (shared board scoped by team index, no player token). The
   modes' subject schemes are entirely separate, not parameterisations of one builder.

7. **Test NATS server.** All integration tests use `testutil.StartServer(t)`, not
   a running external NATS instance. Tests are hermetic.

8. **`AllowAtomicPublish` and `AllowDirect` together.** The game stream sets both
   (atomic batch publish for multi-cell moves, direct get for fast
   last-message-per-subject fetches). Verify this combination works on your NATS
   server version as the first integration test you write for `internal/nats`. If
   it fails, check the NATS server version (requires 2.12+). Mind the two server
   limits: an atomic batch holds at most **1000 messages** (default
   `max_batch_size`; the engine's NoCAS path chunks above it, and an oversized
   GATED batch is split by `splitGatedItems` into a gate head — the txn
   register plus EVERY expectation-carrying message, since a guard in a NoCAS
   tail would be no guard at all — followed by NoCAS tail chunks) and a
   multi-last
   direct get returns at most **1024 responses** (413, no pagination;
   `FetchPlayfieldState` chunks at 512 subjects, bounded by `GetLastMsgsUpToSeq`
   for a consistent snapshot). Note: the CAS merge-retry's batched refetch
   (`refetchAndMerge` → `FetchPlayfieldState` → `GetLastMsgsFor`) uses direct
   get, which is a non-consensus read — but the per-game streams are
   **single-replica**, so the only server is the leader and the read is never
   stale; the merge-retry does get a fresh sequence each retry. (On a
   multi-replica game stream direct get could read a follower briefly behind,
   which would warrant a consistent read.)

9. **Cooperative mode uses a single shared playfield.** Cooperative cell subjects
   carry no player token (the `config.CoopCellSubject` scheme) — both players
   share one wide playfield of width `playerCount × StandardWidth` (20 for 2 players).
   `Cell.PlayerIdx` tags which player's active piece each cell belongs to. Each engine
   has ONE playfield and ONE ordered consumer. Pieces can move anywhere on the full
   board. Collision detection (`CanPlaceCoop`) treats the other player's active cells
   as obstacles. Line clears span the full 20-wide rows. Both players share the SAME
   RNG sequence (`rng.New(meta.Seed)` — there is no `seed+1`); their pieces differ
   only because `spawnPiece` offsets each spawn by `playerIdx × StandardWidth`, so
   each player's pieces appear in their own section of the board. Each engine tracks
   its own `pieceIdx` locally (starting at 0). The UI renders the single wide
   playfield directly — no concatenation of separate playfields. Teams mode reuses
   this entire shared-board machinery per team (`sharedBoard()` is true for coop
   AND teams): each team's board is `teamSize × StandardWidth` wide, sections are
   keyed by `teamSlot`, and `Cell.PlayerIdx` carries the GLOBAL roster index. See
   Phase 8.
