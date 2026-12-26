package lobby

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
)

// Invitation is the KV value under config.LobbyInviteKey(invitee, game). The
// key's lifecycle is the invitation's state, seen by both sides' watchers:
//
//	written              pending
//	deleted by invitee   accepted, or dismissed as stale
//	deleted by inviter   retracted, or its refusal dismissed
//	rewritten Declined   refused, kept for the inviter to see
type Invitation struct {
	GameID    string          `json:"game_id"`
	InviteeID string          `json:"invitee_id"`
	FromID    string          `json:"from_id"`
	FromName  string          `json:"from_name"`
	Mode      config.GameMode `json:"mode"`
	Team      int             `json:"team"`                // teams mode: the team offered
	TeamName  string          `json:"team_name,omitempty"` // absent: the team's letter
	Declined  bool            `json:"declined,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

func (inv Invitation) fresh() bool {
	return time.Since(inv.CreatedAt) <= config.InviteTTL
}

// inviteKey is the KV key without its "invites." prefix.
func inviteKey(inviteeID, gameID string) string {
	return inviteeID + "." + gameID
}

// Invite invites a player to a game, on the given team in teams mode.
func (l *Lobby) Invite(ctx context.Context, toPlayerID, gameID string, team int) error {
	g, ok := l.Games()[gameID]
	if !ok {
		// The cache lags a listing we wrote moments ago: create, then
		// invite, is the normal flow.
		var err error
		if g, _, err = l.fetchListing(ctx, gameID); err != nil {
			return fmt.Errorf("game %s listing: %w", gameID, err)
		}
	}
	inv := Invitation{
		GameID:    gameID,
		InviteeID: toPlayerID,
		FromID:    l.playerID,
		FromName:  l.name,
		Mode:      g.Mode,
		Team:      team,
		CreatedAt: time.Now(),
	}
	if g.Mode == config.ModeTeams {
		inv.TeamName = g.TeamName(team)
	}
	data, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	if _, err := l.kv.Put(ctx, config.LobbyInviteKey(toPlayerID, gameID), data); err != nil {
		return err
	}
	l.publishEvent(EventInviteSent, gameID, toPlayerID, team)
	return nil
}

// Uninvite retracts a pending invitation, or dismisses a refused one.
func (l *Lobby) Uninvite(ctx context.Context, toPlayerID, gameID string) error {
	if err := l.kv.Delete(ctx, config.LobbyInviteKey(toPlayerID, gameID)); err != nil {
		return err
	}
	l.publishEvent(EventInviteRetracted, gameID, toPlayerID, 0)
	return nil
}

// MyInvites returns this player's pending invitations, oldest first.
func (l *Lobby) MyInvites() []Invitation {
	out := l.freshInvites(func(inv Invitation) bool { return inv.InviteeID == l.playerID && !inv.Declined })
	slices.SortFunc(out, func(a, b Invitation) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// InviteTo returns this player's pending invitation to the given game, or nil.
func (l *Lobby) InviteTo(gameID string) *Invitation {
	for _, inv := range l.MyInvites() {
		if inv.GameID == gameID {
			return &inv
		}
	}
	return nil
}

// SentInvites returns the invitations to a game, pending and declined, from
// any inviter, sorted by invitee.
func (l *Lobby) SentInvites(gameID string) []Invitation {
	out := l.freshInvites(func(inv Invitation) bool { return inv.GameID == gameID })
	slices.SortFunc(out, func(a, b Invitation) int { return strings.Compare(a.InviteeID, b.InviteeID) })
	return out
}

func (l *Lobby) freshInvites(match func(Invitation) bool) []Invitation {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []Invitation
	for _, inv := range l.invites {
		if inv.fresh() && match(inv) {
			out = append(out, inv)
		}
	}
	return out
}

// DeclineInvite marks this player's invitation declined; the key stays for
// the inviter to see.
func (l *Lobby) DeclineInvite(ctx context.Context, gameID string) error {
	l.mu.RLock()
	inv, ok := l.invites[inviteKey(l.playerID, gameID)]
	l.mu.RUnlock()
	if !ok || inv.Declined {
		return fmt.Errorf("no pending invitation to game %s", gameID)
	}
	inv.Declined = true
	data, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	if _, err := l.kv.Put(ctx, config.LobbyInviteKey(l.playerID, gameID), data); err != nil {
		return err
	}
	l.publishEvent(EventInviteDeclined, gameID, "", 0)
	return nil
}

// DismissInvite drops this player's invitation to a game that is gone.
func (l *Lobby) DismissInvite(ctx context.Context, gameID string) error {
	return l.kv.Delete(ctx, config.LobbyInviteKey(l.playerID, gameID))
}

// consumeInvite deletes this player's invitation to the game just joined,
// which is what tells the inviter it was accepted.
func (l *Lobby) consumeInvite(ctx context.Context, gameID string) {
	l.mu.RLock()
	_, ok := l.invites[inviteKey(l.playerID, gameID)]
	l.mu.RUnlock()
	if ok {
		_ = l.kv.Delete(ctx, config.LobbyInviteKey(l.playerID, gameID))
	}
}

// handleInviteUpdate tracks every invitation, not just our own: inviters
// follow the ones they sent.
func (l *Lobby) handleInviteUpdate(key string, entry jetstream.KeyValueEntry) {
	// Player IDs cannot contain dots.
	inviteeID, gameID, ok := strings.Cut(key, ".")
	if !ok {
		return // "invites.<player>", from an old client
	}
	var inv Invitation
	put := entry.Operation() == jetstream.KeyValuePut
	if put && json.Unmarshal(entry.Value(), &inv) != nil {
		return
	}
	inv.InviteeID, inv.GameID = inviteeID, gameID
	l.mu.Lock()
	if put {
		l.invites[key] = inv
	} else {
		delete(l.invites, key)
	}
	l.mu.Unlock()
	l.emitUpdate(LobbyUpdateInvite)
}

// invited reports whether this player holds a pending invitation to the
// game, read from the KV as the cache can lag.
func (l *Lobby) invited(ctx context.Context, gameID string) bool {
	entry, err := l.kv.Get(ctx, config.LobbyInviteKey(l.playerID, gameID))
	if err != nil {
		return false
	}
	var inv Invitation
	return json.Unmarshal(entry.Value(), &inv) == nil && !inv.Declined && inv.fresh()
}
