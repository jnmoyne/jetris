package nativeui

import (
	"bytes"
	_ "embed"
	"image"
	_ "image/jpeg" // decoder for the backdrop
	_ "image/png"  // decoder for the logo
	"sync"

	"gioui.org/layout"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
)

// natsIconPNG is the official nats.io "N" logo.
//
//go:embed nats-icon.png
var natsIconPNG []byte

var natsIcon = embeddedImage(natsIconPNG)

// embeddedImage returns a function that decodes data on its first call and
// keeps the result, false if decoding failed.
func embeddedImage(data []byte) func() (paint.ImageOp, bool) {
	return sync.OnceValues(func() (paint.ImageOp, bool) {
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return paint.ImageOp{}, false
		}
		return paint.NewImageOp(img), true
	})
}

// natsLogo draws the logo, or nothing if decoding failed.
func natsLogo(gtx C, size unit.Dp) D {
	src, ok := natsIcon()
	if !ok {
		return D{}
	}
	sz := gtx.Dp(size)
	gtx.Constraints = layout.Exact(image.Pt(sz, sz))
	return widget.Image{Src: src, Fit: widget.Contain}.Layout(gtx)
}

// natsTag is the inline branding chip: the logo and "NATS.io".
func (a *App) natsTag(size unit.Dp, sp unit.Sp) layout.Widget {
	return func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return natsLogo(gtx, size) }),
			layout.Rigid(hSpacer(6)),
			layout.Rigid(a.pixel(sp, "NATS.io", colAccent).Layout),
		)
	}
}

// brandBanner is the strip across the top of the lobby and its sub-screens. A
// non-empty tag closes the line and names the screen.
func (a *App) brandBanner(tag string) layout.Widget {
	return func(gtx C) D {
		gtx.Constraints.Min.X = gtx.Constraints.Max.X
		inset := layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(2)}
		if a.form.compact {
			// Leave the version plate its corner (versionBadge).
			inset.Right = unit.Dp(96)
		}
		return inset.Layout(gtx, func(gtx C) D {
			return layout.Center.Layout(gtx, func(gtx C) D {
				if a.form.compact {
					name := "JETRIS"
					if tag != "" {
						name += " · " + tag
					}
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return natsLogo(gtx, 24) }),
						layout.Rigid(hSpacer(10)),
						layout.Rigid(a.pixel(unit.Sp(14), name, colAccent).Layout),
					)
				}
				children := []layout.FlexChild{
					layout.Rigid(func(gtx C) D { return natsLogo(gtx, 30) }),
					layout.Rigid(hSpacer(10)),
					layout.Rigid(a.pixel(unit.Sp(12), " JETRIS: peer to peer blackboard system made with ", colFg).Layout),
					layout.Rigid(a.pixel(unit.Sp(12), "NATS.io JetStream ", colAccent).Layout),
				}
				if tag != "" {
					children = append(children, layout.Rigid(a.pixel(unit.Sp(12), "· "+tag+" ", colFg).Layout))
				}
				children = append(children,
					layout.Rigid(hSpacer(10)),
					layout.Rigid(func(gtx C) D { return natsLogo(gtx, 30) }),
				)
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx, children...)
			})
		})
	}
}

func (a *App) lobbyBanner(gtx C) D { return a.brandBanner("LOBBY")(gtx) }
