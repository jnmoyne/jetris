package main

import (
	"fmt"
	"strings"
	"time"
)

// tuning is a difficulty's knobs: the think pause after a spawn, the pace of
// the walk's batches, how often and how far down the ranking a blunder picks,
// and how many revealed pieces the planner looks at (never more than the game
// shows).
type tuning struct {
	pieceDelay   time.Duration
	moveDelay    time.Duration
	blunderRate  float64
	blunderDepth int
	lookahead    int
}

func difficultyTuning(d string) tuning {
	switch d {
	case "easy":
		return tuning{pieceDelay: 1500 * time.Millisecond, moveDelay: 300 * time.Millisecond, blunderRate: 0.30, blunderDepth: 4, lookahead: 0}
	case "medium":
		return tuning{pieceDelay: 600 * time.Millisecond, moveDelay: 150 * time.Millisecond, blunderRate: 0.10, blunderDepth: 2, lookahead: 1}
	default:
		return tuning{pieceDelay: 100 * time.Millisecond, moveDelay: 30 * time.Millisecond, lookahead: maxNextCount}
	}
}

// maxNextCount is the game's maximum piece preview (jetris-gameplays.md).
const maxNextCount = 6

func validDifficulty(s string) (string, error) {
	switch strings.ToLower(s) {
	case "easy", "medium", "hard":
		return strings.ToLower(s), nil
	default:
		return "", fmt.Errorf("unknown difficulty %q (want easy, medium or hard)", s)
	}
}
