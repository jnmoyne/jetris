package main

import (
	"testing"
	"time"
)

// On a board scored per seat another seat's line_clear folds its lines but
// never its points, and the ranking goes by each player's latest total.
func TestFoldIndividual(t *testing.T) {
	g := newGame(&Agent{name: "me"}, "crew", 0)
	g.mode, g.individual = modeCooperative, true
	g.foldLineClear(event{Kind: "line_clear", PlayerID: "other", TotalScore: 300, TotalLines: 2})
	if g.sharedScore != 0 || g.totalLines != 2 {
		t.Fatalf("shared score %d, lines %d; want 0 and 2", g.sharedScore, g.totalLines)
	}
	shared := newGame(&Agent{name: "me"}, "crew", 0)
	shared.mode = modeCooperative
	shared.foldLineClear(event{Kind: "line_clear", PlayerID: "other", TotalScore: 300, TotalLines: 2})
	if shared.sharedScore != 300 {
		t.Fatalf("a shared board folds the points: %d, want 300", shared.sharedScore)
	}

	g.roster = []playerSummary{{PlayerID: "me"}, {PlayerID: "other"}, {PlayerID: "third"}}
	g.score = 250
	g.results["third"] = event{Kind: "game_over", PlayerID: "third", TotalScore: 300}
	if w := g.topScorersLocked(); w["me"] || !w["other"] || !w["third"] {
		t.Fatalf("topScorers = %v, want other and third tied at 300", w)
	}
	g.score = 301
	if !g.individualWinnerLocked() {
		t.Fatal("the best score is not the winner")
	}
	for _, r := range g.playerResults(time.Time{}, time.Time{}) {
		want := r["player_id"] == "me"
		if _, got := r["winner"]; got != want {
			t.Errorf("%s: winner %v, want %v", r["player_id"], got, want)
		}
	}
}
