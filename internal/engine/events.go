package engine

import (
	"time"

	"jetris/internal/game"
)

// UpdateKind says what an EngineUpdate reports.
type UpdateKind int

const (
	UpdatePlayfield UpdateKind = iota
	UpdatePieceLocked
	UpdateLineClear
	UpdateGameOver
	UpdateOpponentField
	UpdateScore
	UpdateLevel
	UpdateGameStatus
	UpdateCountdown
	UpdatePlayerEliminated
	UpdateCASFlash // a write was lost
	UpdateRTT
	UpdateBufferedMoves
	UpdateTeamStats
	UpdateRowsCleared // ChangedRows were cleared on this player's board, as numbered before the collapse
	UpdateHold
	UpdateStepAcked // the acked board moved on
	UpdateAward     // a clear or a T-spin on this player's board: Clear, Score, PlayerID
	UpdatePlayerScores
)

// EngineUpdate is one notification to the UI.
type EngineUpdate struct {
	Kind               UpdateKind
	ChangedRows        []int
	Score              int
	Level              int
	GameStatus         string
	Countdown          int // seconds, 0 = GO!
	Won                bool
	EliminatedPlayerID string
	Team               int // the eliminated or flashing player's team
	OpponentID         string
	FlashCells         [][2]int // the piece as it stood
	FlashTargetCells   [][2]int // where a lost step was going, if known
	FlashPlayerIdx     int
	RTT                time.Duration
	TeamScores         []int  // by team index
	TeamLevels         []int  // by team index
	PlayerID           string // UpdateAward: who made the clear
	Clear              game.Clear
}

// EventKind is the kind of a GameEvent.
type EventKind string

const (
	EventLineClear EventKind = "line_clear"
	EventGameOver  EventKind = "game_over"
)

// GameEvent is the payload on a game's events subjects.
type GameEvent struct {
	Kind         EventKind `json:"kind"`
	PlayerID     string    `json:"player_id"`
	LinesCleared int       `json:"lines_cleared,omitempty"`
	ClearedRows  []int     `json:"cleared_rows,omitempty"` // as numbered before the collapse
	Score        int       `json:"score,omitempty"`
	Level        int       `json:"level,omitempty"`       // game_over
	PieceCount   uint64    `json:"piece_count,omitempty"` // the sender's pieces so far
	PlayerIdx    int       `json:"player_idx,omitempty"`
	Team         int       `json:"team"` // 0 = A, 1 = B, …

	// What a line_clear's lock was. TSpin is a game.TSpin. A lock that scored without
	// a clear has lines_cleared 0. Score includes the drop points.
	TSpin      int  `json:"t_spin,omitempty"`
	BackToBack bool `json:"back_to_back,omitempty"`
	Combo      int  `json:"combo,omitempty"`
	Perfect    bool `json:"perfect,omitempty"`

	// The sender's cumulative own totals. Receivers fold the delta, so a missed or
	// replayed event does no harm.
	TotalScore int `json:"total_score,omitempty"`
	TotalLines int `json:"total_lines,omitempty"`
}

// MoveType is a move of the piece.
type MoveType int

const (
	MoveLeft MoveType = iota
	MoveRight
	MoveDown
	RotateCW
	RotateCCW
	MoveHardDrop
	MoveHold
	Rotate180
	MoveGravity // the engine's own row of gravity: no soft-drop point, replayed if lost
)
