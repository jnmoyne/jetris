package nativeui

import (
	"fmt"
	"image"
	"slices"
	"time"

	"gioui.org/io/semantic"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"
)

// The transactions panel: the NATS messages around NOW, transaction by
// transaction, the applied ones above the marker and the coming ones under it.
// NOW is a replay's playhead, or the live edge of a spectator's stream.

// txnWindowN is how many transactions are gathered on either side of NOW.
const txnWindowN = 5

// txnWindowLabel is the panel's semantic label, for the tests.
const txnWindowLabel = "nats transactions"

// replayDeckKeepDp is the room kept for the replay's deck under the panel, in
// addition to msgPanelKeepH.
const replayDeckKeepDp = 130

// replayMsgSection is the replay screen's panel, around the playhead.
func (a *App) replayMsgSection(gtx C, rv *replayView) D {
	before, after := rv.tl.txnsAround(rv.head, txnWindowN)
	rows := func(txns []replayTxn) [][]streamMsg {
		out := make([][]streamMsg, len(txns))
		for i, t := range txns {
			out[i] = rv.txnRows(t)
		}
		return out
	}
	return a.msgStrip(gtx, msgPanelKeepH+replayDeckKeepDp, layout.Inset{Bottom: 4}, func(gtx C) D {
		return a.txnWindow(gtx, rows(before), rows(after), "NOW · "+replayClockMs(rv.head))
	})
}

// txnRows is one transaction of the recording as rows, on the recording's clock.
func (rv *replayView) txnRows(t replayTxn) []streamMsg {
	rows := make([]streamMsg, 0, t.end-t.start)
	for _, m := range rv.tl.msgs[t.start:t.end] {
		rows = append(rows, streamMsg{
			clock:   replayClockMs(m.off),
			subject: m.subject, payload: m.payload,
			batch: t.batch, group: t.idx,
			batched: t.batch != "" || t.end-t.start > 1,
		})
	}
	return rows
}

// replayClockMs is a point on the recording's clock as m:ss.mmm.
func replayClockMs(d time.Duration) string {
	d = max(d, 0)
	return fmt.Sprintf("%s.%03d", formatSurvived(d.Truncate(time.Second)), d.Milliseconds()%1000)
}

// natsTxnSection is the spectator's panel. Nothing is ever under its marker: a
// spectator's engine applies each message as it is delivered.
func (a *App) natsTxnSection(gtx C) D {
	a.mu.Lock()
	before := liveTxns(a.msgLog, txnWindowN*2)
	a.mu.Unlock()
	return a.msgStrip(gtx, msgPanelKeepH, msgStripInset, func(gtx C) D {
		return a.txnWindow(gtx, before, nil, "NOW · LIVE")
	})
}

// liveTxns is the log's last n transactions (runs of one group), oldest first.
func liveTxns(log []streamMsg, n int) [][]streamMsg {
	var out [][]streamMsg
	end := len(log)
	for end > 0 && len(out) < n {
		start := end - 1
		for start > 0 && log[start-1].group == log[end-1].group {
			start--
		}
		out = append(out, log[start:end])
		end = start
	}
	slices.Reverse(out)
	return out
}

// txnWindow draws the NOW marker across the strip's middle (or its foot, with
// nothing after it), the transactions before it stacked up from it and those
// after it down, clipped at the strip's edges.
func (a *App) txnWindow(gtx C, before, after [][]streamMsg, now string) D {
	return bordered(gtx, func(gtx C) D {
		gtx.Constraints.Min = gtx.Constraints.Max // fill the strip even while empty
		sz := gtx.Constraints.Max
		defer clip.Rect(image.Rectangle{Max: sz}).Push(gtx.Ops).Pop()
		semantic.LabelOp(txnWindowLabel).Add(gtx.Ops)
		if len(before) == 0 && len(after) == 0 {
			return layout.Center.Layout(gtx, a.body("Waiting for stream messages…", colMuted))
		}
		inner := gtx
		inner.Constraints.Min = image.Point{}
		record := func(w layout.Widget) (op.CallOp, D) {
			m := op.Record(gtx.Ops)
			d := w(inner)
			return m.Stop(), d
		}
		place := func(call op.CallOp, y int) {
			t := op.Offset(image.Pt(0, y)).Push(gtx.Ops)
			call.Add(gtx.Ops)
			t.Pop()
		}
		marker, md := record(func(gtx C) D { return a.txnNowMarker(gtx, now) })
		y := (sz.Y - md.Size.Y) / 2
		if len(after) == 0 {
			y = sz.Y - md.Size.Y - gtx.Dp(2)
		}
		top := y
		for i := len(before) - 1; i >= 0 && top > 0; i-- {
			call, d := record(a.txnBlock(before[i]))
			top -= d.Size.Y
			place(call, top)
		}
		place(marker, y)
		bottom := y + md.Size.Y
		for _, rows := range after {
			if bottom >= sz.Y {
				break
			}
			call, d := record(a.txnBlock(rows))
			place(call, bottom)
			bottom += d.Size.Y
		}
		return D{Size: sz}
	})
}

// txnBlock is one transaction's rows.
func (a *App) txnBlock(rows []streamMsg) layout.Widget {
	return func(gtx C) D {
		kids := make([]layout.FlexChild, len(rows))
		for i, m := range rows {
			kids[i] = layout.Rigid(func(gtx C) D {
				return a.msgRow(gtx, m, i == 0, i == len(rows)-1)
			})
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, kids...)
	}
}

// txnNowMarker is a gold rule across the strip with the label set into it.
func (a *App) txnNowMarker(gtx C, label string) D {
	return layout.Inset{Top: unit.Dp(3), Bottom: unit.Dp(3)}.Layout(gtx, func(gtx C) D {
		w := gtx.Constraints.Max.X
		lead := gtx.Dp(12)
		macro := op.Record(gtx.Ops)
		d := a.pixel(unit.Sp(8), label, colGold).Layout(gtx)
		call := macro.Stop()
		h := max(d.Size.Y, gtx.Dp(10))
		rule := max(gtx.Dp(2), 2)
		ry := h/2 - rule/2
		fillRect(gtx.Ops, image.Rect(0, ry, lead, ry+rule), colGold)
		fillRect(gtx.Ops, image.Rect(lead+d.Size.X+2*gtx.Dp(6), ry, w, ry+rule), colGold)
		t := op.Offset(image.Pt(lead+gtx.Dp(6), (h-d.Size.Y)/2)).Push(gtx.Ops)
		call.Add(gtx.Ops)
		t.Pop()
		return D{Size: image.Pt(w, h)}
	})
}
