package lobby

import (
	"context"
	"errors"
	"testing"

	"jetris/internal/config"
)

// A game with no agent seats rejects agents; one with some admits that many
// and marks their roster entries. Humans are unaffected.
func TestAgentJoinPolicy(t *testing.T) {
	lbs := setupLobbies(t, 3)
	human, agent1, agent2 := lbs[0], lbs[1], lbs[2]
	agent1.SetAgent(true)
	agent2.SetAgent(true)
	ctx := context.Background()

	noAgents := createGame(t, human, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2})
	if _, err := agent1.JoinGame(ctx, noAgents, 0); !errors.Is(err, ErrAgentsNotAllowed) {
		t.Fatalf("agent join on no-agents game: got err %v, want ErrAgentsNotAllowed", err)
	}
	joinGame(t, human, noAgents, 0)

	oneAgent := createGame(t, human, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 3, MaxAgents: 1})
	joinGame(t, agent1, oneAgent, 0)
	if _, err := agent2.JoinGame(ctx, oneAgent, 0); !errors.Is(err, ErrAgentSlotsFull) {
		t.Fatalf("second agent join: got err %v, want ErrAgentSlotsFull", err)
	}
	joinGame(t, human, oneAgent, 0)

	g := waitListing(t, human, oneAgent, "both players", func(g GameListing) bool { return len(g.Players) == 2 })
	if g.AgentCount() != 1 {
		t.Fatalf("AgentCount = %d, want 1 (players %+v)", g.AgentCount(), g.Players)
	}
	for _, p := range g.Players {
		if p.Agent != (p.PlayerID == agent1.PlayerID()) {
			t.Fatalf("agent flag wrong on %+v", p)
		}
	}
}

// raceJoin has every lobby join team 0 at once and counts those let in; the
// others must fail with refusal.
func raceJoin(t *testing.T, lbs []*Lobby, gameID string, refusal error) int {
	t.Helper()
	results := make(chan error, len(lbs))
	for _, lb := range lbs {
		go func() {
			_, err := lb.JoinGame(context.Background(), gameID, 0)
			results <- err
		}()
	}
	ok := 0
	for range lbs {
		if err := <-results; err == nil {
			ok++
		} else if !errors.Is(err, refusal) {
			t.Fatalf("unexpected join error: %v", err)
		}
	}
	return ok
}

func TestAgentsConcurrentJoinsRespectCap(t *testing.T) {
	lbs := setupLobbies(t, 4)
	for _, b := range lbs[1:] {
		b.SetAgent(true)
	}
	gameID := createGame(t, lbs[0], config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 4, MaxAgents: 1})
	if ok := raceJoin(t, lbs[1:], gameID, ErrAgentSlotsFull); ok != 1 {
		t.Fatalf("%d concurrent agent joins succeeded, want 1", ok)
	}
}

func TestUnjoinGame(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()
	status := func(players int, status config.GameStatus) func(GameListing) bool {
		return func(g GameListing) bool { return len(g.Players) == players && g.Status == status }
	}

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2})
	joinGame(t, a, gameID, 0)
	joinGame(t, b, gameID, 0)

	// An open game does not start on a full roster.
	if err := b.UnjoinGame(ctx, gameID); err != nil {
		t.Fatalf("unjoin: %v", err)
	}
	g := waitListing(t, a, gameID, "b's departure", status(1, config.GameStatusCreated))
	if g.Players[0].PlayerID != a.PlayerID() {
		t.Fatalf("remaining player = %s, want %s", g.Players[0].PlayerID, a.PlayerID())
	}
	joinGame(t, b, gameID, 0)

	// An open game's seats come and go mid-game too.
	a.StartGame(ctx, gameID)
	waitListing(t, a, gameID, "the start", status(2, config.GameStatusInProgress))
	if err := b.UnjoinGame(ctx, gameID); err != nil {
		t.Fatalf("unjoin from a running open game: %v", err)
	}
	waitListing(t, a, gameID, "a mid-game departure", status(1, config.GameStatusInProgress))
	if res := joinGame(t, b, gameID, 0); res.PlayerIdx != 1 {
		t.Fatalf("the freed seat was %d, want 1 (a's seat 0 never moved)", res.PlayerIdx)
	}

	// An invite game's roster is frozen once it starts.
	invite := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: true})
	joinGame(t, a, invite, 0)
	sendInvite(t, a, b, invite, 0)
	joinGame(t, b, invite, 0)
	a.StartGame(ctx, invite)
	waitListing(t, a, invite, "the invite game's start", status(2, config.GameStatusInProgress))
	if err := b.UnjoinGame(ctx, invite); !errors.Is(err, ErrGameStarted) {
		t.Fatalf("unjoin after an invite game's start: got err %v, want ErrGameStarted", err)
	}
}

// Leaving a full invite game before it starts puts it back to created.
func TestUnjoinRevertsStarting(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: true})
	joinGame(t, a, gameID, 0)
	sendInvite(t, a, b, gameID, 0)
	joinGame(t, b, gameID, 0)
	waitListing(t, a, gameID, "a full roster", func(g GameListing) bool { return g.Status == config.GameStatusStarting })
	if err := b.UnjoinGame(context.Background(), gameID); err != nil {
		t.Fatal(err)
	}
	waitListing(t, a, gameID, "created again", func(g GameListing) bool {
		return len(g.Players) == 1 && g.Status == config.GameStatusCreated
	})
}

// In teams mode the agent cap is per team.
func TestAgentJoinPolicyPerTeam(t *testing.T) {
	lbs := setupLobbies(t, 3)
	human, agent1, agent2 := lbs[0], lbs[1], lbs[2]
	agent1.SetAgent(true)
	agent2.SetAgent(true)

	gameID := createGame(t, human, config.GameSpec{Mode: config.ModeTeams, TeamCount: 2, TeamSize: 2, MaxAgents: 1, AgentsPauseAlone: true})
	joinGame(t, agent1, gameID, 0)
	if _, err := agent2.JoinGame(context.Background(), gameID, 0); !errors.Is(err, ErrAgentSlotsFull) {
		t.Fatalf("second agent on team A: got err %v, want ErrAgentSlotsFull", err)
	}
	if res := joinGame(t, agent2, gameID, 1); res.Team != 1 {
		t.Fatalf("second agent landed on team %d, want 1", res.Team)
	}
	joinGame(t, human, gameID, 0)
	g := waitListing(t, human, gameID, "all three players", func(g GameListing) bool { return len(g.Players) == 3 })
	if g.TeamAgentCount(0) != 1 || g.TeamAgentCount(1) != 1 || g.AgentCount() != 2 {
		t.Fatalf("agents per team = %d/%d (total %d), want 1/1 (2): %+v", g.TeamAgentCount(0), g.TeamAgentCount(1), g.AgentCount(), g.Players)
	}
	if g.AgentSeatFree(0) || g.AgentSeatFree(1) {
		t.Fatalf("a team still has an agent seat free: %+v", g.Players)
	}
	if !g.AgentsPauseAlone {
		t.Fatalf("the listing lost the pause-when-alone rule: %+v", g)
	}
}
