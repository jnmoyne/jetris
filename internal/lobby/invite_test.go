package lobby

import (
	"context"
	"errors"
	"testing"

	"jetris/internal/config"
)

func sendInvite(t *testing.T, from, to *Lobby, gameID string, team int) {
	t.Helper()
	if err := from.Invite(context.Background(), to.PlayerID(), gameID, team); err != nil {
		t.Fatal(err)
	}
}

// waitInvites polls until the player holds n pending invitations.
func waitInvites(t *testing.T, lb *Lobby, n int) []Invitation {
	t.Helper()
	var invs []Invitation
	waitFor(t, "the pending invitations", func() bool {
		invs = lb.MyInvites()
		return len(invs) == n
	})
	return invs
}

// waitSent polls the inviter's view of the invitations to a game.
func waitSent(t *testing.T, lb *Lobby, gameID, what string, pred func([]Invitation) bool) []Invitation {
	t.Helper()
	var invs []Invitation
	waitFor(t, what, func() bool {
		invs = lb.SentInvites(gameID)
		return pred(invs)
	})
	return invs
}

// An invite-only game rejects the uninvited, admits the creator and the
// invited — an agent even against the agent policy — and joining consumes the
// invitation.
func TestInviteFlow(t *testing.T) {
	lbs := setupLobbies(t, 3)
	a, b, c := lbs[0], lbs[1], lbs[2]
	c.SetAgent(true)
	ctx := context.Background()

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 3, InviteOnly: true})

	for _, lb := range []*Lobby{b, c} {
		if _, err := lb.JoinGame(ctx, gameID, 0); !errors.Is(err, ErrNotInvited) {
			t.Fatalf("uninvited %s joining: err = %v, want ErrNotInvited", lb.name, err)
		}
	}
	joinGame(t, a, gameID, 0)

	sendInvite(t, a, b, gameID, 0)
	inv := waitInvites(t, b, 1)[0]
	if inv.GameID != gameID || inv.FromID != a.PlayerID() || inv.Mode != config.ModeCompetitive {
		t.Fatalf("invitation = %+v", inv)
	}
	waitSent(t, a, gameID, "the pending invite", func(invs []Invitation) bool { return len(invs) == 1 })
	joinGame(t, b, gameID, 0)
	waitInvites(t, b, 0)
	waitSent(t, a, gameID, "invite consumed by join", func(invs []Invitation) bool { return len(invs) == 0 })

	sendInvite(t, a, c, gameID, 0)
	waitInvites(t, c, 1)
	joinGame(t, c, gameID, 0)
}

// Declining keeps the invitation visible to the inviter, marked declined,
// until they dismiss it, and grants no access.
func TestInviteDecline(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeTeams, PlayerCount: 2, TeamCount: 2, TeamSize: 1, InviteOnly: true})
	sendInvite(t, a, b, gameID, 1)
	inv := waitInvites(t, b, 1)[0]
	if inv.Team != 1 || inv.Mode != config.ModeTeams {
		t.Fatalf("invitation = %+v, want teams/team 1", inv)
	}

	if err := b.DeclineInvite(ctx, gameID); err != nil {
		t.Fatal(err)
	}
	waitInvites(t, b, 0)
	if _, err := b.JoinGame(ctx, gameID, 1); !errors.Is(err, ErrNotInvited) {
		t.Fatalf("join after decline: err = %v, want ErrNotInvited", err)
	}
	invs := waitSent(t, a, gameID, "the declined marker", func(invs []Invitation) bool {
		return len(invs) == 1 && invs[0].Declined
	})
	if invs[0].InviteeID != b.PlayerID() {
		t.Fatalf("declined invitee = %q, want %q", invs[0].InviteeID, b.PlayerID())
	}
	if err := a.Uninvite(ctx, b.PlayerID(), gameID); err != nil {
		t.Fatal(err)
	}
	waitSent(t, a, gameID, "the marker dismissed", func(invs []Invitation) bool { return len(invs) == 0 })
}

// Invitations to several games are held at once, and answering one leaves the
// others pending.
func TestInviteMultiple(t *testing.T) {
	lbs := setupLobbies(t, 3)
	a, b, c := lbs[0], lbs[1], lbs[2]

	g1 := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: true})
	g2 := createGame(t, b, config.GameSpec{Mode: config.ModeCooperative, PlayerCount: 2, InviteOnly: true})
	sendInvite(t, a, c, g1, 0)
	sendInvite(t, b, c, g2, 0)
	if invs := waitInvites(t, c, 2); invs[0].GameID != g1 || invs[1].GameID != g2 {
		t.Fatalf("invitations not oldest first: %+v", invs)
	}
	if c.InviteTo(g1) == nil || c.InviteTo(g2) == nil {
		t.Fatal("InviteTo should find both pending invitations")
	}

	if err := c.DeclineInvite(context.Background(), g1); err != nil {
		t.Fatal(err)
	}
	if invs := waitInvites(t, c, 1); invs[0].GameID != g2 {
		t.Fatalf("remaining invitation = %+v, want game %s", invs[0], g2)
	}
}

func TestInviteRetract(t *testing.T) {
	lbs := setupLobbies(t, 2)
	a, b := lbs[0], lbs[1]
	ctx := context.Background()

	gameID := createGame(t, a, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: true})
	sendInvite(t, a, b, gameID, 0)
	waitInvites(t, b, 1)
	if err := a.Uninvite(ctx, b.PlayerID(), gameID); err != nil {
		t.Fatal(err)
	}
	waitInvites(t, b, 0)
	if _, err := b.JoinGame(ctx, gameID, 0); !errors.Is(err, ErrNotInvited) {
		t.Fatalf("join after retract: err = %v, want ErrNotInvited", err)
	}
}
