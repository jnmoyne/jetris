package engine

import (
	"context"
	"testing"

	"jetris/internal/config"
)

// Past two teams the attacks take turns through the opponents, never our own team.
func TestNextGarbageTargetRotates(t *testing.T) {
	for _, tc := range []struct {
		teams, me int
		want      []int
	}{
		{2, 0, []int{1, 1, 1, 1}},
		{2, 1, []int{0, 0, 0, 0}},
		{3, 0, []int{1, 2, 1, 2}},
		{3, 1, []int{2, 0, 2, 0}},
		{3, 2, []int{0, 1, 0, 1}},
		{4, 1, []int{2, 3, 0, 2, 3, 0}},
	} {
		e := New(nil, "g", "me", "", config.ModeTeams, ModePlayer, 0, tc.me, 0)
		e.teamCount, e.teamSize = tc.teams, 1
		for i, want := range tc.want {
			if got := e.nextGarbageTarget(); got != want {
				t.Fatalf("%d teams, seat on team %d: attack %d hit team %d, want %d", tc.teams, tc.me, i, got, want)
			}
		}
	}
}

// A team with nobody left in the game loses its turn, in an open game too.
func TestNextGarbageTargetSkipsTeamsOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		roster []Seat
		out    map[string]int // by player: their team
	}{
		{"invite game", nil, map[string]int{"b1": 1, "d1": 3, "d2": 3}},
		{"open game, team D left", []Seat{{PlayerID: "me"}, {PlayerID: "b1", Team: 1}, {PlayerID: "b2", Team: 1}, {PlayerID: "c1", Team: 2}}, map[string]int{"b1": 1}},
	} {
		e := New(nil, "g", "me", "", config.ModeTeams, ModePlayer, 0, 0, 0)
		e.teamCount, e.teamSize, e.roster = 4, 2, tc.roster
		for id, team := range tc.out {
			e.eliminatedPlayers[id], e.eliminatedTeam[id] = true, team
		}
		for i, want := range []int{1, 2, 1, 2} {
			if got := e.nextGarbageTarget(); got != want {
				t.Fatalf("%s: attack %d hit team %d, want %d", tc.name, i, got, want)
			}
		}
	}
}

// The last team standing wins, and all out together is a draw.
func TestTeamEndgamePastTwoTeams(t *testing.T) {
	newSpectator := func(teams, teamSize int) *Engine {
		e := New(nil, "g", "watcher", "", config.ModeTeams, ModeSpectator, 0, 0, 0)
		e.teamCount, e.teamSize = teams, teamSize
		return e
	}
	out := func(e *Engine, id string, team int) {
		e.handleGameEvent(context.Background(), GameEvent{Kind: EventGameOver, PlayerID: id, Team: team})
	}
	decided := func(e *Engine) bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.teamOutcomeDone
	}

	// Three teams of one: A falls, then C.
	e := newSpectator(3, 1)
	out(e, "a", 0)
	if decided(e) {
		t.Fatal("three teams: the game was decided when only team A had fallen")
	}
	out(e, "c", 2)
	if !decided(e) {
		t.Fatal("three teams: the game was not decided with only team B left")
	}

	// Three teams of two: a team is out once both its members are.
	e = newSpectator(3, 2)
	for _, p := range []struct {
		id   string
		team int
	}{{"a1", 0}, {"a2", 0}, {"c1", 2}} {
		out(e, p.id, p.team)
	}
	if decided(e) {
		t.Fatal("three teams of two: decided with team C still holding a member")
	}
	out(e, "c2", 2)
	if !decided(e) {
		t.Fatal("three teams of two: not decided with only team B left")
	}

	// Every team out: a draw.
	e = newSpectator(3, 1)
	out(e, "a", 0)
	out(e, "b", 1)
	out(e, "c", 2)
	if !decided(e) {
		t.Fatal("three teams: all out was not decided")
	}
}
