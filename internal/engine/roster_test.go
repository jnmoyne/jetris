package engine

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
)

// startCoopPair starts a two-seat cooperative game with both first pieces on the board, and idle as
// the idle-vacate threshold.
func startCoopPair(t *testing.T, idle time.Duration) (js jetstream.JetStream, gameID string, a, b *Engine) {
	t.Helper()
	gameID = "roster-coop-game"
	js = newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 2, ExtraColumns: 10, Seed: 42})
	a = New(js, gameID, "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0)
	b = New(js, gameID, "p1", "", config.ModeCooperative, ModePlayer, 1, 0, 0)
	a.idleVacateAfter, b.idleVacateAfter = idle, idle
	for _, e := range []*Engine{a, b} {
		start(t, e)
	}
	waitUntil(t, 5*time.Second, func() bool {
		return a.Playfield().ActivePieceForPlayer(0) != nil && a.Playfield().ActivePieceForPlayer(1) != nil &&
			b.Playfield().ActivePieceForPlayer(0) != nil && b.Playfield().ActivePieceForPlayer(1) != nil
	}, "both first pieces on both boards")
	return js, gameID, a, b
}

// The second player can take the free seat mid-game, so CAS is on.
func TestOpenTwoSeatCoopIsNotSolo(t *testing.T) {
	e, _, _ := setupEngineSeats(t, 2)
	start(t, e)
	if e.solo() {
		t.Fatal("a two-seat game with one player present plays solo")
	}
	if got := e.PlayerCount(); got != 2 {
		t.Fatalf("PlayerCount() = %d, want the game's 2 seats", got)
	}
}

// A piece left standing for the threshold is vacated; one that keeps moving is not.
func TestIdlePeerPieceVacatedCoop(t *testing.T) {
	_, _, a, b := startCoopPair(t, 400*time.Millisecond)

	stop := make(chan struct{})
	go func() {
		left := true
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				if left {
					b.MoveLeft()
				} else {
					b.MoveRight()
				}
				left = !left
			}
		}
	}()
	time.Sleep(1200 * time.Millisecond)
	close(stop)
	if a.Playfield().ActivePieceForPlayer(1) == nil {
		t.Fatal("a vacated b's piece while b was still moving it")
	}

	// b crashes.
	b.Stop()
	waitUntil(t, 5*time.Second, func() bool {
		return a.Playfield().ActivePieceForPlayer(1) == nil
	}, "b's abandoned piece to be vacated")
	if a.Playfield().ActivePieceForPlayer(0) == nil {
		t.Fatal("a's own piece went with it")
	}
}

// On a team board the vacate goes through the gate.
func TestIdlePeerPieceVacatedTeams(t *testing.T) {
	_, _, engines := setupTeamsGame(t)
	p0, p1 := engines[0], engines[1]
	p0.idleVacateAfter = 400 * time.Millisecond
	p1.Stop()
	waitUntil(t, 5*time.Second, func() bool {
		return p0.Playfield().ActivePieceForPlayer(1) == nil
	}, "the teammate's abandoned piece to be vacated")
	if p0.Playfield().ActivePieceForPlayer(0) == nil {
		t.Fatal("p0's own piece went with it")
	}
}

// At once, idle or not.
func TestSeatGoneVacatesPiece(t *testing.T) {
	_, _, a, b := startCoopPair(t, time.Hour)
	b.Stop()
	a.SetRoster([]Seat{{PlayerID: "p0", Seat: 0}})
	waitUntil(t, 5*time.Second, func() bool {
		return a.Playfield().ActivePieceForPlayer(1) == nil
	}, "the departed seat's piece to be vacated")
}

func TestVacateOwnPieceOnLeave(t *testing.T) {
	_, _, a, b := startCoopPair(t, time.Hour)
	b.VacateOwnPiece(context.Background())
	if b.Mode() != ModeGameOver {
		t.Fatalf("b's mode after leaving = %v, want game over (play stopped)", b.Mode())
	}
	waitUntil(t, 5*time.Second, func() bool {
		return a.Playfield().ActivePieceForPlayer(1) == nil && b.Playfield().ActivePieceForPlayer(1) == nil
	}, "b's piece to be gone from both boards")
	time.Sleep(300 * time.Millisecond)
	if b.Playfield().ActivePieceForPlayer(1) != nil {
		t.Fatal("b spawned again after leaving")
	}
	if a.Playfield().ActivePieceForPlayer(0) == nil {
		t.Fatal("a's piece went with it")
	}
}

func TestRosterChangeEndsMultiPlayfieldGame(t *testing.T) {
	ctx := context.Background()
	team := New(nil, "g", "me", "", config.ModeTeams, ModePlayer, 0, 0, 0)
	team.teamCount, team.teamSize = 2, 2
	team.gameStarted.Store(true)
	team.ctx = ctx
	team.SetRoster([]Seat{{PlayerID: "me", Seat: 0, Team: 0}, {PlayerID: "mate", Seat: 1, Team: 0, TeamSlot: 1}, {PlayerID: "b0", Seat: 2, Team: 1}})
	if _, _, decided := team.Winners(); decided {
		t.Fatal("decided while both teams are seated")
	}
	team.SetRoster([]Seat{{PlayerID: "me", Seat: 0, Team: 0}, {PlayerID: "mate", Seat: 1, Team: 0, TeamSlot: 1}})
	winners, winTeam, decided := team.Winners()
	if !decided || winTeam != 0 || !winners["me"] || !winners["mate"] {
		t.Fatalf("teams verdict = %v %d %v, want team A", winners, winTeam, decided)
	}
	if won, over := team.GameOutcome(); !won || !over {
		t.Fatal("the team left did not win")
	}

	comp := New(nil, "g", "me", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	comp.playerCount = 3
	comp.gameStarted.Store(true)
	comp.ctx = ctx
	comp.SetRoster([]Seat{{PlayerID: "me", Seat: 0}, {PlayerID: "x", Seat: 1}, {PlayerID: "y", Seat: 2}})
	// x tops out, y leaves: me is the last board standing.
	comp.handleGameEvent(ctx, GameEvent{Kind: EventGameOver, PlayerID: "x"})
	if _, _, decided := comp.Winners(); decided {
		t.Fatal("decided with two boards standing")
	}
	comp.SetRoster([]Seat{{PlayerID: "me", Seat: 0}, {PlayerID: "x", Seat: 1}})
	if w, _, d := comp.Winners(); !d || !w["me"] || len(w) != 1 {
		t.Fatalf("competitive verdict = %v %v, want me", w, d)
	}

	// Before the start nothing is decided.
	early := New(nil, "g", "me", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	early.ctx = ctx
	early.SetRoster([]Seat{{PlayerID: "me", Seat: 0}})
	if _, _, decided := early.Winners(); decided {
		t.Fatal("a game that has not started was decided by its roster")
	}
}

// With a roster the seats held count, not the game's: two of three here.
func TestCompetitiveLastSeatedWins(t *testing.T) {
	ctx := context.Background()
	e := New(nil, "g", "me", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	e.playerCount = 3
	e.gameStarted.Store(true)
	e.ctx = ctx
	e.SetRoster([]Seat{{PlayerID: "me", Seat: 0}, {PlayerID: "x", Seat: 2}})
	e.handleGameEvent(ctx, GameEvent{Kind: EventGameOver, PlayerID: "x"})
	if w, _, d := e.Winners(); !d || !w["me"] {
		t.Fatalf("verdict = %v %v, want me as the last seated board", w, d)
	}
	if won, over := e.GameOutcome(); !won || !over {
		t.Fatal("the last seated board did not win")
	}
}

// The winners' last member tops out right after the win: the next roster push must not count the
// boards again and call it a draw.
func TestTeamsVerdictStandsAfterWinnersTopOut(t *testing.T) {
	ctx := context.Background()
	e := New(nil, "g", "me", "", config.ModeTeams, ModePlayer, 0, 0, 0)
	e.teamCount, e.teamSize = 2, 1
	e.gameStarted.Store(true)
	e.ctx = ctx
	seats := []Seat{{PlayerID: "me", Seat: 0, Team: 0}, {PlayerID: "b0", Seat: 1, Team: 1}}
	e.SetRoster(seats)
	e.handleGameEvent(ctx, GameEvent{Kind: EventGameOver, PlayerID: "b0", Team: 1})
	e.handleGameEvent(ctx, GameEvent{Kind: EventGameOver, PlayerID: "me", Team: 0})
	e.SetRoster(seats)
	if won, over := e.GameOutcome(); !won || !over {
		t.Fatalf("GameOutcome = won %v, over %v; want the win kept", won, over)
	}
	if w, team, decided := e.Winners(); !decided || team != 0 || !w["me"] || w["b0"] {
		t.Fatalf("Winners = %v, team %d, %v; want team A alone", w, team, decided)
	}
}

// A top-out still in progress when the last opponent goes does not undo the win.
func TestLateTopOutKeepsTheWin(t *testing.T) {
	e := New(nil, "g", "me", "", config.ModeCompetitive, ModePlayer, 0, 0, 0)
	e.transitionToSpectator(true)
	e.transitionToSpectator(false)
	if won, over := e.GameOutcome(); !won || !over {
		t.Fatalf("GameOutcome = won %v, over %v; want the win kept", won, over)
	}
	// But a loss can turn into a win: an eliminated player's team prevails.
	e = New(nil, "g", "me", "", config.ModeTeams, ModePlayer, 0, 0, 0)
	e.transitionToSpectator(false)
	e.transitionToSpectator(true)
	if won, _ := e.GameOutcome(); !won {
		t.Fatal("the team's win did not reach its eliminated player")
	}
}
