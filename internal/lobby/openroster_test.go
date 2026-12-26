package lobby

import (
	"context"
	"errors"
	"testing"

	"jetris/internal/config"
)

// The lowest free seat is taken, and nobody else's moves on a departure.
func TestJoinAssignsLowestFreeSeat(t *testing.T) {
	lbs := setupLobbies(t, 3)
	a, b, c := lbs[0], lbs[1], lbs[2]
	ctx := context.Background()
	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 3})
	for i, lb := range lbs {
		if res := joinGame(t, lb, gameID, 0); res.PlayerIdx != i {
			t.Fatalf("joiner %d got seat %d", i, res.PlayerIdx)
		}
	}
	if err := b.UnjoinGame(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	g := waitListing(t, a, gameID, "b's departure", func(g GameListing) bool { return len(g.Players) == 2 })
	if s, ok := g.SeatOf(c.PlayerID()); !ok || s.Seat != 2 {
		t.Fatalf("c's seat after b left = %+v, want seat 2 unmoved", s)
	}
	seat, _, ok := g.FreeSeat(0)
	if !ok || seat != 1 {
		t.Fatalf("free seat = %d (%v), want 1", seat, ok)
	}
	if res := joinGame(t, b, gameID, 0); res.PlayerIdx != 1 {
		t.Fatalf("b came back in seat %d, want its old 1", res.PlayerIdx)
	}
	if _, _, ok := (GameListing{Mode: config.ModeCooperative, PlayerCount: 1, Players: []PlayerSummary{{PlayerID: "x"}}}).FreeSeat(0); ok {
		t.Fatal("a full game has a free seat")
	}
}

// Teams seats are global: team × size + slot.
func TestTeamsSeatIsGlobal(t *testing.T) {
	lbs := setupLobbies(t, 3)
	ctx := context.Background()
	gameID := createGame(t, lbs[0], config.GameSpec{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2})
	r0 := joinGame(t, lbs[0], gameID, 1)
	r1 := joinGame(t, lbs[1], gameID, 1)
	r2 := joinGame(t, lbs[2], gameID, 0)
	if r0.PlayerIdx != 2 || r0.TeamSlot != 0 || r1.PlayerIdx != 3 || r1.TeamSlot != 1 || r2.PlayerIdx != 0 {
		t.Fatalf("seats = %d/%d/%d, want team B's 2 and 3, team A's 0", r0.PlayerIdx, r1.PlayerIdx, r2.PlayerIdx)
	}
	if err := lbs[0].UnjoinGame(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	if again := joinGame(t, lbs[0], gameID, 1); again.PlayerIdx != 2 || again.TeamSlot != 0 {
		t.Fatalf("the freed team B slot came back as %+v, want seat 2 slot 0", again)
	}
}

// An open game is ready once every playfield has a ready player, an invite
// game once its table is full and ready.
func TestReadyToStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		g    GameListing
		want bool
	}{
		{"open coop, one ready of three seats", GameListing{Mode: config.ModeCooperative, PlayerCount: 3, Players: []PlayerSummary{{PlayerID: "a", Ready: true}}}, true},
		{"open coop, one ready and one not", GameListing{Mode: config.ModeCooperative, PlayerCount: 3, Players: []PlayerSummary{{PlayerID: "a", Ready: true}, {PlayerID: "b", Seat: 1}}}, true},
		{"open coop, seated but nobody ready", GameListing{Mode: config.ModeCooperative, PlayerCount: 3, Players: []PlayerSummary{{PlayerID: "a"}, {PlayerID: "b", Seat: 1}}}, false},
		{"open coop, nobody", GameListing{Mode: config.ModeCooperative, PlayerCount: 3}, false},
		{"open teams, a team empty", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}}}, false},
		{"open teams, a team seated but not ready", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}, {PlayerID: "b", Team: 1, Seat: 2}}}, false},
		{"open teams, one ready per team", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}, {PlayerID: "b", Ready: true, Team: 1, Seat: 2}}}, true},
		{"open teams, one ready per team and a teammate not", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}, {PlayerID: "c", Team: 0, Seat: 1, TeamSlot: 1}, {PlayerID: "b", Ready: true, Team: 1, Seat: 2}}}, true},
		{"open competitive, a board empty", GameListing{Mode: config.ModeCompetitive, PlayerCount: 3, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Seat: 0}, {PlayerID: "b", Ready: true, Seat: 1}}}, false},
		{"open competitive, a board seated but not ready", GameListing{Mode: config.ModeCompetitive, PlayerCount: 2, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Seat: 0}, {PlayerID: "b", Seat: 1}}}, false},
		{"open competitive, every board", GameListing{Mode: config.ModeCompetitive, PlayerCount: 2, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Seat: 0}, {PlayerID: "b", Ready: true, Seat: 1}}}, true},
		{"invite coop, ready but short", GameListing{Mode: config.ModeCooperative, PlayerCount: 3, InviteOnly: true, Players: []PlayerSummary{{PlayerID: "a", Ready: true}}}, false},
		{"invite coop, full, one not ready", GameListing{Mode: config.ModeCooperative, PlayerCount: 2, InviteOnly: true, Players: []PlayerSummary{{PlayerID: "a", Ready: true}, {PlayerID: "b", Seat: 1}}}, false},
		{"invite coop, full and ready", GameListing{Mode: config.ModeCooperative, PlayerCount: 2, InviteOnly: true, Players: []PlayerSummary{{PlayerID: "a", Ready: true}, {PlayerID: "b", Ready: true, Seat: 1}}}, true},
	} {
		if got := tc.g.ReadyToStart(); got != tc.want {
			t.Errorf("%s: ReadyToStart() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReadyBlocker(t *testing.T) {
	for _, tc := range []struct {
		name string
		g    GameListing
		want string
	}{
		{"open teams, a team empty", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}}}, "waiting for a ready player on Team B"},
		{"open teams, a team seated but not ready", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}, {PlayerID: "b", Team: 1, Seat: 2}}}, "waiting for a ready player on Team B"},
		{"open teams, only the second team ready", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Team: 0}, {PlayerID: "b", Ready: true, Team: 1, Seat: 2}}}, "waiting for a ready player on Team A"},
		{"open teams, one ready per team", GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}, {PlayerID: "b", Ready: true, Team: 1, Seat: 2}}}, ""},
		{"open competitive, a board not ready", GameListing{Mode: config.ModeCompetitive, PlayerCount: 2, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Seat: 0}, {PlayerID: "b", Seat: 1}}}, "waiting for a ready player on every board"},
		{"open coop, nobody ready", GameListing{Mode: config.ModeCooperative, PlayerCount: 3, Players: []PlayerSummary{{PlayerID: "a"}, {PlayerID: "b", Seat: 1}}}, ""},
		{"invite coop, short, one not ready", GameListing{Mode: config.ModeCooperative, PlayerCount: 3, InviteOnly: true, Players: []PlayerSummary{{PlayerID: "a", Ready: true}, {PlayerID: "b", Seat: 1}}}, ""},
		{"invite coop, short, everyone ready", GameListing{Mode: config.ModeCooperative, PlayerCount: 3, InviteOnly: true, Players: []PlayerSummary{{PlayerID: "a", Ready: true}}}, "waiting for 2 more"},
	} {
		if got := tc.g.ReadyBlocker(); got != tc.want {
			t.Errorf("%s: ReadyBlocker() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The one toggle that moves an open game to starting is elected to run the
// countdown; a later one is not, whether its player joined during the
// countdown or sat unready before it.
func TestReadyElection(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()
	for _, joinsLate := range []bool{true, false} {
		gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2})
		joinGame(t, a, gameID, 0)
		if !joinsLate {
			joinGame(t, b, gameID, 0)
		}
		if res, err := a.ToggleReady(ctx, gameID); err != nil || !res.AllReady {
			t.Fatalf("joins late %v: the first ready player was not elected (err %v)", joinsLate, err)
		}
		waitListing(t, b, gameID, "starting", func(g GameListing) bool { return g.Status == config.GameStatusStarting })
		if joinsLate {
			joinGame(t, b, gameID, 0)
		}
		if res, err := b.ToggleReady(ctx, gameID); err != nil || res.AllReady {
			t.Fatalf("joins late %v: readying during the countdown was elected too (err %v)", joinsLate, err)
		}
	}
}

// A running open game takes joiners into its free seats; a running invite
// game does not.
func TestJoinInProgress(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()
	for _, inviteOnly := range []bool{false, true} {
		gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2, InviteOnly: inviteOnly})
		joinGame(t, a, gameID, 0)
		if inviteOnly {
			sendInvite(t, a, b, gameID, 0)
		}
		a.StartGame(ctx, gameID)
		waitListing(t, b, gameID, "the start", func(g GameListing) bool { return g.Status == config.GameStatusInProgress })
		_, err := b.JoinGame(ctx, gameID, 0)
		if inviteOnly && !errors.Is(err, ErrGameStarted) {
			t.Fatalf("join a running invite game: err %v, want ErrGameStarted", err)
		}
		if !inviteOnly && err != nil {
			t.Fatalf("join a running open game: %v", err)
		}
		// An open game finished but still listed can be left.
		finishGame(t, a, gameID)
		if err := b.UnjoinGame(ctx, gameID); err != nil && !inviteOnly {
			t.Fatalf("leave a finished open game: %v", err)
		}
	}
}

// Team names reach the meta, the listing, the invitation and the ready hint.
func TestTeamNamesOnTheWire(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	meta, g := createBoth(t, a, config.GameSpec{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, TeamNames: []string{"Sharks", ""}, InviteOnly: true})
	if meta.TeamName(0) != "Sharks" || meta.TeamName(1) != "Blue" {
		t.Errorf("meta team names = %v", meta.TeamNames)
	}
	if len(g.TeamNames) != 2 || g.TeamName(0) != "Sharks" || g.TeamName(1) != "Blue" {
		t.Errorf("listing team names = %v", g.TeamNames)
	}
	sendInvite(t, a, b, g.GameID, 1)
	if inv := waitInvites(t, b, 1)[0]; inv.TeamName != "Blue" {
		t.Errorf("invitation names the team %q, want Blue", inv.TeamName)
	}
	open := GameListing{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, PlayerCount: 4, TeamNames: []string{"Sharks", "Jets"}, Players: []PlayerSummary{{PlayerID: "a", Ready: true, Team: 0}}}
	if got := open.ReadyBlocker(); got != "waiting for a ready player on Team Jets" {
		t.Errorf("ReadyBlocker() = %q", got)
	}
}
