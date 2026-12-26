//go:build !js

package webdist

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server serves the browser build to a LAN party.
type Server struct {
	ln     net.Listener
	srv    *http.Server // the page
	plain  *http.Server // with a certificate, http's redirect to it
	scheme string
}

// sniffTimeout is how long a new connection has to show its first byte.
const sniffTimeout = 3 * time.Second

// Serve serves the browser build (Handler) on every interface at port, 0 for a
// free one. join is asked for the party's join link on each request; nil or ""
// is none. On an https port, plain http is redirected.
func Serve(port int, join func() string, opts Options) (*Server, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("http server: %w", err)
	}
	h := Handler(FS(), join)
	if opts.WSBackend != "" {
		h = proxyUpgrades(h, opts.WSBackend)
	}
	s := &Server{ln: ln, scheme: "http", srv: &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}}
	if opts.CertDir == "" {
		go serve(s.srv, ln)
		return s, nil
	}
	cert, err := LoadOrCreateCert(opts.CertDir, opts.Hosts)
	if err != nil {
		ln.Close()
		return nil, fmt.Errorf("LAN party certificate: %w", err)
	}
	s.scheme = "https"
	// HTTP/1.1 only: the proxy cannot hijack an h2 connection.
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
	tlsLn, plainLn := splitListener(ln)
	s.plain = &http.Server{Handler: http.HandlerFunc(redirectHTTPS), ReadHeaderTimeout: 10 * time.Second}
	go serve(s.srv, tls.NewListener(tlsLn, tlsCfg))
	go serve(s.plain, plainLn)
	return s, nil
}

func serve(srv *http.Server, ln net.Listener) {
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		fmt.Println("http server:", err)
	}
}

func (s *Server) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *Server) Scheme() string { return s.scheme }

func (s *Server) Close() {
	s.srv.Close()
	if s.plain != nil {
		s.plain.Close()
	}
	s.ln.Close()
}

// Handler serves the browser build in fsys, or a page saying there is none. A bare
// GET / is redirected to the join link: the address the host reads out loud should
// land a phone there. With a query string, / is the game page.
func Handler(fsys fs.FS, join func() string) http.Handler {
	if !ready(fsys) {
		return http.HandlerFunc(missingBuild)
	}
	files := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		link := ""
		if r.URL.Path == "/" && r.URL.RawQuery == "" && join != nil {
			link = join()
		}
		switch {
		case link != "":
			http.Redirect(w, r, link, http.StatusFound)
		case r.URL.Path == "/" || r.URL.Path == "/index.html":
			serveIndex(w, r, fsys)
		default:
			files.ServeHTTP(w, r)
		}
	})
}

// proxyUpgrades sends every WebSocket upgrade to backend, the rest to next.
func proxyUpgrades(next http.Handler, backend string) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: backend})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWebSocketUpgrade(r) {
			proxy.ServeHTTP(w, r)
		} else {
			next.ServeHTTP(w, r)
		}
	})
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func redirectHTTPS(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusFound)
}

// serveIndex serves index.html without net/http's redirect of it to /.
func serveIndex(w http.ResponseWriter, r *http.Request, fsys fs.FS) {
	data, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(data))
}

func missingBuild(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprint(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Jetris — no browser build</title>
<style>body{margin:0;padding:40px 20px;background:#000;color:#e8f4f2;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}main{max-width:560px;margin:0 auto}h1{font:700 40px/1 ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;letter-spacing:.1em;color:#8fd;text-align:center}code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;color:#5cc8ff}</style></head>
<body><main><h1>JETRIS</h1>
<p>This Jetris build carries no browser version, so there is nothing to play on this page.</p>
<p>The host's copy was built without the WebAssembly build: run <code>scripts/build-wasm.sh</code> and rebuild <code>jetris</code>, or download a release build. Desktop players and agents can still join through the server's <code>nats://</code> address.</p>
</main></body></html>`)
}

// splitListener sorts ln's connections, TLS from plain, into two listeners.
// Closing either closes everything.
func splitListener(ln net.Listener) (tlsLn, plainLn net.Listener) {
	stop := make(chan struct{})
	closeAll := sync.OnceFunc(func() {
		close(stop)
		ln.Close()
	})
	t := &chanListener{Listener: ln, ch: make(chan net.Conn), stop: stop, closeAll: closeAll}
	p := &chanListener{Listener: ln, ch: make(chan net.Conn), stop: stop, closeAll: closeAll}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				closeAll()
				return
			}
			go sniff(c, t, p)
		}
	}()
	return t, p
}

// sniff hands c to the listener its first byte calls for.
func sniff(c net.Conn, tlsLn, plainLn *chanListener) {
	_ = c.SetReadDeadline(time.Now().Add(sniffTimeout))
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}
	dst := plainLn
	if first[0] == 0x16 { // a TLS handshake record
		dst = tlsLn
	}
	select {
	case dst.ch <- &sniffedConn{Conn: c, r: br}:
	case <-dst.stop:
		c.Close()
	}
}

// sniffedConn is a connection whose first bytes are in r's buffer.
type sniffedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *sniffedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// chanListener is one half of a split listener.
type chanListener struct {
	net.Listener
	ch       chan net.Conn
	stop     <-chan struct{}
	closeAll func()
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.stop:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.closeAll()
	return nil
}
