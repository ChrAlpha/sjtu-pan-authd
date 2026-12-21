package space

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestMain(m *testing.M) {
	keepalive = 300 * time.Millisecond
	os.Exit(m.Run())
}

// lockServer grants every request and passes the connection to hold.
func lockServer(t *testing.T, hold func(context.Context, *websocket.Conn)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/bisync-lock" {
			t.Error("incorrect lock request", r.URL)
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		hold(r.Context(), ws)
	}))
	t.Cleanup(server.Close)
	return server
}

// release mimics authd: it records the release before acknowledging it.
func release(released *atomic.Int32) func(context.Context, *websocket.Conn) {
	return func(ctx context.Context, ws *websocket.Conn) {
		typ, b, err := ws.Read(ctx)
		if err != nil || typ != websocket.MessageText || string(b) != "release" {
			return
		}
		released.Add(1)
		ws.Close(websocket.StatusNormalClosure, "")
	}
}

func TestBisyncLockRelease(t *testing.T) {
	var released atomic.Int32
	server := lockServer(t, release(&released))
	var runs int
	err := WithBisyncLock(t.Context(), server.URL, nil, func(ctx context.Context) error {
		runs++
		// Survive several keepalive rounds.
		select {
		case <-ctx.Done():
			t.Error("lock lost while held")
		case <-time.After(4 * keepalive):
		}
		if released.Load() != 0 {
			t.Error("released before run finished")
		}
		return nil
	})
	if err != nil || runs != 1 || released.Load() != 1 {
		t.Fatal("lock not held and released", err, runs, released.Load())
	}
}

func TestBisyncLockCallbackError(t *testing.T) {
	var released atomic.Int32
	server := lockServer(t, release(&released))
	failure := errors.New("rclone failed")
	err := WithBisyncLock(t.Context(), server.URL, nil, func(context.Context) error { return failure })
	if !errors.Is(err, failure) || errors.Is(err, errLost) || released.Load() != 1 {
		t.Fatal("callback error not returned after release", err, released.Load())
	}
}

func TestBisyncLockCancel(t *testing.T) {
	var released atomic.Int32
	server := lockServer(t, release(&released))
	ctx, cancel := context.WithCancel(t.Context())
	err := WithBisyncLock(ctx, server.URL, nil, func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || released.Load() != 1 {
		t.Fatal("canceled run did not release the lock", err, released.Load())
	}
}

func TestBisyncLockLost(t *testing.T) {
	for name, hold := range map[string]func(context.Context, *websocket.Conn){
		"disconnect": func(ctx context.Context, ws *websocket.Conn) {
			time.Sleep(keepalive / 2)
			ws.CloseNow()
		},
		"close": func(ctx context.Context, ws *websocket.Conn) {
			time.Sleep(keepalive / 2)
			ws.Close(websocket.StatusGoingAway, "")
		},
		"unexpected message": func(ctx context.Context, ws *websocket.Conn) {
			ws.Write(ctx, websocket.MessageText, []byte("release"))
			ws.Read(ctx)
		},
		// Stop reading, so pings go unanswered while TCP stays up.
		"partition": func(ctx context.Context, ws *websocket.Conn) {
			time.Sleep(4 * keepalive)
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := lockServer(t, hold)
			start := time.Now()
			err := WithBisyncLock(t.Context(), server.URL, nil, func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			})
			if !errors.Is(err, errLost) || time.Since(start) > 3*keepalive {
				t.Fatal("lock loss not reported promptly", err, time.Since(start))
			}
		})
	}
}

func TestBisyncLockLostAfterRun(t *testing.T) {
	server := lockServer(t, func(ctx context.Context, ws *websocket.Conn) {
		ws.Read(ctx)
		ws.CloseNow()
	})
	err := WithBisyncLock(t.Context(), server.URL, nil, func(context.Context) error { return nil })
	if !errors.Is(err, errLost) {
		t.Fatal("unconfirmed release reported as success", err)
	}
}

func TestBisyncLockRefused(t *testing.T) {
	var granted atomic.Int32
	grant := lockServer(t, func(context.Context, *websocket.Conn) { granted.Add(1) })
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for _, c := range []struct {
		code int
		want string
	}{
		{http.StatusConflict, "another bisync"},
		{http.StatusForbidden, "denied access"},
		{http.StatusNotFound, "did not grant"}, // authd without bisync support
		{http.StatusFound, "did not grant"},    // never follow to another lock
		{http.StatusOK, "did not grant"},       // not a websocket
		{http.StatusUnauthorized, "did not grant"},
		{0, "cannot reach authd"},
	} {
		base := gone.URL
		if c.code != 0 {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", grant.URL+"/v1/bisync-lock")
				http.Error(w, "private", c.code)
			}))
			defer server.Close()
			base = server.URL
		}
		err := WithBisyncLock(t.Context(), base, nil, func(context.Context) error {
			t.Error("ran without the lock", c.code)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "private") {
			t.Error("unexpected refusal", c.code, err)
		}
	}
	if granted.Load() != 0 {
		t.Fatal("followed a redirected lock request")
	}
}
