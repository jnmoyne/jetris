//go:build js

package nats

import "errors"

// ErrNoEmbeddedServer: a browser cannot listen on a socket.
var ErrNoEmbeddedServer = errors.New("the embedded NATS server is not available in the browser")

func StartEmbeddedServer(storeDir string, port, wsPort int) (EmbeddedServer, error) {
	return nil, ErrNoEmbeddedServer
}

func LanIP() string { return "" }
