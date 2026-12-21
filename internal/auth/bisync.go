package auth

import (
	"context"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// keepalive bounds how long a silent holder keeps the bisync lock.
var keepalive = 10 * time.Second

// A managed bisync holds the lock for as long as its websocket lives. A
// contender is turned away before the upgrade. authd releases the lock when
// the holder asks, disconnects or stops answering pings, so no state outlives
// the connection. Token issuance never waits for the lock.
func (s *Service) serveBisyncLock(w http.ResponseWriter, r *http.Request) {
	if !s.bisync.CompareAndSwap(false, true) {
		http.Error(w, "another bisync is running", http.StatusConflict)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.bisync.Store(false)
		return
	}
	err = hold(r.Context(), ws, keepalive)
	// Release before the holder can observe our close frame, so its next run
	// is admitted.
	s.bisync.Store(false)
	if err != nil {
		ws.CloseNow()
		return
	}
	ws.Close(websocket.StatusNormalClosure, "")
}

// hold returns nil once the holder sends its release message, or an error
// when the connection fails or a ping goes unanswered.
func hold(ctx context.Context, ws *websocket.Conn, interval time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			ping, done := context.WithTimeout(ctx, interval)
			err := ws.Ping(ping)
			done()
			if err != nil {
				cancel()
				return
			}
		}
	}()
	_, _, err := ws.Read(ctx)
	return err
}
