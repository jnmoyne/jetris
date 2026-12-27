package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Config struct {
	NATSContext  string
	NATSURL      string
	NATSUser     string
	NATSPassword string
	// PlayerName (--name, or the page's ?player=) skips the login screen.
	PlayerName string
	// ServerLabel (the page's ?name=) names NATSURL for the player.
	ServerLabel string
	// ReplayGameID (--replay, or a share link's ?replay=) is a replay to
	// open on reaching the lobby.
	ReplayGameID string
	// JoinGameID (--join, or a share link's ?game=) is an open game to
	// take a seat in on reaching the lobby.
	JoinGameID       string
	RunEmbedded      bool   // run an in-process nats-server and connect to it
	EmbeddedHost     string // address it is advertised and dialed on, "" for the detected LAN IP; it listens on every interface
	EmbeddedPort     int    // 0 for DefaultEmbeddedPort
	EmbeddedWSPort   int    // WebSocket, for the browser build; 0 for DefaultEmbeddedWSPort
	EmbeddedHTTPPort int    // where the browser build is served; 0 for DefaultEmbeddedHTTPPort
	EmbeddedName     string // "" for DefaultEmbeddedName
}

// The embedded server's defaults, and the directory of its JetStream storage.
const (
	DefaultEmbeddedPort     = 4222
	DefaultEmbeddedWSPort   = 4223
	DefaultEmbeddedHTTPPort = 8080
	DefaultEmbeddedName     = "Jetris LAN Party nats server"
	EmbeddedStoreDir        = "jetstream-data"
)

// ValidatePlayerName checks that a name, which is also the player's ID, can be a
// NATS subject token and part of a KV key.
func ValidatePlayerName(name string) error {
	if len(name) == 0 {
		return fmt.Errorf("player name cannot be empty")
	}
	if len(name) > 32 {
		return fmt.Errorf("player name cannot be longer than 32 characters")
	}
	for _, r := range name {
		if !strings.ContainsRune(playerNameChars, r) {
			return fmt.Errorf("player name cannot contain %q: use only a-z, A-Z, 0-9, - and _", r)
		}
	}
	return nil
}

// playerNameChars is what a KV key takes, less the dot that separates tokens.
const playerNameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_/="

type GameMode int

const (
	ModeCooperative GameMode = iota
	ModeCompetitive
	ModeTeams
)

func (m GameMode) String() string {
	switch m {
	case ModeCooperative:
		return "cooperative"
	case ModeCompetitive:
		return "competitive"
	case ModeTeams:
		return "teams"
	default:
		return "unknown"
	}
}

const (
	DefaultTeamCount = 2
	MinTeamCount     = 2
	MaxTeamCount     = 6
)

// NormalizeTeamCount reads a recorded team count: absent (0) is
// DefaultTeamCount, anything else is clamped.
func NormalizeTeamCount(n int) int {
	if n <= 0 {
		return DefaultTeamCount
	}
	return min(max(n, MinTeamCount), MaxTeamCount)
}

// TeamLetter is A, B, C… for a team index.
func TeamLetter(team int) string {
	if team < 0 || team >= 26 {
		return strconv.Itoa(team)
	}
	return string(rune('A' + team))
}

// MaxTeamNameLen is in runes.
const MaxTeamNameLen = 16

// pieceColorNames are the piece colors, in piece order: I, O, T, S, Z, J, L.
var pieceColorNames = [...]string{"Green", "Blue", "Amber", "Violet", "Teal", "Coral", "Navy"}

// DefaultTeamNames names n teams after the piece colors.
func DefaultTeamNames(n int) []string {
	names := make([]string, n)
	for t := range names {
		names[t] = pieceColorNames[t%len(pieceColorNames)]
	}
	return names
}

// TeamName is the team's recorded name, or its letter if the game has none.
func TeamName(names []string, t int) string {
	if t >= 0 && t < len(names) {
		if name := strings.TrimSpace(names[t]); name != "" {
			return name
		}
	}
	return TeamLetter(t)
}

// NormalizeTeamNames returns exactly n names: the given ones, trimmed and cut
// to MaxTeamNameLen, with the defaults for the blank ones.
func NormalizeTeamNames(names []string, n int) []string {
	if n <= 0 {
		return nil
	}
	out := DefaultTeamNames(n)
	for t, name := range names[:min(n, len(names))] {
		name = strings.TrimSpace(name)
		if r := []rune(name); len(r) > MaxTeamNameLen {
			name = strings.TrimSpace(string(r[:MaxTeamNameLen]))
		}
		if name != "" {
			out[t] = name
		}
	}
	return out
}

// MaxGameNameLen is in characters. The name ends up in a stream name, in
// every subject of the game and in a KV key.
const MaxGameNameLen = 24

// GameName turns what a creator typed into the game's name, which is also its
// ID, or "" if nothing in it is usable. An ID is a stream name, a subject
// token and a KV key, so any run of characters other than ASCII letters,
// digits and underscores becomes one dash: "Friday night!" is Friday-night.
func GameName(s string) string {
	name := make([]byte, 0, MaxGameNameLen)
	sep := false
	for _, r := range s {
		usable := r == '_' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !usable {
			sep = true // a typed dash included
			continue
		}
		// No dash at either end: not before the first character, nor
		// when the cap leaves no room for one after it.
		if sep && len(name) > 0 {
			if len(name)+2 > MaxGameNameLen {
				break
			}
			name = append(name, '-')
		}
		if len(name) >= MaxGameNameLen {
			break
		}
		sep = false
		name = append(name, byte(r))
	}
	return string(name)
}

// GameNameReserved reports a name that would share the lobby's own chat and
// voice channels.
func GameNameReserved(name string) bool {
	return strings.EqualFold(name, LobbyChatGameID)
}

// IsGameName reports whether a game ID is a name given by the creator, not a
// generated ID.
func IsGameName(gameID string) bool {
	return gameID != "" && !isGeneratedGameID(gameID)
}

// isGeneratedGameID reports the UUID form that Lobby.CreateGame deals.
func isGeneratedGameID(id string) bool {
	return len(id) == 36 && uuid.Validate(id) == nil
}

// Bag is the randomizer every seat's piece sequence is drawn with. The values
// are recorded: they must not change.
type Bag string

const (
	BagSingle Bag = ""       // each type once per 7 pieces; the default
	BagDouble Bag = "double" // each type twice per 14 pieces
	BagNone   Bag = "none"   // every piece an independent draw
)

// Normalized reads a recorded bag; anything unknown is the 7-bag.
func (b Bag) Normalized() Bag {
	switch b {
	case BagDouble, BagNone:
		return b
	default:
		return BagSingle
	}
}

// Label is the bag's name on screen.
func (b Bag) Label() string {
	switch b.Normalized() {
	case BagDouble:
		return "double bag"
	case BagNone:
		return "no bag"
	default:
		return "7-bag"
	}
}

// Scoring is how the seats of a cooperative board are scored. The other modes
// always score per board.
type Scoring string

const (
	ScoringShared     Scoring = ""           // one score for the crew; the default
	ScoringIndividual Scoring = "individual" // each seat on its own locks; the top score wins
)

// Normalized reads a recorded scoring; anything unknown is shared.
func (s Scoring) Normalized() Scoring {
	if s == ScoringIndividual {
		return ScoringIndividual
	}
	return ScoringShared
}

// Survival is the difficulty of a cooperative game's rising floor: garbage
// rows come up from the bottom on a clock that quickens with the level
// (game.SurvivalPaceOf), the first top-out ends the game, and the time
// survived is the result.
type Survival string

const (
	SurvivalNone      Survival = "" // no rising floor; the default
	SurvivalTooEasy   Survival = "too_easy"
	SurvivalSuperEasy Survival = "super_easy"
	SurvivalVeryEasy  Survival = "very_easy"
	SurvivalEasy      Survival = "easy"
	SurvivalNormal    Survival = "normal"
	SurvivalHard      Survival = "hard"
)

// SurvivalTiers lists the tiers, easiest first.
func SurvivalTiers() []Survival {
	return []Survival{SurvivalTooEasy, SurvivalSuperEasy, SurvivalVeryEasy, SurvivalEasy, SurvivalNormal, SurvivalHard}
}

// Normalized reads a recorded tier; anything unknown is no rising floor.
func (s Survival) Normalized() Survival {
	switch s {
	case SurvivalTooEasy, SurvivalSuperEasy, SurvivalVeryEasy, SurvivalEasy, SurvivalNormal, SurvivalHard:
		return s
	default:
		return SurvivalNone
	}
}

// String is the tier's name on screen, "" for none.
func (s Survival) String() string {
	switch s.Normalized() {
	case SurvivalTooEasy:
		return "Too easy"
	case SurvivalSuperEasy:
		return "Super easy"
	case SurvivalVeryEasy:
		return "Very easy"
	case SurvivalEasy:
		return "Easy"
	case SurvivalNormal:
		return "Normal"
	case SurvivalHard:
		return "Hard"
	default:
		return ""
	}
}

// Label is the tier's tag on a lobby row, "" for none.
func (s Survival) Label() string {
	if s.Normalized() == SurvivalNone {
		return ""
	}
	return "survival (" + strings.ToLower(s.String()) + ")"
}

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
	GameID             string     `json:"game_id"`
	Mode               GameMode   `json:"mode"`
	PlayerCount        int        `json:"player_count"`
	TeamCount          int        `json:"team_count,omitempty"`           // teams; absent = DefaultTeamCount (Teams)
	TeamSize           int        `json:"team_size,omitempty"`            // teams: seats per team
	TeamNames          []string   `json:"team_names,omitempty"`           // teams; absent = letters (TeamName)
	ExtraColumns       int        `json:"extra_columns,omitempty"`        // shared boards: columns per seat beyond the first; absent = MaxExtraColumns
	NextCount          int        `json:"next_count"`                     // upcoming pieces shown, 0..MaxNextCount; binds agents too
	NoGhost            bool       `json:"no_ghost,omitempty"`             // hides the hard-drop ghost
	Hold               bool       `json:"hold,omitempty"`                 // allows holding a piece, once per piece
	GarbageHoles       int        `json:"garbage_holes,omitempty"`        // holes per garbage row, 0..MaxGarbageHoles; 0 = solid rows, which never clear
	RandomGarbageHoles bool       `json:"random_garbage_holes,omitempty"` // each garbage row draws its own holes, instead of sharing them across an attack
	GuidelineGarbage   bool       `json:"guideline_garbage,omitempty"`    // attacks by the Guideline's table, instead of one row per line
	SplitPieces        bool       `json:"split_pieces,omitempty"`         // deals the seven piece types out between teammates (rng.PieceSets); read it through SplitsPieces
	Bag                Bag        `json:"bag,omitempty"`
	ShowHeadroom       bool       `json:"show_headroom,omitempty"` // draws the headroom rows above the board; display only
	ExtraRows          int        `json:"extra_rows,omitempty"`    // shared boards: rows per seat beyond the first, at the bottom
	LineGoal           int        `json:"line_goal,omitempty"`     // the first board to clear this many lines ends the game; 0 = until a top-out
	Scoring            Scoring    `json:"scoring,omitempty"`       // read it through IndividualScoring
	Survival           Survival   `json:"survival,omitempty"`      // read it through SurvivalTier
	Seed               uint64     `json:"seed"`
	Status             GameStatus `json:"status"`
	CreatorID          string     `json:"creator_id"`
	CreatedAt          time.Time  `json:"created_at"`
	StartedAt          time.Time  `json:"started_at,omitempty"`
	FinishedAt         time.Time  `json:"finished_at,omitempty"`
	Abandoned          bool       `json:"abandoned,omitempty"`
	PieceIdx           uint64     `json:"piece_idx"`
}

// GameRules are the play rules a creator picks. Each is a GameMeta field of
// the same name, except Ghost, which the meta stores inverted.
type GameRules struct {
	NextCount          int
	Ghost              bool
	Hold               bool
	Bag                Bag
	ShowHeadroom       bool
	GarbageHoles       int
	RandomGarbageHoles bool
	GuidelineGarbage   bool
}

// ModernRules is the create wizard's "Modern" preset.
func ModernRules() GameRules {
	return GameRules{
		NextCount:        MaxNextCount,
		Ghost:            true,
		Hold:             true,
		GarbageHoles:     1,
		GuidelineGarbage: true,
	}
}

// Normalized clamps the rules to what a game of mode can honor. A cooperative
// game has garbage only from a rising floor, whose rows need a hole to be
// clearable, and never attacks.
func (r GameRules) Normalized(mode GameMode, survival Survival) GameRules {
	r.NextCount = min(max(r.NextCount, 0), MaxNextCount)
	r.Bag = r.Bag.Normalized()
	if mode == ModeCooperative {
		if survival.Normalized() == SurvivalNone {
			r.GarbageHoles, r.RandomGarbageHoles, r.GuidelineGarbage = 0, false, false
		} else {
			r.GuidelineGarbage = false
			r.GarbageHoles = max(r.GarbageHoles, MinSurvivalHoles)
		}
	}
	r.GarbageHoles = min(max(r.GarbageHoles, 0), MaxGarbageHoles)
	r.RandomGarbageHoles = r.RandomGarbageHoles && r.GarbageHoles > 0
	return r
}

// IsModern reports whether the rules amount to the Modern preset in such a
// game.
func (r GameRules) IsModern(mode GameMode, survival Survival) bool {
	return r.Normalized(mode, survival) == ModernRules().Normalized(mode, survival)
}

// Rules returns the meta's play rules.
func (m GameMeta) Rules() GameRules {
	return GameRules{
		NextCount:          m.NextCount,
		Ghost:              !m.NoGhost,
		Hold:               m.Hold,
		Bag:                m.Bag,
		ShowHeadroom:       m.ShowHeadroom,
		GarbageHoles:       m.GarbageHoles,
		RandomGarbageHoles: m.RandomGarbageHoles,
		GuidelineGarbage:   m.GuidelineGarbage,
	}
}

// Teams is the number of teams, 0 outside teams mode.
func (m GameMeta) Teams() int {
	if m.Mode != ModeTeams {
		return 0
	}
	return NormalizeTeamCount(m.TeamCount)
}

// SplitsPieces reports whether the piece types are dealt out between the
// seats of a board, which takes at least two seats.
func (m GameMeta) SplitsPieces() bool {
	return m.SplitPieces && m.SeatsPerPlayfield() > 1
}

// SeatsPerPlayfield is how many seats share one board.
func (m GameMeta) SeatsPerPlayfield() int {
	return seatsPerPlayfield(m.Mode, m.PlayerCount, m.TeamSize)
}

// BoardWidth is the width of the game's boards.
func (m GameMeta) BoardWidth() int {
	if m.Mode == ModeCompetitive {
		return StandardWidth
	}
	return SharedBoardWidth(m.SeatsPerPlayfield(), m.ExtraColumns)
}

// BoardHeight is the height of the game's boards, headroom included.
func (m GameMeta) BoardHeight() int {
	if m.Mode == ModeCompetitive {
		return StandardHeight
	}
	return SharedBoardHeight(m.SeatsPerPlayfield(), m.ExtraRows)
}

// IndividualScoring reports whether the seats of a cooperative board are
// scored on their own, which takes at least two seats.
func (m GameMeta) IndividualScoring() bool {
	return m.Scoring.Normalized() == ScoringIndividual && m.Mode == ModeCooperative && m.PlayerCount > 1
}

// SurvivalTier is the game's rising floor; only a cooperative game can have
// one.
func (m GameMeta) SurvivalTier() Survival {
	if m.Mode != ModeCooperative {
		return SurvivalNone
	}
	return m.Survival.Normalized()
}

// TeamName is what team t is called.
func (m GameMeta) TeamName(t int) string { return TeamName(m.TeamNames, t) }

func seatsPerPlayfield(mode GameMode, playerCount, teamSize int) int {
	switch mode {
	case ModeCompetitive:
		return 1
	case ModeTeams:
		return max(teamSize, 1)
	default:
		return max(playerCount, 1)
	}
}

// GameSpec is everything a creator decides about a game. Normalized makes it
// legal and Meta records it, except for MaxAgents, AgentsPauseAlone and
// InviteOnly, which are on the lobby listing.
//
// One board shared by everyone is cooperative mode, whatever the scoring;
// several boards are teams mode when seats share them, else competitive.
type GameSpec struct {
	Name             string // also the game's ID (GameName); blank for a generated one
	Mode             GameMode
	PlayerCount      int // the maximum, for an open game
	TeamCount        int
	TeamSize         int
	TeamNames        []string
	ExtraColumns     int
	ExtraRows        int
	LineGoal         int
	Scoring          Scoring
	Survival         Survival
	SplitPieces      bool
	MaxAgents        int  // seats agents may take, per team in teams mode (AgentPolicySeats)
	AgentsPauseAlone bool // open games: an agent left alone stops playing until someone joins
	InviteOnly       bool // only invited players may join, and the roster freezes at the start; else anyone may join or leave at any time
	Rules            GameRules
}

// Normalized clamps the spec to what its mode can honor.
func (s GameSpec) Normalized() GameSpec {
	s.Name = GameName(s.Name)
	if s.Mode == ModeTeams {
		s.TeamCount = NormalizeTeamCount(s.TeamCount)
		s.TeamSize = max(s.TeamSize, 1)
		s.PlayerCount = s.TeamCount * s.TeamSize
		s.TeamNames = NormalizeTeamNames(s.TeamNames, s.TeamCount)
	} else {
		s.TeamCount, s.TeamSize, s.TeamNames = 0, 0, nil
		s.PlayerCount = max(s.PlayerCount, 1)
	}
	s.MaxAgents = min(max(s.MaxAgents, 0), s.AgentPolicySeats())
	// An invite game's roster is frozen once it starts: no agent is left
	// alone.
	s.AgentsPauseAlone = s.AgentsPauseAlone && !s.InviteOnly
	// Before the rules, which depend on it.
	s.Survival = s.Survival.Normalized()
	if s.Mode != ModeCooperative {
		s.Survival = SurvivalNone
	}
	if s.Survival != SurvivalNone {
		s.LineGoal = 0
	}
	s.Rules = s.Rules.Normalized(s.Mode, s.Survival)
	if s.Mode == ModeCompetitive {
		s.ExtraColumns, s.ExtraRows = 0, 0
	} else {
		if s.ExtraColumns > 0 {
			s.ExtraColumns = ExtraColumnsPerPlayer(s.ExtraColumns)
		}
		s.ExtraRows = ExtraRowsPerPlayer(s.ExtraRows)
	}
	s.SplitPieces = s.SplitPieces && s.SeatsPerPlayfield() > 1
	s.Scoring = s.Scoring.Normalized()
	if s.Mode != ModeCooperative || s.PlayerCount < 2 {
		s.Scoring = ScoringShared
	}
	s.LineGoal = NormalizeLineGoal(s.LineGoal)
	return s
}

// AgentPolicySeats is how many seats MaxAgents counts over: a team's in teams
// mode, else the game's.
func (s GameSpec) AgentPolicySeats() int {
	if s.Mode == ModeTeams {
		return max(s.TeamSize, 1)
	}
	return max(s.PlayerCount, 1)
}

// Playfields is how many boards the game is played on.
func (s GameSpec) Playfields() int {
	switch s.Mode {
	case ModeCompetitive:
		return max(s.PlayerCount, 1)
	case ModeTeams:
		return NormalizeTeamCount(s.TeamCount)
	default:
		return 1
	}
}

// SeatsPerPlayfield is how many seats share one board.
func (s GameSpec) SeatsPerPlayfield() int {
	return seatsPerPlayfield(s.Mode, s.PlayerCount, s.TeamSize)
}

// SplitsPieces is GameMeta.SplitsPieces.
func (s GameSpec) SplitsPieces() bool {
	return s.SplitPieces && s.SeatsPerPlayfield() > 1
}

// IndividualScoring is GameMeta.IndividualScoring.
func (s GameSpec) IndividualScoring() bool {
	return s.Scoring.Normalized() == ScoringIndividual && s.Mode == ModeCooperative && s.PlayerCount > 1
}

// Meta is the record a game created from this (normalized) spec starts with.
func (s GameSpec) Meta(gameID, creatorID string, seed uint64, now time.Time) GameMeta {
	return GameMeta{
		GameID:             gameID,
		Mode:               s.Mode,
		PlayerCount:        s.PlayerCount,
		TeamCount:          s.TeamCount,
		TeamSize:           s.TeamSize,
		TeamNames:          append([]string(nil), s.TeamNames...),
		ExtraColumns:       s.ExtraColumns,
		ExtraRows:          s.ExtraRows,
		LineGoal:           s.LineGoal,
		Scoring:            s.Scoring,
		Survival:           s.Survival,
		NextCount:          s.Rules.NextCount,
		NoGhost:            !s.Rules.Ghost,
		Hold:               s.Rules.Hold,
		GarbageHoles:       s.Rules.GarbageHoles,
		RandomGarbageHoles: s.Rules.RandomGarbageHoles,
		GuidelineGarbage:   s.Rules.GuidelineGarbage,
		SplitPieces:        s.SplitPieces,
		Bag:                s.Rules.Bag,
		ShowHeadroom:       s.Rules.ShowHeadroom,
		Seed:               seed,
		Status:             GameStatusCreated,
		CreatorID:          creatorID,
		CreatedAt:          now,
	}
}

// PlayerResult is a seat's result.
type PlayerResult struct {
	PlayerID   string `json:"player_id"`
	Score      int    `json:"score"`
	Level      int    `json:"level,omitempty"` // at the end of the game
	Lines      int    `json:"lines,omitempty"` // cleared by the player's own pieces
	PieceCount uint64 `json:"piece_count"`

	Winner bool `json:"winner,omitempty"`
	Team   int  `json:"team,omitempty"` // index
	Agent  bool `json:"agent,omitempty"`

	// Stats is nil in records before version 4.
	Stats *PlayerStats `json:"stats,omitempty"`
}

// PlayerStats tallies a seat's locks, folded from its line_clear events
// (engine.TallyEvent).
type PlayerStats struct {
	Singles       int   `json:"singles,omitempty"`
	Doubles       int   `json:"doubles,omitempty"`
	Triples       int   `json:"triples,omitempty"`
	Quads         int   `json:"quads,omitempty"`
	TSpins        int   `json:"t_spins,omitempty"`       // 180 spins included; with or without lines
	MiniTSpins    int   `json:"mini_t_spins,omitempty"`  // with or without lines
	BackToBacks   int   `json:"back_to_backs,omitempty"` // difficult clears that extended a chain
	MaxCombo      int   `json:"max_combo,omitempty"`     // 1 = two clears in a row
	PerfectClears int   `json:"perfect_clears,omitempty"`
	Attack        int   `json:"attack,omitempty"`    // garbage rows sent
	PlayedMs      int64 `json:"played_ms,omitempty"` // until its top-out or the finish

	// Pieces is only carried here while folding: PlayerResult.PieceCount
	// records it.
	Pieces int `json:"-"`
}

// Played is PlayedMs as a duration; 0 = unknown.
func (s PlayerStats) Played() time.Duration { return time.Duration(s.PlayedMs) * time.Millisecond }

// ArchiveRecordVersion is the version written now. What each one means:
//
//   - 1, or absent: levels are 0-based.
//   - 2: levels are game.Level's.
//   - 3: each player's score is their own locks' total in every mode; before, a shared board's rows mixed it with the board's score (OwnScores).
//   - 4: players carry their Stats (HasStats).
const ArchiveRecordVersion = 4

const (
	archiveRecordLevels1Based = 2
	archiveRecordOwnScores    = 3
	archiveRecordStats        = 4
)

// ArchiveRecord is the archive stream's record of a finished game. Fields
// named as in GameMeta mean the same.
type ArchiveRecord struct {
	Version      int            `json:"version,omitempty"` // absent = 1 (ArchiveRecordVersion)
	GameID       string         `json:"game_id"`
	Mode         GameMode       `json:"mode"`
	PlayerCount  int            `json:"player_count"`
	Players      []PlayerResult `json:"players"`
	StartedAt    time.Time      `json:"started_at"`
	FinishedAt   time.Time      `json:"finished_at"`
	TotalScore   int            `json:"total_score,omitempty"` // cooperative
	FinalLevel   int            `json:"final_level,omitempty"` // cooperative
	TeamCount    int            `json:"team_count,omitempty"`  // read it through Teams
	TeamSize     int            `json:"team_size,omitempty"`
	TeamNames    []string       `json:"team_names,omitempty"`
	ExtraColumns int            `json:"extra_columns,omitempty"`
	ExtraRows    int            `json:"extra_rows,omitempty"`
	LineGoal     int            `json:"line_goal,omitempty"`
	Scoring      Scoring        `json:"scoring,omitempty"`
	Survival     Survival       `json:"survival,omitempty"`
	BoardRows    int            `json:"board_rows,omitempty"`  // height of the boards; read it through BoardHeight
	WinningTeam  int            `json:"winning_team"`          // teams: index; -1 for a draw or another mode
	TeamScores   []int          `json:"team_scores,omitempty"` // by team
	TeamLevels   []int          `json:"team_levels,omitempty"` // by team
	Boards       []BoardPicture `json:"boards,omitempty"`
	Chat         []ChatLine     `json:"chat,omitempty"` // the last ArchiveChatCap lines
}

// Normalize brings a record read from the stream up to version 2, by making
// its levels 1-based. What later versions added cannot be recomputed.
func (r *ArchiveRecord) Normalize() {
	if r.Version >= archiveRecordLevels1Based {
		return
	}
	for i := range r.Players {
		r.Players[i].Level++
	}
	if r.Mode == ModeCooperative && !r.IndividualScoring() {
		r.FinalLevel++
	}
	for t := range r.TeamLevels {
		r.TeamLevels[t]++
	}
	r.Version = archiveRecordLevels1Based
}

// OwnScores reports whether the players' scores are each their own locks'
// total.
func (r *ArchiveRecord) OwnScores() bool {
	return r.Version >= archiveRecordOwnScores || r.Mode == ModeCompetitive || r.IndividualScoring()
}

// HasStats reports whether the players carry their Stats.
func (r *ArchiveRecord) HasStats() bool {
	return r.Version >= archiveRecordStats
}

// Teams is the number of teams, 0 outside teams mode. Records without
// TeamCount fall back on their per-team scores.
func (r ArchiveRecord) Teams() int {
	if r.Mode != ModeTeams {
		return 0
	}
	if r.TeamCount <= 0 && len(r.TeamScores) > 0 {
		return NormalizeTeamCount(len(r.TeamScores))
	}
	return NormalizeTeamCount(r.TeamCount)
}

// TeamName is what team t was called.
func (r ArchiveRecord) TeamName(t int) string { return TeamName(r.TeamNames, t) }

// BoardHeight is the boards' height, headroom included, as recorded. A replay
// measures it off its cells instead; this is only the fallback.
func (r ArchiveRecord) BoardHeight() int {
	if r.BoardRows > 0 {
		return r.BoardRows
	}
	return TotalRows
}

// ChatLine is a line of the game's chat, copied into the record because the
// chat stream is purged of it.
type ChatLine struct {
	Name      string    `json:"name"`
	Text      string    `json:"text"`
	Timestamp time.Time `json:"ts,omitempty"`
	Spectator bool      `json:"spectator,omitempty"`
}

// ArchiveChatCap bounds the chat lines kept in a record.
const ArchiveChatCap = 200

// Replay retention: a finished game keeps its replay while it is in the
// ReplayKeepSet, that is among the top ReplayTopN of its bucket
// (SameReplayBucket), among the ReplayRecentN last to finish, or pinned.
const (
	ReplayTopN    = 10
	ReplayRecentN = 25
)

// IndividualScoring is GameMeta.IndividualScoring, for the record.
func (r ArchiveRecord) IndividualScoring() bool {
	return r.Scoring.Normalized() == ScoringIndividual && r.Mode == ModeCooperative
}

// IsSurvival reports whether the result is the time survived, not a score.
func (r ArchiveRecord) IsSurvival() bool {
	return r.SurvivalTier() != SurvivalNone
}

// SurvivalTier is GameMeta.SurvivalTier, for the record.
func (r ArchiveRecord) SurvivalTier() Survival {
	if r.Mode != ModeCooperative {
		return SurvivalNone
	}
	return r.Survival.Normalized()
}

// HeadlineScore is the score the game is ranked and listed by: the crew's,
// the best team's or the best player's.
func (r ArchiveRecord) HeadlineScore() int {
	switch r.Mode {
	case ModeCooperative:
		if !r.IndividualScoring() {
			return r.TotalScore
		}
	case ModeTeams:
		if len(r.TeamScores) > 0 {
			return slices.Max(r.TeamScores)
		}
	}
	best := 0
	for _, p := range r.Players {
		best = max(best, p.Score)
	}
	return best
}

// Duration is how long the game lasted, 0 if unknown.
func (r ArchiveRecord) Duration() time.Duration {
	if r.StartedAt.IsZero() || r.FinishedAt.IsZero() {
		return 0
	}
	return max(r.FinishedAt.Sub(r.StartedAt), 0)
}

// RankBefore reports whether r outranks o: by the higher score, then the
// shorter game; between survival games by the longer game, then the higher
// score; then by RecentBefore. Survival games all rank after the others. It
// is a total order: every client computes the same ranking.
func (r ArchiveRecord) RankBefore(o ArchiveRecord) bool {
	survival := r.IsSurvival()
	if survival != o.IsSurvival() {
		return !survival
	}
	higher := cmp.Compare(r.HeadlineScore(), o.HeadlineScore())
	longer := cmp.Compare(r.Duration(), o.Duration())
	order := cmp.Or(higher, -longer)
	if survival {
		order = cmp.Or(longer, higher)
	}
	if order != 0 {
		return order > 0
	}
	return r.RecentBefore(o)
}

// RecentBefore reports whether r finished after o. The game ID makes it a
// total order.
func (r ArchiveRecord) RecentBefore(o ArchiveRecord) bool {
	if !r.FinishedAt.Equal(o.FinishedAt) {
		return r.FinishedAt.After(o.FinishedAt)
	}
	return r.GameID < o.GameID
}

// SameReplayBucket reports whether two records are ranked against each other:
// same mode, scoring and survival tier, both with or both without agents.
func (r ArchiveRecord) SameReplayBucket(o ArchiveRecord) bool {
	return r.replayBucket() == o.replayBucket()
}

type replayBucketKey struct {
	mode       GameMode
	individual bool
	survival   Survival
	agents     bool
}

func (r ArchiveRecord) replayBucket() replayBucketKey {
	return replayBucketKey{r.Mode, r.IndividualScoring(), r.SurvivalTier(), r.HasAgents()}
}

// uniqueRecords keeps one record per game, the last one.
func uniqueRecords(recs []ArchiveRecord) []ArchiveRecord {
	idx := make(map[string]int, len(recs))
	out := make([]ArchiveRecord, 0, len(recs))
	for _, r := range recs {
		if r.GameID == "" {
			continue
		}
		if i, dup := idx[r.GameID]; dup {
			out[i] = r
			continue
		}
		idx[r.GameID] = len(out)
		out = append(out, r)
	}
	return out
}

// rankedReplayBuckets groups the records by bucket, each in RankBefore order.
func rankedReplayBuckets(recs []ArchiveRecord) map[replayBucketKey][]ArchiveRecord {
	buckets := make(map[replayBucketKey][]ArchiveRecord)
	for _, r := range uniqueRecords(recs) {
		k := r.replayBucket()
		buckets[k] = append(buckets[k], r)
	}
	for _, b := range buckets {
		sort.SliceStable(b, func(i, j int) bool { return b[i].RankBefore(b[j]) })
	}
	return buckets
}

// ReplayTopRanked returns the games in the top ReplayTopN of their bucket.
func ReplayTopRanked(recs []ArchiveRecord) map[string]bool {
	top := make(map[string]bool)
	for _, b := range rankedReplayBuckets(recs) {
		for _, r := range b[:min(len(b), ReplayTopN)] {
			top[r.GameID] = true
		}
	}
	return top
}

// ReplayTopRankedCut returns the games the history marks TOP 10: those of
// ReplayTopRanked whose bucket holds more games than that, so that the mark
// means something.
func ReplayTopRankedCut(recs []ArchiveRecord) map[string]bool {
	top := make(map[string]bool)
	for _, b := range rankedReplayBuckets(recs) {
		if len(b) <= ReplayTopN {
			continue
		}
		for _, r := range b[:ReplayTopN] {
			top[r.GameID] = true
		}
	}
	return top
}

// ReplayRank is rec's rank in its bucket, 1 being the best, and the size of
// the bucket. recs need not hold rec yet.
func ReplayRank(recs []ArchiveRecord, rec ArchiveRecord) (rank, of int) {
	rank, of = 1, 1
	for _, r := range uniqueRecords(recs) {
		if r.GameID == rec.GameID || !r.SameReplayBucket(rec) {
			continue
		}
		of++
		if r.RankBefore(rec) {
			rank++
		}
	}
	return rank, of
}

// ReplayRecent returns the ReplayRecentN last games to finish.
func ReplayRecent(recs []ArchiveRecord) map[string]bool {
	all := uniqueRecords(recs)
	sort.SliceStable(all, func(i, j int) bool { return all[i].RecentBefore(all[j]) })
	recent := make(map[string]bool, ReplayRecentN)
	for _, r := range all[:min(len(all), ReplayRecentN)] {
		recent[r.GameID] = true
	}
	return recent
}

// ReplayKeepSet returns the games whose replay is kept (see ReplayTopN).
func ReplayKeepSet(recs []ArchiveRecord, pinned map[string]bool) map[string]bool {
	keep := ReplayTopRanked(recs)
	for id := range ReplayRecent(recs) {
		keep[id] = true
	}
	for id, on := range pinned {
		if on {
			keep[id] = true
		}
	}
	return keep
}

// ReplayPin is the value of a pin (LobbyPinKey), for the record only: the
// key's existence is what pins.
type ReplayPin struct {
	GameID   string    `json:"game_id"`
	PinnedBy string    `json:"pinned_by,omitempty"` // a player name
	PinnedAt time.Time `json:"pinned_at"`
}

// HasAgents reports whether an agent played.
func (r ArchiveRecord) HasAgents() bool {
	return slices.ContainsFunc(r.Players, func(p PlayerResult) bool { return p.Agent })
}

// Agent classes, in the order the history lists them.
const (
	AgentClassAgentsOnly = iota
	AgentClassMixed
	AgentClassHumansOnly // also a record with no players
)

// AgentClass is who played: agents, humans or both.
func (r ArchiveRecord) AgentClass() int {
	switch {
	case !r.HasAgents():
		return AgentClassHumansOnly
	case slices.ContainsFunc(r.Players, func(p PlayerResult) bool { return !p.Agent }):
		return AgentClassMixed
	default:
		return AgentClassAgentsOnly
	}
}

// BoardPicture is one board's visible rows as the game ended.
type BoardPicture struct {
	Label  string      `json:"label,omitempty"` // player ID or team name, "" in cooperative
	Idx    int         `json:"idx"`             // player or team, for the color; -1 for none
	Width  int         `json:"w"`
	Height int         `json:"h"`
	Cells  []BoardCell `json:"cells,omitempty"` // the non-empty ones
}

// BoardCell is one cell of a BoardPicture; Data is its game.Cell message as
// published.
type BoardCell struct {
	Row  int             `json:"r"` // 0 = first visible row
	Col  int             `json:"c"`
	Data json.RawMessage `json:"d"`
}

const (
	// Every board has the same headroom, where pieces spawn. Only shared
	// boards grow, downwards (SharedBoardHeight).
	HeadroomRows    = 4
	VisibleRows     = 20
	VisibleRowStart = HeadroomRows
	TotalRows       = HeadroomRows + VisibleRows
	StandardHeight  = TotalRows
	StandardWidth   = 10

	// Range and default of GameMeta.ExtraRows.
	MinExtraRows     = 0
	MaxExtraRows     = 10
	DefaultExtraRows = MinExtraRows

	// Default and cap of GameMeta.LineGoal.
	DefaultLineGoal = 40
	MaxLineGoal     = 999

	// Cap of GameMeta.NextCount.
	MaxNextCount = 6

	// Cap of GameMeta.GarbageHoles.
	MaxGarbageHoles = 4
	// Its floor in a survival game: a raised row must be clearable.
	MinSurvivalHoles = 1

	// Range and default of GameMeta.ExtraColumns. The minimum is as wide
	// as an I, so neighbors never spawn on each other; the maximum gives
	// each seat a full board's width.
	MinExtraColumns     = 4
	MaxExtraColumns     = StandardWidth
	DefaultExtraColumns = MinExtraColumns

	// A landed piece locks after LockDelay. Each shift or rotation
	// restarts it, up to LockDelayMoveResets times, a count renewed when
	// the piece reaches a new lowest row.
	LockDelay           = 500 * time.Millisecond
	LockDelayMoveResets = 15

	// IdlePieceVacateAfter is how long a falling piece may stand still on
	// a shared board before the other players remove it. A live piece
	// always falls or locks sooner.
	IdlePieceVacateAfter = 10 * time.Second

	// SpawnBlockedVacateAfter is how long the same cells of another
	// seat's piece may block a seat's spawn before it removes them. A
	// live piece rewrites its cells sooner.
	SpawnBlockedVacateAfter = 3 * time.Second

	// SpawnHoldRelease is how long moves pressed after a hard drop are
	// held for the next piece while its spawn is blocked, before they are
	// dropped.
	SpawnHoldRelease = time.Second

	LobbyKVBucket     = "JETRIS_LOBBY"
	ChatStream        = "JETRIS_CHAT"
	LobbyChatGameID   = "lobby" // a reserved game ID (GameNameReserved)
	LobbyVoiceRoom    = LobbyChatGameID
	LobbyChatSubject  = chatSubjectPrefix + LobbyChatGameID
	ArchiveStream     = "JETRIS_ARCHIVE"
	ArchiveSubject    = "jetris.archive"
	ChatMaxAge        = 7 * 24 * time.Hour
	PresenceHeartbeat = 30 * time.Second
	// PresenceTTL is the per-key expiry of a lobby presence entry: the
	// server removes a client that stops its heartbeats.
	PresenceTTL = 5 * time.Minute
)

// Abandoned games get a Delete button in the lobby: a started one after
// AbandonedIdleTimeout without a message, an unstarted one
// AbandonedUnstartedTimeout after its creation, an open one only after
// AbandonedOpenTimeout without activity.
const (
	AbandonedCheckInterval    = 1 * time.Minute
	AbandonedIdleTimeout      = 1 * time.Minute
	AbandonedUnstartedTimeout = 15 * time.Minute
	AbandonedOpenTimeout      = 14 * 24 * time.Hour
)

// ExtraColumnsPerPlayer reads a recorded ExtraColumns: absent (0) is
// MaxExtraColumns, anything else is clamped.
func ExtraColumnsPerPlayer(extraCols int) int {
	if extraCols <= 0 {
		return MaxExtraColumns
	}
	return min(max(extraCols, MinExtraColumns), MaxExtraColumns)
}

// SharedBoardWidth is the width of a board shared by that many seats.
func SharedBoardWidth(players, extraCols int) int {
	return StandardWidth + max(players-1, 0)*ExtraColumnsPerPlayer(extraCols)
}

// SharedSpawnOffset is how far right of the standard spawn column a seat
// spawns when every seat is held: the seats fill the board's width, one
// extraCols step apart.
func SharedSpawnOffset(section, extraCols int) int {
	return max(section, 0) * ExtraColumnsPerPlayer(extraCols)
}

// SharedSpawnOffsetAmong is SharedSpawnOffset when only the seats in present
// are held (order and repeats do not matter; slot counts as present): the
// players are ranked in slot order, one step apart, and the group is centered
// on the board. If present holds no valid seat, every seat counts.
func SharedSpawnOffsetAmong(slot int, present []int, seats, extraCols int) int {
	if seats <= 1 || slot < 0 || slot >= seats {
		return SharedSpawnOffset(slot, extraCols)
	}
	others, rank := 0, 0 // rank: how many of the others sit before the slot
	for s := range seats {
		if s != slot && slices.Contains(present, s) {
			others++
			if s < slot {
				rank++
			}
		}
	}
	if others == 0 && !slices.Contains(present, slot) {
		return SharedSpawnOffset(slot, extraCols)
	}
	// A step of width is spare for each empty seat.
	step := ExtraColumnsPerPlayer(extraCols)
	return (seats-1-others)*step/2 + rank*step
}

// TeamBoardWidth is SharedBoardWidth for a team.
func TeamBoardWidth(teamSize, extraCols int) int {
	return SharedBoardWidth(teamSize, extraCols)
}

// ExtraRowsPerPlayer clamps a recorded ExtraRows.
func ExtraRowsPerPlayer(extraRows int) int {
	return min(max(extraRows, MinExtraRows), MaxExtraRows)
}

// SharedBoardHeight is the height, headroom included, of a board shared by
// that many seats.
func SharedBoardHeight(players, extraRows int) int {
	return StandardHeight + max(players-1, 0)*ExtraRowsPerPlayer(extraRows)
}

// TeamBoardHeight is SharedBoardHeight for a team.
func TeamBoardHeight(teamSize, extraRows int) int {
	return SharedBoardHeight(teamSize, extraRows)
}

// NormalizeLineGoal clamps a recorded LineGoal.
func NormalizeLineGoal(n int) int {
	if n <= 0 {
		return 0
	}
	return min(n, MaxLineGoal)
}

func GameStream(gameID string) string {
	return "JETRIS_GAME_" + gameID
}

func GameSubjectFilter(gameID string) string {
	return "jetris.game." + gameID + ".>"
}

// The replay stream holds a copy of each kept game's stream,
// "jetris.game.<id>.<tail>" republished as "jetris.replay.<id>.<tail>". A
// marker message ends each copy: until it is there, the replay does not
// count.
const (
	ReplayStream = "JETRIS_REPLAY"
	// ReplaySubjectFilter matches the whole stream.
	ReplaySubjectFilter = replaySubjectPrefix + ">"
	// ReplayMarkerFilter matches every game's marker.
	ReplayMarkerFilter = replaySubjectPrefix + "*." + replayMarkerToken
	// ReplayTsHeader carries the original timestamp, in Unix nanoseconds:
	// the replay stream stamps its own.
	ReplayTsHeader = "Jetris-Ts"
	// ReplayBatchHeader carries the Nats-Batch-Id the message was
	// committed under, if any. The replay stream would act on the
	// original header.
	ReplayBatchHeader = "Jetris-Batch"

	replaySubjectPrefix = "jetris.replay."
	replayMarkerToken   = "done"
)

// ReplayFilter matches one game's replay, marker included.
func ReplayFilter(gameID string) string {
	return replaySubjectPrefix + gameID + ".>"
}

// ReplayMarkerSubject is one game's marker. No game subject has the tail
// "done".
func ReplayMarkerSubject(gameID string) string {
	return replaySubjectPrefix + gameID + "." + replayMarkerToken
}

// ReplayCopySubject maps a game's subject to its replay subject, "" for a
// subject of something else.
func ReplayCopySubject(gameID, gameSubject string) string {
	tail, ok := strings.CutPrefix(gameSubject, "jetris.game."+gameID+".")
	if !ok || tail == "" {
		return ""
	}
	return replaySubjectPrefix + gameID + "." + tail
}

// GameIDFromReplayMarker extracts the game ID from a marker subject, "" if it
// is not one.
func GameIDFromReplayMarker(subject string) string {
	tail, ok := strings.CutPrefix(subject, replaySubjectPrefix)
	if !ok {
		return ""
	}
	id, ok := strings.CutSuffix(tail, "."+replayMarkerToken)
	if !ok || strings.Contains(id, ".") {
		return ""
	}
	return id
}

// CoopCellSubject is the subject of one cell of the board everybody shares.
// Who owns the cell is in the payload.
func CoopCellSubject(gameID string, row, col int) string {
	return "jetris.game." + gameID + ".playfield.cell." + strconv.Itoa(row) + "." + strconv.Itoa(col)
}

// CoopCellSubjectFilter matches every cell of the shared board.
func CoopCellSubjectFilter(gameID string) string {
	return "jetris.game." + gameID + ".playfield.cell.>"
}

// CompetitiveCellSubject is the subject of one cell of a player's own board.
func CompetitiveCellSubject(gameID, playerID string, row, col int) string {
	return "jetris.game." + gameID + ".player." + playerID + ".playfield.cell." + strconv.Itoa(row) + "." + strconv.Itoa(col)
}

// CompetitiveCellSubjectFilter matches every cell of a player's board.
func CompetitiveCellSubjectFilter(gameID, playerID string) string {
	return "jetris.game." + gameID + ".player." + playerID + ".playfield.cell.>"
}

// TeamCellSubject is the subject of one cell of a team's board. Who owns the
// cell is in the payload.
func TeamCellSubject(gameID string, team, row, col int) string {
	return "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.cell." + strconv.Itoa(row) + "." + strconv.Itoa(col)
}

// TeamCellSubjectFilter matches every cell of a team's board.
func TeamCellSubjectFilter(gameID string, team int) string {
	return "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.cell.>"
}

// Every board that takes garbage (competitive, teams, and cooperative in a
// survival game) has two registers, next to its cells:
//
//   - garbage: the total rows owed to the board since the start, advanced by the attackers, or the survival clock, under per-subject CAS. The latest total subsumes the others.
//   - txn: the exactly-once gate of the bulk writes to the board. It is the first message of their atomic batch, under per-subject CAS, so of several engines racing to apply one only one commits. It holds the total rows applied: owed less applied is the deficit.
const (
	garbageSubjectSuffix = ".playfield.garbage"
	txnSubjectSuffix     = ".playfield.txn"
)

// CompetitiveGarbageSubject is a player's garbage register.
func CompetitiveGarbageSubject(gameID, playerID string) string {
	return "jetris.game." + gameID + ".player." + playerID + garbageSubjectSuffix
}

// CompetitiveTxnSubject is a player's txn register.
func CompetitiveTxnSubject(gameID, playerID string) string {
	return "jetris.game." + gameID + ".player." + playerID + txnSubjectSuffix
}

// CompetitivePlayfieldFilter matches a player's cells and registers.
func CompetitivePlayfieldFilter(gameID, playerID string) string {
	return "jetris.game." + gameID + ".player." + playerID + ".playfield.>"
}

// TeamGarbageSubject is a team's garbage register.
func TeamGarbageSubject(gameID string, team int) string {
	return "jetris.game." + gameID + ".team." + strconv.Itoa(team) + garbageSubjectSuffix
}

// TeamTxnSubject is a team's txn register.
func TeamTxnSubject(gameID string, team int) string {
	return "jetris.game." + gameID + ".team." + strconv.Itoa(team) + txnSubjectSuffix
}

// TeamPlayfieldFilter matches a team's cells and registers.
func TeamPlayfieldFilter(gameID string, team int) string {
	return "jetris.game." + gameID + ".team." + strconv.Itoa(team) + ".playfield.>"
}

// CoopGarbageSubject is the shared board's garbage register.
func CoopGarbageSubject(gameID string) string {
	return "jetris.game." + gameID + garbageSubjectSuffix
}

// CoopTxnSubject is the shared board's txn register.
func CoopTxnSubject(gameID string) string {
	return "jetris.game." + gameID + txnSubjectSuffix
}

// CoopPlayfieldFilter matches the shared board's cells and registers.
func CoopPlayfieldFilter(gameID string) string {
	return "jetris.game." + gameID + ".playfield.>"
}

// IsGarbageSubject reports whether the subject is a garbage register.
func IsGarbageSubject(subject string) bool {
	return strings.HasSuffix(subject, garbageSubjectSuffix)
}

// IsTxnSubject reports whether the subject is a txn register.
func IsTxnSubject(subject string) bool {
	return strings.HasSuffix(subject, txnSubjectSuffix)
}

func MetaSubject(gameID string) string {
	return "jetris.game." + gameID + ".meta"
}

func RosterSubject(gameID, playerID string) string {
	return "jetris.game." + gameID + ".roster." + playerID
}

// EventKindSubject is the subject of one kind of event of one player. The
// game stream keeps only the latest message per subject, so a line_clear
// carries cumulative totals.
func EventKindSubject(gameID, kind, playerID string) string {
	return "jetris.game." + gameID + ".events." + kind + "." + playerID
}

// EventsSubjectFilter matches every event of a game.
func EventsSubjectFilter(gameID string) string {
	return "jetris.game." + gameID + ".events.>"
}

func CountdownSubject(gameID string) string {
	return "jetris.game." + gameID + ".countdown"
}

// FlashSubject carries a player's CAS-failure flash to the spectators, over
// core NATS: it is outside the game's subjects so that no stream keeps it.
func FlashSubject(gameID, playerID string) string {
	return "jetris.flash." + gameID + "." + playerID
}

// FlashSubjectFilter matches every player's flashes in a game.
func FlashSubjectFilter(gameID string) string {
	return "jetris.flash." + gameID + ".*"
}

// VoiceSubject carries a player's voice to everyone in a game, over core
// NATS: it is outside the game's subjects so that no stream keeps it. The
// sender comes last, so that a receiver can drop its own frames.
func VoiceSubject(gameID, playerID string) string {
	return "jetris.voice." + gameID + ".all." + playerID
}

// VoiceTeamSubject carries a player's voice to their team.
func VoiceTeamSubject(gameID string, team int, playerID string) string {
	return "jetris.voice." + gameID + ".team." + strconv.Itoa(team) + "." + playerID
}

// VoiceSubjectFilter matches the voice sent to everyone in a game.
func VoiceSubjectFilter(gameID string) string {
	return "jetris.voice." + gameID + ".all.*"
}

// VoiceTeamSubjectFilter matches the voice sent to one team.
func VoiceTeamSubjectFilter(gameID string, team int) string {
	return "jetris.voice." + gameID + ".team." + strconv.Itoa(team) + ".*"
}

// VoiceAnySubjectFilter matches all the voice of a game.
func VoiceAnySubjectFilter(gameID string) string {
	return "jetris.voice." + gameID + ".>"
}

// ParseVoiceSubject returns the sender and the team a voice subject is for,
// -1 for everyone.
func ParseVoiceSubject(subject string) (playerID string, team int, ok bool) {
	tokens := strings.Split(subject, ".")
	if len(tokens) < 5 || tokens[0] != "jetris" || tokens[1] != "voice" {
		return "", 0, false
	}
	switch {
	case len(tokens) == 5 && tokens[3] == "all" && tokens[4] != "":
		return tokens[4], -1, true
	case len(tokens) == 6 && tokens[3] == "team" && tokens[5] != "":
		t, err := strconv.Atoi(tokens[4])
		if err != nil || t < 0 {
			return "", 0, false
		}
		return tokens[5], t, true
	}
	return "", 0, false
}

// The lobby's chat and the games' share the chat stream: a game stream keeps
// only the latest message per subject.

const chatSubjectPrefix = "jetris.chat."

// GameChatSubject is the subject of one game's chat.
func GameChatSubject(gameID string) string {
	return chatSubjectPrefix + gameID
}

// ChatSubjectFilter matches every chat, the lobby's included.
const ChatSubjectFilter = chatSubjectPrefix + "*"

// GameIDFromChatSubject extracts the game ID, "" for the lobby's chat.
func GameIDFromChatSubject(subject string) string {
	if id, ok := strings.CutPrefix(subject, chatSubjectPrefix); ok && id != LobbyChatGameID {
		return id
	}
	return ""
}

func LobbyPlayerKey(playerID string) string {
	return "players." + playerID
}

func LobbyGameKey(gameID string) string {
	return "games." + gameID
}

// LobbyPinPrefix is the KV key prefix of the pinned replays. Pins have no
// TTL.
const LobbyPinPrefix = "pins."

// LobbyPinKey is the key whose existence pins a game's replay.
func LobbyPinKey(gameID string) string {
	return LobbyPinPrefix + gameID
}

// GameIDFromPinKey extracts the game ID, "" if the key is not a pin.
func GameIDFromPinKey(key string) string {
	if id, ok := strings.CutPrefix(key, LobbyPinPrefix); ok {
		return id
	}
	return ""
}

// LobbyInviteKey is the key of a player's invitation to a game. It is deleted
// when they join or the inviter retracts it, and rewritten with Declined set
// when they decline.
func LobbyInviteKey(inviteeID, gameID string) string {
	return LobbyInvitePrefix(inviteeID) + gameID
}

// LobbyInvitePrefix is the KV key prefix of a player's invitations.
func LobbyInvitePrefix(inviteeID string) string {
	return "invites." + inviteeID + "."
}

// InviteTTL is how long an invitation is valid. It is checked by the readers:
// the key has no TTL.
const InviteTTL = 2 * time.Minute

// Lobby events are core NATS pings, kept by no stream, that something
// changed; the state itself is in the KV.

// LobbyEventSubject is the subject of one kind of lobby event, such as
// "game.joined".
func LobbyEventSubject(kind string) string {
	return "jetris.lobby.event." + kind
}

// LobbyEventsFilter matches every lobby event.
const LobbyEventsFilter = "jetris.lobby.event.>"

// The server log is a journal of what happens in the lobby, for display only.
// Agents' comings and goings are not logged.
const (
	LogStream        = "JETRIS_LOG"
	LogSubjectPrefix = "jetris.log."
	LogSubjectFilter = "jetris.log.>"
	LogMaxAge        = 100 * 24 * time.Hour
	// LogDuplicateWindow deduplicates by message ID: every lobby that
	// sees a player's presence expire logs the same departure.
	LogDuplicateWindow = 2 * time.Minute

	LogKindConnected    = "connected"
	LogKindDisconnected = "disconnected"
	LogKindReconnected  = "reconnected" // after a dropped connection
	LogKindGameCreated  = "game.created"
	LogKindGameStarted  = "game.started"
)

// LogSubject is the subject of one kind of log entry, such as "game.created".
func LogSubject(kind string) string {
	return LogSubjectPrefix + kind
}

// LogEntry is the payload of a server log message.
type LogEntry struct {
	Kind        string    `json:"kind"`
	PlayerID    string    `json:"player_id"`
	Name        string    `json:"name"`
	Agent       bool      `json:"agent,omitempty"`
	GameID      string    `json:"game_id,omitempty"` // game entries only, as are Mode and PlayerCount
	Mode        GameMode  `json:"mode,omitempty"`
	PlayerCount int       `json:"player_count,omitempty"`
	Time        time.Time `json:"time"`
	Seq         uint64    `json:"-"` // stream sequence, set by the reader
}

// Text is the entry as a line of the log, without its time.
func (e LogEntry) Text() string {
	who := e.Name
	if e.Agent {
		who += " (agent)"
	}
	switch e.Kind {
	case LogKindConnected:
		return who + " connected to the lobby"
	case LogKindDisconnected:
		return who + " disconnected from the lobby"
	case LogKindReconnected:
		return who + " reconnected to the lobby"
	case LogKindGameCreated:
		return who + " created a " + e.gameDesc()
	case LogKindGameStarted:
		return who + " started a " + e.gameDesc()
	default:
		return who + " " + e.Kind
	}
}

// gameDesc is, for instance, "2-player competitive game".
func (e LogEntry) gameDesc() string {
	if e.PlayerCount == 1 {
		return "solo game"
	}
	if e.PlayerCount > 1 {
		return fmt.Sprintf("%d-player %s game", e.PlayerCount, e.Mode)
	}
	return e.Mode.String() + " game"
}
