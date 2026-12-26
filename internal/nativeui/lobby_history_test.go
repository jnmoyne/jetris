package nativeui

import (
	"slices"
	"testing"
	"time"

	"jetris/internal/config"
)

// The score sort groups by crew and ranks within each, the date sort ignores
// crews, and each filter box governs its own crew.
func TestArchivesForDisplay(t *testing.T) {
	t0 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	recs := func() []config.ArchiveRecord {
		return []config.ArchiveRecord{
			{GameID: "human-high", Mode: config.ModeCompetitive, FinishedAt: t0,
				Players: []config.PlayerResult{{PlayerID: "alice", Score: 30}, {PlayerID: "bob"}}},
			{GameID: "human-low", Mode: config.ModeCompetitive, FinishedAt: t0.Add(time.Hour),
				Players: []config.PlayerResult{{PlayerID: "carol", Score: 5}, {PlayerID: "dan"}}},
			{GameID: "mixed", Mode: config.ModeCompetitive, FinishedAt: t0.Add(30 * time.Minute),
				Players: []config.PlayerResult{{PlayerID: "eve", Score: 10}, {PlayerID: "pixel-3f-hard", Agent: true}}},
			// The lowest score, but first in its sort.
			{GameID: "agents-only", Mode: config.ModeCompetitive, FinishedAt: t0.Add(2 * time.Hour),
				Players: []config.PlayerResult{{PlayerID: "botA", Score: 3, Agent: true}, {PlayerID: "botB", Score: 1, Agent: true}}},
		}
	}

	a := newTestApp()
	a.histHumansCb.Value, a.histMixedCb.Value, a.histAgentsOnlyCb.Value = true, true, true

	a.histSortEnum.Value = "score"
	got := a.archivesForDisplay(recs(), nonePinned)
	if want := []string{"agents-only", "mixed", "human-high", "human-low"}; !sameIDs(got, want) {
		t.Fatalf("score sort = %v, want %v", ids(got), want)
	}

	a.histSortEnum.Value = "date"
	got = a.archivesForDisplay(recs(), nonePinned)
	if want := []string{"agents-only", "human-low", "mixed", "human-high"}; !sameIDs(got, want) {
		t.Fatalf("date sort = %v, want %v", ids(got), want)
	}

	// "Agents only" does not cover the mixed game.
	a.histSortEnum.Value = "score"
	a.histAgentsOnlyCb.Value = false
	got = a.archivesForDisplay(recs(), nonePinned)
	if want := []string{"mixed", "human-high", "human-low"}; !sameIDs(got, want) {
		t.Fatalf("without agents-only = %v, want %v", ids(got), want)
	}
	a.histHumansCb.Value, a.histMixedCb.Value, a.histAgentsOnlyCb.Value = true, false, false
	if got, want := a.archivesForDisplay(recs(), nonePinned), []string{"human-high", "human-low"}; !sameIDs(got, want) {
		t.Fatalf("players only = %v, want %v", ids(got), want)
	}
	a.histHumansCb.Value, a.histMixedCb.Value, a.histAgentsOnlyCb.Value = false, true, false
	if got, want := a.archivesForDisplay(recs(), nonePinned), []string{"mixed"}; !sameIDs(got, want) {
		t.Fatalf("agents and players = %v, want %v", ids(got), want)
	}
	a.histHumansCb.Value, a.histMixedCb.Value, a.histAgentsOnlyCb.Value = false, false, true
	if got, want := a.archivesForDisplay(recs(), nonePinned), []string{"agents-only"}; !sameIDs(got, want) {
		t.Fatalf("agents only = %v, want %v", ids(got), want)
	}
	a.histHumansCb.Value, a.histMixedCb.Value, a.histAgentsOnlyCb.Value = false, false, false
	if got := a.archivesForDisplay(recs(), nonePinned); len(got) != 0 {
		t.Fatalf("all filters off = %v, want nothing", ids(got))
	}

	// Pinned only narrows the list in the same order; off, pins change nothing.
	a.histHumansCb.Value, a.histMixedCb.Value, a.histAgentsOnlyCb.Value = true, true, true
	pinned := func(id string) bool { return id == "human-low" || id == "agents-only" }
	a.histPinnedCb.Value = true
	if got, want := a.archivesForDisplay(recs(), pinned), []string{"agents-only", "human-low"}; !sameIDs(got, want) {
		t.Fatalf("pinned only = %v, want %v", ids(got), want)
	}
	a.histAgentsOnlyCb.Value = false
	if got, want := a.archivesForDisplay(recs(), pinned), []string{"human-low"}; !sameIDs(got, want) {
		t.Fatalf("pinned only, without agents-only = %v, want %v", ids(got), want)
	}
	if got := a.archivesForDisplay(recs(), nonePinned); len(got) != 0 {
		t.Fatalf("pinned only with nothing pinned = %v, want nothing", ids(got))
	}
	a.histPinnedCb.Value = false
	if got, want := a.archivesForDisplay(recs(), pinned), []string{"mixed", "human-high", "human-low"}; !sameIDs(got, want) {
		t.Fatalf("pinned only off = %v, want the crew boxes' list", ids(got))
	}
}

func nonePinned(string) bool { return false }

// Only teams games count, draws credit no team, and points sum the teams' final
// scores.
func TestTeamStandings(t *testing.T) {
	recs := []config.ArchiveRecord{
		{Mode: config.ModeTeams, WinningTeam: 0, TeamScores: []int{100, 40}},
		{Mode: config.ModeTeams, WinningTeam: 1, TeamScores: []int{10, 90}},
		{Mode: config.ModeTeams, WinningTeam: 0, TeamScores: []int{55, 20}},
		{Mode: config.ModeTeams, WinningTeam: -1, TeamScores: []int{5, 5}}, // draw
		{Mode: config.ModeCompetitive, WinningTeam: 0,
			Players: []config.PlayerResult{{PlayerID: "x", Score: 999}}}, // not a teams game
	}
	wins, points, games := teamStandings(recs)
	if games != 4 {
		t.Fatalf("games = %d, want 4", games)
	}
	if !slices.Equal(wins, []int{2, 1}) {
		t.Fatalf("wins = %v, want [2 1]", wins)
	}
	if !slices.Equal(points, []int{170, 155}) {
		t.Fatalf("points = %v, want [170 155]", points)
	}

	// A three-way game adds a column for team C.
	wide := append(append([]config.ArchiveRecord(nil), recs...),
		config.ArchiveRecord{Mode: config.ModeTeams, TeamCount: 3, WinningTeam: 2, TeamScores: []int{1, 2, 300}})
	wins, points, games = teamStandings(wide)
	if games != 5 {
		t.Fatalf("games = %d, want 5", games)
	}
	if !slices.Equal(wins, []int{2, 1, 1}) {
		t.Fatalf("wins = %v, want [2 1 1]", wins)
	}
	if !slices.Equal(points, []int{171, 157, 300}) {
		t.Fatalf("points = %v, want [171 157 300]", points)
	}
	if d := newTestApp().teamStandingsLine(testCtx(1200, 60), wide); d.Size.X == 0 {
		t.Fatal("standings line should render a three-team history")
	}

	a := newTestApp()
	if d := a.teamStandingsLine(testCtx(1200, 60), recs); d.Size.X == 0 {
		t.Fatal("standings line should render when teams games exist")
	}
	if d := a.teamStandingsLine(testCtx(1200, 60), recs[4:]); d.Size.X != 0 {
		t.Fatal("standings line should be empty without teams games")
	}
}

func ids(recs []config.ArchiveRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.GameID
	}
	return out
}

func sameIDs(recs []config.ArchiveRecord, want []string) bool {
	return slices.Equal(ids(recs), want)
}
