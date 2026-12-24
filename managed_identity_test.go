package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

func TestManagedIdentityDirectory(t *testing.T) {
	f := newFixture(t, "Recovery")
	const root = "/api/v1/directory/lib/space/Sync"
	var changed string
	var writes atomic.Int32
	f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		resp, err := f.cloud.RoundTrip(r)
		if err != nil || !r.URL.Query().Has("info") {
			return resp, err
		}
		var body string
		switch r.URL.Path {
		case root:
			body = `{"type":"dir","inode":123}`
			if changed == root {
				body = `{"type":"dir","inode":456}`
			}
		case root + "/Recovery":
			body = `{"type":"dir","creationTime":"2026-01-01T00:00:00Z"}`
			if changed == root+"/Recovery" {
				body = `{"type":"dir","creationTime":"2026-01-02T00:00:00Z"}`
			}
		default:
			return resp, nil
		}
		resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader(body))
		resp.ContentLength = int64(len(body))
		return resp, nil
	})
	f.must(options{resync: true})
	f.must(options{})
	writes.Store(0)
	put(t, f.root, "pending", "unpublished")
	for _, dir := range []string{root, root + "/Recovery"} {
		changed = dir
		if err := f.run(options{}); err != errBoundary || writes.Load() != 0 {
			t.Fatalf("replaced remote directory %s: %v, %d writes", dir, err, writes.Load())
		}
	}
}

func TestManagedIdentityOnRefresh(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	put(t, f.root, "pending", "unpublished")
	var refreshed, crossed atomic.Bool
	f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || strings.Contains(r.URL.Path, "/lib/other/") {
			crossed.Store(true)
		}
		if r.URL.Host == "pan.sjtu.edu.cn" {
			// Force an otherwise fresh token through the normal reissue path.
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"code":"InvalidAccessToken"}`))}, nil
		}
		resp, err := f.cloud.RoundTrip(r)
		if err != nil || r.URL.Path != "/v1/space-token" || r.Header.Get("Cache-Control") != "no-cache" {
			return resp, err
		}
		defer resp.Body.Close()
		var tok space.Token
		if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
			return nil, err
		}
		tok.SpaceID = "other"
		body, err := json.Marshal(tok)
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		refreshed.Store(true)
		return resp, nil
	})
	if err := f.run(options{}); err != errBoundary || !refreshed.Load() || crossed.Load() {
		t.Fatalf("changed space: %v, refreshed=%t, issued mutation or crossed spaces=%t", err, refreshed.Load(), crossed.Load())
	}
}

func TestManagedIdentityDeepPreview(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	p := f.profile()
	var cp checkpoint
	if err := readJSON(filepath.Join(p.dir, "stage-1.json"), &cp); err != nil {
		t.Fatal(err)
	}
	object := "Sync/Recovery/" + cp.Files["nested/private.txt"].CipherPath
	var read, write atomic.Bool
	f.c.transport = lockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			write.Store(true)
		}
		if r.URL.Host == "objects.test" && r.URL.Query().Get("file") == object {
			read.Store(true)
		}
		return f.cloud.RoundTrip(r)
	})
	f.cloud.stats = nil
	f.must(options{})
	warm := f.cloud.stats["Recovery"]
	if read.Load() || warm.Downloads != 1 {
		t.Fatalf("warm read missed cache: %+v", warm)
	}
	files := maps.Clone(f.cloud.files)
	plain, vault := get(t, p.dir, "stage-0.json"), get(t, p.dir, "stage-1.json")
	f.cloud.stats = nil
	f.must(options{dry: true, verify: true})
	deep := f.cloud.stats["Recovery"]
	if !read.Load() || deep.Bytes < warm.Bytes+len(files[object]) {
		t.Fatalf("deep audit did not read unchanged non-marker: warm=%+v deep=%+v", warm, deep)
	}
	if write.Load() || !maps.EqualFunc(files, f.cloud.files, bytes.Equal) || plain != get(t, p.dir, "stage-0.json") || vault != get(t, p.dir, "stage-1.json") {
		t.Fatal("read-only audit wrote remotely or published a checkpoint")
	}
}
