package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

// Exercise the actual WebDAV client, HTTP listener, token cache and SMH
// adapter together. Only the three remote hosts are simulated.
func TestRclone(t *testing.T) {
	setClientHome(t, t.TempDir())
	binary, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone is not on PATH")
	}
	cloud := &testCloud{t: t, files: map[string][]byte{}}
	srv := httptest.NewServer(protect("", webDAV("https://authd.test", cloud)))
	defer srv.Close()
	run := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary, append([]string{"--config", os.DevNull, "--retries", "1", "--low-level-retries", "1", "--webdav-url", srv.URL + "/", "--webdav-vendor", "other"}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("rclone %v: %v %s", args, err, stderr.String())
		}
		return string(out)
	}
	name := "test #报告%.txt"
	src := ":webdav:" + name
	dst := ":webdav:copy"
	run("sample data", "rcat", src)
	if !strings.Contains(run("", "lsf", ":webdav:"), name) {
		t.Error("file missing from directory")
	}
	run("", "copyto", src, dst)
	run("", "mkdir", ":webdav:Recovery/empty")
	run("", "moveto", dst, ":webdav:Recovery/moved")
	if got := run("", "lsf", "-R", ":webdav:"); !strings.Contains(got, "Recovery/moved") || !strings.Contains(got, "Recovery/empty/") {
		t.Errorf("nested listing: %q", got)
	}
	if got := run("", "cat", "--offset", "2", "--count", "3", ":webdav:Recovery/moved"); got != "mpl" {
		t.Errorf("unexpected range %q", got)
	}
	run("", "deletefile", ":webdav:Recovery/moved")
	if got := run("", "cat", src); got != "sample data" {
		t.Errorf("original changed %q", got)
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if got := cloud.stats["Recovery"]; got.Downloads != 1 || got.Bytes != 3 || got.Uploads != 0 {
		t.Error("unexpected partial download", got)
	}
	if got := cloud.stats[""]; got.Downloads != 1 || got.Bytes != len("sample data") || got.Uploads != 1 {
		t.Error("unexpected full transfer", got)
	}
	if cloud.issued != 1 || cloud.copies != 1 || cloud.moves != 1 || len(cloud.files) != 1 {
		t.Error("unexpected operation counts", cloud.issued, cloud.copies, cloud.moves, len(cloud.files))
	}
}

func TestDAVUpstreamStatus(t *testing.T) {
	setClientHome(t, t.TempDir())
	cloud := &testCloud{t: t, files: map[string][]byte{"a": []byte("hello")}, redirectWrites: true}
	srv := httptest.NewServer(protect("", webDAV("https://authd.test", cloud)))
	defer srv.Close()
	for _, method := range []string{"MKCOL", "DELETE", "MOVE", "COPY", "GET"} {
		req, err := http.NewRequest(method, srv.URL+"/a", nil)
		if err != nil {
			t.Fatal(err)
		}
		if method == "GET" {
			req.Header.Set("Range", "bytes=5-")
		} else {
			req.Header.Set("Destination", "/b")
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if method == "GET" {
			if res.StatusCode != 416 || res.Header.Get("Content-Range") != "bytes */5" || len(body) != 0 {
				t.Errorf("unsatisfiable range returned %d %q and %d bytes", res.StatusCode, res.Header.Get("Content-Range"), len(body))
			}
		} else if res.StatusCode != 502 {
			t.Errorf("redirected %s returned %d", method, res.StatusCode)
		}
	}
}

type traffic struct {
	Requests, Downloads, Bytes, Uploads int
}

type testCloud struct {
	redirectWrites        bool
	missingCRC            string
	mu                    sync.Mutex
	t                     *testing.T
	files                 map[string][]byte
	dirs                  map[string]bool
	stats                 map[string]traffic
	uploads               map[string][]byte
	downloads             int
	root                  string
	issued, copies, moves int
}

func (c *testCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	if local(r.URL.Host) && r.URL.Path == "/v1/bisync-lock" {
		return http.DefaultTransport.RoundTrip(r)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	w := httptest.NewRecorder()
	c.handle(w, r)
	c.recordTraffic(r, w)
	resp := w.Result()
	resp.Request = r
	return resp, nil
}

// Count storage traffic separately from metadata, including partial reads.
// The keys identify the synthetic subtrees used in managed sync tests.
func (c *testCloud) recordTraffic(r *http.Request, w *httptest.ResponseRecorder) {
	var p string
	switch r.URL.Host {
	case "pan.sjtu.edu.cn":
		_, p, _ = strings.Cut(r.URL.Path, "/lib/space/")
	case "objects.test":
		p = r.URL.Query().Get("file")
		if r.Method == http.MethodPut {
			p = strings.TrimPrefix(r.URL.Path, "/")
		}
	default:
		return
	}
	first, _, _ := strings.Cut(strings.TrimPrefix(p, c.root+"/"), "/")
	var key string
	switch {
	case strings.EqualFold(first, "Recovery"):
		key = "Recovery"
	case strings.EqualFold(first, "Archive"):
		key = "Archive"
	case strings.HasPrefix(strings.ToLower(first), "recovery-previous-"):
		key = "history"
	}
	if c.stats == nil {
		c.stats = make(map[string]traffic)
	}
	stats := c.stats[key]
	stats.Requests++
	if w.Code/100 == 2 {
		if r.URL.Host == "objects.test" && r.Method == http.MethodGet {
			stats.Downloads++
			stats.Bytes += w.Body.Len()
		}
		if r.Method == http.MethodPost && r.URL.Query().Has("confirm") {
			stats.Uploads++
		}
	}
	c.stats[key] = stats
}

// Infer parents from the current fixture while retaining empty MKCOLs.
func (c *testCloud) directories() map[string]bool {
	dirs := map[string]bool{"": true}
	add := func(name string) {
		for name != "." && !dirs[name] {
			dirs[name] = true
			name = path.Dir(name)
		}
	}
	add(c.root)
	for d := range c.dirs {
		add(d)
	}
	for file := range c.files {
		add(path.Dir(file))
	}
	return dirs
}

func (c *testCloud) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	enc := json.NewEncoder(w)
	switch {
	case r.URL.Host == "authd.test" || local(r.URL.Host):
		if r.URL.RequestURI() != "/v1/space-token" {
			c.t.Error("file traffic reached authd")
		}
		c.issued++
		enc.Encode(space.Token{LibraryID: "lib", SpaceID: "space", AccessToken: "short", ExpiresAt: time.Now().Add(time.Hour)})
		return
	case r.URL.Host == "objects.test":
		if r.Referer() != "" || q.Has("access_token") {
			c.t.Error("token leaked to storage")
		}
		if r.Method == "PUT" {
			if c.uploads == nil {
				c.uploads = make(map[string][]byte)
			}
			c.uploads[strings.TrimPrefix(r.URL.Path, "/")], _ = io.ReadAll(r.Body)
		} else {
			c.downloads++
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(c.files[q.Get("file")]))
		}
		return
	case r.URL.Host == "pan.sjtu.edu.cn":
		if q.Get("access_token") != "short" {
			c.t.Error("missing space token")
		}
	default:
		c.t.Error("unexpected host")
		w.WriteHeader(500)
		return
	}
	endpoint, p, ok := strings.Cut(r.URL.Path, "/lib/space/")
	if !ok {
		w.WriteHeader(400)
		return
	}
	if c.redirectWrites && r.Method != "GET" {
		http.Redirect(w, r, "https://objects.test/?file=a", http.StatusSeeOther)
		return
	}
	meta := func(name string) map[string]any {
		m := map[string]any{"name": path.Base(name), "type": "file", "size": len(c.files[name]), "modificationTime": "2026-01-03T00:00:00Z"}
		if name != c.missingCRC {
			crc := crc64.Checksum(c.files[name], crc64.MakeTable(crc64.ECMA))
			m["crc64"] = strconv.FormatUint(crc, 10)
		}
		return m
	}
	switch r.Method + " " + endpoint {
	case "GET /api/v1/directory":
		dirs := c.directories()
		if q.Has("info") {
			if dirs[p] {
				fmt.Fprint(w, `{"type":"dir"}`)
			} else if _, ok := c.files[p]; ok {
				enc.Encode(meta(p))
			} else {
				w.WriteHeader(404)
			}
			return
		}
		if !dirs[p] {
			w.WriteHeader(404)
			return
		}
		isChild := func(name string) bool {
			return name != "" && path.Dir(name) == path.Clean(p)
		}
		var items []any
		for name := range dirs {
			if isChild(name) {
				items = append(items, map[string]string{"name": path.Base(name), "type": "dir"})
			}
		}
		for name := range c.files {
			if isChild(name) {
				items = append(items, meta(name))
			}
		}
		enc.Encode(map[string]any{"totalNum": len(items), "contents": items})
	case "PUT /api/v1/directory":
		if c.directories()[p] {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if c.dirs == nil {
			c.dirs = make(map[string]bool)
		}
		c.dirs[p] = true
	case "DELETE /api/v1/directory":
		delete(c.dirs, p)
	case "PUT /api/v1/file":
		var op struct{ From, CopyFrom string }
		json.NewDecoder(r.Body).Decode(&op)
		switch {
		case op.CopyFrom != "":
			c.files[p] = c.files[op.CopyFrom]
			c.copies++
		case op.From != "":
			c.files[p] = c.files[op.From]
			delete(c.files, op.From)
			c.moves++
		default:
			enc.Encode(map[string]any{"confirmKey": p, "domain": "objects.test", "path": "/" + p})
		}
	case "POST /api/v1/file":
		if _, ok := c.uploads[p]; !q.Has("confirm") || !ok {
			c.t.Error("missing upload confirmation")
		}
		c.files[p] = c.uploads[p]
		delete(c.uploads, p)
		enc.Encode(map[string]any{"path": []string{p}})
	case "GET /api/v1/file":
		if _, ok := c.files[p]; !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Location", "https://objects.test/?file="+url.QueryEscape(p))
		w.WriteHeader(http.StatusFound)
	case "DELETE /api/v1/file":
		if q.Get("permanent") != "0" {
			c.t.Error("unexpected permanent delete")
		}
		delete(c.files, p)
	default:
		c.t.Errorf("unexpected SMH request %s %s", r.Method, endpoint)
		w.WriteHeader(400)
	}
}
