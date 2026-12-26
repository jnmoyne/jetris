package nativeui

import (
	_ "embed"
	"sync"

	"gioui.org/font"
	"gioui.org/font/gofont"
	"gioui.org/font/opentype"
	"gioui.org/unit"
	"gioui.org/widget/material"
)

// pressStart2P is the "Press Start 2P" pixel face (SIL OFL 1.1,
// PressStart2P-OFL.txt), used for titles, buttons and HUD stats. Body text uses
// the Go faces.
//
//go:embed PressStart2P-Regular.ttf
var pressStart2P []byte

// pixelTypeface selects the pixel face in a shaper built from uiFontCollection.
const pixelTypeface font.Typeface = "PressStart2P"

// uiFontCollection is the app's font set: the Go faces plus the pixel face.
var uiFontCollection = sync.OnceValue(func() []font.FontFace {
	coll := gofont.Collection()
	faces, err := opentype.ParseCollection(pressStart2P)
	if err != nil {
		return coll // pixel labels fall back to the Go faces
	}
	for i := range faces {
		faces[i].Font.Typeface = pixelTypeface
	}
	return append(coll, faces...)
})

// pixel returns a label in the pixel face, which renders large: use about two
// thirds of a Go face's size.
func (a *App) pixel(size unit.Sp, txt string, col colorN) material.LabelStyle {
	l := material.Label(a.th, size, txt)
	l.Font.Typeface = pixelTypeface
	l.Color = col
	return l
}
