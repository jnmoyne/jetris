package lobby

import (
	"fmt"
	"slices"
	"time"

	"jetris/internal/config"
)

// GameListing is a game's lobby KV entry: its roster and state, and a mirror
// of the GameMeta settings the lobby shows.
type GameListing struct {
	GameID             string            `json:"game_id"`
	Mode               config.GameMode   `json:"mode"`
	Status             config.GameStatus `json:"status"`
	PlayerCount        int               `json:"player_count"`
	TeamCount          int               `json:"team_count,omitempty"` // absent: two, see Teams
	TeamSize           int               `json:"team_size,omitempty"`
	TeamNames          []string          `json:"team_names,omitempty"` // absent: letters, see TeamName
	ExtraColumns       int               `json:"extra_columns,omitempty"`
	MaxAgents          int               `json:"max_agents,omitempty"`         // agent seats, per team in teams mode; 0 = no agents
	AgentsPauseAlone   bool              `json:"agents_pause_alone,omitempty"` // open games: the last player left, if an agent, pauses until someone joins
	NextCount          int               `json:"next_count,omitempty"`
	NoGhost            bool              `json:"no_ghost,omitempty"`
	Hold               bool              `json:"hold,omitempty"`
	GarbageHoles       int               `json:"garbage_holes,omitempty"`
	RandomGarbageHoles bool              `json:"random_garbage_holes,omitempty"`
	GuidelineGarbage   bool              `json:"guideline_garbage,omitempty"`
	SplitPieces        bool              `json:"split_pieces,omitempty"`
	Bag                config.Bag        `json:"bag,omitempty"`
	ShowHeadroom       bool              `json:"show_headroom,omitempty"`
	ExtraRows          int               `json:"extra_rows,omitempty"`
	LineGoal           int               `json:"line_goal,omitempty"` // 0 = until top out
	Scoring            config.Scoring    `json:"scoring,omitempty"`
	Survival           config.Survival   `json:"survival,omitempty"`
	InviteOnly         bool              `json:"invite_only,omitempty"` // unset: an open game, see Dynamic
	CreatorID          string            `json:"creator_id,omitempty"`
	Players            []PlayerSummary   `json:"players"`
	CreatedAt          time.Time         `json:"created_at"`
	FinishedAt         time.Time         `json:"finished_at,omitempty"`
}

// PlayerSummary is one seat of a game's roster.
type PlayerSummary struct {
	PlayerID string `json:"player_id"`
	Name     string `json:"name"`
	Ready    bool   `json:"ready"`
	// Seat is the player's index on every cell they write. Unique and never
	// renumbered. Old listings carry zeros: read it through NormalizedSeats.
	Seat     int  `json:"seat"`
	Team     int  `json:"team"`
	TeamSlot int  `json:"team_slot"` // section of the team's board, stable like Seat
	Agent    bool `json:"agent,omitempty"`
}

// NormalizedSeats returns the roster with every seat filled in. Repeated seats
// mean a listing from before the field, whose seats were roster positions.
func (g GameListing) NormalizedSeats() []PlayerSummary {
	out := slices.Clone(g.Players)
	seen := make(map[int]bool, len(out))
	for _, p := range out {
		seen[p.Seat] = true
	}
	if len(seen) < len(out) {
		for i := range out {
			out[i].Seat = i
		}
	}
	return out
}

func (g GameListing) Rules() config.GameRules { return g.meta().Rules() }

func (g GameListing) TeamName(t int) string { return config.TeamName(g.TeamNames, t) }

// Teams is the number of teams, 0 outside teams mode.
func (g GameListing) Teams() int { return g.meta().Teams() }

func (g GameListing) SplitsPieces() bool { return g.meta().SplitsPieces() }

func (g GameListing) Playfields() int {
	return config.GameSpec{Mode: g.Mode, PlayerCount: g.PlayerCount, TeamCount: g.TeamCount}.Playfields()
}

func (g GameListing) SeatsPerPlayfield() int { return g.meta().SeatsPerPlayfield() }

func (g GameListing) IndividualScoring() bool { return g.meta().IndividualScoring() }

// Dynamic reports an open game: anyone may take a free seat or leave at any
// time, mid-game included. An invite-only roster is frozen at the start.
func (g GameListing) Dynamic() bool { return !g.InviteOnly }

// meta is the listing's shape and rules as a GameMeta, for its derived values.
func (g GameListing) meta() config.GameMeta {
	return config.GameMeta{
		Mode:               g.Mode,
		PlayerCount:        g.PlayerCount,
		TeamCount:          g.TeamCount,
		TeamSize:           g.TeamSize,
		ExtraColumns:       g.ExtraColumns,
		ExtraRows:          g.ExtraRows,
		Scoring:            g.Scoring,
		SplitPieces:        g.SplitPieces,
		NextCount:          g.NextCount,
		NoGhost:            g.NoGhost,
		Hold:               g.Hold,
		Bag:                g.Bag,
		ShowHeadroom:       g.ShowHeadroom,
		GarbageHoles:       g.GarbageHoles,
		RandomGarbageHoles: g.RandomGarbageHoles,
		GuidelineGarbage:   g.GuidelineGarbage,
	}
}

func (g GameListing) BoardWidth() int { return g.meta().BoardWidth() }

// BoardHeight includes the headroom.
func (g GameListing) BoardHeight() int { return g.meta().BoardHeight() }

func (g GameListing) count(match func(PlayerSummary) bool) int {
	n := 0
	for _, p := range g.Players {
		if match(p) {
			n++
		}
	}
	return n
}

func (g GameListing) TeamMemberCount(team int) int {
	return g.count(func(p PlayerSummary) bool { return p.Team == team })
}

func (g GameListing) AgentCount() int {
	return g.count(func(p PlayerSummary) bool { return p.Agent })
}

func (g GameListing) TeamAgentCount(team int) int {
	return g.count(func(p PlayerSummary) bool { return p.Agent && p.Team == team })
}

// AgentSeatFree reports whether MaxAgents lets one more agent in: on the given
// team in teams mode, in the whole game elsewhere.
func (g GameListing) AgentSeatFree(team int) bool {
	if g.Mode == config.ModeTeams {
		return g.TeamAgentCount(team) < g.MaxAgents
	}
	return g.AgentCount() < g.MaxAgents
}

// FreeSeat finds the lowest free seat, or in teams mode the lowest free slot of
// the given team, whose seat is team × TeamSize + slot. ok is false when there
// is none.
func (g GameListing) FreeSeat(team int) (seat, slot int, ok bool) {
	taken := make(map[int]bool, len(g.Players))
	for _, p := range g.NormalizedSeats() {
		taken[p.Seat] = true
	}
	first, size := 0, g.PlayerCount
	if g.Mode == config.ModeTeams {
		if team < 0 || team >= g.Teams() {
			return 0, 0, false
		}
		size = max(g.TeamSize, 1)
		first = team * size
	}
	for slot := range size {
		if !taken[first+slot] {
			return first + slot, slot, true
		}
	}
	return 0, 0, false
}

func (g GameListing) indexOf(playerID string) int {
	return slices.IndexFunc(g.Players, func(p PlayerSummary) bool { return p.PlayerID == playerID })
}

func (g GameListing) SeatOf(playerID string) (PlayerSummary, bool) {
	if i := g.indexOf(playerID); i >= 0 {
		return g.NormalizedSeats()[i], true
	}
	return PlayerSummary{}, false
}

// unreadyPlayfield is the first playfield without a ready player, or -1.
func (g GameListing) unreadyPlayfield() int {
	ready := map[int]bool{}
	for _, p := range g.NormalizedSeats() {
		if p.Ready {
			switch g.Mode {
			case config.ModeTeams:
				ready[p.Team] = true
			case config.ModeCompetitive:
				ready[p.Seat] = true
			default:
				ready[0] = true
			}
		}
	}
	for pf := range g.Playfields() {
		if !ready[pf] {
			return pf
		}
	}
	return -1
}

func (g GameListing) allReady() bool {
	return !slices.ContainsFunc(g.Players, func(p PlayerSummary) bool { return !p.Ready })
}

// Started reports a game in progress or over.
func (g GameListing) Started() bool {
	return hasStarted(g.Status)
}

// rosterFrozen reports whether seats can no longer be taken or freed: an
// invite game once it starts, an open game once it is over.
func (g GameListing) rosterFrozen() bool {
	return g.Started() && (!g.Dynamic() || g.Status != config.GameStatusInProgress)
}

// ReadyToStart reports whether the countdown can run: an open game needs a
// ready player on every playfield, whoever else is seated; an invite game
// every seat filled and ready.
func (g GameListing) ReadyToStart() bool {
	if g.Dynamic() {
		return g.unreadyPlayfield() < 0
	}
	return len(g.Players) > 0 && len(g.Players) >= g.PlayerCount && g.allReady()
}

// ReadyBlocker names what keeps the game from starting beyond what the ready
// tally shows, "" if nothing: an open game's playfield without a ready player,
// or an invite game's empty seats once everyone present is ready.
func (g GameListing) ReadyBlocker() string {
	if !g.Dynamic() {
		if n := g.PlayerCount - len(g.Players); n > 0 && g.allReady() {
			return fmt.Sprintf("waiting for %d more", n)
		}
		return ""
	}
	pf := g.unreadyPlayfield()
	switch {
	case pf < 0 || g.Playfields() < 2:
		return ""
	case g.Mode == config.ModeTeams:
		return "waiting for a ready player on Team " + g.TeamName(pf)
	}
	return "waiting for a ready player on every board"
}
