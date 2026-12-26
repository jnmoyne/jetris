package main

import (
	"context"
	"testing"
	"time"
)

// A peer's top-out ends the crew's game, and finishing it is ours to do too:
// the topper's own finish may never land.
func TestPeerCoopGameOverFinishes(t *testing.T) {
	game := func(mode int) *Game {
		g := newGame(&Agent{name: "me"}, "g", 0)
		g.mode = mode
		return g
	}
	crew := game(modeCooperative)
	crew.onGameOver(event{Kind: "game_over", PlayerID: "other", TotalScore: 10, TotalLines: 1})
	if !crew.isEnded() || !crew.finishOnEnd() {
		t.Fatalf("crew: ended %v finish %v; want the peer's top-out to end and finish the game", crew.isEnded(), crew.finishOnEnd())
	}
	own := game(modeCooperative)
	own.onGameOver(event{Kind: "game_over", PlayerID: "me"})
	if own.finishOnEnd() {
		t.Fatal("our own echo is the topper's finish, not a peer's")
	}
	comp := game(modeCompetitive)
	comp.onGameOver(event{Kind: "game_over", PlayerID: "rival"})
	if comp.isEnded() || comp.finishOnEnd() {
		t.Fatalf("competitive: ended %v finish %v; a rival's top-out decides nothing", comp.isEnded(), comp.finishOnEnd())
	}
}

// Out in competitive, the record does not name us a winner, even before the
// echo of our own game_over.
func TestToppedOutIsNoWinner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := pipelineTestGame(t, ctx, pubPessimistic)
	g.roster = []playerSummary{{PlayerID: "me"}, {PlayerID: "rival", Seat: 1}}
	g.topOut(ctx)
	for _, r := range g.playerResults(time.Time{}, time.Time{}) {
		if won := r["winner"] == true; won != (r["player_id"] == "rival") {
			t.Errorf("%s: winner %v", r["player_id"], won)
		}
	}
}
