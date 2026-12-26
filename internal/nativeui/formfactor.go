package nativeui

// Form factor: the device, how it is held, and how much room there is. Every
// device gets the same screens and the same panels (panels.go); compact only
// changes where panels go and how small things get. The browser reports the
// device (view_js.go); elsewhere it is inferred from the touch flag and the
// window size.

type deviceKind uint8

const (
	deviceDesktop deviceKind = iota
	deviceTablet
	devicePhone
)

const (
	// phoneShortSideDp separates phones from tablets by their short side (dp):
	// the largest phones are about 430 across, the smallest iPad 744.
	phoneShortSideDp = 560
	// compactW and compactH (dp) are what the full game screen wants: the 200
	// dp HUD column beside a playfield and opponent thumbnails, and the chat
	// strip under 20 rows of board.
	compactW = 900
	compactH = 700
)

// screenForm is one frame's form factor. App.form holds the current frame's; it
// belongs to the UI goroutine.
type screenForm struct {
	device   deviceKind
	w, h     int // dp, at the display's metric
	portrait bool
	compact  bool
}

// formOf reads the frame's form factor. gtx must have the display's metric.
func (a *App) formOf(gtx C) screenForm {
	var f screenForm
	if m := gtx.Metric.PxPerDp; m > 0 {
		f.w, f.h = int(float32(gtx.Constraints.Max.X)/m), int(float32(gtx.Constraints.Max.Y)/m)
	}
	f.portrait = f.h > f.w
	switch {
	case a.deviceHinted:
		f.device = a.deviceHint
	case a.touchUI:
		f.device = deviceTablet
		if min(f.w, f.h) <= phoneShortSideDp {
			f.device = devicePhone
		}
	}
	f.compact = f.device == devicePhone ||
		(f.device == deviceTablet && f.portrait) ||
		f.w < compactW || f.h < compactH
	return f
}
