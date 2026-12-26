package webdist

// Options is how Serve serves the LAN party page.
type Options struct {
	// CertDir is where the page's certificate is kept (LoadOrCreateCert).
	// Without one the page is plain http, and its voice chat listen-only.
	CertDir string
	Hosts   []string // what the page is advertised on, for the certificate
	// WSBackend is the embedded nats-server's WebSocket listener, to which the
	// page's port proxies every upgrade: a browser never asks about a socket's
	// certificate, so the socket has to be on the origin the guest accepted.
	WSBackend string
}
