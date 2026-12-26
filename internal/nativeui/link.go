package nativeui

// The NATS link's health. nats.go reconnects on its own, but meanwhile every
// move waits behind the in-flight publish (5 s ack timeout), so the game
// freezes and then catches up in a burst. The HUD's LINK stat explains the
// pause while it lasts.

import (
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
)

// watchLink starts from a healthy link and installs the connection callbacks,
// which nats.go runs on its own goroutine.
func (a *App) watchLink(nc *nats.Conn) {
	a.mu.Lock()
	a.linkDownAt, a.linkErr = time.Time{}, ""
	a.mu.Unlock()
	nc.SetDisconnectErrHandler(func(_ *nats.Conn, err error) { a.linkLost(err) })
	nc.SetReconnectHandler(func(nc *nats.Conn) { a.linkBack(nc.ConnectedUrl()) })
	nc.SetClosedHandler(func(_ *nats.Conn) { a.linkClosed() })
}

func (a *App) linkLost(err error) {
	msg := "connection lost"
	if err != nil {
		msg += ": " + err.Error()
	}
	a.linkDown(msg, " — reconnecting")
}

func (a *App) linkBack(url string) {
	a.mu.Lock()
	down := linkDownFor(a.linkDownAt, time.Now())
	a.linkDownAt, a.linkErr = time.Time{}, ""
	a.mu.Unlock()
	a.linkNote(fmt.Sprintf("reconnected to %s after %s", url, formatLinkDown(down)))
	a.invalidate()
}

// linkClosed: nats.go gave up, or the app closed the connection on the way out.
func (a *App) linkClosed() { a.linkDown("connection closed", "") }

// linkDown starts the outage, or continues it, with msg as its cause.
func (a *App) linkDown(msg, noteSuffix string) {
	a.mu.Lock()
	if a.linkDownAt.IsZero() {
		a.linkDownAt = time.Now()
	}
	a.linkErr = msg
	a.mu.Unlock()
	a.linkNote(msg + noteSuffix)
	a.invalidate()
}

func (a *App) linkNote(text string) {
	a.recordStreamMsg(time.Now(), "link", []byte(text), "")
}

// linkDownFor is how long the link has been down: 0 for a healthy link (zero
// since), never 0 for a down one.
func linkDownFor(since, now time.Time) time.Duration {
	if since.IsZero() {
		return 0
	}
	return max(now.Sub(since), time.Millisecond)
}

// formatSurvived renders a survival time: "3:42", "1:02:03".
func formatSurvived(d time.Duration) string {
	s := max(0, int(d.Round(time.Second).Seconds()))
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// formatLinkDown renders an outage: "3.2s", "42s", "1m05s".
func formatLinkDown(d time.Duration) string {
	s := d.Seconds()
	switch {
	case s < 10:
		return fmt.Sprintf("%.1fs", s)
	case s < 60:
		return fmt.Sprintf("%ds", int(s))
	default:
		return fmt.Sprintf("%dm%02ds", int(s)/60, int(s)%60)
	}
}
