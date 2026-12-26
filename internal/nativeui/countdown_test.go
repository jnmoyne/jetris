package nativeui

import (
	"testing"

	"jetris/internal/config"
	"jetris/internal/engine"
)

// The overlay shows only before the start: at the end the status has moved on
// with the countdown still at 0 (a stale GO!).
func TestCountdownVisible(t *testing.T) {
	v := func(status string, countdown int, gameOver bool) gameView {
		return gameView{status: status, countdown: countdown, gameOver: gameOver}
	}
	cases := []struct {
		name string
		view gameView
		mode engine.Mode
		want bool
	}{
		{"player pre-start", v(string(config.GameStatusStarting), 3, false), engine.ModePlayer, true},
		{"spectator pre-start", v(string(config.GameStatusStarting), 0, false), engine.ModeSpectator, true},
		{"no countdown yet", v(string(config.GameStatusStarting), -1, false), engine.ModeSpectator, false},
		{"in progress", v(string(config.GameStatusInProgress), 0, false), engine.ModeSpectator, false},
		{"finished (stale GO!)", v(string(config.GameStatusFinished), 0, false), engine.ModeSpectator, false},
		{"archived", v(string(config.GameStatusArchived), 0, false), engine.ModeSpectator, false},
		{"local game over", v(string(config.GameStatusStarting), 0, true), engine.ModePlayer, false},
		{"finished local player", v(string(config.GameStatusStarting), 0, false), engine.ModeGameOver, false},
	}
	for _, tc := range cases {
		if got := countdownVisible(tc.view, tc.mode); got != tc.want {
			t.Errorf("%s: countdownVisible = %v, want %v", tc.name, got, tc.want)
		}
	}
}
