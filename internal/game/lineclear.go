package game

import (
	"math"
	"time"
)

// CompletedRows returns the indices of the rows that can clear (Row.IsFull),
// top to bottom.
func CompletedRows(pf *Playfield) []int {
	var rows []int
	for i, row := range pf.Rows {
		if row.IsFull() {
			rows = append(rows, i)
		}
	}
	return rows
}

// The level and speed curve of Tetris Worlds
// (https://harddrop.com/wiki/Tetris_Worlds), in every game mode.
const (
	MinLevel      = 1
	MaxLevel      = 15
	LinesPerLevel = 10
)

// Level returns the level a line total has reached.
func Level(totalLinesCleared int) int {
	return min(MinLevel+max(totalLinesCleared, 0)/LinesPerLevel, MaxLevel)
}

// GravityInterval returns the time a piece spends on each row at level L,
// clamped to MinLevel..MaxLevel: (0.8 − (L−1)×0.007)^(L−1) seconds, from
// 1000 ms down to 7 ms. The last two levels are faster than a 60 Hz frame.
func GravityInterval(level int) time.Duration {
	l := float64(min(max(level, MinLevel), MaxLevel) - 1)
	return time.Duration(math.Pow(0.8-l*0.007, l) * float64(time.Second))
}
