package dav

import (
	"bufio"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

var modTime = time.Date(2026, 12, 1, 8, 30, 0, 0, time.FixedZone("CST", 8*3600))

// fakeDrive is an in-memory space.Drive. Directories have nil data.
type fakeDrive struct {
	mu      sync.Mutex
	files   map[string][]byte
	dirs    map[string]bool
	md5s    map[string]string
	err     error // returned by every call when set
	broken  bool  // Download bodies fail after the first bytes
	uploads []upload
}

type upload struct {
	path string
	size int64
	err  error
}

func newFakeDrive() *fakeDrive {
	return &fakeDrive{files: map[string][]byte{}, dirs: map[string]bool{"/": true}}
}

func (d *fakeDrive) Stat(_ context.Context, p string) (space.Entry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return space.Entry{}, d.err
	}
	return d.stat(p)
}

func (d *fakeDrive) stat(p string) (space.Entry, error) {
	if d.dirs[p] {
		return space.Entry{Name: path.Base(p), Dir: true, Modified: modTime}, nil
	}
	if b, ok := d.files[p]; ok {
		return space.Entry{Name: path.Base(p), Size: int64(len(b)), Modified: modTime, MD5: d.md5s[p]}, nil
	}
	return space.Entry{}, fs.ErrNotExist
}

func (d *fakeDrive) List(_ context.Context, p string) ([]space.Entry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	var out []space.Entry
	for _, m := range []map[string]bool{d.dirs, keys(d.files)} {
		for q := range m {
			if q != "/" && path.Dir(q) == p {
				e, _ := d.stat(q)
				out = append(out, e)
			}
		}
	}
	return out, nil
}

func keys(m map[string][]byte) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

type brokenReader struct{ r io.Reader }

func (b *brokenReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, errors.New("object storage reset")
	}
	return n, err
}

func (d *fakeDrive) Download(_ context.Context, p, byteRange string) (*http.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	b, ok := d.files[p]
	if !ok {
		return nil, fs.ErrNotExist
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/octet-stream"}}}
	var start, end int
	if _, err := fmt.Sscanf(byteRange, "bytes=%d-%d", &start, &end); err == nil {
		resp.StatusCode = http.StatusPartialContent
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(b)))
		b = b[start : end+1]
	}
	resp.ContentLength = int64(len(b))
	var body io.Reader = strings.NewReader(string(b))
	if d.broken {
		resp.ContentLength = -1
		body = &brokenReader{io.LimitReader(body, 2)}
	}
	resp.Body = io.NopCloser(body)
	return resp, nil
}

func (d *fakeDrive) Upload(_ context.Context, p string, body io.Reader, size int64) error {
	b, err := io.ReadAll(body)
	if err == nil && int64(len(b)) != size {
		err = fmt.Errorf("read %d bytes, want %d", len(b), size)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.uploads = append(d.uploads, upload{p, size, err})
	switch {
	case err != nil:
		return err
	case d.err != nil:
		return d.err
	case !d.dirs[path.Dir(p)]:
		return fs.ErrNotExist
	case d.dirs[p]:
		return fs.ErrExist
	}
	d.files[p] = b
	return nil
}

func (d *fakeDrive) Mkdir(_ context.Context, p string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.err != nil:
		return d.err
	case !d.dirs[path.Dir(p)]:
		return fs.ErrNotExist
	case d.dirs[p] || d.files[p] != nil:
		return fs.ErrExist
	}
	d.dirs[p] = true
	return nil
}

func (d *fakeDrive) Remove(_ context.Context, p string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
	if _, err := d.stat(p); err != nil {
		return err
	}
	delete(d.files, p)
	delete(d.dirs, p)
	return nil
}

func (d *fakeDrive) Move(_ context.Context, src, dst string, overwrite bool) error {
	return d.transfer(src, dst, overwrite, true)
}

func (d *fakeDrive) Copy(_ context.Context, src, dst string, overwrite bool) error {
	return d.transfer(src, dst, overwrite, false)
}

func (d *fakeDrive) transfer(src, dst string, overwrite, move bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
	b, ok := d.files[src]
	if !ok {
		return fs.ErrNotExist
	}
	if _, err := d.stat(dst); err == nil && !overwrite {
		return fs.ErrExist
	}
	if move {
		delete(d.files, src)
	}
	d.files[dst] = b
	return nil
}

func serve(t *testing.T, d *fakeDrive) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(New(d))
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, srv *httptest.Server, method, target string, body io.Reader, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+target, body)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func wantStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("%s %s: status %d, want %d", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, want)
	}
}

func TestOptions(t *testing.T) {
	srv := serve(t, newFakeDrive())
	resp, _ := do(t, srv, "OPTIONS", "/", nil)
	wantStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("DAV"); got != "1" {
		t.Errorf("DAV = %q, want 1", got)
	}
	if got := resp.Header.Get("Allow"); got != allow {
		t.Errorf("Allow = %q", got)
	}
	for _, m := range []string{"LOCK", "PROPPATCH", "POST"} {
		resp, _ := do(t, srv, m, "/a", nil)
		wantStatus(t, resp, http.StatusMethodNotAllowed)
	}
}

func TestPropfind(t *testing.T) {
	d := newFakeDrive()
	d.dirs["/docs"] = true
	d.dirs["/docs/a b#c"] = true
	d.files["/docs/报告 50%&.txt"] = []byte("hello")
	d.files["/docs/empty"] = nil
	srv := serve(t, d)
	lastMod := "<D:getlastmodified>Tue, 01 Dec 2026 00:30:00 GMT</D:getlastmodified>"

	resp, body := do(t, srv, "PROPFIND", "/docs", nil, "Depth", "1")
	wantStatus(t, resp, http.StatusMultiStatus)
	for _, want := range []string{
		`<D:multistatus xmlns:D="DAV:" xmlns:oc="http://owncloud.org/ns">`,
		"<D:href>/docs/</D:href>",
		"<D:href>/docs/a%20b%23c/</D:href><D:propstat><D:prop><D:resourcetype><D:collection></D:collection></D:resourcetype>" + lastMod + "</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>",
		"<D:href>/docs/%E6%8A%A5%E5%91%8A%2050%25&amp;.txt</D:href><D:propstat><D:prop><D:resourcetype></D:resourcetype><D:getcontentlength>5</D:getcontentlength>" + lastMod,
		"<D:href>/docs/empty</D:href><D:propstat><D:prop><D:resourcetype></D:resourcetype><D:getcontentlength>0</D:getcontentlength>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("Depth 1 body lacks %s\n%s", want, body)
		}
	}
	if n := strings.Count(body, "<D:response>"); n != 4 {
		t.Errorf("Depth 1 returned %d responses, want 4", n)
	}

	resp, body = do(t, srv, "PROPFIND", "/docs/a%20b%23c/", nil, "Depth", "0")
	wantStatus(t, resp, http.StatusMultiStatus)
	if n := strings.Count(body, "<D:response>"); n != 1 || !strings.Contains(body, "<D:href>/docs/a%20b%23c/</D:href>") {
		t.Errorf("Depth 0 body:\n%s", body)
	}

	resp, body = do(t, srv, "PROPFIND", "/", nil, "Depth", "1")
	wantStatus(t, resp, http.StatusMultiStatus)
	if !strings.Contains(body, "<D:href>/</D:href>") || !strings.Contains(body, "<D:href>/docs/</D:href>") {
		t.Errorf("root body:\n%s", body)
	}

	resp, body = do(t, srv, "PROPFIND", "/docs/empty", nil, "Depth", "1")
	wantStatus(t, resp, http.StatusMultiStatus)
	if n := strings.Count(body, "<D:response>"); n != 1 {
		t.Errorf("file Depth 1 returned %d responses", n)
	}

	for _, depth := range []string{"", "infinity"} {
		resp, body = do(t, srv, "PROPFIND", "/docs", nil, "Depth", depth)
		wantStatus(t, resp, http.StatusForbidden)
		if !strings.Contains(body, "<D:propfind-finite-depth/>") {
			t.Errorf("Depth %q body: %s", depth, body)
		}
	}

	resp, _ = do(t, srv, "PROPFIND", "/missing", nil, "Depth", "0")
	wantStatus(t, resp, http.StatusNotFound)
}

func TestPropfindChecksums(t *testing.T) {
	d := newFakeDrive()
	d.dirs["/docs"] = true
	d.files["/docs/known.txt"] = []byte("hello")
	d.files["/docs/unknown.txt"] = []byte("world")
	sum := "5d41402abc4b2a76b9719d911017c592"
	d.md5s = map[string]string{"/docs/known.txt": sum}
	srv := serve(t, d)
	checksum := "<D:getcontentlength>5</D:getcontentlength><D:getlastmodified>Tue, 01 Dec 2026 00:30:00 GMT</D:getlastmodified><oc:checksums><oc:checksum>MD5:" + sum + "</oc:checksum></oc:checksums></D:prop>"

	resp, body := do(t, srv, "PROPFIND", "/docs", nil, "Depth", "1")
	wantStatus(t, resp, http.StatusMultiStatus)
	if strings.Count(body, "<oc:checksums>") != 1 || !strings.Contains(body, "<D:href>/docs/known.txt</D:href><D:propstat><D:prop><D:resourcetype></D:resourcetype>"+checksum) {
		t.Errorf("Depth 1 checksums:\n%s", body)
	}
	resp, body = do(t, srv, "PROPFIND", "/docs/known.txt", nil, "Depth", "0")
	wantStatus(t, resp, http.StatusMultiStatus)
	if !strings.Contains(body, checksum) {
		t.Errorf("Depth 0 checksum:\n%s", body)
	}
	resp, body = do(t, srv, "PROPFIND", "/docs/unknown.txt", nil, "Depth", "0")
	wantStatus(t, resp, http.StatusMultiStatus)
	if strings.Contains(body, "checksum") {
		t.Errorf("unknown MD5 published:\n%s", body)
	}

	// Decode as a namespace-aware client does, such as rclone's owncloud
	// vendor, which reads prop>checksums>checksum.
	_, body = do(t, srv, "PROPFIND", "/docs", nil, "Depth", "1")
	var ms struct {
		Responses []struct {
			Href      string `xml:"DAV: href"`
			Checksums []struct {
				XMLName xml.Name
				Value   string `xml:",chardata"`
			} `xml:"propstat>prop>checksums>checksum"`
		} `xml:"DAV: response"`
	}
	if err := xml.Unmarshal([]byte(body), &ms); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range ms.Responses {
		for _, c := range r.Checksums {
			if c.XMLName.Space != "http://owncloud.org/ns" {
				t.Errorf("%s: checksum namespace %q", r.Href, c.XMLName.Space)
			}
			got[r.Href] += c.Value
		}
	}
	if len(ms.Responses) != 3 || len(got) != 1 || got["/docs/known.txt"] != "MD5:"+sum {
		t.Errorf("decoded %d responses, checksums %v", len(ms.Responses), got)
	}
}

func TestGetAndHead(t *testing.T) {
	d := newFakeDrive()
	d.files["/a/x y.bin"] = []byte("0123456789")
	srv := serve(t, d)

	resp, body := do(t, srv, http.MethodGet, "/a/x%20y.bin", nil)
	wantStatus(t, resp, http.StatusOK)
	if body != "0123456789" || resp.ContentLength != 10 || resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("GET = %q, length %d, header %v", body, resp.ContentLength, resp.Header)
	}

	resp, body = do(t, srv, http.MethodGet, "/a/x%20y.bin", nil, "Range", "bytes=2-4")
	wantStatus(t, resp, http.StatusPartialContent)
	if body != "234" || resp.Header.Get("Content-Range") != "bytes 2-4/10" {
		t.Errorf("ranged GET = %q, header %v", body, resp.Header)
	}

	resp, body = do(t, srv, http.MethodHead, "/a/x%20y.bin", nil)
	wantStatus(t, resp, http.StatusOK)
	if body != "" || resp.ContentLength != 10 || resp.Header.Get("Last-Modified") != "Tue, 01 Dec 2026 00:30:00 GMT" || resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Errorf("HEAD = %q, length %d, header %v", body, resp.ContentLength, resp.Header)
	}

	resp, _ = do(t, srv, http.MethodGet, "/a/missing", nil)
	wantStatus(t, resp, http.StatusNotFound)
	resp, _ = do(t, srv, http.MethodHead, "/a/missing", nil)
	wantStatus(t, resp, http.StatusNotFound)
}

func TestGetStreamError(t *testing.T) {
	d := newFakeDrive()
	d.files["/f"] = []byte("0123456789")
	d.broken = true
	srv := serve(t, d)
	resp, err := srv.Client().Get(srv.URL + "/f")
	if err == nil {
		defer resp.Body.Close()
		var b []byte
		if b, err = io.ReadAll(resp.Body); err == nil {
			t.Fatalf("truncated body %q read without error", b)
		}
	}
}

func TestPut(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	d := newFakeDrive()
	d.dirs["/dir"] = true
	srv := serve(t, d)

	resp, _ := do(t, srv, http.MethodPut, "/dir/a%25b.txt", strings.NewReader("known"))
	wantStatus(t, resp, http.StatusCreated)
	resp, _ = do(t, srv, http.MethodPut, "/dir/empty", http.NoBody)
	wantStatus(t, resp, http.StatusCreated)

	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/dir/chunked", io.MultiReader(strings.NewReader("un"), strings.NewReader("known")))
	req.ContentLength = -1
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantStatus(t, resp, http.StatusCreated)

	resp, _ = do(t, srv, http.MethodPut, "/dir/known", strings.NewReader("replaced"))
	wantStatus(t, resp, http.StatusCreated)

	want := []upload{{"/dir/a%b.txt", 5, nil}, {"/dir/empty", 0, nil}, {"/dir/chunked", 7, nil}, {"/dir/known", 8, nil}}
	if fmt.Sprint(d.uploads) != fmt.Sprint(want) {
		t.Errorf("uploads = %v, want %v", d.uploads, want)
	}
	if got := string(d.files["/dir/chunked"]); got != "unknown" {
		t.Errorf("chunked content = %q", got)
	}

	resp, _ = do(t, srv, http.MethodPut, "/nodir/f", strings.NewReader("x"))
	wantStatus(t, resp, http.StatusConflict)
	resp, _ = do(t, srv, http.MethodPut, "/dir", strings.NewReader("x"))
	wantStatus(t, resp, http.StatusConflict)
	resp, _ = do(t, srv, http.MethodPut, "/", strings.NewReader("x"))
	wantStatus(t, resp, http.StatusMethodNotAllowed)

	d.err = errors.New("upload https://s3.example/obj?signature=secret failed")
	req, _ = http.NewRequest(http.MethodPut, srv.URL+"/dir/fails", strings.NewReader("data"))
	req.ContentLength = -1
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	wantStatus(t, resp, http.StatusBadGateway)
	if strings.Contains(string(b), "secret") {
		t.Errorf("response leaks drive error: %s", b)
	}

	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// A client that disconnects mid-body must not produce a committed upload.
func TestPutTruncatedBody(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	d := newFakeDrive()
	srv := serve(t, d)
	for _, header := range []string{"Content-Length: 10\r\n\r\nabc", "Transfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n"} {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "PUT /f HTTP/1.1\r\nHost: x\r\n%s", header)
		conn.(*net.TCPConn).CloseWrite()
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 400 {
				t.Errorf("%q: status %d", header, resp.StatusCode)
			}
		}
		conn.Close()
	}
	if _, ok := d.files["/f"]; ok {
		t.Error("truncated upload was stored")
	}
	if len(d.uploads) != 1 || d.uploads[0].err == nil {
		t.Errorf("uploads = %v, want one failed known-size upload", d.uploads)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestMkcol(t *testing.T) {
	d := newFakeDrive()
	srv := serve(t, d)
	resp, _ := do(t, srv, "MKCOL", "/new%20dir", nil)
	wantStatus(t, resp, http.StatusCreated)
	if !d.dirs["/new dir"] {
		t.Error("directory not created")
	}
	for target, want := range map[string]int{
		"/new%20dir": http.StatusMethodNotAllowed,
		"/":          http.StatusMethodNotAllowed,
		"/no/parent": http.StatusConflict,
	} {
		resp, _ := do(t, srv, "MKCOL", target, nil)
		wantStatus(t, resp, want)
	}
	resp, _ = do(t, srv, "MKCOL", "/body", strings.NewReader("<x/>"))
	wantStatus(t, resp, http.StatusUnsupportedMediaType)
	if d.dirs["/body"] {
		t.Error("MKCOL with body created a directory")
	}
}

func TestDelete(t *testing.T) {
	d := newFakeDrive()
	d.dirs["/d"] = true
	d.files["/d/f#1"] = []byte("x")
	srv := serve(t, d)
	resp, _ := do(t, srv, http.MethodDelete, "/d/f%231", nil)
	wantStatus(t, resp, http.StatusNoContent)
	if _, ok := d.files["/d/f#1"]; ok {
		t.Error("file not removed")
	}
	resp, _ = do(t, srv, http.MethodDelete, "/d/f%231", nil)
	wantStatus(t, resp, http.StatusNotFound)
	for _, target := range []string{"/", "/d/..", "/%2E%2E/"} {
		resp, _ = do(t, srv, http.MethodDelete, target, nil)
		wantStatus(t, resp, http.StatusForbidden)
	}
	if !d.dirs["/d"] || !d.dirs["/"] {
		t.Error("root delete removed something")
	}
}

func TestCopy(t *testing.T) {
	d := newFakeDrive()
	d.files["/original"] = []byte("data")
	srv := serve(t, d)
	resp, _ := do(t, srv, "COPY", "/original", nil, "Destination", srv.URL+"/copy")
	wantStatus(t, resp, http.StatusCreated)
	resp, _ = do(t, srv, "COPY", "/original", nil, "Destination", "/copy", "Overwrite", "F")
	wantStatus(t, resp, http.StatusPreconditionFailed)
	if string(d.files["/original"]) != "data" || string(d.files["/copy"]) != "data" {
		t.Error("copy lost data")
	}
}

func TestMove(t *testing.T) {
	d := newFakeDrive()
	d.dirs["/d"] = true
	d.files["/a"] = []byte("A")
	d.files["/b"] = []byte("B")
	srv := serve(t, d)
	host := strings.TrimPrefix(srv.URL, "http://")

	resp, _ := do(t, srv, "MOVE", "/a", nil, "Destination", srv.URL+"/b", "Overwrite", "F")
	wantStatus(t, resp, http.StatusPreconditionFailed)
	if string(d.files["/a"]) != "A" || string(d.files["/b"]) != "B" {
		t.Fatal("Overwrite: F changed files")
	}

	resp, _ = do(t, srv, "MOVE", "/a", nil, "Destination", srv.URL+"/b")
	wantStatus(t, resp, http.StatusCreated)
	if _, ok := d.files["/a"]; ok || string(d.files["/b"]) != "A" {
		t.Fatal("overwriting move did not replace destination")
	}

	resp, _ = do(t, srv, "MOVE", "/b", nil, "Destination", "/d/%E6%96%B0%20c%23", "Overwrite", "T")
	wantStatus(t, resp, http.StatusCreated)
	if string(d.files["/d/新 c#"]) != "A" {
		t.Fatalf("escaped destination not decoded: %v", d.files)
	}

	for _, tc := range []struct {
		src  string
		hdr  []string
		want int
	}{
		{"/missing", []string{"Destination", "/x"}, http.StatusNotFound},
		{"/", []string{"Destination", "/x"}, http.StatusForbidden},
		{"/d", []string{"Destination", "/"}, http.StatusForbidden},
		{"/d", []string{"Destination", "/d"}, http.StatusForbidden},
		{"/d", []string{"Destination", "/d/sub"}, http.StatusForbidden},
		{"/d", []string{}, http.StatusBadRequest},
		{"/d", []string{"Destination", "/x", "Overwrite", "maybe"}, http.StatusBadRequest},
		{"/d", []string{"Destination", "http://elsewhere.example/x"}, http.StatusBadGateway},
		{"/d", []string{"Destination", "http://" + host + "/d/../d/./sub"}, http.StatusForbidden},
	} {
		resp, _ := do(t, srv, "MOVE", tc.src, nil, tc.hdr...)
		if resp.StatusCode != tc.want {
			t.Errorf("MOVE %s %v: status %d, want %d", tc.src, tc.hdr, resp.StatusCode, tc.want)
		}
	}
}

func TestDriveErrors(t *testing.T) {
	d := newFakeDrive()
	srv := serve(t, d)
	for _, tc := range []struct {
		err  error
		want int
	}{
		{fs.ErrPermission, http.StatusForbidden},
		{fmt.Errorf("get https://pan.example/?access_token=secret: %w", context.DeadlineExceeded), http.StatusBadGateway},
	} {
		d.err = tc.err
		for _, method := range []string{"PROPFIND", http.MethodGet, http.MethodHead, "MKCOL", http.MethodDelete} {
			resp, body := do(t, srv, method, "/x", nil, "Depth", "0")
			if resp.StatusCode != tc.want || strings.Contains(body, "secret") {
				t.Errorf("%s with %v: status %d body %q, want %d", method, tc.err, resp.StatusCode, body, tc.want)
			}
		}
	}
}
