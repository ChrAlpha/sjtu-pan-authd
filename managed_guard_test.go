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
	if err := checkOverlap(filepath.Join(f.home, "sjtu-pan-authd", "managed"), "", t.TempDir(), "Other", nil); err != nil {
		t.Fatal(err)
	}
}

func TestManagedMarkerLoss(t *testing.T) {
	for _, when := range []string{
		"directory", "after-inspection", "before-confirm",
		"remote-root-before-confirm", "remote-vault-before-confirm",
	} {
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
			removeRemote := func(name string) {
				f.cloud.mu.Lock()
				delete(f.cloud.files, name)
				f.cloud.mu.Unlock()
			}
			f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
				resp, err := f.cloud.RoundTrip(r)
				if when == "after-inspection" && r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/space/Sync") && !r.URL.Query().Has("info") {
					removeRemote(key)
				}
				if r.Method == "PUT" && r.URL.Host == "objects.test" && r.URL.Path == "/Sync/pending" {
					switch when {
					case "before-confirm":
						os.Remove(filepath.Join(f.root, marker))
					case "remote-root-before-confirm":
						removeRemote("Sync/" + marker)
					case "remote-vault-before-confirm":
						removeRemote(key)
					}
				}
				return resp, err
			})
			err := f.run(options{})
			if _, committed := f.cloud.files["Sync/pending"]; err != errMarker || committed {
				t.Fatalf("%s: %v, committed=%v", when, err, committed)
			}
		})
	}
}

func TestManagedIgnoredHistory(t *testing.T) {
	f := newFixture(t, "Recovery")
	history := filepath.Join(f.root, "rEcOvErY-previous-old")
	if err := os.Mkdir(history, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(history, 0700)
	if _, err := os.ReadDir(history); err == nil {
		t.Skip("mode 000 still permits reading this directory")
	} else if !os.IsPermission(err) {
		t.Fatal(err)
	}
	f.must(options{resync: true})

	// Enroll a disjoint pair in the same registry to trigger the relocation scan.
	other := f.device()
	other.home, other.file = f.home, filepath.Join(f.home, "other.toml")
	other.config = strings.Replace(other.config, "remote = 'Sync'", "remote = 'Other'", 1)
	put(t, other.home, "other.toml", other.config)
	for name, data := range f.cloud.files {
		if rel, ok := strings.CutPrefix(name, "Sync/"); ok {
			f.cloud.files["Other/"+rel] = data
		}
	}
	other.must(options{resync: true})

	put(t, f.root, "pending", "edit")
	f.must(options{})
	if string(f.cloud.files["Sync/pending"]) != "edit" {
		t.Fatal("ordinary edit missing after enrolling second pair")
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
