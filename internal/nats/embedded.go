//go:build !js

package nats

import (
	"fmt"
	"net"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

// StartEmbeddedServer runs a JetStream nats-server in this process, storing
// under storeDir and listening on every interface at port and, unless wsPort
// is 0, for the browser build's WebSockets at wsPort (no TLS: a LAN party has
// no certificates). It returns once the server accepts connections. Port -1
// is a free one.
func StartEmbeddedServer(storeDir string, port, wsPort int) (*natsserver.Server, error) {
	opts := &natsserver.Options{
		Host:      "0.0.0.0",
		Port:      port,
		JetStream: true,
		StoreDir:  storeDir,
	}
	if wsPort != 0 {
		opts.Websocket = natsserver.WebsocketOpts{Host: "0.0.0.0", Port: wsPort, NoTLS: true}
	}
	s, err := natsserver.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("embedded nats-server: %w", err)
	}
	s.Start()
	if !s.ReadyForConnections(5 * time.Second) {
		s.Shutdown()
		if wsPort != 0 {
			return nil, fmt.Errorf("embedded nats-server not ready (are ports %d and %d already in use?)", port, wsPort)
		}
		return nil, fmt.Errorf("embedded nats-server not ready (is port %d already in use?)", port)
	}
	return s, nil
}

// LanIP returns the machine's IPv4 address on the local network, for other
// players to dial: the one that routes outward (the UDP dial sends nothing),
// else the first of the interfaces', else loopback.
func LanIP() string {
	if conn, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		ip, _ := conn.LocalAddr().(*net.UDPAddr)
		conn.Close()
		if ip != nil && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			return ip.IP.To4().String()
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() {
				if v4 := ipn.IP.To4(); v4 != nil {
					return v4.String()
				}
			}
		}
	}
	return "127.0.0.1"
}
