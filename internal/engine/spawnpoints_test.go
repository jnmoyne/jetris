package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// The seats present are ranked in slot order, a step apart, the group centred; a competitive board
// never moves.
func TestSpawnPointAmongSeatsPresent(t *testing.T) {
	spawnCol := func(e *Engine) int {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.spawnPositionLocked(game.PieceT).Col
	}
	check := func(t *testing.T, e *Engine, want int, what string) {
		t.Helper()
		if got := spawnCol(e); got != want {
			t.Errorf("%s: spawns at col %d, want %d", what, got, want)
		}
	}

	// Seat 2 of a three-seat crew on an 18-wide board.
	e := New(nil, "g", "p2", "", config.ModeCooperative, ModePlayer, 2, 0, 0)
	e.seatsPerBoard, e.extraCols = 3, 4
	check(t, e, 11, "no roster pushed (every seat presumed)")
	e.SetRoster([]Seat{{PlayerID: "p2", Seat: 2}})
	check(t, e, 7, "alone")
	e.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}, {PlayerID: "p2", Seat: 2}})
	check(t, e, 9, "two of three, the higher seat")
	e.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}, {PlayerID: "p1", Seat: 1}, {PlayerID: "p2", Seat: 2}})
	check(t, e, 11, "a full house")
	e.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}})
	check(t, e, 9, "a roster that lacks us (we are present all the same)")
	e.SetRoster(nil)
	check(t, e, 11, "an empty roster")

	// Slot 2 of team B: only the team's own slots count.
	tm := New(nil, "g", "b2", "", config.ModeTeams, ModePlayer, 5, 1, 2)
	tm.seatsPerBoard, tm.extraCols = 3, 4
	tm.SetRoster([]Seat{{PlayerID: "b2", Seat: 5, Team: 1, TeamSlot: 2}, {PlayerID: "a0", Seat: 0, Team: 0}})
	check(t, tm, 7, "alone on the team board (the other team seated)")
	tm.SetRoster([]Seat{{PlayerID: "b2", Seat: 5, Team: 1, TeamSlot: 2}, {PlayerID: "b0", Seat: 3, Team: 1, TeamSlot: 0}, {PlayerID: "a0", Seat: 0, Team: 0}})
	check(t, tm, 9, "two of the team's three")

	c := New(nil, "g", "me", "", config.ModeCompetitive, ModePlayer, 1, 0, 0)
	c.seatsPerBoard, c.extraCols = 1, 4
	c.SetRoster([]Seat{{PlayerID: "me", Seat: 1}})
	check(t, c, 3, "competitive")
}

// Over the wire: a seat joining leaves the piece in play, and moves the next one's spawn.
func TestSpawnPointMovesWithTheRoster(t *testing.T) {
	gameID := "spawn-points-test-game"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 3, ExtraColumns: 4, Seed: 5})

	e := New(js, gameID, "p2", "", config.ModeCooperative, ModePlayer, 2, 0, 0)
	e.SetRoster([]Seat{{PlayerID: "p2", Seat: 2}}) // as the lobby does before the start
	start(t, e)
	waitUntil(t, 5*time.Second, func() bool {
		return e.Playfield().ActivePieceForPlayer(2) != nil
	}, "the first piece to spawn")
	if p := e.Playfield().ActivePieceForPlayer(2); p.Col != 7 {
		t.Fatalf("alone on an 18-wide board, the first piece spawned at col %d, want the middle, 7", p.Col)
	}

	// The next piece comes in a step to the right of the newcomer's point.
	e.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}, {PlayerID: "p2", Seat: 2}})
	if p := e.Playfield().ActivePieceForPlayer(2); p == nil || p.Col != 7 {
		t.Fatalf("the piece in play moved on the join: %+v", p)
	}
	gen := e.spawnGen.Load()
	e.HardDrop()
	waitUntil(t, 5*time.Second, func() bool {
		return e.spawnGen.Load() > gen && e.Playfield().ActivePieceForPlayer(2) != nil
	}, "the next piece to spawn after the drop")
	if p := e.Playfield().ActivePieceForPlayer(2); p.Col != 9 {
		t.Errorf("with seats 0 and 2 present, seat 2's next piece spawned at col %d, want 9", p.Col)
	}

	// The full house has the layout the board was built for.
	e.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}, {PlayerID: "p1", Seat: 1}, {PlayerID: "p2", Seat: 2}})
	gen = e.spawnGen.Load()
	e.HardDrop()
	waitUntil(t, 5*time.Second, func() bool {
		return e.spawnGen.Load() > gen && e.Playfield().ActivePieceForPlayer(2) != nil
	}, "the next piece to spawn after the second drop")
	if p := e.Playfield().ActivePieceForPlayer(2); p.Col != 11 {
		t.Errorf("with every seat held, seat 2's next piece spawned at col %d, want its section's 11", p.Col)
	}
}
