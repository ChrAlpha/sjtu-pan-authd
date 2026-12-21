package space

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// Remote returns a node-local cache. Calls after the same rejection share
// the replacement, even when many rclone workers saw the old token fail.
func Remote(base string, transport http.RoundTripper) Source {
	c := &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var mu sync.Mutex
	var current Token
	return func(ctx context.Context, rejected string) (Token, error) {
		mu.Lock()
		defer mu.Unlock()
		if current.Fresh() && current.AccessToken != rejected {
			return current, nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/space-token", nil)
		if err != nil {
			return Token{}, errors.New("invalid authd URL")
		}
		if rejected != "" && rejected == current.AccessToken {
			req.Header.Set("Cache-Control", "no-cache")
			current = Token{}
		}
		res, err := c.Do(req)
		if err != nil {
			return Token{}, errors.New("cannot reach authd")
		}
		defer res.Body.Close()
		switch res.StatusCode {
		case http.StatusUnauthorized:
			return Token{}, errors.New("sign in at " + base + "/_auth")
		case http.StatusForbidden:
			return Token{}, errors.New("authd denied access to this node")
		case http.StatusOK:
		default:
			return Token{}, errors.New("authd could not issue a space token")
		}
		var next Token
		if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&next) != nil || !next.Valid() {
			return Token{}, errors.New("invalid token response from authd")
		}
		current = next
		return current, nil
	}
}
