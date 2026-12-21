package smh

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func md5hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// files serves mutable file contents with their SMH metadata at the space
// root: info and listing report size and crc64, and downloads redirect to
// object storage.
type files struct {
	mu   sync.Mutex
	data map[string][]byte
}

func serveFiles(f *fake, data map[string][]byte) *files {
	sf := &files{data: data}
	for name := range data {
		f.api("GET", "directory", name, "info", func(w http.ResponseWriter, r *http.Request) {
			sf.mu.Lock()
			b := sf.data[name]
			sf.mu.Unlock()
			reply(map[string]any{"name": name, "type": "file", "size": strconv.Itoa(len(b)), "crc64": crc(b)})(w, r)
		})
		f.api("GET", "file", name, "", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://"+cosHost+"/obj/"+name, http.StatusFound)
		})
	}
	f.api("GET", "directory", "", "", func(w http.ResponseWriter, r *http.Request) {
		sf.mu.Lock()
		defer sf.mu.Unlock()
		var contents []map[string]any
		for name, b := range sf.data {
			contents = append(contents, map[string]any{"name": name, "type": "file", "size": len(b), "crc64": crc(b)})
		}
		reply(map[string]any{"contents": contents, "totalNum": len(contents)})(w, r)
	})
	f.mux.HandleFunc("GET "+cosHost+"/obj/{name}", func(w http.ResponseWriter, r *http.Request) {
		sf.mu.Lock()
		b := sf.data[r.PathValue("name")]
		sf.mu.Unlock()
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Write(b)
	})
	return sf
}

func (sf *files) set(name string, b []byte) {
	sf.mu.Lock()
	sf.data[name] = b
	sf.mu.Unlock()
}

func cachedFake(t *testing.T, dir string) (*fake, *Client) {
	f, _ := newFake(t)
	return f, New(&http.Client{Transport: f}, f.source, dir)
}

func download(t *testing.T, c *Client, p, byteRange string) []byte {
	t.Helper()
	resp, err := c.Download(context.Background(), p, byteRange)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func statMD5(t *testing.T, c *Client, p string) string {
	t.Helper()
	e, err := c.Stat(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return e.MD5
}

func listMD5(t *testing.T, c *Client) map[string]string {
	t.Helper()
	entries, err := c.List(context.Background(), "/")
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, e := range entries {
		m[e.Name] = e.MD5
	}
	return m
}

// checkCacheDir asserts the cache holds only content keys and MD5s, never
// names, and no leftover temporary files.
func checkCacheDir(t *testing.T, dir string) {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := regexp.MustCompile(`^[0-9a-f]{16}-[0-9]+$`)
	for _, de := range des {
		b, _ := os.ReadFile(filepath.Join(dir, de.Name()))
		if !key.MatchString(de.Name()) || len(b) != 32 {
			t.Errorf("cache file %q holds %q", de.Name(), b)
		}
	}
}

func TestMD5ColdWarmAndRestart(t *testing.T) {
	dir := t.TempDir()
	a, b := []byte("first document"), []byte("second")
	f, c := cachedFake(t, dir)
	serveFiles(f, map[string][]byte{"a": a, "b": b})

	if got := statMD5(t, c, "/a"); got != "" {
		t.Fatalf("cold stat: %q", got)
	}
	if got := download(t, c, "/a", ""); !bytes.Equal(got, a) {
		t.Fatalf("download %q", got)
	}
	if got := statMD5(t, c, "/a"); got != md5hex(a) {
		t.Fatalf("warm stat: %q", got)
	}
	if got := listMD5(t, c); got["a"] != md5hex(a) || got["b"] != "" {
		t.Fatalf("warm list: %v", got)
	}

	// A new client on the same directory, as after a restart, needs no
	// download for content it saw before.
	f, c = cachedFake(t, dir)
	serveFiles(f, map[string][]byte{"a": a, "b": b})
	if got := listMD5(t, c); got["a"] != md5hex(a) || got["b"] != "" {
		t.Fatalf("list after restart: %v", got)
	}
	for _, r := range f.requests() {
		if strings.Contains(r, cosHost) {
			t.Errorf("restart downloaded content: %v", f.requests())
		}
	}
	checkCacheDir(t, dir)
}

func TestMD5SameSizeEditInvalidates(t *testing.T) {
	f, c := cachedFake(t, t.TempDir())
	old, edited := []byte("version 1"), []byte("version 2")
	sf := serveFiles(f, map[string][]byte{"doc": old})
	download(t, c, "/doc", "")
	if got := statMD5(t, c, "/doc"); got != md5hex(old) {
		t.Fatalf("before edit: %q", got)
	}
	sf.set("doc", edited)
	if got := statMD5(t, c, "/doc"); got != "" {
		t.Fatalf("same-size edit kept MD5 %q", got)
	}
	download(t, c, "/doc", "")
	if got := statMD5(t, c, "/doc"); got != md5hex(edited) {
		t.Fatalf("after edit: %q", got)
	}
	// Reverting the content brings the old MD5 back.
	sf.set("doc", old)
	if got := statMD5(t, c, "/doc"); got != md5hex(old) {
		t.Fatalf("after revert: %q", got)
	}
}

func TestMD5UploadRecords(t *testing.T) {
	content := []byte("uploaded document")
	f, _, s, _ := uploadFake(t)
	c := New(&http.Client{Transport: f}, f.source, t.TempDir())
	f.api("PUT", "file", "up", "", reply(map[string]any{"confirmKey": "ck-1", "domain": cosHost, "path": "/lib/up", "headers": signed()}))
	f.api("GET", "directory", "up", "info", func(w http.ResponseWriter, r *http.Request) {
		b := s.objects["/lib/up"]
		reply(map[string]any{"type": "file", "size": strconv.Itoa(len(b)), "crc64": crc(b)})(w, r)
	})
	if err := c.Upload(context.Background(), "/up", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
	if got := statMD5(t, c, "/up"); got != md5hex(content) {
		t.Fatalf("after upload: %q", got)
	}
}

func TestMD5FailedUploadsRecordNothing(t *testing.T) {
	dir := t.TempDir()
	f, _ := newFake(t)
	c := New(&http.Client{Transport: f}, f.source, dir)
	s := &store{t: t, objects: map[string][]byte{}}
	f.mux.HandleFunc("PUT "+cosHost+"/", s.handle)
	f.api("PUT", "file", "rejected", "", reply(map[string]any{"confirmKey": "ck-1", "domain": cosHost, "path": "/lib/r", "headers": map[string]string{}}))
	f.api("PUT", "file", "unconfirmed", "", reply(map[string]any{"confirmKey": "ck-2", "domain": cosHost, "path": "/lib/u", "headers": signed()}))
	f.api("POST", "file", "ck-2", "confirm", reply(map[string]any{"path": nil}))
	for _, p := range []string{"/rejected", "/unconfirmed"} {
		if err := c.Upload(context.Background(), p, strings.NewReader("data"), 4); err == nil {
			t.Fatalf("%s: upload succeeded", p)
		}
	}
	if des, _ := os.ReadDir(dir); len(des) != 0 {
		t.Errorf("failed uploads cached %v", des)
	}
}

func TestMD5AbsentCRC(t *testing.T) {
	dir := t.TempDir()
	f, c := cachedFake(t, dir)
	content := []byte("abc")
	serveFiles(f, map[string][]byte{"a": content})
	download(t, c, "/a", "")
	f.api("GET", "directory", "missing", "info", reply(map[string]any{"type": "file", "size": "3"}))
	if got := statMD5(t, c, "/missing"); got != "" {
		t.Errorf("missing crc64: %q", got)
	}
	for name, v := range map[string]any{"null": nil, "empty": "", "garbage": "x1", "negative": "-1", "object": map[string]any{}} {
		it := map[string]any{"type": "file", "size": "3", "crc64": v}
		f.api("GET", "directory", name, "info", reply(it))
		e, err := c.Stat(context.Background(), "/"+name)
		if err != nil || e.MD5 != "" || e.Size != 3 {
			t.Errorf("%s: %+v, %v", name, e, err)
		}
	}
	// Numeric crc64 values work like strings; directories never get an MD5.
	n, _ := strconv.ParseUint(crc(content), 10, 64)
	f.api("GET", "directory", "num", "info", reply(map[string]any{"type": "file", "size": 3, "crc64": n}))
	f.api("GET", "directory", "dir", "info", reply(map[string]any{"type": "dir", "size": "3", "crc64": crc(content)}))
	if got := statMD5(t, c, "/num"); got != md5hex(content) {
		t.Errorf("numeric crc64: %q", got)
	}
	if got := statMD5(t, c, "/dir"); got != "" {
		t.Errorf("dir: %q", got)
	}
}

func TestMD5Disabled(t *testing.T) {
	f, c := cachedFake(t, "")
	content := []byte("abc")
	serveFiles(f, map[string][]byte{"a": content})
	resp, err := c.Download(context.Background(), "/a", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.Body.(*recorder); ok {
		t.Error("disabled cache still hashes downloads")
	}
	resp.Body.Close()
	if got := statMD5(t, c, "/a"); got != "" {
		t.Errorf("disabled: %q", got)
	}
}

func TestMD5PartialDownloadsRecordNothing(t *testing.T) {
	dir := t.TempDir()
	f, c := cachedFake(t, dir)
	content := []byte("0123456789")
	serveFiles(f, map[string][]byte{"a": content})
	f.api("GET", "file", "short", "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "20")
		w.Write(content)
	})
	f.api("GET", "file", "gone", "", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		w.Write(content)
	})
	f.api("GET", "file", "range", "", func(w http.ResponseWriter, r *http.Request) {
		// A server may answer a range request with the whole file.
		w.Write(content)
	})

	// Ranges, bodies that end short of their length, non-200 answers, and
	// bodies closed before their end leave the cache empty.
	if got := download(t, c, "/a", "bytes=0-"); !bytes.Equal(got, content) {
		t.Fatalf("range: %q", got)
	}
	download(t, c, "/range", "bytes=0-4")
	download(t, c, "/short", "")
	download(t, c, "/gone", "")
	resp, err := c.Download(context.Background(), "/a", "")
	if err != nil {
		t.Fatal(err)
	}
	io.ReadFull(resp.Body, make([]byte, 5))
	resp.Body.Close()
	if des, _ := os.ReadDir(dir); len(des) != 0 {
		t.Fatalf("partial downloads cached %v", des)
	}
}

type failingBody struct{ r io.Reader }

func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		err = errors.New("connection reset")
	}
	return n, err
}

func (failingBody) Close() error { return nil }

func TestMD5InterruptedDownloadRecordsNothing(t *testing.T) {
	dir := t.TempDir()
	f, c := cachedFake(t, dir)
	content := []byte("0123456789")
	serveFiles(f, map[string][]byte{"a": content})
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := f.RoundTrip(r)
		if err == nil && r.URL.Host == cosHost {
			// The full body arrives, then the connection fails instead of
			// ending cleanly.
			resp.Body, resp.ContentLength = failingBody{resp.Body}, -1
		}
		return resp, err
	})}
	resp, err := c.Download(context.Background(), "/a", "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || !bytes.Equal(b, content) {
		t.Fatalf("%q, %v", b, err)
	}
	if des, _ := os.ReadDir(dir); len(des) != 0 {
		t.Fatalf("interrupted download cached %v", des)
	}
}

func TestMD5UnknownLengthCleanEOF(t *testing.T) {
	f, c := cachedFake(t, t.TempDir())
	content := []byte("streamed")
	serveFiles(f, map[string][]byte{"a": content})
	f.api("GET", "file", "a", "", func(w http.ResponseWriter, r *http.Request) {
		w.Write(content) // no Content-Length
	})
	download(t, c, "/a", "")
	if got := statMD5(t, c, "/a"); got != md5hex(content) {
		t.Fatalf("unknown length: %q", got)
	}
}

func TestMD5CacheErrorsAreMisses(t *testing.T) {
	content := []byte("abc")
	n, _ := strconv.ParseUint(crc(content), 10, 64)

	// An unusable directory never interrupts transfers.
	blocked := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocked, nil, 0o600)
	f, c := cachedFake(t, filepath.Join(blocked, "cache"))
	serveFiles(f, map[string][]byte{"a": content})
	if got := download(t, c, "/a", ""); !bytes.Equal(got, content) {
		t.Fatalf("download with broken cache: %q", got)
	}
	if got := statMD5(t, c, "/a"); got != "" {
		t.Errorf("broken cache: %q", got)
	}

	// Corrupt entries are misses and are replaced by the next download.
	dir := t.TempDir()
	cache := md5Cache(dir)
	for _, bad := range []string{"", "short", strings.Repeat("A", 32), strings.Repeat("0", 31) + "\n"} {
		os.WriteFile(cache.file(3, n), []byte(bad), 0o600)
		f, c = cachedFake(t, dir)
		serveFiles(f, map[string][]byte{"a": content})
		if got := statMD5(t, c, "/a"); got != "" {
			t.Errorf("corrupt %q: %q", bad, got)
		}
		download(t, c, "/a", "")
		if got := statMD5(t, c, "/a"); got != md5hex(content) {
			t.Errorf("after replacing %q: %q", bad, got)
		}
	}
	checkCacheDir(t, dir)
}

func TestMD5ConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	data := map[string][]byte{}
	for i := range 8 {
		data[fmt.Sprintf("f%d", i)] = bytes.Repeat([]byte{byte('a' + i)}, 1000+i%2)
	}
	f, c := cachedFake(t, dir)
	serveFiles(f, data)
	other := New(&http.Client{Transport: f}, f.source, dir)

	var wg sync.WaitGroup
	for round := range 4 {
		for name := range data {
			for _, cl := range []*Client{c, other} {
				wg.Go(func() {
					if round%2 == 0 {
						download(t, cl, "/"+name, "")
					}
					if got := statMD5(t, cl, "/"+name); got != "" && got != md5hex(data[name]) {
						t.Errorf("%s: torn MD5 %q", name, got)
					}
				})
			}
		}
	}
	wg.Wait()
	got := listMD5(t, c)
	for name, b := range data {
		if got[name] != md5hex(b) {
			t.Errorf("%s: %q", name, got[name])
		}
	}
	checkCacheDir(t, dir)
}
