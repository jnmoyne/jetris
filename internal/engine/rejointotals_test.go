package engine

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/game"
)

// The others fold the delta between a sender's totals, and drop lower ones as stale: a player who
// rejoins must take up their totals from the history. Seed 5: a horizontal I first, so one hard
// drop is the next clear.
func TestRejoinRestoresOwnTotals(t *testing.T) {
	gameID := "rejoin-own-totals-game"
	ctx := context.Background()
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeCooperative, PlayerCount: 2, Seed: 5})

	// p0 cleared a line for 200, p1 two for 320.
	publishLineClear(t, js, gameID, GameEvent{PlayerID: "p0", LinesCleared: 1, ClearedRows: []int{27}, Score: 200, TotalScore: 200, TotalLines: 1})
	publishLineClear(t, js, gameID, GameEvent{PlayerID: "p1", PlayerIdx: 1, LinesCleared: 2, ClearedRows: []int{27, 26}, Score: 320, TotalScore: 320, TotalLines: 2})

	b := start(t, New(js, gameID, "p1", "", config.ModeCooperative, ModePlayer, 1, 0, 0))
	a := start(t, New(js, gameID, "p0", "", config.ModeCooperative, ModePlayer, 0, 0, 0))

	waitUntil(t, 3*time.Second, func() bool { return a.Score() == 520 && b.Score() == 520 }, "the crew total on both engines")
	if got := a.OwnLines(); got != 1 {
		t.Fatalf("rejoined player's own lines = %d, want 1", got)
	}
	if got, want := a.Level(), game.Level(3); got != want {
		t.Fatalf("rejoined player's level = %d, want %d (3 crew lines)", got, want)
	}

	// The I's hard drop completes the prepared row.
	waitUntil(t, 3*time.Second, func() bool { return a.Playfield().ActivePieceForPlayer(0) != nil }, "p0's first piece")
	pf := a.Playfield()
	bottom := pf.Height - 1
	cells := make([]game.Cell, pf.Width)
	gap := map[int]bool{3: true, 4: true, 5: true, 6: true}
	for c := range cells {
		if !gap[c] {
			cells[c] = game.Cell{Occupied: true, PieceType: game.PieceL, PlayerIdx: 1}
		}
	}
	publishCoopRowCells(t, js, gameID, bottom, cells)
	waitUntil(t, 3*time.Second, func() bool {
		n := 0
		for _, c := range a.Playfield().Rows[bottom].Cells {
			if c.Occupied {
				n++
			}
		}
		return n == pf.Width-len(gap)
	}, "the prepared bottom row to apply")
	a.HardDrop()
	waitUntil(t, 3*time.Second, func() bool { return a.OwnLines() == 2 }, "p0's clear to register")

	// The event carries p0's totals, history included, so b folds it as news.
	stream, err := js.Stream(ctx, config.GameStream(gameID))
	if err != nil {
		t.Fatal(err)
	}
	last, err := stream.GetLastMsgForSubject(ctx, config.EventKindSubject(gameID, string(EventLineClear), "p0"))
	if err != nil {
		t.Fatal(err)
	}
	var ev GameEvent
	if err := json.Unmarshal(last.Data, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.LinesCleared != 1 || ev.TotalLines != 2 || ev.TotalScore != 200+ev.Score {
		t.Fatalf("rejoined player's clear announced lines %d total %d, score %d total %d; want a single, 2 lines in all, and 200 + the single", ev.LinesCleared, ev.TotalLines, ev.Score, ev.TotalScore)
	}
	waitUntil(t, 3*time.Second, func() bool { return b.Score() == 520+ev.Score }, "the teammate to fold the rejoined player's clear")
	if got := a.Score(); got != 520+ev.Score {
		t.Fatalf("rejoined player's shared score = %d, want %d", got, 520+ev.Score)
	}
}

// On a team board the share goes back onto the team's scoreboard too.
func TestRejoinRestoresOwnTotalsTeams(t *testing.T) {
	gameID := "rejoin-own-totals-teams-game"
	js := newGame(t, gameID, config.GameMeta{Mode: config.ModeTeams, PlayerCount: 4, TeamSize: 2, Seed: 42})
	publishLineClear(t, js, gameID, GameEvent{PlayerID: "p0", Team: 0, LinesCleared: 1, Score: 200, TotalScore: 200, TotalLines: 1})
	publishLineClear(t, js, gameID, GameEvent{PlayerID: "p2", PlayerIdx: 2, Team: 1, LinesCleared: 2, Score: 300, TotalScore: 300, TotalLines: 2})

	a := start(t, New(js, gameID, "p0", "", config.ModeTeams, ModePlayer, 0, 0, 0))

	waitUntil(t, 3*time.Second, func() bool {
		ts := a.TeamScores()
		return a.Score() == 200 && ts[0] == 200 && ts[1] == 300
	}, "the rejoined player's team share and the other team's history")
	if got := a.OwnLines(); got != 1 {
		t.Fatalf("rejoined player's own lines = %d, want 1", got)
	}
}
