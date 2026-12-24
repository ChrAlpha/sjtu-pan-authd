// Package schedule coalesces local changes and remote checks into serial runs.
package schedule

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"
)

// Run attempts a sync on startup and then after local activity or a poll.
// The callback returns zero on success, a positive retry delay on transient
// failures, or a negative duration to wait for the next periodic check. Local
// edits cannot bypass backoff. Both configured intervals must be positive.
func Run(ctx context.Context, root string, debounce, poll time.Duration, attempt func(context.Context) time.Duration) error {
	interval := min(time.Second, max(time.Millisecond, debounce/4))
	previous := snapshot(ctx, root)
	settle := false
	for ctx.Err() == nil {
		retry := attempt(ctx)
		if ctx.Err() != nil {
			break
		}
		next := time.Now().Add(poll)
		if retry > 0 {
			next = time.Now().Add(retry)
		}

		// An edit during a transfer and our own writeback can look the
		// same. Allow one extra pass after such changes, then rely on
		// the next edit or periodic content scan to avoid a feedback loop.
		var first, last time.Time
		current := snapshot(ctx, root)
		settle = retry == 0 && !settle && current != previous
		if settle {
			first = time.Now()
			last = first
		}
		previous = current
		for ctx.Err() == nil {
			now := time.Now()
			if !now.Before(next) {
				settle = false
				break
			}
			if !first.IsZero() && (now.Sub(last) >= debounce || now.Sub(first)/6 >= debounce) {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(min(interval, next.Sub(now))):
			}
			if catchUp(now, time.Now(), next, retry) {
				settle = false
				break
			}
			if retry == 0 {
				current = snapshot(ctx, root)
				if current != previous {
					previous = current
					settle = false
					last = time.Now()
					if first.IsZero() {
						first = last
					}
				}
			}
		}
	}
	return ctx.Err()
}

// Some systems pause monotonic clocks during sleep. Check the wall clock
// too, preserving retry deadlines even if a machine wakes several times.
func catchUp(start, now, next time.Time, retry time.Duration) bool {
	return !now.UTC().Before(next.UTC()) || retry == 0 && now.UTC().Sub(start.UTC()) > 3*time.Second
}

// Metadata polling has no event queue to overflow. A failed walk is a
// different snapshot, so the regular sync preflight reports path failures.
// Content changes that preserve metadata are caught by the periodic sync.
func snapshot(ctx context.Context, root string) [sha256.Size]byte {
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%d %d %d\n", path, info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		return [sha256.Size]byte{}
	}
	return [sha256.Size]byte(h.Sum(nil))
}
