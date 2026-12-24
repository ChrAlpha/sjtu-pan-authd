package main

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type lockTransport func(*http.Request) (*http.Response, error)

func (fn lockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// Keep the real authd websocket and both DAV paths. Pause only the first
// vault's object upload, after the ordinary change was already confirmed.
func TestManagedLockAcrossStages(t *testing.T) {
	a := newFixture(t, "Recovery", "Archive")
	a.must(options{resync: true})
	b := a.device()
	put(t, b.root, "Archive/"+marker, get(t, a.root, "Archive/"+marker))
	other := b.profile()
	p := a.profile()
	before := maps.Clone(a.cloud.files)
	last := get(t, p.dir, "stage-1.json")
	put(t, a.root, "ordinary", "committed")
	put(t, a.root, "Recovery/new", "interrupted")
	put(t, a.root, "Archive/new", "later")

	stall := &stalledUpload{testCloud: a.cloud, started: make(chan struct{}), stopped: make(chan struct{})}
	var socket io.Closer
	var upgrades int
	a.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "objects.test" && upgrades == 1 && r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/Sync/Recovery/") {
			return stall.RoundTrip(r)
		}
		resp, err := a.cloud.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusSwitchingProtocols {
			socket = resp.Body
			upgrades++
		}
		return resp, err
	})
	const retry = 5 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	done := make(chan struct{})
	var result error
	var delay time.Duration
	go func() {
		defer close(done)
		result, delay = a.c.attempt(ctx, a.file, options{}, retry)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-stall.started:
	case <-done:
		t.Fatalf("ended before the encrypted upload: %v", result)
	case <-ctx.Done():
		t.Fatal("encrypted upload did not start")
	}
	if upgrades != 1 || string(a.cloud.files["Sync/ordinary"]) != "committed" {
		t.Fatalf("expected one lease and a completed ordinary stage, got %d upgrades", upgrades)
	}
	if err, wait := a.c.attempt(ctx, a.file, options{}, retry); err != errBusy || wait != retry {
		t.Fatalf("concurrent local trigger: %v, wait %v", err, wait)
	}
	issued := a.cloud.issued
	// Use the other device's resolved profile without changing the process
	// environment while the first client and its rclone child are active.
	second := report{Phases: make([]phaseStatus, 1+len(other.paths))}
	if err := b.c.run(ctx, other, options{resync: true}, &second); err != errBusy || issued != a.cloud.issued {
		t.Fatalf("second device got %v, tokens issued %d", err, a.cloud.issued-issued)
	}

	// Break the live transport, without canceling the parent context.
	socket.Close()
	select {
	case <-stall.stopped:
	case <-ctx.Done():
		t.Fatal("upload survived disconnection")
	}
	<-done
	if ctx.Err() != nil || result != errNetwork || delay != retry {
		t.Fatalf("after lock loss: %v, wait %v", result, delay)
	}
	before["Sync/ordinary"] = []byte("committed")
	if !maps.EqualFunc(before, a.cloud.files, bytes.Equal) || len(a.cloud.uploads) != 0 || get(t, p.dir, "stage-1.json") != last {
		t.Fatal("lost lock advanced the failed stage, continued writes, or discarded prior progress")
	}
	var rep report
	if readJSON(p.statusFile(), &rep) != nil || rep.Retry == nil || rep.Result != errNetwork.Error() || len(rep.Phases) != 3 || rep.Phases[0].Result != "ok" || rep.Phases[2].Result != "pending" {
		t.Fatal("lost lock or skipped stage not visible in status")
	}
	a.must(options{})
	if upgrades != 2 {
		t.Fatalf("successful retry did not use one shared lock, total upgrades %d", upgrades)
	}
	b.must(options{resync: true})
	if get(t, b.root, "Recovery/new") != "interrupted" || get(t, b.root, "Archive/new") != "later" || a.cloud.stats[""].Uploads != 1 {
		t.Fatal("retry failed to converge or replayed the committed ordinary upload")
	}
}

func TestManagedLockRecovery(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	p := f.profile()
	put(t, f.root, "pending", "offline")
	f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "pan.sjtu.edu.cn" {
			return nil, io.ErrUnexpectedEOF
		}
		return f.cloud.RoundTrip(r)
	})
	const retry = 10 * time.Second
	if err, wait := f.c.attempt(t.Context(), f.file, options{}, retry); err != errNetwork || wait != retry {
		t.Fatalf("storage outage: %v, wait %v", err, wait)
	}
	f.c.transport = f.cloud
	put(t, p.dir, "stage-1.json", "{}")
	if err, wait := f.c.attempt(t.Context(), f.file, options{}, retry); err != errState || wait >= 0 {
		t.Fatalf("damaged checkpoint: %v, wait %v", err, wait)
	}
	f.must(options{dry: true, resync: true})
	if _, ok := f.cloud.files["Sync/pending"]; ok || get(t, p.dir, "stage-1.json") != "{}" {
		t.Fatal("unapproved rebuild or write")
	}
	f.must(options{resync: true})
	if string(f.cloud.files["Sync/pending"]) != "offline" || f.cloud.stats["Recovery"].Uploads != 0 {
		t.Fatal("recovery lost the pending change or re-encrypted unchanged files")
	}
	if err := os.Remove(filepath.Join(f.root, "pending")); err != nil {
		t.Fatal(err)
	}
	if err, wait := f.c.attempt(t.Context(), f.file, options{}, retry); err != errDelete || wait >= 0 {
		t.Fatalf("unapproved deletion: %v, wait %v", err, wait)
	}
	f.must(options{dry: true, maxDelete: 100})
	if string(f.cloud.files["Sync/pending"]) != "offline" {
		t.Fatal("deletion propagated before approval")
	}
	f.must(options{maxDelete: 100})
	if _, ok := f.cloud.files["Sync/pending"]; ok {
		t.Fatal("approved deletion failed")
	}
}

func TestManagedLockVaultOutage(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "objects.test" && r.Method == http.MethodGet {
			return nil, io.ErrUnexpectedEOF
		}
		return f.cloud.RoundTrip(r)
	})
	const retry = 10 * time.Second
	if err, wait := f.c.attempt(t.Context(), f.file, options{}, retry); err != errNetwork || wait != retry {
		t.Fatalf("object outage: %v, wait %v", err, wait)
	}
	f.c.transport = f.cloud
	f.must(options{})
}

type interruptedBody struct{ io.ReadCloser }

func (interruptedBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestManagedLockInterruptedBody(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	put(t, f.root, "pending", "edit")
	f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := f.cloud.RoundTrip(r)
		if err == nil && r.URL.Host == "objects.test" && r.Method == "GET" {
			resp.Body = interruptedBody{resp.Body}
		}
		return resp, err
	})
	if err, delay := f.c.attempt(t.Context(), f.file, options{}, 5*time.Second); err != errNetwork || delay != 5*time.Second || f.cloud.files["Sync/pending"] != nil {
		t.Fatalf("truncated response: %v, %v, uploaded=%v", err, delay, f.cloud.files["Sync/pending"] != nil)
	}
}

func TestManagedMoveBeforeUpload(t *testing.T) {
	for _, when := range []string{"atomic-save", "during-scan"} {
		t.Run(when, func(t *testing.T) {
			f := newFixture(t, "Recovery")
			f.must(options{resync: true})
			src := filepath.Join(f.root, "Recovery", "nested", "private.txt")
			moved := filepath.Join(f.root, "moved.txt")
			move := func() {
				if err := os.Rename(src, moved); err != nil {
					t.Fatal(err)
				}
				put(t, f.root, "Recovery/nested/private.txt", "replacement")
			}
			if when == "atomic-save" {
				put(t, f.root, "Recovery/tmp", "sensitive-Recovery")
				if err := os.Rename(filepath.Join(f.root, "Recovery", "tmp"), src); err != nil {
					t.Fatal(err)
				}
				f.must(options{})
				move()
			} else {
				put(t, f.root, "ordinary", "change")
			}
			checks := 0
			var requests atomic.Int32
			f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
				if when == "during-scan" && strings.HasSuffix(r.URL.Path, "/Sync/RCLONE_TEST") && r.URL.Query().Has("info") {
					checks++
					if checks == 2 {
						move()
					}
				}
				if r.Method != "GET" && strings.HasSuffix(r.URL.Path, "/moved.txt") {
					requests.Add(1)
				}
				return f.cloud.RoundTrip(r)
			})
			err := f.run(options{})
			if err != errBoundary || requests.Load() != 0 || f.cloud.files["Sync/moved.txt"] != nil || f.cloud.uploads["Sync/moved.txt"] != nil {
				t.Fatalf("move not blocked before transfer: %v, %d upstream writes", err, requests.Load())
			}
		})
	}
}
