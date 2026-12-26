// Package render decides what a cell looks like, on every board.
package render

import (
	"image/color"

	"jetris/internal/game"
)

func rgb(v uint32) color.NRGBA {
	return color.NRGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xff}
}

var (
	boardBg     = rgb(0x111111)
	gridLine    = rgb(0x1a1a1a)
	ownOutline  = rgb(0xffffff)
	garbageGrey = rgb(0x808080)
)

// The ghost is dimmer than any real cell (active 0.9, locked 0.7).
const (
	ghostFillAlpha    = 0.24
	ghostOutlineAlpha = 0.56
)

var playerColors = [...]color.NRGBA{
	rgb(0x00ffff), // cyan
	rgb(0xff00ff), // magenta
	rgb(0xffff00), // yellow
	rgb(0xff8800), // orange
	rgb(0x00ff00), // green
	rgb(0xff4444), // red
	rgb(0x8888ff), // light blue
	rgb(0xff88ff), // pink
	rgb(0x88ffff), // light cyan
	rgb(0xffaa44), // amber
}

// pieceColors are the four of the nats.io mark (its green, blue, teal and
// navy) and three in the same tone. The mirror pairs (S/Z, J/L) are far apart.
var pieceColors = [...]color.NRGBA{
	game.PieceI: rgb(0x8dc63f), // green
	game.PieceO: rgb(0x27aae1), // blue
	game.PieceT: rgb(0xf0b429), // amber
	game.PieceS: rgb(0x9b6fd8), // violet
	game.PieceZ: rgb(0x34a574), // teal
	game.PieceJ: rgb(0xea5a47), // coral
	game.PieceL: rgb(0x375c93), // navy
}

// PlayerColorRGBA returns a player's color; they cycle, for any idx.
func PlayerColorRGBA(idx int) color.NRGBA {
	const n = len(playerColors)
	return playerColors[(idx%n+n)%n]
}

// pieceColor is the background for a type this build does not know.
func pieceColor(pt game.PieceType) color.NRGBA {
	if pt < 0 || int(pt) >= len(pieceColors) {
		return boardBg
	}
	return pieceColors[pt]
}

// blend puts fg over bg at the given opacity.
func blend(fg, bg color.NRGBA, alpha float64) color.NRGBA {
	mix := func(f, b uint8) uint8 { return uint8(float64(f)*alpha + float64(b)*(1-alpha) + 0.5) }
	return color.NRGBA{R: mix(fg.R, bg.R), G: mix(fg.G, bg.G), B: mix(fg.B, bg.B), A: 0xff}
}

// CellAppearance is how a square is drawn: a fill, and inside it a border
// OutlineW px wide. Panels splits the fill into the four tints of the NATS
// mark, for every cell that is not empty.
type CellAppearance struct {
	Fill     color.NRGBA
	Outline  color.NRGBA
	OutlineW int
	Panels   bool
}

// CellStyle returns a cell's appearance to the player localPlayerIdx, or to a
// spectator if it is negative. Without showOutline (small boards) nothing says
// whose a locked cell is.
func CellStyle(c game.Cell, localPlayerIdx int, showOutline bool) CellAppearance {
	ap := CellAppearance{Fill: boardBg, Outline: gridLine, OutlineW: 1, Panels: c.Active || c.Occupied || c.Adversarial}
	player := PlayerColorRGBA(c.PlayerIdx)
	switch {
	case c.Active:
		ap.Fill = blend(pieceColor(c.PieceType), boardBg, 0.9)
		if localPlayerIdx < 0 {
			ap.Outline, ap.OutlineW = player, 2
		} else if c.PlayerIdx == localPlayerIdx {
			ap.Outline, ap.OutlineW = ownOutline, 2
		}
	case c.Adversarial:
		// The sender's color, greyed so as not to look like a piece.
		ap.Fill = blend(blend(player, garbageGrey, 0.5), boardBg, 0.6)
		if showOutline {
			ap.Outline, ap.OutlineW = blend(player, boardBg, 0.5), 2
		}
	case c.Occupied:
		ap.Fill = blend(pieceColor(c.PieceType), boardBg, 0.7)
		if showOutline {
			ap.Outline, ap.OutlineW = player, 2
		}
	}
	return ap
}

// GhostStyle returns the appearance of a cell of the hard-drop ghost, which is
// flat where real cells have panels.
func GhostStyle(pt game.PieceType) CellAppearance {
	return CellAppearance{
		Fill:     blend(pieceColor(pt), boardBg, ghostFillAlpha),
		Outline:  blend(pieceColor(pt), boardBg, ghostOutlineAlpha),
		OutlineW: 2,
	}
}

// PieceLetterRGBA returns a piece's color for text on the dark UI: lifted
// toward white as far as it takes to be legible.
func PieceLetterRGBA(pt game.PieceType) color.NRGBA {
	c := pieceColor(pt)
	const minLum = 110.0
	lum := 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B) // Rec. 601
	if lum >= minLum {
		return c
	}
	t := (minLum - lum) / (255 - lum)
	lift := func(v uint8) uint8 { return uint8(float64(v) + t*(255-float64(v)) + 0.5) }
	return color.NRGBA{R: lift(c.R), G: lift(c.G), B: lift(c.B), A: c.A}
}
