//go:build js

package webdist

import "errors"

// A page cannot listen for connections: these stubs let the callers compile.

type Server struct{}

func Serve(port int, join func() string, opts Options) (*Server, error) {
	return nil, errors.New("the browser build cannot serve the LAN party page")
}

func (s *Server) Port() int { return 0 }

func (s *Server) Scheme() string { return "http" }

func (s *Server) Close() {}

func Ready() bool { return false }
