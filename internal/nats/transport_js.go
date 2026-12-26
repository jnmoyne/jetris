//go:build js

package nats

import (
	"net"
	neturl "net/url"
	"strings"
	"syscall/js"
	"time"

	"github.com/nats-io/nats.go"
)

// transportOptions makes nats.go speak its protocol over a browser WebSocket,
// wss for a wss:// or tls:// URL and ws for any other. nats.go gets a nats://
// URL so that it does no WebSocket framing of its own.
func transportOptions(rawURL string) (string, []nats.Option) {
	scheme := "ws"
	host := rawURL
	if u, err := neturl.Parse(rawURL); err == nil && u.Host != "" {
		host = u.Host
		if u.Scheme == "wss" || u.Scheme == "tls" {
			scheme = "wss"
		}
	} else if i := strings.Index(rawURL, "://"); i >= 0 {
		host = rawURL[i+3:]
	}
	d := &wsDialer{scheme: scheme, timeout: 10 * time.Second}
	return "nats://" + host, []nats.Option{
		nats.SetCustomDialer(d),
		nats.SkipHostLookup(),          // no DNS in the browser
		nats.IgnoreDiscoveredServers(), // they are TCP ports
	}
}

// Dialable reports whether this build can dial url.
func Dialable(rawURL string) bool {
	return browserDialable(SecurePage(), rawURL)
}

// SecurePage reports whether the page was served over https, where the
// browser refuses ws:// sockets (mixed content).
func SecurePage() bool {
	loc := js.Global().Get("location")
	return loc.Truthy() && loc.Get("protocol").String() == "https:"
}

// wsDialer is a nats.CustomDialer.
type wsDialer struct {
	scheme  string
	timeout time.Duration
}

func (d *wsDialer) Dial(network, address string) (net.Conn, error) {
	return dialWebSocket(d.scheme+"://"+address, d.timeout)
}

// SkipTLSHandshake: with wss:// the browser has done it.
func (d *wsDialer) SkipTLSHandshake() bool { return true }
