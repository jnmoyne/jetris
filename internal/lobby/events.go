package lobby

import "time"

type LobbyUpdateKind int

const (
	LobbyUpdatePlayers LobbyUpdateKind = iota
	LobbyUpdateGames
	LobbyUpdateChat
	LobbyUpdateArchive
	LobbyUpdateInvite
	LobbyUpdateLog
)

// LobbyUpdate tells the UI which snapshot changed.
type LobbyUpdate struct {
	Kind LobbyUpdateKind
}

// Lobby event kinds, the last token of config.LobbyEventSubject.
const (
	EventGameCreated     = "game.created"
	EventGameJoined      = "game.joined"
	EventGameLeft        = "game.left" // a seat was freed, not a mere screen change
	EventInviteSent      = "invite.sent"
	EventInviteRetracted = "invite.retracted"
	EventInviteDeclined  = "invite.declined"
)

// LobbyEvent is the payload of a core NATS lobby event: a signal, not state.
type LobbyEvent struct {
	Kind     string    `json:"kind"`
	GameID   string    `json:"game_id,omitempty"`
	PlayerID string    `json:"player_id"`           // who acted
	TargetID string    `json:"target_id,omitempty"` // invite events: the invitee
	Team     int       `json:"team,omitempty"`      // teams-mode invites: the team offered
	Time     time.Time `json:"time"`
}

type ChatMessage struct {
	PlayerID  string    `json:"player_id"`
	Name      string    `json:"name"`
	Text      string    `json:"text"`
	Timestamp time.Time `json:"timestamp"`
	Spectator bool      `json:"spectator,omitempty"`
	GameID    string    `json:"-"` // from the delivery subject; "" is the lobby chat
	System    bool      `json:"-"` // a line this client wrote itself (arrivals, link loss), never published
}
