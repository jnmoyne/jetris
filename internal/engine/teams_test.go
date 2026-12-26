package engine

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
	natspkg "jetris/internal/nats"
)

// setupTeamsGame starts a 2v2 teams game with four engines: p0 and p1 on team 0, p2 and p3 on team
// 1, each with its first piece, a T (seed 42).
func setupTeamsGame(t *testing.T) (js jetstream.JetStream, gameID string, engines [4]*Engine) {
	t.Helper()
	gameID = "teams-test-game"
	js = newGame(t, gameID, config.GameMeta{Mode: config.ModeTeams, PlayerCount: 4, TeamSize: 2, Seed: 42})

	specs := []struct {
		id              string
		idx, team, slot int
	}{
		{"p0", 0, 0, 0},
		{"p1", 1, 0, 1},
		{"p2", 2, 1, 0},
		{"p3", 3, 1, 1},
	}
	for i, s := range specs {
		e := start(t, New(js, gameID, s.id, "", config.ModeTeams, ModePlayer, s.idx, s.team, s.slot))
		engines[i] = e
	}

	waitUntil(t, 5*time.Second, func() bool {
		for i, s := range specs {
			if engines[i].Playfield().ActivePieceForPlayer(s.idx) == nil {
				return false
			}
		}
		return true
	}, "all four first pieces to spawn")
	return js, gameID, engines
}

// publishTeamRowCells writes the non-empty cells of a row of a team's board.
func publishTeamRowCells(t *testing.T, js jetstream.JetStream, gameID string, team, row int, cells []game.Cell) {
	t.Helper()
	ctx := context.Background()
	for col, c := range cells {
		if c == (game.Cell{}) {
			continue
		}
		data, err := c.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.Publish(ctx, config.TeamCellSubject(gameID, team, row, col), data); err != nil {
			t.Fatal(err)
		}
	}
}

// A clear raises the opposing board by one row, though both its members race to apply it, and leaves
// the clearing team's board alone.
func TestTeamsGarbageHitsOpposingBoardExactlyOnce(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p0, p1, p2, p3 := engines[0], engines[1], engines[2], engines[3]

	// All but p0's T columns (3-5).
	pf := p0.Playfield()
	bottom := pf.Height - 1
	gap := map[int]bool{3: true, 4: true, 5: true}
	cells := make([]game.Cell, pf.Width)
	for c := 0; c < pf.Width; c++ {
		if !gap[c] {
			cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
		}
	}
	publishTeamRowCells(t, js, gameID, 0, bottom, cells)
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, c := range p0.Playfield().Rows[bottom].Cells {
			if c.Occupied {
				n++
			}
		}
		return n == pf.Width-len(gap)
	}, "pre-filled bottom row to apply")

	p0.HardDrop()

	waitUntil(t, 3*time.Second, func() bool { return scoredClear(p0, 1) }, "p0's clear to score")
	waitUntil(t, 3*time.Second, func() bool { return p1.Score() == p0.Score() }, "p1 to fold the team score")

	// Every engine has the per-team scores, the opposing team's too.
	waitUntil(t, 3*time.Second, func() bool {
		want := []int{p0.Score(), 0}
		for _, e := range engines {
			if !slices.Equal(e.TeamScores(), want) {
				return false
			}
		}
		return true
	}, "all four engines to converge on team scores A=p0's clear, B=0")

	if got := p2.Score(); got != 0 {
		t.Fatalf("p2 (opposing team) own score = %d, want 0", got)
	}

	waitUntil(t, 3*time.Second, func() bool {
		return p2.Playfield().AdversarialRowCount() == 1 && p3.Playfield().AdversarialRowCount() == 1
	}, "team 1's board to gain one garbage row")

	// Time for a second application to show.
	time.Sleep(500 * time.Millisecond)
	if got := p2.Playfield().AdversarialRowCount(); got != 1 {
		t.Fatalf("team 1 board has %d adversarial rows, want exactly 1 (double-applied shrink?)", got)
	}

	if got := p0.Playfield().AdversarialRowCount(); got != 0 {
		t.Fatalf("team 0 board has %d adversarial rows, want 0", got)
	}

	// No false lock-in from the raise.
	if p2.Playfield().ActivePieceForPlayer(2) == nil {
		t.Fatal("p2 lost its active piece during the shrink")
	}
	if p3.Playfield().ActivePieceForPlayer(3) == nil {
		t.Fatal("p3 lost its active piece during the shrink")
	}
}

// topOutTeamPlayer moves the piece out of the headroom, walls off its spawn area and hard-drops.
func topOutTeamPlayer(t *testing.T, js jetstream.JetStream, gameID string, e *Engine, playerIdx, colOffset int) {
	t.Helper()
	waitUntil(t, 5*time.Second, func() bool {
		p := e.Playfield().ActivePieceForPlayer(playerIdx)
		if p == nil {
			return false
		}
		if lowestCellRow(p) >= 8 {
			return true
		}
		e.MoveDown()
		return false
	}, "piece to descend below the spawn area")

	// The section's first column stays open, or both teammates' walls would complete the rows.
	for _, row := range []int{2, 3} {
		cells := make([]game.Cell, e.Playfield().Width)
		for c := colOffset + 1; c < colOffset+10; c++ {
			cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: playerIdx}
		}
		publishTeamRowCells(t, js, gameID, 1, row, cells)
	}
	waitUntil(t, 3*time.Second, func() bool {
		return e.Playfield().Rows[3].Cells[colOffset+3].Occupied
	}, "spawn wall to apply")

	e.HardDrop()
	waitUntil(t, 5*time.Second, func() bool { return e.Mode() == ModeGameOver }, "player to top out")
}

// With one player out the team plays on; with both out the other team wins, all its members.
func TestTeamsEliminationTeamPlaysOnThenTeamWin(t *testing.T) {
	js, gameID, engines := setupTeamsGame(t)
	p0, p1, p2, p3 := engines[0], engines[1], engines[2], engines[3]
	ctx := context.Background()

	// The lossy Updates channel must be drained all along.
	var mu sync.Mutex
	wonByID := map[string]bool{}
	for _, e := range []*Engine{p0, p1} {
		e := e
		go func() {
			for {
				select {
				case u := <-e.Updates:
					if u.Kind == UpdateGameOver {
						mu.Lock()
						wonByID[e.PlayerID()] = u.Won
						mu.Unlock()
					}
				case <-time.After(30 * time.Second):
					return
				}
			}
		}()
	}

	// p2: columns 0-9.
	topOutTeamPlayer(t, js, gameID, p2, 2, 0)

	waitUntil(t, 3*time.Second, func() bool { return p0.IsEliminated("p2") }, "p0 to record p2's elimination")
	meta, _, err := natspkg.FetchGameMeta(ctx, js, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Status != config.GameStatusInProgress {
		t.Fatalf("game status after first elimination = %s, want in_progress (team plays on)", meta.Status)
	}
	if p3.Mode() != ModePlayer {
		t.Fatal("p3 stopped playing after their teammate topped out")
	}
	if p0.Mode() != ModePlayer || p1.Mode() != ModePlayer {
		t.Fatal("team 0 stopped playing after an opposing elimination")
	}
	// p2's piece is vacated, seen from p3.
	waitUntil(t, 3*time.Second, func() bool {
		return p3.Playfield().ActivePieceForPlayer(2) == nil
	}, "p2's piece to be vacated from the team board")

	// p3: columns 10-19.
	topOutTeamPlayer(t, js, gameID, p3, 3, 10)

	waitUntil(t, 5*time.Second, func() bool {
		return p0.Mode() == ModeGameOver && p1.Mode() == ModeGameOver
	}, "team 0 to receive the win")
	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return wonByID["p0"] && wonByID["p1"]
	}, "team 0's engines to emit Won=true")

	waitUntil(t, 5*time.Second, func() bool {
		m, _, err := natspkg.FetchGameMeta(ctx, js, gameID)
		return err == nil && (m.Status == config.GameStatusFinished || m.Status == config.GameStatusArchived)
	}, "game meta to transition to finished")
}
