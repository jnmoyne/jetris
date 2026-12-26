package nativeui

import (
	"image"
	"strings"

	"gioui.org/layout"
	"gioui.org/unit"
)

// version stays "dev" for a plain go build; releases stamp main.version.
var version = "dev"

// SetVersion records the build version. Call it before the window opens.
func SetVersion(v string) {
	if v = strings.TrimSpace(v); v != "" {
		version = v
	}
}

// NotifyUpdate records that the newer release tag is available at url. Safe
// from any goroutine.
func (a *App) NotifyUpdate(tag, url string) {
	a.mu.Lock()
	a.updateTag, a.updateURL = tag, url
	a.mu.Unlock()
	a.invalidate()
}

// update returns the newer release's tag and page, "" when none is known.
func (a *App) update() (tag, url string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.updateTag, a.updateURL
}

// versionLabel is the plate's text: "VER 1.2.3 · 1.3.0 AVAILABLE".
func versionLabel(update string) string {
	s := "VER " + plainVersion(version)
	if update != "" {
		s += " · " + plainVersion(update) + " AVAILABLE"
	}
	return s
}

// plainVersion is a release tag without its "v", in capitals.
func plainVersion(tag string) string {
	return strings.ToUpper(strings.TrimPrefix(tag, "v"))
}

// versionLabelShort is the plate for a phone, where the full one would cover
// the banner: no build metadata, and only the newer release once one is known.
func versionLabelShort(update string) string {
	if update != "" {
		return "NEW " + plainVersion(update)
	}
	v, _, _ := strings.Cut(plainVersion(version), "-")
	return "VER " + v
}

// versionBadge draws the version plate in the window's top-right corner, over
// every screen; gold while a newer release is available.
func (a *App) versionBadge(gtx C) {
	update, _ := a.update()
	col := colMuted
	if update != "" {
		col = colGold
	}
	txt := versionLabel(update)
	if a.form.compact {
		txt = versionLabelShort(update)
	}
	lbl := a.pixel(unit.Sp(8), txt, col)
	lbl.MaxLines = 1
	layout.Inset{Top: unit.Dp(6), Right: unit.Dp(8)}.Layout(gtx, func(gtx C) D {
		return layout.NE.Layout(gtx, func(gtx C) D {
			return layout.Background{}.Layout(gtx,
				func(gtx C) D {
					sz := gtx.Constraints.Min
					fillRect(gtx.Ops, image.Rect(0, 0, sz.X, sz.Y), colPanel)
					fillRect(gtx.Ops, image.Rect(0, 0, sz.X, gtx.Dp(1)), colBorder)
					fillRect(gtx.Ops, image.Rect(0, sz.Y-gtx.Dp(1), sz.X, sz.Y), colBorder)
					return D{Size: sz}
				},
				func(gtx C) D {
					return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3), Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx, lbl.Layout)
				},
			)
		})
	})
}
