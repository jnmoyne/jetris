package nativeui

// Opt-in visual verification of a spectator's team boards: every board
// carries its team's name and score and, under them, the team's members —
// each in their piece colour with their own points, a member who is out
// muted — on one line where the board has the width, wrapped where it has
// not. Skipped unless FW_SNAPSHOT_DIR is set (needs a GPU):
//
//	FW_SNAPSHOT_DIR=/tmp go test ./internal/nativeui/ -run TestSpectatorTeamsSnapshots

import (
	"context"
	"encoding/json"
	"image"
	"os"
	"testing"
	"time"

	"gioui.org/gpu/headless"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
	natspkg "jetris/internal/nats"
	"jetris/internal/testutil"
)

func TestSpectatorTeamsSnapshots(t *testing.T) {
	dir := os.Getenv("FW_SNAPSHOT_DIR")
	if dir == "" {
		t.Skip("set FW_SNAPSHOT_DIR to render the spectator's team boards")
	}
	url, _ := testutil.StartServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const gameID = "team-rosters"
	if err := natspkg.EnsureGameStream(ctx, js, gameID); err != nil {
		t.Fatal(err)
	}
	meta := config.GameMeta{
		GameID: gameID, Mode: config.ModeTeams, PlayerCount: 8, TeamSize: 4,
		ExtraColumns: config.MinExtraColumns, NextCount: 3, Seed: 42,
		Status: config.GameStatusInProgress, CreatorID: "host", CreatedAt: time.Now(), StartedAt: time.Now(),
	}
	data, _ := json.Marshal(meta)
	if err := natspkg.PublishMeta(ctx, js, gameID, data, 0); err != nil {
		t.Fatal(err)
	}
	roster := make([]lobby.PlayerSummary, 0, 8)
	for i, name := range []string{"golang-mk1-9d5c-hard", "golang-mk2-66b0-hard", "golang-mk1-4bbb-hard", "golang-mk2-8f1c-hard",
		"golang-mk1-0a2e-hard", "golang-mk2-3189-hard", "golang-mk1-77d1-hard", "golang-mk2-c40e-hard"} {
		roster = append(roster, lobby.PlayerSummary{PlayerID: name, Name: name, Seat: i, Team: i % 2, TeamSlot: i / 2, Agent: true, Ready: true})
	}
	for _, size := range []image.Point{{1600, 900}, {900, 700}} {
		w, err := headless.NewWindow(size.X, size.Y)
		if err != nil {
			t.Fatalf("headless window: %v", err)
		}
		a := newTestApp()
		e := engine.New(js, gameID, "watcher", "", config.ModeTeams, engine.ModeSpectator, 0, 0, 0)
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		e.SetRoster(engineSeats(roster))
		a.eng, a.gamePlayers, a.readyPlayers = e, roster, roster
		a.screen = screenGame
		a.gameStatus = string(config.GameStatusInProgress)
		time.Sleep(300 * time.Millisecond)
		name := "spectator_teams_wide"
		if size.X < 1200 {
			name = "spectator_teams_narrow"
		}
		snapshotPNGSized(t, w, dir, name, size, func(gtx C) { a.layout(gtx) })
		e.Stop()
		w.Release()
	}
}
