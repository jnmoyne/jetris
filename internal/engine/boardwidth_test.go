package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
)

// A shared board is the standard width for its first seat and ExtraColumns wider for
// every other, the spawn points that far apart; a meta without the field keeps a full
// 10-column section per seat.
func TestSharedBoardWidthFromMeta(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          config.GameMode
		players       int
		teamSize      int
		extraCols     int
		wantWidth     int
		wantSpawnCols []int // one per seat, the piece's Col at spawn
	}{
		{"coop 2 at the default 4", config.ModeCooperative, 2, 0, 4, 14, []int{3, 7}},
		{"coop 3 at the default 4", config.ModeCooperative, 3, 0, 4, 18, []int{3, 7, 11}},
		{"coop 2 at the maximum 10", config.ModeCooperative, 2, 0, 10, 20, []int{3, 13}},
		{"coop 2 with no setting", config.ModeCooperative, 2, 0, 0, 20, []int{3, 13}},
		{"teams 2v2 at the default 4", config.ModeTeams, 4, 2, 4, 14, []int{3, 7}},
		{"teams 3v3 at the default 4", config.ModeTeams, 6, 3, 4, 18, []int{3, 7, 11}},
		{"teams 2v2 with no setting", config.ModeTeams, 4, 2, 0, 20, []int{3, 13}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gameID := "board-width-test-game"
			js := newGame(t, gameID, config.GameMeta{
				Mode: tc.mode, PlayerCount: tc.players, TeamSize: tc.teamSize,
				ExtraColumns: tc.extraCols, Seed: 5,
			})

			// One engine per seat of ONE board.
			engines := make([]*Engine, len(tc.wantSpawnCols))
			for i := range engines {
				idx, team, slot := i, 0, 0
				if tc.mode == config.ModeTeams {
					slot = i
				}
				e := start(t, New(js, gameID, "p"+string(rune('0'+i)), "", tc.mode, ModePlayer, idx, team, slot))
				engines[i] = e
			}

			for i, e := range engines {
				if got := e.Playfield().Width; got != tc.wantWidth {
					t.Errorf("seat %d board width = %d, want %d", i, got, tc.wantWidth)
				}
			}

			for i, e := range engines {
				e := e
				i := i
				waitUntil(t, 5*time.Second, func() bool {
					return e.Playfield().ActivePieceForPlayer(e.PlayerIdx()) != nil
				}, "seat's first piece to spawn")
				p := e.Playfield().ActivePieceForPlayer(e.PlayerIdx())
				if p.Col != tc.wantSpawnCols[i] {
					t.Errorf("seat %d spawned at col %d, want %d", i, p.Col, tc.wantSpawnCols[i])
				}
				for _, c := range p.Cells() {
					if c[1] < 0 || c[1] >= tc.wantWidth {
						t.Errorf("seat %d spawn cell at col %d is off a %d-wide board", i, c[1], tc.wantWidth)
					}
				}
			}
		})
	}
}
