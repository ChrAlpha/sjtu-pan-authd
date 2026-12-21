package smh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

const (
	apiPrefix = "/api/v1/"
	cosHost   = "cos.example.test"
)

// fake serves the SMH API and object storage through an http.RoundTripper.
type fake struct {
	t      *testing.T
	mux    *http.ServeMux
	routes map[string]map[string]http.HandlerFunc // pattern, action

	mu       sync.Mutex
	log      []string
	tokens   []string // source results; a rejected head is dropped, the last repeats
	valid    string   // the only token the API accepts
	rejected []string // rejected arguments seen by the source
	tokenErr error
}

func newFake(t *testing.T) (*fake, *Client) {
	f := &fake{t: t, mux: http.NewServeMux(), routes: map[string]map[string]http.HandlerFunc{}, tokens: []string{"tok-1"}, valid: "tok-1"}
	c := New(&http.Client{Transport: f}, f.source, "")
	return f, c
}

func (f *fake) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.log = append(f.log, req.Method+" "+req.URL.Host+req.URL.EscapedPath())
	f.mu.Unlock()
	// Redirected client requests leave Host empty; the mux matches on it.
	sreq := req.Clone(req.Context())
	sreq.Host = req.URL.Host
	if req.Body != nil && req.Body != http.NoBody {
		// Like net/http.Transport, fail on body read errors and on bodies
		// that do not match the declared length.
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if req.ContentLength > 0 && int64(len(data)) != req.ContentLength {
			return nil, fmt.Errorf("http: ContentLength=%d with Body length %d", req.ContentLength, len(data))
		}
		sreq.Body = io.NopCloser(bytes.NewReader(data))
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, sreq)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func (f *fake) source(_ context.Context, rejected string) (space.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tokenErr != nil {
		return space.Token{}, f.tokenErr
	}
	if rejected != "" {
		f.rejected = append(f.rejected, rejected)
		if len(f.tokens) > 1 && f.tokens[0] == rejected {
			f.tokens = f.tokens[1:]
		}
	}
	return space.Token{LibraryID: "lib", SpaceID: "sp", AccessToken: f.tokens[0], ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *fake) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

// api registers an SMH API handler for method, kind and the escaped
// space-relative path. It checks the access token and dispatches on the bare
// action flag, if any.
func (f *fake) api(method, kind, rel, action string, h http.HandlerFunc) {
	want := apiPrefix + kind + "/lib/sp/" + rel
	pattern := method + " pan.sjtu.edu.cn" + want
	if rel == "" {
		pattern += "{$}"
	}
	if f.routes[pattern] == nil {
		f.routes[pattern] = map[string]http.HandlerFunc{}
		f.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.EscapedPath() != want {
				f.t.Errorf("escaped path %q, want %q", r.URL.EscapedPath(), want)
			}
			action, _, _ := strings.Cut(r.URL.RawQuery, "&")
			if strings.Contains(action, "=") {
				action = ""
			}
			h := f.routes[pattern][action]
			if h == nil {
				f.t.Errorf("%s %s: unexpected action %q", method, rel, action)
				http.NotFound(w, r)
				return
			}
			f.mu.Lock()
			valid := f.valid
			f.mu.Unlock()
			if r.URL.Query().Get("access_token") != valid {
				apiErr(w, http.StatusUnauthorized, "InvalidAccessToken")
				return
			}
			h(w, r)
		})
	}
	f.routes[pattern][action] = h
}

func apiErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"code":%q,"message":"synthetic"}`, code)
}

func reply(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
}

func decodeBody(t *testing.T, r *http.Request) map[string]string {
	t.Helper()
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q", ct)
	}
	var m map[string]string
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Errorf("decode request body: %v", err)
	}
	return m
}

func TestStat(t *testing.T) {
	f, c := newFake(t)
	mod := "2026-12-01T08:09:10.123Z"
	f.api("GET", "directory", "a%20b/c%2Bd%25e%23f%3Fg/%E6%96%87%E4%BB%B6.txt", "info", reply(map[string]any{
		"name": "文件.txt", "type": "file", "size": "12345", "modificationTime": mod,
	}))
	f.api("GET", "directory", "dir", "info", reply(map[string]any{"name": "dir", "type": "dir", "modificationTime": mod}))
	f.api("GET", "directory", "num", "info", reply(map[string]any{"name": "num", "type": "image", "size": 7}))
	f.api("GET", "directory", "", "info", reply(map[string]any{"path": []string{}, "modificationTime": mod}))

	ctx := context.Background()
	want, _ := time.Parse(time.RFC3339, mod)
	e, err := c.Stat(ctx, "/a b/c+d%e#f?g/文件.txt")
	if err != nil || e != (space.Entry{Name: "文件.txt", Size: 12345, Modified: want}) {
		t.Fatalf("file: %+v, %v", e, err)
	}
	e, err = c.Stat(ctx, "/dir")
	if err != nil || e != (space.Entry{Name: "dir", Dir: true, Modified: want}) {
		t.Fatalf("dir: %+v, %v", e, err)
	}
	e, err = c.Stat(ctx, "/num")
	if err != nil || e.Size != 7 || e.Dir {
		t.Fatalf("numeric size: %+v, %v", e, err)
	}
	e, err = c.Stat(ctx, "/")
	if err != nil || e != (space.Entry{Dir: true, Modified: want}) {
		t.Fatalf("root: %+v, %v", e, err)
	}
}

func TestErrorsMapToFS(t *testing.T) {
	f, c := newFake(t)
	f.api("GET", "directory", "missing", "info", func(w http.ResponseWriter, r *http.Request) {
		apiErr(w, http.StatusNotFound, "FileNotFound")
	})
	f.api("GET", "directory", "forbidden", "info", func(w http.ResponseWriter, r *http.Request) {
		apiErr(w, http.StatusForbidden, "NoPermission")
	})
	f.api("GET", "directory", "broken", "info", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	f.api("GET", "directory", "badsize", "info", reply(map[string]any{"type": "file", "size": "x"}))
	f.api("PUT", "directory", "exists", "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("conflict_resolution_strategy") != "ask" {
			t.Errorf("mkdir query %q", r.URL.RawQuery)
		}
		apiErr(w, http.StatusConflict, "SameNameDirectoryOrFileExists")
	})
	ctx := context.Background()
	if _, err := c.Stat(ctx, "/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	if _, err := c.Stat(ctx, "/forbidden"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("forbidden: %v", err)
	}
	if _, err := c.Stat(ctx, "/broken"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("broken: %v", err)
	}
	if _, err := c.Stat(ctx, "/badsize"); err == nil {
		t.Error("bad size accepted")
	}
	if err := c.Mkdir(ctx, "/exists"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("mkdir: %v", err)
	}
	if got := len(f.rejected); got != 0 {
		t.Errorf("non-auth errors refreshed the token %d times", got)
	}
}

func TestInvalidPathsSendNothing(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	for _, p := range []string{"", "a", "/a/", "/a/../b", "/a//b", "/."} {
		if _, err := c.Stat(ctx, p); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Stat(%q): %v", p, err)
		}
		if err := c.Upload(ctx, p, strings.NewReader(""), 0); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Upload(%q): %v", p, err)
		}
		if err := c.Move(ctx, "/x", p, true); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Move to %q: %v", p, err)
		}
	}
	if err := c.Upload(ctx, "/x", strings.NewReader(""), -1); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("negative size: %v", err)
	}
	if err := c.Remove(ctx, "/"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("remove root: %v", err)
	}
	for _, m := range [][2]string{{"/", "/x"}, {"/x", "/"}} {
		if err := c.Move(ctx, m[0], m[1], false); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Move(%q, %q): %v", m[0], m[1], err)
		}
	}
	for _, m := range [][2]string{{"/a", "/a"}, {"/a", "/a/b"}, {"/a/b", "/a"}} {
		if err := c.Move(ctx, m[0], m[1], true); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Move(%q, %q): %v", m[0], m[1], err)
		}
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("requests sent: %v", got)
	}
}

func listing(total int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		size, _ := strconv.Atoi(q.Get("page_size"))
		if q.Get("order_by") != "name" || q.Get("order_by_type") != "asc" || size != pageSize || page < 1 {
			http.Error(w, "bad listing query "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		var contents []map[string]any
		for i := (page - 1) * size; i < min(page*size, total); i++ {
			contents = append(contents, map[string]any{"name": fmt.Sprintf("f%05d", i), "type": "file", "size": strconv.Itoa(i)})
		}
		reply(map[string]any{"contents": contents, "totalNum": total})(w, r)
	}
}

func TestListPages(t *testing.T) {
	f, c := newFake(t)
	f.api("GET", "directory", "big%20dir", "", listing(2*pageSize+5))
	f.api("GET", "directory", "", "", listing(0))
	f.api("GET", "directory", "shrunk", "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			listing(pageSize+1)(w, r)
			return
		}
		reply(map[string]any{"contents": []any{}, "totalNum": pageSize + 1})(w, r)
	})
	f.api("GET", "directory", "mixed", "", reply(map[string]any{
		"contents": []map[string]any{{"name": "d", "type": "dir"}, {"name": "x", "type": "doc", "size": "3"}},
		"totalNum": 2,
	}))

	ctx := context.Background()
	entries, err := c.List(ctx, "/big dir")
	if err != nil || len(entries) != 2*pageSize+5 {
		t.Fatalf("big: %d entries, %v", len(entries), err)
	}
	for i, e := range entries {
		if e.Name != fmt.Sprintf("f%05d", i) || e.Size != int64(i) || e.Dir {
			t.Fatalf("entry %d: %+v", i, e)
		}
	}
	if n := len(f.requests()); n != 3 {
		t.Errorf("%d page requests", n)
	}
	if entries, err := c.List(ctx, "/"); err != nil || len(entries) != 0 {
		t.Errorf("root: %v, %v", entries, err)
	}
	if _, err := c.List(ctx, "/shrunk"); err == nil {
		t.Error("truncated listing accepted")
	}
	entries, err = c.List(ctx, "/mixed")
	if err != nil || !slices.Equal(entries, []space.Entry{{Name: "d", Dir: true}, {Name: "x", Size: 3}}) {
		t.Errorf("mixed: %+v, %v", entries, err)
	}
}

func TestDownloadFollowsRedirectWithRange(t *testing.T) {
	f, c := newFake(t)
	content := "0123456789"
	f.api("GET", "file", "dir/a%20b.bin", "", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+cosHost+"/obj/key?sign=secret-signature", http.StatusFound)
	})
	f.api("GET", "file", "missing", "", func(w http.ResponseWriter, r *http.Request) {
		apiErr(w, http.StatusNotFound, "FileNotFound")
	})
	f.mux.HandleFunc("GET "+cosHost+"/obj/key", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("access_token") != "" {
			t.Error("access token leaked to object storage")
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
	})

	ctx := context.Background()
	resp, err := c.Download(ctx, "/dir/a b.bin", "bytes=2-5")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "2345" || resp.Header.Get("Content-Range") != "bytes 2-5/10" {
		t.Fatalf("ranged: %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
	}
	resp, err = c.Download(ctx, "/dir/a b.bin", "")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != content {
		t.Fatalf("full: %d %q", resp.StatusCode, body)
	}
	if _, err := c.Download(ctx, "/missing", ""); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}

func TestRejectedTokenIsRefreshedOnce(t *testing.T) {
	f, c := newFake(t)
	f.tokens, f.valid = []string{"stale", "fresh"}, "fresh"
	f.api("GET", "directory", "a", "info", reply(map[string]any{"type": "file", "size": "1"}))
	var moves []map[string]string
	f.api("PUT", "file", "b", "", func(w http.ResponseWriter, r *http.Request) {
		moves = append(moves, decodeBody(t, r))
	})
	f.api("PUT", "file", "c", "", func(w http.ResponseWriter, r *http.Request) {
		moves = append(moves, decodeBody(t, r))
		f.mu.Lock()
		f.valid = "newest"
		f.tokens = []string{"fresh", "newest"}
		f.mu.Unlock()
		apiErr(w, http.StatusUnauthorized, "InvalidAccessToken")
	})

	ctx := context.Background()
	if err := c.Move(ctx, "/a", "/b", false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.rejected, []string{"stale"}) {
		t.Errorf("rejected %v", f.rejected)
	}
	if len(moves) != 1 || moves[0]["from"] != "a" {
		t.Errorf("move bodies %v", moves)
	}

	// A rejected request is repeated once with the same body; a second
	// rejection is final.
	moves, f.rejected = nil, nil
	if err := c.Move(ctx, "/a", "/c", false); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("second rejection of the same request: %v", err)
	}
	if !slices.Equal(f.rejected, []string{"fresh"}) || len(moves) != 2 || moves[0]["from"] != "a" || moves[1]["from"] != "a" {
		t.Errorf("rejected %v, moves %v", f.rejected, moves)
	}

	// A token that stays rejected fails after exactly one retry.
	f.mu.Lock()
	f.tokens, f.valid, f.rejected, f.log = []string{"x1", "x2", "x3"}, "none", nil, nil
	f.mu.Unlock()
	if _, err := c.Stat(ctx, "/a"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("persistent rejection: %v", err)
	}
	if !slices.Equal(f.rejected, []string{"x1"}) || len(f.requests()) != 2 {
		t.Errorf("rejected %v after %v", f.rejected, f.requests())
	}
}

func TestSourceAndTransportErrors(t *testing.T) {
	f, c := newFake(t)
	f.tokenErr = errors.New("login required")
	if _, err := c.Stat(context.Background(), "/a"); !errors.Is(err, f.tokenErr) {
		t.Errorf("source error: %v", err)
	}
	f.tokenErr = nil
	f.tokens, f.valid = []string{"very-secret-token"}, "very-secret-token"
	c.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("network down")
	})}
	_, err := c.Stat(context.Background(), "/a")
	if err == nil || strings.Contains(err.Error(), "very-secret-token") || !strings.Contains(err.Error(), "network down") {
		t.Errorf("transport error: %v", err)
	}
	err = c.Upload(context.Background(), "/a", strings.NewReader("x"), 1)
	if err == nil || strings.Contains(err.Error(), "very-secret-token") {
		t.Errorf("upload transport error: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// store is a fake object storage bucket that checks signed headers.
type store struct {
	t       *testing.T
	mu      sync.Mutex
	objects map[string][]byte // key: path or path#part
	reject  int               // part number to reject
}

func (s *store) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "signed" || r.Header.Get("X-Cos-Security-Token") != "sts" {
		http.Error(w, "unsigned", http.StatusForbidden)
		return
	}
	if r.TransferEncoding != nil || r.ContentLength < 0 {
		s.t.Errorf("object PUT without Content-Length: %v %d", r.TransferEncoding, r.ContentLength)
	}
	key := r.URL.Path
	if n := r.URL.Query().Get("partNumber"); n != "" {
		if r.URL.Query().Get("uploadId") != "up-1" {
			http.Error(w, "no upload id", http.StatusBadRequest)
			return
		}
		if n == strconv.Itoa(s.reject) {
			http.Error(w, "rejected", http.StatusForbidden)
			return
		}
		key += "#" + n
	}
	data, err := io.ReadAll(r.Body)
	if err != nil || int64(len(data)) != r.ContentLength {
		s.t.Errorf("object body %d of %d bytes: %v", len(data), r.ContentLength, err)
	}
	s.mu.Lock()
	s.objects[key] = data
	s.mu.Unlock()
}

func signed() map[string]string {
	return map[string]string{"Authorization": "signed", "x-cos-security-token": "sts"}
}

func uploadFake(t *testing.T) (*fake, *Client, *store, *[]map[string]string) {
	f, c := newFake(t)
	s := &store{t: t, objects: map[string][]byte{}}
	f.mux.HandleFunc("PUT "+cosHost+"/", s.handle)
	var confirms []map[string]string
	f.api("POST", "file", "ck-1", "confirm", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("conflict_resolution_strategy") != "overwrite" {
			t.Errorf("confirm query %q", r.URL.RawQuery)
		}
		confirms = append(confirms, decodeBody(t, r))
		reply(map[string]any{"path": []string{"x"}})(w, r)
	})
	return f, c, s, &confirms
}

func crc(b []byte) string {
	return strconv.FormatUint(crc64.Checksum(b, crc64.MakeTable(crc64.ECMA)), 10)
}

func TestUploadSimple(t *testing.T) {
	for _, content := range [][]byte{nil, []byte("hello, smh")} {
		f, c, s, confirms := uploadFake(t)
		f.api("PUT", "file", "dir/new%20file.txt", "", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("conflict_resolution_strategy") != "overwrite" || q.Get("filesize") != strconv.Itoa(len(content)) {
				t.Errorf("simple upload query %q", r.URL.RawQuery)
			}
			decodeBody(t, r)
			reply(map[string]any{"confirmKey": "ck-1", "domain": cosHost, "path": "/lib/obj 1", "headers": signed()})(w, r)
		})
		if err := c.Upload(context.Background(), "/dir/new file.txt", bytes.NewReader(content), int64(len(content))); err != nil {
			t.Fatalf("%d bytes: %v", len(content), err)
		}
		if got, ok := s.objects["/lib/obj 1"]; !ok || !bytes.Equal(got, content) {
			t.Errorf("%d bytes: stored %q, %v", len(content), got, ok)
		}
		if len(*confirms) != 1 || (*confirms)[0]["crc64"] != crc(content) {
			t.Errorf("confirms %v, want crc64 %s", *confirms, crc(content))
		}
	}
}

func TestUploadMultipart(t *testing.T) {
	f, c, s, confirms := uploadFake(t)
	c.cache = md5Cache(t.TempDir())
	size := int64(simpleLimit + 3*minPartSize + 17)
	parts := int((size + minPartSize - 1) / minPartSize)
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i * 7 / 3)
	}
	soon := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	partHeaders := func(from, to int) map[string]any {
		m := map[string]any{}
		for n := from; n <= to; n++ {
			m[strconv.Itoa(n)] = map[string]any{"headers": signed()}
		}
		return m
	}
	f.api("POST", "file", "big.bin", "multipart", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("conflict_resolution_strategy") != "overwrite" || q.Get("filesize") != strconv.FormatInt(size, 10) {
			t.Errorf("multipart query %q", r.URL.RawQuery)
		}
		if got := decodeBody(t, r)["partNumberRange"]; got != fmt.Sprintf("1-%d", parts) {
			t.Errorf("initial range %q", got)
		}
		// Sign only two parts so that the rest needs renewal.
		reply(map[string]any{"confirmKey": "ck-1", "domain": cosHost, "path": "/lib/big", "uploadId": "up-1",
			"parts": partHeaders(1, 2), "expiration": later})(w, r)
	})
	var renewals []string
	f.api("POST", "file", "ck-1", "renew", func(w http.ResponseWriter, r *http.Request) {
		rng := decodeBody(t, r)["partNumberRange"]
		renewals = append(renewals, rng)
		var from, to int
		fmt.Sscanf(rng, "%d-%d", &from, &to)
		exp := later
		if from == 3 {
			exp = soon // forces another renewal before part 4
		}
		reply(map[string]any{"parts": partHeaders(from, to), "expiration": exp})(w, r)
	})

	if err := c.Upload(context.Background(), "/big.bin", bytes.NewReader(content), size); err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("3-%d", parts), fmt.Sprintf("4-%d", parts)}; !slices.Equal(renewals, want) {
		t.Errorf("renewals %v, want %v", renewals, want)
	}
	var joined []byte
	for n := 1; n <= parts; n++ {
		joined = append(joined, s.objects["/lib/big#"+strconv.Itoa(n)]...)
	}
	if len(s.objects) != parts || !bytes.Equal(joined, content) {
		t.Errorf("stored %d parts, %d bytes", len(s.objects), len(joined))
	}
	if len(*confirms) != 1 || (*confirms)[0]["crc64"] != crc(content) {
		t.Errorf("confirms %v", *confirms)
	}
	if got := c.cache.get(size, crc64.Checksum(content, crcTable)); got != md5hex(content) {
		t.Errorf("multipart MD5 = %q, want digest of the whole upload", got)
	}
}

func TestPartSizeKeepsPartLimit(t *testing.T) {
	if got := partSize(simpleLimit + 1); got != minPartSize {
		t.Errorf("part size %d for a small multipart upload", got)
	}
	for _, size := range []int64{simpleLimit + 1, maxParts * minPartSize, maxParts*minPartSize + 1, 200 << 30, 1 << 40} {
		ps := partSize(size)
		if parts := (size + ps - 1) / ps; parts > maxParts || ps%(1<<20) != 0 || ps < minPartSize {
			t.Errorf("size %d: part size %d gives %d parts", size, ps, parts)
		}
	}
}

func TestUploadFailsClosed(t *testing.T) {
	ticket := map[string]any{"confirmKey": "ck-1", "domain": cosHost, "path": "/lib/obj", "headers": signed()}
	cases := map[string]struct {
		body   io.Reader
		size   int64
		ticket map[string]any
		reject int
	}{
		"short body":        {strings.NewReader("abc"), 10, ticket, 0},
		"read error":        {io.MultiReader(strings.NewReader("ab"), iotestErr{}), 10, ticket, 0},
		"rejected object":   {strings.NewReader("abc"), 3, map[string]any{"confirmKey": "ck-1", "domain": cosHost, "path": "/lib/obj"}, 0},
		"incomplete ticket": {strings.NewReader("abc"), 3, map[string]any{"confirmKey": "ck-1", "path": "/lib/obj"}, 0},
		"rejected part":     {bytes.NewReader(make([]byte, simpleLimit+1)), simpleLimit + 1, nil, 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, c, s, confirms := uploadFake(t)
			s.reject = tc.reject
			f.api("PUT", "file", "f", "", reply(tc.ticket))
			f.api("POST", "file", "f", "multipart", reply(map[string]any{"confirmKey": "ck-1", "domain": cosHost,
				"path": "/lib/big", "uploadId": "up-1", "expiration": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"parts": map[string]any{"1": map[string]any{"headers": signed()}, "2": map[string]any{"headers": signed()}}}))
			if err := c.Upload(context.Background(), "/f", tc.body, tc.size); err == nil {
				t.Fatal("upload succeeded")
			}
			if len(*confirms) != 0 {
				t.Fatal("failed upload was confirmed")
			}
			if s.objects["/lib/big#3"] != nil {
				t.Error("upload continued after a rejected part")
			}
		})
	}
}

type iotestErr struct{}

func (iotestErr) Read([]byte) (int, error) { return 0, errors.New("client went away") }

func TestUploadRequiresConfirmation(t *testing.T) {
	f, c := newFake(t)
	s := &store{t: t, objects: map[string][]byte{}}
	f.mux.HandleFunc("PUT "+cosHost+"/", s.handle)
	f.api("PUT", "file", "f", "", reply(map[string]any{"confirmKey": "ck-1", "domain": cosHost, "path": "/lib/obj", "headers": signed()}))
	f.api("POST", "file", "ck-1", "confirm", reply(map[string]any{"status": 0}))
	if err := c.Upload(context.Background(), "/f", strings.NewReader("x"), 1); err == nil {
		t.Fatal("unconfirmed upload accepted")
	}
}

func TestRemove(t *testing.T) {
	f, c := newFake(t)
	f.api("GET", "directory", "f%20x", "info", reply(map[string]any{"type": "file"}))
	f.api("GET", "directory", "d", "info", reply(map[string]any{"type": "dir"}))
	f.api("GET", "directory", "gone", "info", func(w http.ResponseWriter, r *http.Request) {
		apiErr(w, http.StatusNotFound, "FileNotFound")
	})
	recycle := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("permanent") != "0" {
			t.Errorf("delete query %q", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusNoContent)
	}
	f.api("DELETE", "file", "f%20x", "", recycle)
	f.api("DELETE", "directory", "d", "", recycle)

	ctx := context.Background()
	if err := c.Remove(ctx, "/f x"); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(ctx, "/d"); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(ctx, "/gone"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("gone: %v", err)
	}
	want := []string{
		"GET pan.sjtu.edu.cn/api/v1/directory/lib/sp/f%20x",
		"DELETE pan.sjtu.edu.cn/api/v1/file/lib/sp/f%20x",
		"GET pan.sjtu.edu.cn/api/v1/directory/lib/sp/d",
		"DELETE pan.sjtu.edu.cn/api/v1/directory/lib/sp/d",
		"GET pan.sjtu.edu.cn/api/v1/directory/lib/sp/gone",
	}
	if got := f.requests(); !slices.Equal(got, want) {
		t.Errorf("requests\n%v\nwant\n%v", got, want)
	}
}

func TestMove(t *testing.T) {
	f, c := newFake(t)
	f.api("GET", "directory", "src%20dir", "info", reply(map[string]any{"type": "dir"}))
	f.api("GET", "directory", "a", "info", reply(map[string]any{"type": "file"}))
	f.api("GET", "directory", "gone", "info", func(w http.ResponseWriter, r *http.Request) {
		apiErr(w, http.StatusNotFound, "FileNotFound")
	})
	move := func(from, strategy string, status int, code string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if got := r.URL.Query().Get("conflict_resolution_strategy"); got != strategy {
				t.Errorf("strategy %q, want %q", got, strategy)
			}
			if got := decodeBody(t, r)["from"]; got != from {
				t.Errorf("from %q, want %q", got, from)
			}
			if status != 0 {
				apiErr(w, status, code)
			}
		}
	}
	f.api("PUT", "directory", "dst/new%2Bname", "", move("src dir", "ask", 0, ""))
	f.api("PUT", "file", "exists", "", move("a", "ask", http.StatusConflict, "SameNameDirectoryOrFileExists"))
	f.api("PUT", "file", "taken", "", move("a", "overwrite", 0, ""))
	f.api("PUT", "file", "locked", "", move("a", "overwrite", http.StatusForbidden, "NoPermission"))

	ctx := context.Background()
	check := func(name string, err error, target error, want ...string) {
		t.Helper()
		if (target == nil && err != nil) || (target != nil && !errors.Is(err, target)) {
			t.Errorf("%s: %v, want %v", name, err, target)
		}
		f.mu.Lock()
		got := f.log
		f.log = nil
		f.mu.Unlock()
		if !slices.Equal(got, want) {
			t.Errorf("%s requests\n%v\nwant\n%v", name, got, want)
		}
	}
	const api = "pan.sjtu.edu.cn/api/v1/"
	check("rename dir", c.Move(ctx, "/src dir", "/dst/new+name", false), nil,
		"GET "+api+"directory/lib/sp/src%20dir", "PUT "+api+"directory/lib/sp/dst/new%2Bname")
	check("existing destination", c.Move(ctx, "/a", "/exists", false), fs.ErrExist,
		"GET "+api+"directory/lib/sp/a", "PUT "+api+"file/lib/sp/exists")
	check("overwrite", c.Move(ctx, "/a", "/taken", true), nil,
		"GET "+api+"directory/lib/sp/a", "PUT "+api+"file/lib/sp/taken")
	// A failed overwrite is a single request, so the destination survives.
	check("failed overwrite", c.Move(ctx, "/a", "/locked", true), fs.ErrPermission,
		"GET "+api+"directory/lib/sp/a", "PUT "+api+"file/lib/sp/locked")
	check("missing source", c.Move(ctx, "/gone", "/taken", true), fs.ErrNotExist,
		"GET "+api+"directory/lib/sp/gone")
}

func TestCopy(t *testing.T) {
	f, c := newFake(t)
	f.api("GET", "directory", "a%20file", "info", reply(map[string]any{"type": "file"}))
	f.api("PUT", "file", "copy", "", func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		if body["copyFrom"] != "a file" || len(body) != 1 || r.URL.Query().Get("conflict_resolution_strategy") != "overwrite" {
			t.Error("unexpected copy request")
		}
	})
	if err := c.Copy(t.Context(), "/a file", "/copy", true); err != nil {
		t.Fatal(err)
	}
	if len(f.requests()) != 2 {
		t.Error("expected one metadata read and a server-side copy")
	}
}
