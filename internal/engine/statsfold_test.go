package engine

import (
	"context"
	"slices"
	"testing"

	"jetris/internal/config"
)

// The other team's clear moves its scoreboard and level here, and leaves our own alone.
func TestTeamStatsFoldOnAllEngines(t *testing.T) {
	e := New(nil, "g", "me", "", config.ModeTeams, ModePlayer, 0, 0, 0)

	// Ten lines: level 2.
	e.handleGameEvent(context.Background(), GameEvent{
		Kind: EventLineClear, PlayerID: "them", Team: 1,
		Score: 20, LinesCleared: 10, TotalScore: 20, TotalLines: 10,
	})

	if got, want := e.TeamScores(), []int{0, 20}; !slices.Equal(got, want) {
		t.Fatalf("TeamScores = %v, want %v", got, want)
	}
	if got, want := e.TeamLevels(), []int{1, 2}; !slices.Equal(got, want) {
		t.Fatalf("TeamLevels = %v, want %v", got, want)
	}
	if e.Score() != 0 || e.Level() != 1 {
		t.Fatalf("own score/level = %d/%d, want 0/1 (other team's clear)", e.Score(), e.Level())
	}
}

// Three teams have three columns, and an event naming a team the game does not have is ignored.
func TestTeamStatsFoldPastTwoTeams(t *testing.T) {
	e := New(nil, "g", "me", "", config.ModeTeams, ModePlayer, 0, 0, 0)
	e.teamCount = 3

	e.handleGameEvent(context.Background(), GameEvent{
		Kind: EventLineClear, PlayerID: "them", Team: 2,
		Score: 40, LinesCleared: 10, TotalScore: 40, TotalLines: 10,
	})
	e.handleGameEvent(context.Background(), GameEvent{
		Kind: EventLineClear, PlayerID: "stray", Team: 5, // not a team of this game
		Score: 900, LinesCleared: 90, TotalScore: 900, TotalLines: 90,
	})

	if got, want := e.TeamScores(), []int{0, 0, 40}; !slices.Equal(got, want) {
		t.Fatalf("TeamScores = %v, want %v", got, want)
	}
	if got, want := e.TeamLevels(), []int{1, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("TeamLevels = %v, want %v", got, want)
	}
}

// A crewmate's clear adds its lines, and so moves our level.
func TestCoopLineClearFoldsLinesAndLevel(t *testing.T) {
	e := New(nil, "g", "me", "", config.ModeCooperative, ModePlayer, 0, 0, 0)

	e.handleGameEvent(context.Background(), GameEvent{
		Kind: EventLineClear, PlayerID: "other",
		Score: 20, LinesCleared: 10, TotalScore: 20, TotalLines: 10,
	})

	if e.Score() != 20 {
		t.Fatalf("score = %d, want 20", e.Score())
	}
	if e.Level() != 2 {
		t.Fatalf("level = %d, want 2 after folding 10 shared lines", e.Level())
	}
	if e.AchievedLevel() != 2 {
		t.Fatalf("AchievedLevel = %d, want 2", e.AchievedLevel())
	}
}
