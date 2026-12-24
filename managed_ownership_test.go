package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func checkOwnershipRetry(t *testing.T, f *fixture) {
	t.Helper()
	err := f.run(options{})
	const target = "Sync/moved.txt"
	_, committed := f.cloud.files[target]
	_, pending := f.cloud.uploads[target]
	if err != errBoundary || committed || pending {
		t.Fatalf("retry after move: %v, committed=%v, pending=%v", err, committed, pending)
	}
}

func TestManagedOwnershipPartial(t *testing.T) {
	for _, fault := range []string{"locked", "unreadable"} {
		t.Run(fault, func(t *testing.T) {
			f := newFixture(t, "Recovery")
			f.must(options{resync: true})
			p := f.profile()
			before := get(t, p.dir, "stage-1.json")
			put(t, f.root, "Recovery/new.txt", "sensitive-Recovery")
			if fault == "locked" {
				delete(f.keys, "recovery")
			} else {
				f.cloud.files["Sync/Recovery/unreadable"] = []byte("unknown")
			}
			if err := f.run(options{}); err != errPartial || get(t, p.dir, "stage-1.json") != before {
				t.Fatalf("failed vault advanced its checkpoint or returned %v", err)
			}
			if err := os.Rename(filepath.Join(f.root, "Recovery", "new.txt"), filepath.Join(f.root, "moved.txt")); err != nil {
				t.Fatal(err)
			}
			checkOwnershipRetry(t, f)
		})
	}
}

func TestManagedOwnershipDuringInspection(t *testing.T) {
	for _, kind := range []string{"file", "directory", "resync"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, "Recovery")
			if kind == "resync" {
				f.cloud.files["Sync/ordinary.txt"] = []byte("cloud")
			}
			f.must(options{resync: true})
			p := f.profile()
			src, dst := "Recovery/nested/private.txt", "moved.txt"
			switch kind {
			case "file":
				// Same contents, new ID since the last successful vault checkpoint.
				put(t, f.root, "Recovery/tmp", get(t, f.root, src))
				if err := os.Rename(filepath.Join(f.root, "Recovery", "tmp"), filepath.Join(f.root, src)); err != nil {
					t.Fatal(err)
				}
			case "directory":
				src, dst = "Recovery/nested", "private-folder"
			case "resync":
				dst = "ordinary.txt"
			}
			put(t, f.root, "pending", "ordinary change")
			var moved, sent atomic.Bool
			f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
				// The first root listing follows inspection of the ordinary local files.
				if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/space/Sync") && !r.URL.Query().Has("info") && moved.CompareAndSwap(false, true) {
					if err := os.Rename(filepath.Join(f.root, src), filepath.Join(f.root, dst)); err != nil {
						t.Error(err)
					}
				}
				if r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/Sync/"+dst) {
					sent.Store(true)
				}
				return f.cloud.RoundTrip(r)
			})
			err := f.run(options{resync: kind == "resync"})
			if !moved.Load() || err != errBoundary || sent.Load() || f.cloud.dirs["Sync/"+dst] {
				t.Errorf("move during inspection: %v, moved=%v, upstream PUT=%v", err, moved.Load(), sent.Load())
			}
			for name, data := range treeContents(t, p.backupDir(0)) {
				if strings.Contains(data, "sensitive-Recovery") {
					t.Errorf("protected bytes in ordinary backup %s", name)
				}
			}
			if kind == "resync" && get(t, f.root, dst) != "sensitive-Recovery" {
				t.Error("resync overwrote the moved protected file")
			}
			if kind != "file" {
				return
			}
			for name, data := range treeContents(t, p.state) {
				if strings.HasPrefix(name, "run-") && strings.Contains(data, dst) {
					t.Errorf("protected name in retained work %s", name)
				}
			}
			f.c.transport = f.cloud
			put(t, f.root, src, "replacement")
			checkOwnershipRetry(t, f)
		})
	}
}
