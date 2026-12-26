package nativeui

import (
	"testing"

	"jetris/internal/config"
	"jetris/internal/engine"
)

// Cleared rows strobe on a player's board in every mode, never for a spectator.
func TestRowsClearedStrobesForPlayersInEveryMode(t *testing.T) {
	cases := []struct {
		name  string
		gmode config.GameMode
		mode  engine.Mode
		want  bool
	}{
		{"cooperative player", config.ModeCooperative, engine.ModePlayer, true},
		{"competitive player", config.ModeCompetitive, engine.ModePlayer, true},
		{"teams player", config.ModeTeams, engine.ModePlayer, true},
		{"cooperative spectator", config.ModeCooperative, engine.ModeSpectator, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp()
			a.mu.Lock()
			a.resetBoardFX()
			a.mu.Unlock()
			e := engine.New(nil, "g1", "alice", "", tc.gmode, tc.mode, 0, 0, 0)
			pumpOne(t, a, e, engine.EngineUpdate{Kind: engine.UpdateRowsCleared, ChangedRows: []int{22, 23}})

			a.mu.Lock()
			_, got22 := a.rowStrobes[22]
			_, got23 := a.rowStrobes[23]
			a.mu.Unlock()
			if got := got22 && got23; got != tc.want {
				t.Fatalf("rows 22/23 strobing = %v/%v, want both %v", got22, got23, tc.want)
			}
		})
	}
}
