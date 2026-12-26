package nats

import "net"

// EmbeddedServer is the part of *natsserver.Server the app needs, so that the
// browser build does not link nats-server.
type EmbeddedServer interface {
	Addr() net.Addr
	// WebsocketURL names the bind address and the WebSocket port, 0 if
	// there is none.
	WebsocketURL() string
	ID() string
	Shutdown()
}
