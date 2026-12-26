package nativeui

import (
	"fmt"
	"image"
	"strings"
	"time"

	"gioui.org/font"
	"gioui.org/gesture"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget/material"
)

// streamMsg is one game-stream message as the "Show NATS messages" panel lists
// it. group, its transaction's ordinal, picks the row's tint.
type streamMsg struct {
	ts      time.Time // the stream's, not the receive time
	subject string
	payload string
	batch   string // the Nats-Batch-Id, "" for a single publish
	group   int
	batched bool   // bracketed: one of several of a transaction
	clock   string // when set, shown in place of ts (natstxn.go)
}

// msgLogCap bounds the log: several minutes of a busy board.
const msgLogCap = 5000

// msgGroupCap bounds the batch ordinals remembered. A batch's messages come in
// nearly together, with only a few of other batches in between.
const msgGroupCap = 64

// The message strip's geometry, in dp.
const (
	msgPanelHeight = 170 // the default minimum height
	msgPanelMinH   = 56  // the least the handle can drag it to
	msgPanelKeepH  = 120 // always left for the board and chat above it
	msgDividerH    = 12
)

// The payloads' syntax colors.
var (
	colJSONKey = colAccent
	colJSONStr = colNATSGreen
	colJSONNum = colGold
	colJSONLit = colOrange
)

// msgGroupPalette tints the transactions, in turn: neighbours never share one.
var msgGroupPalette = []colorN{
	colAccent,
	colNATSGreen,
	colGold,
	{R: 0xc0, G: 0x7f, B: 0xff, A: 0xff}, // violet
	{R: 0xff, G: 0x7f, B: 0xa8, A: 0xff}, // pink
	{R: 0x4f, G: 0xd8, B: 0xd8, A: 0xff}, // teal
}

// recordStreamMsg is the engine's OnStreamMsg, on its consumer goroutines. It
// keeps nothing while the panel is off.
func (a *App) recordStreamMsg(ts time.Time, subject string, payload []byte, batchID string) {
	a.mu.Lock()
	if !a.msgShow {
		a.mu.Unlock()
		return
	}
	// Append-only: the frame reads slices of it outside the lock.
	a.msgLog = append(a.msgLog, streamMsg{
		ts:      ts,
		subject: subject,
		payload: string(payload),
		batch:   batchID,
		group:   a.msgGroup(batchID),
		batched: batchID != "",
	})
	if len(a.msgLog) > msgLogCap {
		a.msgLog = a.msgLog[len(a.msgLog)-msgLogCap:]
	}
	a.mu.Unlock()
	a.invalidate()
}

// msgGroup is a batch's ordinal, or a fresh one for a new batch or a message
// with none ("" never groups). a.mu held.
func (a *App) msgGroup(batchID string) int {
	if g, ok := a.msgGroupOf[batchID]; ok {
		return g
	}
	a.msgGroupSeq++
	if batchID != "" {
		a.msgGroupOf[batchID] = a.msgGroupSeq
		a.msgGroupSeen = append(a.msgGroupSeen, batchID)
		if len(a.msgGroupSeen) > msgGroupCap {
			delete(a.msgGroupOf, a.msgGroupSeen[0])
			a.msgGroupSeen = a.msgGroupSeen[1:]
		}
	}
	return a.msgGroupSeq
}

// resetMsgGroups starts the tints over, for a new log. a.mu held.
func (a *App) resetMsgGroups() {
	a.msgGroupOf = map[string]int{}
	a.msgGroupSeen = nil
	a.msgGroupSeq = 0
}

// natsMsgSection is the player's message strip: the log, newest at the bottom.
func (a *App) natsMsgSection(gtx C) D {
	return a.msgStrip(gtx, msgPanelKeepH, msgStripInset, a.natsMsgPanel)
}

// msgStripInset is the game screen's margin round its message strip.
var msgStripInset = layout.Inset{Left: 12, Right: 12, Bottom: 10}

// msgStrip lays out a message panel under the divider that resizes it. keep is
// the room always left for the rest of the screen.
func (a *App) msgStrip(gtx C, keep unit.Dp, inset layout.Inset, panel layout.Widget) D {
	h := a.msgPanelHeightPx(gtx, gtx.Dp(keep))
	return a.tutMark(gtx, tutNatsPanel, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(a.msgPanelDivider),
			layout.Rigid(func(gtx C) D {
				gtx.Constraints.Min.Y, gtx.Constraints.Max.Y = h, h
				return inset.Layout(gtx, panel)
			}),
		)
	})
}

// msgPanelHeightPx is this frame's strip height: 20% of the window, at least
// msgPanelHeight, until the divider is dragged; then msgPanelDp, still kept
// within a smaller window.
func (a *App) msgPanelHeightPx(gtx C, keep int) int {
	avail := gtx.Constraints.Max.Y
	lo := gtx.Dp(unit.Dp(msgPanelMinH))
	hi := max(lo, avail-keep)

	h := max(gtx.Dp(unit.Dp(msgPanelHeight)), avail*20/100)
	if a.msgPanelDp > 0 {
		h = gtx.Dp(unit.Dp(a.msgPanelDp))
	}
	h = min(max(h, lo), hi)

	// Only the frame's last drag event: each is relative to the divider as it
	// stood LAST frame, so two would count the same movement twice.
	var drag *pointer.Event
	for {
		ev, ok := a.msgDrag.Update(gtx.Metric, gtx.Source, gesture.Vertical)
		if !ok {
			break
		}
		switch ev.Kind {
		case pointer.Press:
			a.msgGrabY = ev.Position.Y
		case pointer.Drag:
			drag = &ev
		}
	}
	if drag != nil {
		h = min(max(h+int(a.msgGrabY-drag.Position.Y), lo), hi)
		a.msgPanelDp = float32(h) / gtx.Metric.PxPerDp
	}
	return h
}

// msgPanelDivider is the strip's resize handle, lit while dragged.
func (a *App) msgPanelDivider(gtx C) D {
	w := gtx.Constraints.Max.X
	h := gtx.Dp(unit.Dp(msgDividerH))

	rule, grip := colBorder, colMuted
	if a.msgDrag.Pressed() {
		rule, grip = colAccent, colAccent
	}
	y := h / 2
	fillRect(gtx.Ops, image.Rect(gtx.Dp(12), y-1, w-gtx.Dp(12), y+1), rule)
	gw, gh := gtx.Dp(56), gtx.Dp(4)
	fillRect(gtx.Ops, image.Rect(w/2-gw/2, y-gh/2, w/2+gw/2, y+gh/2), grip)

	defer clip.Rect(image.Rect(0, 0, w, h)).Push(gtx.Ops).Pop()
	a.msgDrag.Add(gtx.Ops)
	pointer.CursorRowResize.Add(gtx.Ops)
	return D{Size: image.Pt(w, h)}
}

func (a *App) natsMsgPanel(gtx C) D {
	a.mu.Lock()
	msgs := a.msgLog
	a.mu.Unlock()
	return bordered(gtx, func(gtx C) D {
		gtx.Constraints.Min = gtx.Constraints.Max // fill the strip even while empty
		if len(msgs) == 0 {
			return layout.Center.Layout(gtx, a.body("Waiting for stream messages…", colMuted))
		}
		return material.List(a.th, &a.msgList).Layout(gtx, len(msgs), func(gtx C, i int) D {
			first := i == 0 || msgs[i-1].group != msgs[i].group
			last := i == len(msgs)-1 || msgs[i+1].group != msgs[i].group
			return a.msgRow(gtx, msgs[i], first, last)
		})
	})
}

// msgRow draws one message: batch id, time, subject, payload. A transaction's
// rows share a tint and a bracket down their left edge, its id beside the
// first, and a gap above it.
func (a *App) msgRow(gtx C, m streamMsg, firstOfGroup, lastOfGroup bool) D {
	c := msgGroupPalette[m.group%len(msgGroupPalette)]
	gutterCol, gutter := colMuted, ""
	if m.batched && firstOfGroup {
		gutterCol, gutter = c, m.batch
	}
	clock := m.clock
	if clock == "" {
		clock = m.ts.Format("15:04:05.000")
	}
	children := []layout.FlexChild{
		layout.Rigid(a.mono(shortBatchID(gutter)+"  ", gutterCol)),
		layout.Rigid(a.mono(clock+"  ", colMuted)),
		layout.Rigid(a.mono(m.subject+"  ", colAccent)),
	}
	for _, s := range jsonSpans(m.payload) {
		children = append(children, layout.Rigid(a.mono(s.text, s.col)))
	}

	gap := unit.Dp(0)
	if firstOfGroup {
		gap = unit.Dp(3)
	}
	return layout.Inset{Top: gap}.Layout(gtx, func(gtx C) D {
		// The text first: the background goes under it, but takes its height.
		macro := op.Record(gtx.Ops)
		dims := layout.Inset{Left: unit.Dp(12), Right: unit.Dp(6)}.Layout(gtx, func(gtx C) D {
			return layout.Flex{}.Layout(gtx, children...)
		})
		call := macro.Stop()

		if m.batched {
			h := dims.Size.Y
			bar, stub, th := gtx.Dp(3), gtx.Dp(9), max(gtx.Dp(2), 2)
			fillRect(gtx.Ops, image.Rect(0, 0, max(dims.Size.X, gtx.Constraints.Max.X), h), withAlpha(c, 0.07))
			fillRect(gtx.Ops, image.Rect(0, 0, bar, h), withAlpha(c, 0.85))
			if firstOfGroup {
				fillRect(gtx.Ops, image.Rect(0, 0, stub, th), withAlpha(c, 0.85))
			}
			if lastOfGroup {
				fillRect(gtx.Ops, image.Rect(0, h-th, stub, h), withAlpha(c, 0.85))
			}
		}
		call.Add(gtx.Ops)
		return dims
	})
}

// msgBatchIDLen is how much of a Nats-Batch-Id is shown.
const msgBatchIDLen = 6

// shortBatchID cuts or pads an id to msgBatchIDLen, so that the columns line up.
func shortBatchID(id string) string {
	return fmt.Sprintf("%-*.*s", msgBatchIDLen, msgBatchIDLen, id)
}

// mono is body() in Go Mono, smaller.
func (a *App) mono(txt string, c colorN) layout.Widget {
	return func(gtx C) D {
		l := material.Body2(a.th, txt)
		l.Color = c
		l.TextSize = unit.Sp(12)
		l.Font.Typeface = font.Typeface("Go Mono")
		return l.Layout(gtx)
	}
}

// jsonSpan is a run of payload text in one color.
type jsonSpan struct {
	text string
	col  colorN
}

// jsonSpans colors a JSON payload for display. Text it does not recognize comes
// out as punctuation.
func jsonSpans(s string) []jsonSpan {
	var spans []jsonSpan
	emit := func(text string, col colorN) {
		if n := len(spans); n > 0 && spans[n-1].col == col {
			spans[n-1].text += text
			return
		}
		spans = append(spans, jsonSpan{text: text, col: col})
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '"':
			j := i + 1
			for j < len(s) && (s[j] != '"' || s[j-1] == '\\') {
				j++
			}
			if j < len(s) {
				j++ // include the closing quote
			}
			k := j // past any spaces: a ':' there makes it a key
			for k < len(s) && s[k] == ' ' {
				k++
			}
			col := colJSONStr
			if k < len(s) && s[k] == ':' {
				col = colJSONKey
			}
			emit(s[i:j], col)
			i = j
		case c == '-' || (c >= '0' && c <= '9'):
			j := i
			for j < len(s) && strings.ContainsRune("-+.eE0123456789", rune(s[j])) {
				j++
			}
			emit(s[i:j], colJSONNum)
			i = j
		case strings.HasPrefix(s[i:], "true"):
			emit("true", colJSONLit)
			i += len("true")
		case strings.HasPrefix(s[i:], "false"):
			emit("false", colJSONLit)
			i += len("false")
		case strings.HasPrefix(s[i:], "null"):
			emit("null", colJSONLit)
			i += len("null")
		default:
			emit(s[i:i+1], colMuted)
			i++
		}
	}
	return spans
}
