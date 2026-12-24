package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedRelocation(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	parent := t.TempDir()
	if err := os.Rename(f.root, filepath.Join(parent, "Moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.file); err != nil {
		t.Fatal(err)
	}
	put(t, parent, marker, "")
	f.cloud.files["Other/RCLONE_TEST"] = []byte{}
	if err := bisync(t.Context(), []string{"--resync", parent, "Other", f.url}, f.cloud); err != errOverlap {
		t.Fatalf("relocated child: %v", err)
	}
	if err := rejectOverlap(filepath.Join(f.home, "sjtu-pan-authd", "managed"), "", t.TempDir(), "Other"); err != nil {
		t.Fatal(err)
	}
}

func TestManagedMarkerLoss(t *testing.T) {
	for _, when := range []string{"directory", "after-inspection", "before-confirm"} {
		t.Run(when, func(t *testing.T) {
			f := newFixture(t, "Recovery")
			f.must(options{resync: true})
			put(t, f.root, "pending", "edit")
			var cp checkpoint
			if err := readJSON(filepath.Join(f.profile().dir, "stage-1.json"), &cp); err != nil {
				t.Fatal(err)
			}
			key := "Sync/Recovery/" + cp.Files[marker].CipherPath
			if when == "directory" {
				delete(f.cloud.files, key)
				f.cloud.dirs = map[string]bool{strings.TrimSuffix(key, "/"): true}
			}
			f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
				resp, err := f.cloud.RoundTrip(r)
				if when == "after-inspection" && r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/space/Sync") && !r.URL.Query().Has("info") {
					f.cloud.mu.Lock()
					delete(f.cloud.files, key)
					f.cloud.mu.Unlock()
				}
				if when == "before-confirm" && r.Method == "PUT" && r.URL.Host == "objects.test" {
					os.Remove(filepath.Join(f.root, marker))
				}
				return resp, err
			})
			err := f.run(options{})
			if err != errMarker || f.cloud.files["Sync/pending"] != nil {
				t.Fatalf("%s: %v, committed=%v", when, err, f.cloud.files["Sync/pending"] != nil)
			}
		})
	}
}

func TestManagedNestedMarkers(t *testing.T) {
	f := newFixture(t, "Recovery")
	if err := os.Remove(filepath.Join(f.root, "Rime", marker)); err != nil {
		t.Fatal(err)
	}
	if err := f.run(options{resync: true}); err == nil {
		t.Fatal("missing nested access file accepted")
	}
}

func TestManagedFailedStartup(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	p := f.profile()
	var previous report
	if readJSON(p.statusFile(), &previous) != nil || previous.Result != "ok" {
		t.Fatal("missing successful attempt")
	}
	// Suppress native desktop notifications in this isolated failure test.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, failure := range []error{errConfig, errBoundary} {
		if failure == errConfig {
			if err := os.Remove(f.file); err != nil {
				t.Fatal(err)
			}
		} else {
			put(t, f.home, "sync.toml", f.config)
			if err := os.Rename(f.root, f.root+"-moved"); err != nil {
				t.Fatal(err)
			}
		}
		if err := watchOrStatus(ctx, "watch", f.file, f.cloud); err != failure {
			t.Fatal(err)
		}
		var current report
		if readJSON(p.statusFile(), &current) != nil || current.Result != failure.Error() || !current.Attempt.After(previous.Attempt) || current.Phases[0].Result == "ok" || !current.Phases[0].LastSuccess.Equal(*previous.Phases[0].LastSuccess) {
			t.Fatal("failed startup left stale status or dropped last success")
		}
	}
}
