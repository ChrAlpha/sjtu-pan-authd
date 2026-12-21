package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
	"github.com/coder/websocket"
)

func TestMain(m *testing.M) {
	keepalive = 300 * time.Millisecond
	os.Exit(m.Run())
}

func lock(base string, run func(context.Context) error) error {
	return space.WithBisyncLock(context.Background(), base, nil, run)
}

func idle(context.Context) error { return nil }

// Wait for authd to notice a holder that left without releasing.
func eventuallyFree(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(4 * keepalive)
	for lock(base, idle) != nil {
		if time.Now().After(deadline) {
			t.Fatal("lock was not released")
		}
		time.Sleep(keepalive / 10)
	}
}

func TestBisyncLock(t *testing.T) {
	f := setup(t)
	login(t, f.service)
	server := httptest.NewServer(f.service.Handler())
	defer server.Close()

	err := lock(server.URL, func(ctx context.Context) error {
		if err := lock(server.URL, func(context.Context) error {
			t.Error("admitted a concurrent bisync")
			return nil
		}); err == nil || !strings.Contains(err.Error(), "another bisync") {
			t.Error("contender not rejected", err)
		}
		req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/v1/bisync-lock", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusConflict {
			t.Error("contender reached the upgrade", err)
		} else {
			res.Body.Close()
		}
		res, err := http.Get(server.URL + "/v1/space-token")
		if err != nil || res.StatusCode != http.StatusOK {
			t.Error("lock blocked token issuance", err)
		} else {
			res.Body.Close()
		}
		// The lock outlives several keepalive rounds.
		select {
		case <-ctx.Done():
			t.Error("lock lost while held")
		case <-time.After(4 * keepalive):
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Every way a run ends releases the lock before WithBisyncLock returns.
	failure := errors.New("rclone failed")
	if err := lock(server.URL, func(context.Context) error { return failure }); !errors.Is(err, failure) {
		t.Fatal("callback error lost", err)
	}
	if err := lock(server.URL, idle); err != nil {
		t.Fatal("callback error kept the lock", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	err = space.WithBisyncLock(ctx, server.URL, nil, func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	if err := lock(server.URL, idle); err != nil {
		t.Fatal("cancellation kept the lock", err)
	}
}

func TestBisyncLockHolderLost(t *testing.T) {
	f := setup(t)
	server := httptest.NewServer(f.service.Handler())
	defer server.Close()
	for name, leave := range map[string]func(*websocket.Conn){
		"disconnect": func(ws *websocket.Conn) { ws.CloseNow() },
		// Keep TCP open but never read, so authd's pings go unanswered.
		"partition": func(*websocket.Conn) {},
	} {
		t.Run(name, func(t *testing.T) {
			ws, _, err := websocket.Dial(t.Context(), server.URL+"/v1/bisync-lock", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			if lock(server.URL, idle) == nil {
				t.Fatal("admitted a second holder")
			}
			leave(ws)
			eventuallyFree(t, server.URL)
		})
	}
}
