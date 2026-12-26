package engine

import (
	"context"
	"testing"

	"jetris/internal/config"
)

// Scored per seat, a crewmate's clear adds its lines to ours but not its points.
func TestIndividualScoringKeepsOwnScore(t *testing.T) {
	e := New(nil, "g", "me", "", config.ModeCooperative, ModePlayer, 0, 0, 0)
	e.individual = true
	ctx := context.Background()

	e.handleGameEvent(ctx, GameEvent{Kind: EventLineClear, PlayerID: "other", Score: 20, LinesCleared: 10, TotalScore: 20, TotalLines: 10})
	if e.Score() != 0 {
		t.Fatalf("score = %d, want 0: another seat's points are not ours", e.Score())
	}
	if e.Level() != 2 {
		t.Fatalf("level = %d, want 2 after folding 10 shared lines", e.Level())
	}
	if got := e.PlayerScores()["other"]; got != 20 {
		t.Fatalf("PlayerScores()[other] = %d, want 20", got)
	}
	if got := e.PlayerLines()["other"]; got != 10 {
		t.Fatalf("PlayerLines()[other] = %d, want 10", got)
	}
	if !e.IndividualScoring() {
		t.Fatal("IndividualScoring() = false")
	}
	if _, _, decided := e.Winners(); decided {
		t.Fatal("the game is decided before anyone topped out")
	}
}

// The top-out ends the game for everyone and the top scorer wins, all of them on a tie.
func TestIndividualScoringTopOutRanks(t *testing.T) {
	ctx := context.Background()
	run := func(mine, theirs int) *Engine {
		e := New(nil, "g", "me", "", config.ModeCooperative, ModePlayer, 0, 0, 0)
		e.individual = true
		e.handleGameEvent(ctx, GameEvent{Kind: EventLineClear, PlayerID: "me", Score: mine, TotalScore: mine})
		e.handleGameEvent(ctx, GameEvent{Kind: EventLineClear, PlayerID: "other", Score: theirs, TotalScore: theirs})
		e.handleGameEvent(ctx, GameEvent{Kind: EventGameOver, PlayerID: "other", Score: theirs, TotalScore: theirs})
		return e
	}

	lost := run(50, 80)
	winners, winTeam, decided := lost.Winners()
	if !decided || winTeam != -1 || !winners["other"] || winners["me"] || len(winners) != 1 {
		t.Fatalf("Winners() = %v, %d, %v; want other alone", winners, winTeam, decided)
	}
	if won, over := lost.GameOutcome(); !over || won {
		t.Fatalf("GameOutcome() = won %v over %v; want lost", won, over)
	}
	if lost.Mode() != ModeGameOver {
		t.Fatalf("mode = %v, want game over", lost.Mode())
	}

	won := run(100, 80)
	winners, _, decided = won.Winners()
	if !decided || !winners["me"] || len(winners) != 1 {
		t.Fatalf("Winners() = %v, %v; want me alone", winners, decided)
	}
	if w, over := won.GameOutcome(); !over || !w {
		t.Fatalf("GameOutcome() = won %v over %v; want won", w, over)
	}

	tie := run(80, 80)
	winners, _, _ = tie.Winners()
	if !winners["me"] || !winners["other"] {
		t.Fatalf("a tie crowns everyone tied, got %v", winners)
	}

	// The first verdict stands.
	if tie.decideOutcome(map[string]bool{"nobody": true}, 3, false) {
		t.Fatal("decideOutcome decided twice")
	}
	if winners, winTeam, _ := tie.Winners(); winners["nobody"] || winTeam != -1 {
		t.Fatalf("the verdict moved: %v, %d", winners, winTeam)
	}
}

// A seated player who never scored ranks at zero; one who left does not rank.
func TestTopScorersFollowTheRoster(t *testing.T) {
	e := New(nil, "g", "me", "", config.ModeCooperative, ModePlayer, 0, 0, 0)
	e.individual = true
	ctx := context.Background()
	e.handleGameEvent(ctx, GameEvent{Kind: EventLineClear, PlayerID: "gone", Score: 500, TotalScore: 500})
	e.SetRoster([]Seat{{PlayerID: "me", Seat: 0}, {PlayerID: "quiet", Seat: 1}})
	if w := e.topScorers(); !w["me"] || !w["quiet"] || w["gone"] {
		t.Fatalf("topScorers() = %v, want the two seated players tied at zero", w)
	}
}
