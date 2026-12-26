package nats

import "strings"

// browserDialable reports whether a browser can dial rawURL: over a WebSocket
// only, and from an https page (securePage) only over TLS (mixed content). It
// is not in transport_js.go so that it can be tested.
func browserDialable(securePage bool, rawURL string) bool {
	s := strings.ToLower(strings.TrimSpace(rawURL))
	if strings.HasPrefix(s, "wss://") {
		return true
	}
	return !securePage && strings.HasPrefix(s, "ws://")
}
