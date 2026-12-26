package nativeui

import (
	_ "embed"
	"image"

	"gioui.org/layout"
	"gioui.org/widget"
)

// loginBackdropJPG is rendered by TestRenderLoginBackdrop with the game's own
// board drawer: re-run it when the look of the cells changes.
//
//go:embed login-backdrop.jpg
var loginBackdropJPG []byte

// backdropDim is the alpha of the colBg veil over the artwork.
const backdropDim = 0.28

var backdropImage = embeddedImage(loginBackdropJPG)

// loginBackdrop covers the window with the artwork, or draws nothing if
// decoding failed.
func (a *App) loginBackdrop(gtx C) D {
	size := gtx.Constraints.Max
	src, ok := backdropImage()
	if !ok {
		return D{Size: size}
	}
	gtx.Constraints = layout.Exact(size)
	widget.Image{Src: src, Fit: widget.Cover, Position: layout.Center}.Layout(gtx)
	fillRect(gtx.Ops, image.Rectangle{Max: size}, withAlpha(colBg, backdropDim))
	return D{Size: size}
}
