package main

import (
	"sync"
	"testing"
)

// The listing may not show our own join yet, and the lobby watch may hand us a
// roster meanwhile (-race).
func TestConfigureTakesTheTeamFromTheSeat(t *testing.T) {
	peer := playerSummary{PlayerID: "peer"}
	listing := obj{}
	listing.set("players", []playerSummary{peer})
	g := newGame(&Agent{name: "me", listings: map[string]obj{"g": listing}}, "g", 3)
	var wg sync.WaitGroup
	wg.Go(func() { g.onRoster([]playerSummary{peer}) })
	g.configure(toObj([]byte(`{"mode":2,"player_count":4,"team_count":2,"extra_columns":4}`)))
	wg.Wait()
	if g.team != 1 || g.teamSlot != 1 || g.w != width+4 {
		t.Errorf("seat 3 of two teams of two: team %d slot %d on %d columns, want 1, 1 and %d", g.team, g.teamSlot, g.w, width+4)
	}
}
