package auth

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

//go:embed login.html
var page []byte

//go:embed login.js
var script []byte

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_auth", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("GET /_auth/login.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Write(script)
	})
	mux.HandleFunc("GET /_auth/status", s.serveToken)
	mux.HandleFunc("POST /_auth", s.serveLogin)
	mux.HandleFunc("GET /v1/space-token", s.serveToken)
	mux.HandleFunc("GET /v1/bisync-lock", s.serveBisyncLock)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func (s *Service) serveToken(w http.ResponseWriter, r *http.Request) {
	token, err := s.current(r.Context(), r.Header.Get("Cache-Control") == "no-cache")
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errLogin) {
			code = http.StatusUnauthorized
		}
		http.Error(w, err.Error(), code)
		return
	}
	if r.URL.Path == "/_auth/status" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(token)
}

type event struct {
	QR    []byte `json:"qr,omitempty"`
	Error string `json:"error,omitempty"`
	Done  bool   `json:"done,omitempty"`
}

// A single POST owns the QR subscription. Closing the tab cancels the scan.
func (s *Service) serveLogin(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	w.Header().Set("Content-Type", "application/x-ndjson")
	stream := json.NewEncoder(w)
	err := s.signIn(ctx, func(img []byte) error {
		if err := stream.Encode(event{QR: img}); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	})
	if err != nil {
		stream.Encode(event{Error: err.Error()})
		return
	}
	stream.Encode(event{Done: true})
}
