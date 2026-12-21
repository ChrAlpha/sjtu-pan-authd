package space

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// keepalive bounds how long a partitioned holder keeps running.
var keepalive = 10 * time.Second

var errLost = errors.New("lost the bisync lock held by authd")

// WithBisyncLock runs run while holding the bisync lock that authd at base
// grants to one client of the personal space at a time. run is never called
// unless the lock was granted, and its context is canceled when the lock is
// lost. A nil result means authd confirmed the release.
//
// The lock only orders managed bisync runs. It does not fence other WebDAV
// clients or storage writes, and a network partition is detected only after
// a missed ping.
func WithBisyncLock(ctx context.Context, base string, transport http.RoundTripper, run func(context.Context) error) error {
	interval := keepalive
	c := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ws, res, err := websocket.Dial(ctx, base+"/v1/bisync-lock", &websocket.DialOptions{HTTPClient: c})
	if err != nil {
		if res == nil {
			return errors.New("cannot reach authd")
		}
		switch res.StatusCode {
		case http.StatusConflict:
			return errors.New("another bisync is running for this personal space")
		case http.StatusForbidden:
			return errors.New("authd denied access to this node")
		default:
			return errors.New("authd did not grant the bisync lock")
		}
	}
	defer ws.CloseNow()

	held, lose := context.WithCancelCause(ctx)
	defer lose(nil)
	// authd sends no messages, only its close frame after a release.
	closed := make(chan error, 1)
	go func() {
		_, _, err := ws.Read(context.Background())
		lose(errLost)
		closed <- err
	}()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-held.Done():
				return
			case <-ticker.C:
			}
			ping, done := context.WithTimeout(held, interval)
			err := ws.Ping(ping)
			done()
			if err != nil && held.Err() == nil {
				lose(errLost)
				ws.CloseNow()
				return
			}
		}
	}()

	err = run(held)
	if context.Cause(held) == errLost {
		return errLost
	}
	// Release even after cancellation so a following run is admitted.
	release, done := context.WithTimeout(context.WithoutCancel(ctx), interval)
	defer done()
	if ws.Write(release, websocket.MessageText, []byte("release")) != nil {
		return errors.Join(err, errLost)
	}
	select {
	case cerr := <-closed:
		if websocket.CloseStatus(cerr) != websocket.StatusNormalClosure {
			return errors.Join(err, errLost)
		}
	case <-release.Done():
		return errors.Join(err, errLost)
	}
	return err
}
