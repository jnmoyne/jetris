package engine

import (
	"testing"

	"jetris/internal/config"
)

func startHeadroomEngine(t *testing.T, gameID string, show bool) *Engine {
	t.Helper()
	js := newGame(t, gameID, config.GameMeta{
		Mode: config.ModeCooperative, PlayerCount: 1, NextCount: 1,
		ShowHeadroom: show, Seed: 5,
	})
	e := start(t, New(js, gameID, "p1", "", config.ModeCooperative, ModePlayer, 0, 0, 0))
	return e
}

// The setting is read off the meta, and the visible rows start where they did.
func TestShowHeadroomReachesEngine(t *testing.T) {
	e := startHeadroomEngine(t, "headroom-shown", true)
	if !e.ShowHeadroom() {
		t.Error("the engine does not show the headroom its meta asks for")
	}
	if e.VisibleRowStart() != config.VisibleRowStart {
		t.Errorf("visible rows start at %d with the headroom shown, want %d", e.VisibleRowStart(), config.VisibleRowStart)
	}
	plain := startHeadroomEngine(t, "headroom-hidden", false)
	if plain.ShowHeadroom() {
		t.Error("a meta without the field shows the headroom")
	}
}

func TestOfflineShowHeadroom(t *testing.T) {
	shown := Offline(OfflineGame{Mode: config.ModeCooperative, Seed: 42, Rules: config.GameRules{NextCount: 1, Ghost: true, ShowHeadroom: true}})
	if !shown.ShowHeadroom() {
		t.Error("the offline engine ignores the hidden-rows rule")
	}
	if Offline(OfflineGame{Mode: config.ModeCooperative, Seed: 42, Rules: config.GameRules{NextCount: 1, Ghost: true}}).ShowHeadroom() {
		t.Error("the offline engine shows the headroom without the rule")
	}
}
