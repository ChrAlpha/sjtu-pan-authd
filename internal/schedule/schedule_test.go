package schedule

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func write(t *testing.T, root string, n int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "edit"), []byte(strings.Repeat("a", n)), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDebounceAndPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start := time.Now()
		ctx, stop := context.WithCancel(t.Context())
		var runs []time.Duration
		go func() {
			err := Run(ctx, dir, 10*time.Second, 5*time.Minute, func(context.Context) time.Duration {
				runs = append(runs, time.Since(start))
				return 0
			})
			if err != context.Canceled {
				t.Errorf("watch stopped with %v", err)
			}
		}()
		time.Sleep(500 * time.Millisecond)
		for i := 1; i <= 3; i++ {
			write(t, dir, i)
			time.Sleep(3 * time.Second)
		}
		time.Sleep(5*time.Minute + 8*time.Second)
		stop()
		synctest.Wait()
		want := []time.Duration{0, 17 * time.Second, 5*time.Minute + 17*time.Second}
		if !slices.Equal(runs, want) {
			t.Fatalf("attempts %v, want %v", runs, want)
		}
	})
}

func TestContinuousEdits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		ctx, stop := context.WithCancel(t.Context())
		start := time.Now()
		var runs []time.Duration
		go func() {
			Run(ctx, dir, 10*time.Second, 5*time.Minute, func(context.Context) time.Duration {
				runs = append(runs, time.Since(start))
				return 0
			})
		}()
		time.Sleep(500 * time.Millisecond)
		for i := 1; i <= 64; i++ {
			write(t, dir, i)
			time.Sleep(time.Second)
		}
		stop()
		synctest.Wait()
		if !slices.Equal(runs, []time.Duration{0, 61 * time.Second}) {
			t.Errorf("continuous edits delayed sync: %v", runs)
		}
	})
}

func TestEditDuringTransferAndWriteback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start := time.Now()
		ctx, stop := context.WithTimeout(t.Context(), 60*time.Second)
		defer stop()
		var runs []time.Duration
		go func() {
			time.Sleep(500 * time.Millisecond)
			write(t, dir, 1)
		}()
		Run(ctx, dir, 10*time.Second, 5*time.Minute, func(context.Context) time.Duration {
			runs = append(runs, time.Since(start))
			time.Sleep(time.Second)
			if len(runs) > 1 {
				write(t, dir, len(runs))
			}
			return 0
		})
		if !slices.Equal(runs, []time.Duration{0, 11 * time.Second}) {
			t.Errorf("lost edit or feedback loop: %v", runs)
		}
	})
}

func TestRetryAndReview(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start := time.Now()
		ctx, stop := context.WithTimeout(t.Context(), 66*time.Second)
		defer stop()
		var runs []time.Duration
		go func() {
			time.Sleep(time.Second)
			write(t, dir, 1)
			time.Sleep(29750 * time.Millisecond)
			write(t, dir, 2)
		}()
		Run(ctx, dir, 2*time.Second, 15*time.Second, func(context.Context) time.Duration {
			runs = append(runs, time.Since(start))
			switch len(runs) {
			case 1:
				return 30 * time.Second
			case 3:
				return -1
			default:
				return 0
			}
		})
		if !slices.Equal(runs, []time.Duration{0, 30 * time.Second, 33 * time.Second, 48 * time.Second, 63 * time.Second}) {
			t.Errorf("retry/review attempts %v", runs)
		}
	})
}

func TestWake(t *testing.T) {
	start := time.Now()
	next := start.Add(time.Minute)
	wake := start.UTC().Add(30 * time.Second)
	if !catchUp(start, wake, next, 0) || catchUp(start, wake, next, time.Minute) || !catchUp(start, wake.Add(time.Minute), next, time.Minute) {
		t.Fatal("wake should trigger a check while respecting backoff")
	}
}
