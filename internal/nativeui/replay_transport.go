package nativeui

import (
	"image"
	"slices"
	"time"

	"gioui.org/gesture"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/semantic"
	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"jetris/internal/render"
)

// The replay's transport, a tape machine's deck: every control moves the
// playhead or changes how fast it moves.

const (
	// In dp.
	replayTicksH    = 22 // the band of clear markers
	replaySliderH   = 16 // the scrub slider under it
	replayTrackPad  = 7  // the track's inset, which keeps the thumb inside
	replayThumbW    = 8
	replayTickW     = 3
	replayScrubMaxW = 1000

	replayScrubLabel = "replay timeline" // the scrubber's semantic label
	replayMsgsLabel  = "NATS MSGS"
	replayMsgsKey    = key.Name("N") // toggles the NATS messages panel
)

// replayTransportEvents drains the deck's input, before the boards are painted. A
// drag is measured against the track as laid out last frame.
func (a *App) replayTransportEvents(gtx C, rv *replayView) {
	dur := rv.tl.dur
	if a.replayPlayBtn.Clicked(gtx) {
		rv.toggle(gtx.Now)
	}
	if a.replayStartBtn.Clicked(gtx) {
		rv.cue(0, gtx.Now)
	}
	if a.replayRewBtn.Clicked(gtx) {
		rv.cue(rv.head-replaySkip, gtx.Now)
	}
	if a.replayFwdBtn.Clicked(gtx) {
		rv.cue(rv.head+replaySkip, gtx.Now)
	}
	if a.replayEndBtn.Clicked(gtx) {
		rv.cue(dur, gtx.Now)
	}
	for i := range a.replaySpeedBtns {
		if a.replaySpeedBtns[i].Clicked(gtx) {
			rv.speed = replaySpeeds[i]
			rv.anchor = gtx.Now
		}
	}
	if a.replayMsgsBtn.Clicked(gtx) {
		a.replayMsgsShown = !a.replayMsgsShown
	}
	if rv.trackW <= 0 {
		return // not laid out yet
	}
	for {
		ev, ok := a.replayScrub.Update(gtx.Metric, gtx.Source, gesture.Horizontal)
		if !ok {
			break
		}
		if ev.Kind == pointer.Press || ev.Kind == pointer.Drag {
			f := clampF(float64(ev.Position.X-float32(rv.trackX0))/float64(rv.trackW), 0, 1)
			rv.cue(time.Duration(f*float64(dur)), gtx.Now)
		}
	}
}

// replayKeyFilters are the replay screen's shortcuts. The key.FocusFilter is what
// makes the tag focusable.
func replayKeyFilters(tag event.Tag) []event.Filter {
	fs := []event.Filter{key.FocusFilter{Target: tag}}
	for _, n := range []key.Name{
		key.NameSpace,
		key.NameLeftArrow, key.NameRightArrow, key.NameUpArrow, key.NameDownArrow,
		key.NameHome, key.NameEnd, key.NameEscape, replayMsgsKey,
	} {
		fs = append(fs, key.Filter{Focus: tag, Name: n})
	}
	return fs
}

// replayKeys drains the replay screen's keyboard and reports whether it asked to
// leave (ESC), for the caller to do outside a.mu. It takes the focus back every
// frame: a button left with it would take the space bar.
func (a *App) replayKeys(gtx C, rv *replayView) (leave bool) {
	tag := &a.replayTag
	if !gtx.Source.Focused(tag) {
		gtx.Source.Execute(key.FocusCmd{Tag: tag})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for e := range drain[key.Event](gtx, replayKeyFilters(tag)...) {
		if e.State != key.Press {
			continue
		}
		if e.Name == key.NameEscape {
			leave = true
			continue
		}
		if rv.tl == nil || a.shareOpen {
			continue // still loading, or under the share modal
		}
		switch e.Name {
		case key.NameSpace:
			rv.toggle(gtx.Now)
		case key.NameLeftArrow:
			rv.cue(rv.head-replaySkip, gtx.Now)
		case key.NameRightArrow:
			rv.cue(rv.head+replaySkip, gtx.Now)
		case key.NameUpArrow:
			rv.speed = replayStepSpeed(rv.speed, 1)
			rv.anchor = gtx.Now
		case key.NameDownArrow:
			rv.speed = replayStepSpeed(rv.speed, -1)
			rv.anchor = gtx.Now
		case key.NameHome:
			rv.cue(0, gtx.Now)
		case key.NameEnd:
			rv.cue(rv.tl.dur, gtx.Now)
		case replayMsgsKey:
			a.replayMsgsShown = !a.replayMsgsShown
		}
	}
	return leave
}

// replayStepSpeed is the playback rate step places along replaySpeeds from sp.
func replayStepSpeed(sp float64, step int) float64 {
	i := slices.Index(replaySpeeds[:], sp) + step
	return replaySpeeds[min(max(i, 0), len(replaySpeeds)-1)]
}

func (a *App) replayKeyHint(gtx C) D {
	return a.keyHintLine(gtx, "SPACE PLAY/PAUSE · ← → SKIP 10s · ↑ ↓ SPEED · HOME END · N NATS MSGS · ESC LOBBY")
}

// keyHintLine centers a line of shortcuts; none on a touch screen.
func (a *App) keyHintLine(gtx C, txt string) D {
	if a.touchUI {
		return D{}
	}
	return layout.Center.Layout(gtx, func(gtx C) D {
		gtx.Constraints.Min.X = 0
		return a.pixel(unit.Sp(8), txt, colMuted).Layout(gtx)
	})
}

// replayTransport is the deck: the scrubber, then the buttons, in three rows on a
// compact screen.
func (a *App) replayTransport(gtx C, rv *replayView, pinned bool) D {
	keys := func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return a.transportButton(gtx, &a.replayStartBtn, "|<", false) }),
			layout.Rigid(hSpacer(6)),
			layout.Rigid(func(gtx C) D { return a.transportButton(gtx, &a.replayRewBtn, "<< 10s", false) }),
			layout.Rigid(hSpacer(6)),
			layout.Rigid(func(gtx C) D {
				label := "PLAY"
				if rv.playing {
					label = "PAUSE"
				}
				return a.transportButton(gtx, &a.replayPlayBtn, label, true)
			}),
			layout.Rigid(hSpacer(6)),
			layout.Rigid(func(gtx C) D { return a.transportButton(gtx, &a.replayFwdBtn, "10s >>", false) }),
			layout.Rigid(hSpacer(6)),
			layout.Rigid(func(gtx C) D { return a.transportButton(gtx, &a.replayEndBtn, ">|", false) }),
		)
	}
	speeds := func(gtx C) D {
		kids := []layout.FlexChild{
			layout.Rigid(a.pixel(unit.Sp(8), "SPEED", colMuted).Layout),
			layout.Rigid(hSpacer(8)),
		}
		for i, sp := range replaySpeeds {
			kids = append(kids,
				layout.Rigid(func(gtx C) D {
					return a.transportButton(gtx, &a.replaySpeedBtns[i], speedLabel(sp), sp == rv.speed)
				}),
				layout.Rigid(hSpacer(4)),
			)
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx, kids...)
	}
	back := func(gtx C) D { return a.secondaryButton(gtx, &a.replayBackBtn, "Back to Lobby") }
	pin := func(gtx C) D {
		label := "Pin"
		if pinned {
			label = "Unpin"
		}
		return a.secondaryButton(gtx, &a.replayPinBtn, label)
	}
	share := func(gtx C) D { return a.secondaryButton(gtx, &a.replayShareBtn, "Share") }
	msgs := func(gtx C) D { return a.transportButton(gtx, &a.replayMsgsBtn, replayMsgsLabel, a.replayMsgsShown) }
	actions := func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(msgs),
			layout.Rigid(hSpacer(8)),
			layout.Rigid(pin),
			layout.Rigid(hSpacer(8)),
			layout.Rigid(share),
			layout.Rigid(hSpacer(8)),
			layout.Rigid(back),
		)
	}

	return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			gtx.Constraints.Max.X = min(gtx.Constraints.Max.X, gtx.Dp(replayScrubMaxW))
			return a.replayScrubber(gtx, rv)
		}),
		layout.Rigid(spacer(10)),
		layout.Rigid(func(gtx C) D {
			if a.form.compact {
				return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(keys),
					layout.Rigid(spacer(8)),
					layout.Rigid(speeds),
					layout.Rigid(spacer(8)),
					layout.Rigid(actions),
				)
			}
			return layout.Center.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(keys),
					layout.Rigid(hSpacer(20)),
					layout.Rigid(speeds),
					layout.Rigid(hSpacer(20)),
					layout.Rigid(actions),
				)
			})
		}),
	)
}

// replayScrubber draws the timeline over the slider: one marker per line clear, in
// the color of who cleared and taller for more lines, then the groove with the
// countdown dimmed at its head and the played part filled.
func (a *App) replayScrubber(gtx C, rv *replayView) D {
	w := gtx.Constraints.Max.X
	pad := gtx.Dp(replayTrackPad)
	ticksH, sliderH := gtx.Dp(replayTicksH), gtx.Dp(replaySliderH)
	gap := gtx.Dp(4)
	h := ticksH + gap + sliderH
	track := max(w-2*pad, 1)
	rv.trackX0, rv.trackW = pad, track

	dur := max(rv.tl.dur, time.Millisecond)
	atX := func(off time.Duration) int {
		return pad + int(clampF(float64(off)/float64(dur), 0, 1)*float64(track))
	}

	baseY := ticksH - gtx.Dp(2)
	fillRect(gtx.Ops, image.Rect(pad, baseY, pad+track, baseY+gtx.Dp(2)), colBorder)

	tickW := gtx.Dp(replayTickW)
	for _, m := range rv.tl.marks {
		mh := gtx.Dp(unit.Dp(float32(5 + 3*min(max(m.lines, 1), 4))))
		x := atX(m.off)
		col := colMuted
		if m.color >= 0 {
			col = render.PlayerColorRGBA(m.color)
		}
		fillRect(gtx.Ops, image.Rect(x-tickW/2, baseY-mh, x-tickW/2+tickW, baseY), col)
	}

	gy := ticksH + gap + sliderH/2
	gh := gtx.Dp(4)
	groove := image.Rect(pad, gy-gh/2, pad+track, gy+gh/2)
	fillRect(gtx.Ops, groove, colBorder)
	if rv.tl.startOff > 0 {
		fillRect(gtx.Ops, image.Rect(pad, groove.Min.Y, atX(rv.tl.startOff), groove.Max.Y), colMuted)
	}
	head := atX(rv.head)
	if head > pad {
		fillRect(gtx.Ops, image.Rect(pad, groove.Min.Y, head, groove.Max.Y), colAccent)
	}

	fillRect(gtx.Ops, image.Rect(head, 0, head+max(gtx.Dp(1), 1), baseY), withAlpha(colFg, 0.35))
	thumbCol := colAccent
	if a.replayScrub.Pressed() {
		thumbCol = colGold
	}
	tw := gtx.Dp(replayThumbW)
	fillRect(gtx.Ops, image.Rect(head-tw/2, ticksH+gap, head-tw/2+tw, ticksH+gap+sliderH), thumbCol)

	defer clip.Rect(image.Rect(0, 0, w, h)).Push(gtx.Ops).Pop()
	a.replayScrub.Add(gtx.Ops)
	semantic.LabelOp(replayScrubLabel).Add(gtx.Ops)
	return D{Size: image.Pt(w, h)}
}

// transportButton is one of the deck's keys; on fills it.
func (a *App) transportButton(gtx C, btn *widget.Clickable, label string, on bool) D {
	b := pixelize(material.Button(a.th, btn, label))
	b.TextSize = unit.Sp(9)
	b.Inset = layout.Inset{Top: unit.Dp(7), Bottom: unit.Dp(7), Left: unit.Dp(10), Right: unit.Dp(10)}
	if !on {
		b.Background, b.Color = colPanel, colAccent
	}
	return widget.Border{Color: colAccent, Width: unit.Dp(2)}.Layout(gtx, b.Layout)
}

// replayProgressBar is a bordered groove filled to frac.
func (a *App) replayProgressBar(gtx C, frac float64) D {
	w := max(gtx.Constraints.Min.X, gtx.Dp(120))
	h := gtx.Dp(14)
	fillRect(gtx.Ops, image.Rect(0, 0, w, h), colBorder)
	in := gtx.Dp(2)
	fillRect(gtx.Ops, image.Rect(in, in, w-in, h-in), colPanel)
	if fw := int(clampF(frac, 0, 1) * float64(w-2*in)); fw > 0 {
		fillRect(gtx.Ops, image.Rect(in, in, in+fw, h-in), colNATSGreen)
	}
	return D{Size: image.Pt(w, h)}
}
