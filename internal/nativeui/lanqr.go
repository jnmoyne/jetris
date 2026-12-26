package nativeui

// The LAN party's join link and its QR code. The host serves the browser build
// over HTTP (internal/webdist); the link is that page with the embedded
// server's WebSocket address in its query (web/join.html).

import (
	"cmp"
	"image"
	"image/color"

	"gioui.org/layout"
	"gioui.org/unit"

	"jetris/internal/qr"
	"jetris/internal/webdist"
)

// Black on white whatever the theme: scanners expect dark on light.
var (
	colQRDark  = color.NRGBA{A: 0xff}
	colQRLight = color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
)

// browserBuildReady reports whether this binary carries the browser build.
// Without it there is no page to open, and the lobby shows only the NATS
// address. Snapshot tests replace it.
var browserBuildReady = webdist.Ready

// lanJoinLink is the LAN party's join link, or "" while no party is up. The
// page's bare "/" redirects to it (webdist.Handler) and the HTTP server reads
// it on every request, so it must stay cheap.
func (a *App) lanJoinLink() string {
	page, server, name, ok := a.lanLinkParts()
	if !ok {
		return ""
	}
	link, _ := webdist.JoinLink(page, server, name)
	return link
}

// lanPageURL is the LAN page's address as a phone types it, or "" while no
// party is up.
func (a *App) lanPageURL() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.embHTTPAddr == "" {
		return ""
	}
	return cmp.Or(a.embHTTPScheme, "http") + "://" + a.embHTTPAddr + "/"
}

// handleQRModal dispatches the Show QR code button and the modal's OK, and
// reports whether the modal is up. It closes when this session leaves the
// party: the party's servers run on, but a code for a server this lobby is not
// on would mislead.
func (a *App) handleQRModal(gtx C, modal bool) bool {
	if a.qrShowBtn.Clicked(gtx) && !modal {
		a.qrOpen = true
	}
	if a.qrOKBtn.Clicked(gtx) {
		a.qrOpen = false
	}
	if _, _, page := a.lanAddrs(); a.qrOpen && (page == "" || a.lanJoinLink() == "") {
		a.qrOpen = false
	}
	return a.qrOpen
}

// qrOverlay is the QR code modal. The code is re-encoded only when the link
// changes.
func (a *App) qrOverlay(gtx C) D {
	link := a.lanJoinLink()
	if link != a.qrLink || a.qrCode == nil {
		a.qrLink = link
		a.qrCode, _ = qr.Encode([]byte(link))
	}
	return modalBox(gtx, 520, 22, colNATSGreen, func(gtx C) D {
		// The code shrinks to fit a small window, leaving 240 dp for the rest
		// of the modal.
		side := max(min(gtx.Constraints.Max.X, gtx.Constraints.Max.Y-gtx.Dp(240)), gtx.Dp(120))
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(a.pixel(unit.Sp(13), "SCAN TO JOIN FROM A BROWSER", colNATSGreen).Layout),
			layout.Rigid(spacer(14)),
			layout.Rigid(func(gtx C) D {
				if a.qrCode == nil {
					return a.body("The join link is too long for a QR code.", colErr)(gtx)
				}
				return drawQR(gtx, a.qrCode, side)
			}),
			layout.Rigid(spacer(12)),
			layout.Rigid(a.body(link, colFg)),
			layout.Rigid(spacer(8)),
			layout.Rigid(a.body("Phones on this network scan the code, type a name and land in this lobby — or open "+a.lanPageURL()+" in a browser. The page has a certificate of its own: accept it once, and the voice chat's microphone works.", colMuted)),
			layout.Rigid(spacer(16)),
			layout.Rigid(func(gtx C) D { return a.primaryButton(gtx, &a.qrOKBtn, "OK") }),
		)
	})
}

// drawQR paints code with its quiet zone on a white plate of side px, rounded
// down to whole modules. A run of dark modules is one rectangle.
func drawQR(gtx C, code *qr.Code, side int) D {
	n := code.Size + 2*qr.QuietZone
	px := max(side/n, 1)
	side = px * n
	fillRect(gtx.Ops, image.Rect(0, 0, side, side), colQRLight)
	for row := 0; row < code.Size; row++ {
		y := (row + qr.QuietZone) * px
		for col := 0; col < code.Size; {
			if !code.Dark(row, col) {
				col++
				continue
			}
			start := col
			for col < code.Size && code.Dark(row, col) {
				col++
			}
			fillRect(gtx.Ops, image.Rect((start+qr.QuietZone)*px, y, (col+qr.QuietZone)*px, y+px), colQRDark)
		}
	}
	return D{Size: image.Pt(side, side)}
}
