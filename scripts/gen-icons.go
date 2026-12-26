//go:build ignore

// gen-icons draws the browser page's icons, web/apple-touch-icon.png and
// web/favicon.ico: a J piece as the game draws it (nativeui's drawCell). Run
// `go run scripts/gen-icons.go` from the repo root and commit the results.
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"os"
)

var (
	white = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	black = color.NRGBA{A: 0xff}
	coral = color.NRGBA{R: 0xea, G: 0x5a, B: 0x47, A: 0xff} // render.pieceColors[PieceJ]
)

// lerp mixes c toward to by t (0..1).
func lerp(c, to color.NRGBA, t float64) color.NRGBA {
	mix := func(a, b uint8) uint8 { return uint8(float64(a) + (float64(b)-float64(a))*t) }
	return color.NRGBA{R: mix(c.R, to.R), G: mix(c.G, to.G), B: mix(c.B, to.B), A: c.A}
}

// jCells are the J's (row, col) cells as it spawns.
var jCells = [][2]int{{0, 0}, {1, 0}, {1, 1}, {1, 2}}

// icon draws the piece in the middle of a size×size black square, a cell being
// cell px wide with a frame of gap px around its four panels.
func icon(size, cell, gap int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	fill := func(x0, y0, x1, y1 int, c color.NRGBA) {
		draw.Draw(img, image.Rect(x0, y0, x1, y1), image.NewUniform(c), image.Point{}, draw.Src)
	}
	fill(0, 0, size, size, black)
	for _, rc := range jCells {
		x, y := (size-3*cell)/2+rc[1]*cell+gap, (size-2*cell)/2+rc[0]*cell+gap
		in := cell - 2*gap
		mx, my := x+in/2, y+in/2
		fill(x, y, mx, my, lerp(coral, white, 0.28))
		fill(mx, y, x+in, my, coral)
		fill(x, my, mx, y+in, lerp(coral, black, 0.35))
		fill(mx, my, x+in, y+in, lerp(coral, white, 0.12))
	}
	return img
}

func encode(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

// ico puts the PNG of a size×size image in an ICO container.
func ico(img []byte, size uint8) []byte {
	var out bytes.Buffer
	for _, field := range []any{
		[]uint16{0, 1, 1},              // reserved, an icon, one image
		[]uint8{size, size, 0, 0},      // width, height, palette, reserved
		[]uint16{1, 32},                // planes, bits per pixel
		[]uint32{uint32(len(img)), 22}, // length and offset of the image
		img,
	} {
		binary.Write(&out, binary.LittleEndian, field)
	}
	return out.Bytes()
}

func write(path string, data []byte) {
	if err := os.WriteFile(path, data, 0o644); err != nil {
		log.Fatal(err)
	}
}

func main() {
	write("web/apple-touch-icon.png", encode(icon(180, 44, 2)))
	write("web/favicon.ico", ico(encode(icon(32, 8, 1)), 32))
}
