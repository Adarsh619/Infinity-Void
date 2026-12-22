// Package health tells an orchestrator such as Kubernetes how a program is
// doing, on a port that is open before the program has a config.
package health

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// Server answers /healthz (the process is up) and /readyz (send it traffic).
type Server struct {
	srv *http.Server // nil = off
	why atomic.Pointer[string]
}

// Start listens on addr; "" turns the server off, and its methods do nothing.
// It isn't ready until Ready is called.
func Start(addr string) (*Server, error) {
	s := &Server{}
	s.NotReady("waiting for a config")
	if addr == "" {
		return s, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("-health-listen: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if why := *s.why.Load(); why != "" {
			http.Error(w, why, http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	s.srv = &http.Server{Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

// Ready makes /readyz answer 200.
func (s *Server) Ready() { s.NotReady("") }

// NotReady makes /readyz answer 503 with reason.
func (s *Server) NotReady(reason string) { s.why.Store(&reason) }

// Close stops the server.
func (s *Server) Close() error {
	if s.srv == nil {
		return nil
	}
	return s.srv.Close()
}
