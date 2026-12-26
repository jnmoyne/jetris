package nativeui

import (
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget/material"

	"jetris/internal/engine"
	"jetris/internal/game"
)

// The LAB switch: how a player's moves play the round trip through the stream.
//
//   - Pessimistic sync (labSync): a batch's commit ack is awaited before the
//     next goes out, and the board shows only what the consumer delivered.
//   - Optimistic async (labAsync, the default): engine.PublishOptimistic with
//     one batch in flight, and the piece is drawn at once where it is being
//     steered (optimisticBoard).
//
// In a solo game the engine is the only writer and plays on its local board:
// there sync lets one batch out at a time, async every batch as it is made
// (engine/solo.go).

// The switch's settings (labEnum's values) and async's pipeline depth.
const (
	labSync     = "sync"
	labAsync    = "async"
	labInflight = 1
)

func (a *App) labAsync() bool { return a.labEnum.Value != labSync }

// publishModeOf is the engine mode behind a setting.
func publishModeOf(async bool) engine.PublishMode {
	if async {
		return engine.PublishOptimistic
	}
	return engine.PublishSync
}

var (
	glyphSad = []string{
		"..XXXX..",
		".X....X.",
		"X.X..X.X",
		"X......X",
		"X..XX..X",
		"X.X..X.X",
		".X....X.",
		"..XXXX..",
	}
	glyphHappy = []string{
		"..XXXX..",
		".X....X.",
		"X.X..X.X",
		"X......X",
		"X.X..X.X",
		"X..XX..X",
		".X....X.",
		"..XXXX..",
	}
)

// labToggles is the switch in the HUD: two radio rows, each with a face.
func (a *App) labToggles(gtx C) D {
	row := func(value, label string, face []string, col colorN) layout.Widget {
		return func(gtx C) D {
			rb := material.RadioButton(a.th, &a.labEnum, value, label)
			rb.Color = colFg
			rb.IconColor = colAccent
			rb.TextSize = unit.Sp(12)
			rb.Size = unit.Dp(18)
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(rb.Layout),
				layout.Rigid(hSpacer(6)),
				layout.Rigid(glyphWidget(face, unit.Dp(16), col)),
			)
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.header("MOVE PUBLISHING")),
		layout.Rigid(row(labSync, "Pessimistic sync", glyphSad, colErr)),
		layout.Rigid(row(labAsync, "Optimistic async", glyphHappy, colGo)),
	)
}

// optimisticBoard moves the player's piece in snap, whose rows are the frame's
// own clone, to where they are steering it, and returns the outline of the
// drawn piece (steered, white) and, when elsewhere, of the piece the acks have
// (acked, grey). A hard drop on its way shows the piece already locked where it
// will land, and a lost step ahead of it reverts that. No outlines when there
// is no piece to steer.
func optimisticBoard(eng *engine.Engine, snap engine.BoardSnapshot, localIdx int) (out engine.BoardSnapshot, steered, acked map[[2]int]bool) {
	drawn, ok := eng.IntentPiece()
	if !ok {
		return snap, nil, nil
	}
	ackedPiece, ok := eng.AckedPiece()
	if !ok {
		return snap, nil, nil
	}
	pf := &game.Playfield{Width: snap.Width, Height: snap.Height, Rows: snap.Rows}
	if dest, ok := eng.PendingDrop(); ok {
		drawn = dest
		pf.ClearActiveCellsForPlayer(localIdx)
		for rc := range pieceOutline(dest, snap) {
			pf.Rows[rc[0]].Cells[rc[1]] = game.Cell{Occupied: true, PieceType: dest.Type, PlayerIdx: localIdx}
		}
	} else {
		pf.SetActivePieceForPlayer(drawn, localIdx)
		if ackedPiece == drawn {
			return snap, pieceOutline(drawn, snap), nil
		}
	}
	return snap, pieceOutline(drawn, snap), pieceOutline(ackedPiece, snap)
}

// pieceOutline is p's cells within the board.
func pieceOutline(p game.Piece, snap engine.BoardSnapshot) map[[2]int]bool {
	outline := make(map[[2]int]bool, 4)
	for _, rc := range p.Cells() {
		if rc[0] >= 0 && rc[0] < snap.Height && rc[1] >= 0 && rc[1] < snap.Width {
			outline[rc] = true
		}
	}
	return outline
}
