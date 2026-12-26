package nativeui

// Opt-in (needs a GPU): the split-pieces box in the create wizard, and a split
// 2v2, whose legend shows every seat's ration.

import (
	"image"
	"testing"
	"time"

	"jetris/internal/config"
	"jetris/internal/engine"
	"jetris/internal/lobby"
)

func TestSplitPiecesSnapshots(t *testing.T) {
	dir := snapshotDir(t)
	size := image.Pt(1280, 820)
	w := snapshotWindow(t, size)

	// The rules step for a 2v2 on custom rules.
	t.Run("wizard", func(t *testing.T) {
		a := newTestApp()
		a.lobby = lobby.New(nil, nil, "tester", "tester")
		a.screen = screenLobby
		a.createWizStep = wizStepRules
		a.rulesEnum.Value = "custom"
		a.boardsEnum.Value = "multiple"
		a.countEd.SetText("2")
		a.splitPiecesCb.Value = true
		snapshotPNGSized(t, w, dir, "wizard_split_pieces", size, func(gtx C) { a.layout(gtx) })
	})

	t.Run("game", func(t *testing.T) {
		js := gameServer(t)
		const gameID = "split-shots"
		publishGame(t, js, gameID, config.GameMeta{Mode: config.ModeTeams, PlayerCount: 4, TeamSize: 2,
			ExtraColumns: config.DefaultExtraColumns, NextCount: 3, SplitPieces: true, Seed: 42})
		e := engine.New(js, gameID, "alice", "", config.ModeTeams, engine.ModePlayer, 0, 0, 0)
		startEngine(t, e)
		a := newTestApp()
		enterGame(a, e, []lobby.PlayerSummary{
			{PlayerID: "alice", Name: "alice", Team: 0, TeamSlot: 0, Ready: true},
			{PlayerID: "bob", Name: "bob", Team: 0, TeamSlot: 1, Ready: true},
			{PlayerID: "carol", Name: "carol", Team: 1, TeamSlot: 0, Ready: true},
			{PlayerID: "dave", Name: "dave", Team: 1, TeamSlot: 1, Ready: true},
		}...)
		time.Sleep(300 * time.Millisecond) // the first piece spawns and the preview fills
		snapshotPNGSized(t, w, dir, "game_split_pieces", size, func(gtx C) { a.layout(gtx) })
	})
}
