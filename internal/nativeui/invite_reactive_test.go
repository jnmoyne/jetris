package nativeui

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"jetris/internal/config"
	"jetris/internal/lobby"
)

// The picker follows the live lobby: newcomers are added, those who leave or
// enter a game are dropped, selections survive, and you are never listed.
func TestReconcileInvitePicker(t *testing.T) {
	inLobby := func(name string, agent bool) lobby.PlayerPresence {
		return lobby.PlayerPresence{PlayerID: name, Name: name, Agent: agent, Status: lobby.StatusInLobby}
	}

	picker := map[string]*inviteChoice{}

	live := map[string]lobby.PlayerPresence{
		"me":    inLobby("me", false),
		"alice": inLobby("alice", false),
		"nova":  inLobby("nova", true),
	}
	reconcileInvitePicker(picker, live, "me", nil)
	if len(picker) != 2 || picker["alice"] == nil || picker["nova"] == nil || picker["me"] != nil {
		t.Fatalf("after first reconcile: %v", slices.Collect(maps.Keys(picker)))
	}
	if !picker["nova"].agent {
		t.Error("nova should be flagged as an agent")
	}

	// In the keep set (involved with this game) alice stays listed after
	// entering a game; without it she is dropped.
	picker["alice"].sel.Value = true
	aliceChoice := picker["alice"]
	live["bob"] = inLobby("bob", false)
	live["alice"] = lobby.PlayerPresence{PlayerID: "alice", Name: "alice", Status: lobby.StatusInGame}
	reconcileInvitePicker(picker, live, "me", map[string]bool{"alice": true})
	if picker["alice"] != aliceChoice {
		t.Error("alice is involved with this game (keep) — must stay, widgets preserved")
	}
	reconcileInvitePicker(picker, live, "me", nil)

	if picker["alice"] != nil {
		t.Error("alice entered a game — should be dropped from the picker")
	}
	if picker["bob"] == nil {
		t.Error("bob joined the lobby — should be added")
	}
	if picker["nova"] == nil {
		t.Error("nova stayed in the lobby — should be preserved")
	}

	// nova quits.
	delete(live, "nova")
	reconcileInvitePicker(picker, live, "me", nil)
	if picker["nova"] != nil {
		t.Error("nova left the lobby — should be dropped")
	}

	// A player who stays keeps their widget.
	picker["bob"].sel.Value = true
	bobChoice := picker["bob"]
	reconcileInvitePicker(picker, live, "me", nil)
	if picker["bob"] != bobChoice || !picker["bob"].sel.Value {
		t.Error("bob stayed — its selection widget must be preserved")
	}
}

// Inviting a player again after a decline keeps them selected, although the old
// declined marker is still in the KV for a few frames.
func TestReinviteAfterDecline(t *testing.T) {
	url, creator := linkedGameServer(t)
	ctx := context.Background()
	id, err := creator.CreateGame(ctx, config.GameSpec{Mode: config.ModeCompetitive, PlayerCount: 2, InviteOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	bob := lobbyOn(t, url, "bob")
	waitFor(t, "bob in the lobby", func() bool { _, ok := creator.Players()["bob"]; return ok })
	a := newTestApp()
	a.lobby = creator
	a.reopenInvitePicker(creator.Games()[id])
	c := a.invitePicker["bob"]
	status := func(want inviteRowStatus) {
		t.Helper()
		waitFor(t, fmt.Sprintf("row status %d", want), func() bool {
			return pickerRowStatus(creator.Games()[id], creator.SentInvites(id), "bob") == want
		})
		a.handleInvitePicker(looseCtx(800, 600))
	}

	c.sel.Value = true
	a.handleInvitePicker(looseCtx(800, 600))
	status(rowPending)
	waitFor(t, "bob's invitation", func() bool { return len(bob.MyInvites()) == 1 })
	if err := bob.DeclineInvite(ctx, id); err != nil {
		t.Fatal(err)
	}
	status(rowDeclined)
	if c.sel.Value {
		t.Fatal("the decline left bob selected")
	}

	c.sel.Value = true
	a.handleInvitePicker(looseCtx(800, 600)) // sends the invitation
	a.handleInvitePicker(looseCtx(800, 600)) // the marker is still there
	status(rowPending)
	if !c.sel.Value {
		t.Fatal("the old marker deselected bob after he was invited again")
	}
	waitFor(t, "bob's second invitation", func() bool { return len(bob.MyInvites()) == 1 })
	if err := bob.DeclineInvite(ctx, id); err != nil {
		t.Fatal(err)
	}
	status(rowDeclined)
	if c.sel.Value {
		t.Fatal("the second decline left bob selected")
	}
}
