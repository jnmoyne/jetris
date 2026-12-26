package engine

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/game"
)

// A spawn covered only by another player's falling piece is deferred, not a top-out; by locked cells
// it is one.

// setupPartialTeamsGame starts a 2v2 teams game with engines for p1 (team 0, slot 1) and p2 (team 1)
// only: the tests write p0's cells, a falling piece with no gravity race.
func setupPartialTeamsGame(t *testing.T) (js jetstream.JetStream, gameID string, p1, p2 *Engine) {
	t.Helper()
	gameID = "teams-spawn-test-game"
	js = newGame(t, gameID, config.GameMeta{Mode: config.ModeTeams, PlayerCount: 4, TeamSize: 2, Seed: 42})

	p1 = start(t, New(js, gameID, "p1", "", config.ModeTeams, ModePlayer, 1, 0, 1))
	p2 = start(t, New(js, gameID, "p2", "", config.ModeTeams, ModePlayer, 2, 1, 0))

	waitUntil(t, 5*time.Second, func() bool {
		return p1.Playfield().ActivePieceForPlayer(1) != nil &&
			p2.Playfield().ActivePieceForPlayer(2) != nil
	}, "p1 and p2 first pieces to spawn")
	return js, gameID, p1, p2
}

// publishTeamAreaCells writes the same cell over an area of a team's board, empty ones included.
func publishTeamAreaCells(t *testing.T, js jetstream.JetStream, gameID string, team int, rows []int, colFrom, colTo int, cell game.Cell) {
	t.Helper()
	ctx := context.Background()
	data, err := cell.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		for col := colFrom; col < colTo; col++ {
			if _, err := js.Publish(ctx, config.TeamCellSubject(gameID, team, row, col), data); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// blockP1Spawn covers p1's spawn rows with blocker cells and hard-drops p1's piece.
func blockP1Spawn(t *testing.T, js jetstream.JetStream, gameID string, p1 *Engine, blocker game.Cell) {
	t.Helper()
	waitUntil(t, 5*time.Second, func() bool {
		p := p1.Playfield().ActivePieceForPlayer(1)
		if p == nil {
			return false
		}
		if lowestCellRow(p) >= 8 {
			return true
		}
		p1.MoveDown()
		return false
	}, "p1's piece to descend below the spawn area")

	// The spawn rows, across p1's section (columns 10-19).
	publishTeamAreaCells(t, js, gameID, 0, []int{2, 3}, 10, 20, blocker)
	waitUntil(t, 3*time.Second, func() bool {
		c := p1.Playfield().Rows[3].Cells[13]
		return c == blocker
	}, "the spawn blocker to apply on p1's replica")

	p1.HardDrop()
}

// The player stays in, with the same piece index, and spawns when the blocker has gone.
func TestTeamsSpawnBlockedByTeammatePieceDefersNotEliminates(t *testing.T) {
	js, gameID, p1, p2 := setupPartialTeamsGame(t)

	fakeActive := game.Cell{
		Active: true, PieceType: game.PieceT, Orientation: 0,
		AnchorRow: 2, AnchorCol: 13, PlayerIdx: 0,
	}
	blockP1Spawn(t, js, gameID, p1, fakeActive)

	// For about 2.5 gravity ticks: no piece, and no elimination anywhere.
	waitUntil(t, 3*time.Second, func() bool { return p1.PieceIdx() == 1 }, "p1's first lock-in")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := p1.Mode(); got != ModePlayer {
			t.Fatalf("p1 mode = %v while spawn blocked by an active piece; want ModePlayer (spurious top-out)", got)
		}
		if p1.Playfield().ActivePieceForPlayer(1) != nil {
			t.Fatal("p1 has an active piece while the spawn area is covered by a teammate's piece")
		}
		if p2.IsEliminated("p1") {
			t.Fatal("p2 recorded p1 as eliminated during a deferred spawn")
		}
		time.Sleep(100 * time.Millisecond)
	}

	publishTeamAreaCells(t, js, gameID, 0, []int{2, 3}, 10, 20, game.Cell{})
	waitUntil(t, 3*time.Second, func() bool {
		return p1.Playfield().ActivePieceForPlayer(1) != nil
	}, "the deferred spawn to complete after the blocker cleared")

	active := 0
	for _, row := range p1.Playfield().Rows {
		for _, c := range row.Cells {
			if c.Active && c.PlayerIdx == 1 {
				active++
			}
		}
	}
	if active != 4 {
		t.Fatalf("p1 has %d active cells after the deferred spawn, want exactly 4 (double spawn?)", active)
	}
	if got := p1.PieceIdx(); got != 1 {
		t.Fatalf("p1 pieceIdx = %d after the deferred spawn, want 1 (deferral must not consume pieces)", got)
	}
	if p1.Mode() != ModePlayer {
		t.Fatal("p1 is not playing after the deferred spawn completed")
	}
}

func TestTeamsSpawnPendingThenLockedCellsTopsOut(t *testing.T) {
	js, gameID, p1, p2 := setupPartialTeamsGame(t)

	fakeActive := game.Cell{
		Active: true, PieceType: game.PieceT, Orientation: 0,
		AnchorRow: 2, AnchorCol: 13, PlayerIdx: 0,
	}
	blockP1Spawn(t, js, gameID, p1, fakeActive)
	waitUntil(t, 3*time.Second, func() bool { return p1.PieceIdx() == 1 }, "p1's first lock-in")

	// The blocker locks where it is.
	time.Sleep(500 * time.Millisecond)
	if got := p1.Mode(); got != ModePlayer {
		t.Fatalf("p1 mode = %v before the blocker locked; want ModePlayer", got)
	}
	locked := game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 0}
	publishTeamAreaCells(t, js, gameID, 0, []int{2, 3}, 10, 20, locked)

	waitUntil(t, 5*time.Second, func() bool { return p1.Mode() == ModeGameOver }, "p1 to top out on locked spawn cells")
	waitUntil(t, 3*time.Second, func() bool { return p2.IsEliminated("p1") }, "p2 to record p1's elimination")
}
