// Package auth keeps the jAccount session on the authd host.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

var (
	errSpace = errors.New("different personal space")
	errSave  = errors.New("could not save login")
)

type Service struct {
	path      string
	transport http.RoundTripper

	mu      sync.Mutex
	session session
	token   space.Token

	bisync atomic.Bool
}

func Open(path string, transport http.RoundTripper) (*Service, error) {
	s := &Service{path: path, transport: transport}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, &s.session) != nil || s.session.SpaceID == "" || s.session.LibraryID == "" || s.session.UserToken == "" {
		return nil, fmt.Errorf("invalid session in %s", path)
	}
	return s, nil
}

func save(path string, next session) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".session-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(next)
	if closeErr := f.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

// Publish credentials together, after validation and durable replacement.
// Never switch the drive beneath ongoing sync jobs.
func (s *Service) install(next session, t space.Token) error {
	if s.session.SpaceID != "" && (t.SpaceID != s.session.SpaceID || t.LibraryID != s.session.LibraryID) {
		return errSpace
	}
	next.LibraryID, next.SpaceID = t.LibraryID, t.SpaceID
	if next != s.session {
		if err := save(s.path, next); err != nil {
			return errSave
		}
		s.session = next
	}
	s.token = t
	return nil
}

// Leave the existing session usable while the owner scans.
func (s *Service) signIn(ctx context.Context, show showQR) error {
	var next session
	c := newClient(s.transport, next)
	if err := next.login(ctx, c, show); err != nil {
		return err
	}
	token, err := next.exchange(ctx, c)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.install(next, token)
}

func (s *Service) current(ctx context.Context, force bool) (space.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.token.Fresh() {
		return s.token, nil
	}
	next := s.session
	c := newClient(s.transport, next)
	var token space.Token
	err := errLogin
	if time.Now().Before(next.UserExpiry) {
		token, err = next.exchange(ctx, c)
	}
	if errors.Is(err, errLogin) && next.AuthCookie != "" {
		if err = next.login(ctx, c, nil); err == nil {
			token, err = next.exchange(ctx, c)
		}
	}
	if err != nil {
		return space.Token{}, err
	}
	if err := s.install(next, token); err != nil {
		return space.Token{}, err
	}
	return token, nil
}
