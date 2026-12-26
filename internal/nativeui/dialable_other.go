//go:build !js

package nativeui

// The desktop dials every scheme, so only addURLHint is ever shown. The others
// keep login.go the same in both builds, and serve the tests that stand in a
// browser-like dialable.
const (
	addURLHint     = "nats://host:4222"
	undialableHint = "needs ws:// or wss://"
	undialableErr  = "a browser can only dial ws:// or wss:// URLs"
)
