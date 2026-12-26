package engine

import (
	"testing"
	"time"

	"jetris/internal/config"
)

// A shared board is the standard height for its first seat and ExtraRows taller for
// every other, growing downwards; a competitive one ignores the setting, and a meta
// without the field keeps the standard board.
func TestSharedBoardHeightFromMeta(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       config.GameMode
		players    int
		teamSize   int
		extraRows  int
		wantHeight int
	}{
		{"coop 3 at 5 extra rows", config.ModeCooperative, 3, 0, 5, 34},
		{"coop 2 with no setting", config.ModeCooperative, 2, 0, 0, config.TotalRows},
		{"teams 2v2 at the maximum 10", config.ModeTeams, 4, 2, 10, 34},
		{"competitive ignores the setting", config.ModeCompetitive, 2, 0, 10, config.TotalRows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gameID := "board-height-test-game"
			meta := config.GameMeta{
				Mode: tc.mode, PlayerCount: tc.players, TeamSize: tc.teamSize,
				ExtraColumns: 4, ExtraRows: tc.extraRows, Seed: 5,
			}
			js := newGame(t, gameID, meta)

			e := start(t, New(js, gameID, "p0", "", tc.mode, ModePlayer, 0, 0, 0))

			if got := e.Playfield().Height; got != tc.wantHeight {
				t.Errorf("board height = %d, want %d", got, tc.wantHeight)
			}
			if got := e.VisibleRowStart(); got != config.VisibleRowStart {
				t.Errorf("visible rows start at %d, want the headroom's %d", got, config.VisibleRowStart)
			}
			if got, want := e.ExtraRows(), meta.ExtraRows; tc.mode != config.ModeCompetitive && got != want {
				t.Errorf("ExtraRows() = %d, want %d", got, want)
			}

			waitUntil(t, 5*time.Second, func() bool {
				return e.Playfield().ActivePieceForPlayer(e.PlayerIdx()) != nil
			}, "the first piece to spawn")
			p := e.Playfield().ActivePieceForPlayer(e.PlayerIdx())
			for _, c := range p.Cells() {
				if c[0] < 0 || c[0] >= config.HeadroomRows+1 {
					t.Errorf("spawn cell at row %d is outside the headroom of a %d-row board", c[0], tc.wantHeight)
				}
			}
			if len(e.Playfield().Rows) != tc.wantHeight {
				t.Fatalf("board has %d rows, want %d", len(e.Playfield().Rows), tc.wantHeight)
			}
		})
	}
}
