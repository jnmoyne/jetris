package render

import (
	"image/color"
	"testing"

	"jetris/internal/game"
)

func TestCellStyle(t *testing.T) {
	iFill, zFill := blend(pieceColor(game.PieceI), boardBg, 0.9), blend(pieceColor(game.PieceZ), boardBg, 0.7)
	garbage := blend(blend(PlayerColorRGBA(3), garbageGrey, 0.5), boardBg, 0.6)
	active := game.Cell{Active: true, PieceType: game.PieceI, PlayerIdx: 1}
	locked := game.Cell{Occupied: true, PieceType: game.PieceZ, PlayerIdx: 1}
	dead := game.Cell{Adversarial: true, Occupied: true, PlayerIdx: 3}
	for _, tc := range []struct {
		name        string
		cell        game.Cell
		localIdx    int
		showOutline bool
		want        CellAppearance
	}{
		{"empty", game.Cell{}, 0, true, CellAppearance{boardBg, gridLine, 1, false}},
		{"active-own", active, 1, true, CellAppearance{iFill, ownOutline, 2, true}},
		{"active-other", active, 0, true, CellAppearance{iFill, gridLine, 1, true}},
		{"active-spectator", active, -1, true, CellAppearance{iFill, PlayerColorRGBA(1), 2, true}},
		{"occupied-outline", locked, 0, true, CellAppearance{zFill, PlayerColorRGBA(1), 2, true}},
		{"occupied-no-outline", locked, 0, false, CellAppearance{zFill, gridLine, 1, true}},
		{"adversarial", dead, 0, true, CellAppearance{garbage, blend(PlayerColorRGBA(3), boardBg, 0.5), 2, true}},
		{"adversarial-no-outline", dead, 0, false, CellAppearance{garbage, gridLine, 1, true}},
	} {
		if got := CellStyle(tc.cell, tc.localIdx, tc.showOutline); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestGhostStyle(t *testing.T) {
	for pt := game.PieceI; pt <= game.PieceL; pt++ {
		c := pieceColor(pt)
		want := CellAppearance{blend(c, boardBg, ghostFillAlpha), blend(c, boardBg, ghostOutlineAlpha), 2, false}
		if got := GhostStyle(pt); got != want {
			t.Errorf("%v: %+v, want %+v", pt, got, want)
		}
	}
}

// The index of a cell comes off the wire: anything must do.
func TestPlayerColorCycles(t *testing.T) {
	for idx, want := range map[int]color.NRGBA{
		0: rgb(0x00ffff), 9: rgb(0xffaa44), 10: rgb(0x00ffff), 23: rgb(0xff8800), -1: rgb(0xffaa44), -10: rgb(0x00ffff),
	} {
		if got := PlayerColorRGBA(idx); got != want {
			t.Errorf("PlayerColorRGBA(%d) = %v, want %v", idx, got, want)
		}
	}
}
