package nativeui

// Opt-in (needs a GPU): a spectator's team boards, each with its score and
// members, on one line where the board has the width and wrapped where it has
// not.

import (
	"image"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
)

func TestSpectatorTeamsSnapshots(t *testing.T) {
	dir := snapshotDir(t)
	js := gameServer(t)
	const gameID = "team-rosters"
	publishGame(t, js, gameID, config.GameMeta{Mode: config.ModeTeams, PlayerCount: 8, TeamSize: 4,
		ExtraColumns: config.MinExtraColumns, NextCount: 3, Seed: 42})
	roster := make([]lobby.PlayerSummary, 0, 8)
	for i, name := range []string{"golang-mk1-9d5c-hard", "golang-mk2-66b0-hard", "golang-mk1-4bbb-hard", "golang-mk2-8f1c-hard",
		"golang-mk1-0a2e-hard", "golang-mk2-3189-hard", "golang-mk1-77d1-hard", "golang-mk2-c40e-hard"} {
		roster = append(roster, lobby.PlayerSummary{PlayerID: name, Name: name, Seat: i, Team: i % 2, TeamSlot: i / 2, Agent: true, Ready: true})
	}
	for _, size := range []image.Point{{1600, 900}, {900, 700}} {
		w := snapshotWindow(t, size)
		e := engine.New(js, gameID, "watcher", "", config.ModeTeams, engine.ModeSpectator, 0, 0, 0)
		startEngine(t, e)
		e.SetRoster(engineSeats(roster))
		a := newTestApp()
		enterGame(a, e, roster...)
		time.Sleep(300 * time.Millisecond)
		name := "spectator_teams_wide"
		if size.X < 1200 {
			name = "spectator_teams_narrow"
		}
		snapshotPNGSized(t, w, dir, name, size, func(gtx C) { a.layout(gtx) })
	}
}
