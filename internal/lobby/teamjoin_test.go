package lobby

import (
	"context"
	"errors"
	"testing"

	"jetris/internal/config"
)

// toggleReady readies every lobby's player in turn and reports which toggles
// were elected to run the countdown.
func toggleReady(t *testing.T, lbs []*Lobby, gameID string) []bool {
	t.Helper()
	elected := make([]bool, len(lbs))
	for i, lb := range lbs {
		res, err := lb.ToggleReady(context.Background(), gameID)
		if err != nil {
			t.Fatal(err)
		}
		elected[i] = res.AllReady
	}
	return elected
}

// Seats are global and stable (team × size + slot), and a full open game
// waits for its players' readiness, one toggle being elected to start it.
func TestTeamsJoinAssignsSlotsAndRejectsFullTeam(t *testing.T) {
	lbs := setupLobbies(t, 4)
	ctx := context.Background()
	gameID := createGame(t, lbs[0], config.GameSpec{Mode: config.ModeTeams, PlayerCount: 4, TeamCount: 2, TeamSize: 2})

	join := func(i, team int, want JoinResult) {
		t.Helper()
		if got := joinGame(t, lbs[i], gameID, team); got != want {
			t.Fatalf("lobby %d joining team %d: got %+v, want %+v", i, team, got, want)
		}
	}
	join(0, 0, JoinResult{PlayerIdx: 0, Team: 0, TeamSlot: 0})
	join(1, 0, JoinResult{PlayerIdx: 1, Team: 0, TeamSlot: 1})
	if _, err := lbs[2].JoinGame(ctx, gameID, 0); !errors.Is(err, ErrTeamFull) {
		t.Fatalf("join on full team: got err %v, want ErrTeamFull", err)
	}
	join(2, 1, JoinResult{PlayerIdx: 2, Team: 1, TeamSlot: 0})
	join(2, 1, JoinResult{PlayerIdx: 2, Team: 1, TeamSlot: 0}) // a rejoin
	join(3, 1, JoinResult{PlayerIdx: 3, Team: 1, TeamSlot: 1})

	g := waitListing(t, lbs[0], gameID, "the full roster", func(g GameListing) bool { return len(g.Players) == 4 })
	if g.Status != config.GameStatusCreated {
		t.Fatalf("a full open game moved to %s on its own", g.Status)
	}
	if a, b := g.TeamMemberCount(0), g.TeamMemberCount(1); a != 2 || b != 2 {
		t.Fatalf("team member counts = %d and %d, want 2 and 2", a, b)
	}
	elected := 0
	for _, e := range toggleReady(t, lbs, gameID) {
		if e {
			elected++
		}
	}
	if elected != 1 {
		t.Fatalf("%d clients were elected to run the countdown, want exactly 1", elected)
	}
	waitListing(t, lbs[0], gameID, "starting", func(g GameListing) bool { return g.Status == config.GameStatusStarting })
}

func TestTeamsThreeWayJoin(t *testing.T) {
	lbs := setupLobbies(t, 3)
	gameID := createGame(t, lbs[0], config.GameSpec{Mode: config.ModeTeams, PlayerCount: 3, TeamCount: 3, TeamSize: 1})
	if meta := fetchMeta(t, lbs[0], gameID); meta.Teams() != 3 || meta.TeamSize != 1 || meta.PlayerCount != 3 {
		t.Fatalf("meta = %d teams of %d, %d seats; want 3 of 1, 3 seats", meta.Teams(), meta.TeamSize, meta.PlayerCount)
	}

	if _, err := lbs[0].JoinGame(context.Background(), gameID, 3); err == nil {
		t.Fatal("join on team 3 of a three-team game: want an error")
	}
	for i, lb := range lbs {
		if r := joinGame(t, lb, gameID, i); r.Team != i || r.TeamSlot != 0 {
			t.Fatalf("join team %d: got %+v, want team %d slot 0", i, r, i)
		}
	}
	g := waitListing(t, lbs[0], gameID, "the full roster", func(g GameListing) bool { return len(g.Players) == 3 })
	if g.Teams() != 3 {
		t.Fatalf("listing Teams() = %d, want 3", g.Teams())
	}
	for team := range 3 {
		if got := g.TeamMemberCount(team); got != 1 {
			t.Fatalf("team %d member count = %d, want 1", team, got)
		}
	}
	if e := toggleReady(t, lbs, gameID); e[0] || e[1] || !e[2] {
		t.Fatalf("elected = %v, want the last toggle alone", e)
	}
	waitListing(t, lbs[0], gameID, "starting", func(g GameListing) bool { return g.Status == config.GameStatusStarting })
}

func TestTeamsConcurrentJoinsRespectCapacity(t *testing.T) {
	lbs := setupLobbies(t, 3)
	gameID := createGame(t, lbs[0], config.GameSpec{Mode: config.ModeTeams, PlayerCount: 2, TeamCount: 2, TeamSize: 1})
	if ok := raceJoin(t, lbs[:2], gameID, ErrTeamFull); ok != 1 {
		t.Fatalf("%d concurrent joins of a one-seat team succeeded, want 1", ok)
	}
}
