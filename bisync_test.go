package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/auth"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
	"github.com/coder/websocket"
)

func setClientHome(t *testing.T, home string) {
	t.Helper()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "AppData", "LocalAppData"} {
		t.Setenv(k, home)
	}
}

// Pause a single upload before storage accepts any bytes.
type stalledUpload struct {
	*testCloud
	started, resume, stopped chan struct{}
}

func (s *stalledUpload) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "objects.test" && req.Method == http.MethodPut {
		close(s.started)
		select {
		case <-s.resume:
		case <-req.Context().Done():
			req.Body.Close()
			close(s.stopped)
			return nil, req.Context().Err()
		}
	}
	return s.testCloud.RoundTrip(req)
}

func TestBisyncHTTPSProxy(t *testing.T) {
	const owner = "user@example.test"
	upstream := httptest.NewServer(protect(owner, new(auth.Service).Handler()))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	proxy := httputil.NewSingleHostReverseProxy(u)
	var allowed atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if allowed.Load() {
			r.Header.Set("Tailscale-User-Login", owner)
		}
		proxy.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	lock := func(run func(context.Context) error) error {
		return space.WithBisyncLock(t.Context(), server.URL, server.Client().Transport, run)
	}
	idle := func(context.Context) error { return nil }
	if err := lock(idle); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("missing identity: %v", err)
	}
	allowed.Store(true)
	if err := lock(func(context.Context) error {
		if err := lock(idle); err == nil || !strings.Contains(err.Error(), "another bisync") {
			t.Errorf("contention: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := lock(idle); err != nil {
		t.Fatal(err)
	}
}

func TestBisyncLockLostDuringUpload(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is not on PATH")
	}
	setClientHome(t, t.TempDir())
	local := t.TempDir()
	for n, b := range map[string]string{"RCLONE_TEST": "", "doc": "local"} {
		if err := os.WriteFile(filepath.Join(local, n), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cloud := &stalledUpload{testCloud: &testCloud{t: t, root: "PCDoc", files: map[string][]byte{"PCDoc/RCLONE_TEST": {}}}, started: make(chan struct{}), stopped: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		select {
		case <-cloud.started:
		case <-ctx.Done():
		}
	}))
	defer srv.Close()
	err := bisync(ctx, []string{"--resync", local, "PCDoc", srv.URL}, cloud)
	if err == nil || !strings.Contains(err.Error(), "lost the bisync lock") {
		t.Fatalf("lock loss returned %v", err)
	}
	select {
	case <-cloud.stopped:
	case <-ctx.Done():
		t.Fatal("in-flight upload was not canceled")
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if _, ok := cloud.files["PCDoc/doc"]; ok {
		t.Fatal("upload was confirmed after lock loss")
	}
}

func TestBisyncArguments(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	setClientHome(t, home)
	reject := func(want string, args ...string) {
		t.Helper()
		if err := run(append([]string{"bisync"}, args...)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("bisync %v: %v, want %q", args, err, want)
		}
	}
	reject("Usage:")
	reject("Usage:", dir)
	reject("Usage:", "--max-delete", "101", dir, "x")
	reject("Usage:", "--max-delete", "-1", dir, "x")
	reject("Usage:", "--force", dir, "x")
	reject("configuration directory", home, "PCDoc")
	reject("missing", filepath.Join(dir, "missing"), "x")
	reject("authd URL", dir, "x", "http://remote")
	for _, remote := range []string{"", ".", "../x", "x/../y", "/x", `x\y`} {
		reject("PAN_DIR must be", dir, remote)
	}
}

func TestBisyncDirectoryAliases(t *testing.T) {
	docs, links := t.TempDir(), t.TempDir()
	alias := filepath.Join(links, "alias")
	if err := os.Symlink(docs, alias); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	check := func(root, home, want string) {
		t.Helper()
		setClientHome(t, home)
		err := run([]string{"bisync", "--resync", "--dry-run", root, "PCDoc", srv.URL})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("root %q, home %q: %v, want %q", root, home, err, want)
		}
	}
	check(alias, filepath.Join(docs, "future", "config"), "configuration directory")
	check(docs, filepath.Join(alias, "future", "config"), "configuration directory")
	check(alias, t.TempDir(), "authd denied access")
	setClientHome(t, docs)
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sjtu-pan-authd"), 0700); err != nil {
		t.Fatal(err)
	}
	check(alias, docs, "configuration directory")
}

func TestBisyncCacheUnderLocalRoot(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is not on PATH")
	}
	local := t.TempDir()
	setClientHome(t, t.TempDir())
	t.Setenv("XDG_CACHE_HOME", local)
	t.Setenv("LocalAppData", local)
	if dir, err := os.UserCacheDir(); err != nil || dir != local {
		t.Skip("system cache directory cannot be redirected independently")
	}
	if err := os.WriteFile(filepath.Join(local, "RCLONE_TEST"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	cloud := &testCloud{t: t, root: "PCDoc", files: map[string][]byte{"PCDoc/RCLONE_TEST": {}, "PCDoc/file": []byte("contents")}}
	srv := httptest.NewServer(protect("", new(auth.Service).Handler()))
	defer srv.Close()
	if err := bisync(t.Context(), []string{"--resync", local, "PCDoc", srv.URL}, cloud); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(local, "sjtu-pan-authd")); !os.IsNotExist(err) {
		t.Fatal("sync created a cache inside the local folder")
	}
	if b, err := os.ReadFile(filepath.Join(local, "file")); err != nil || string(b) != "contents" {
		t.Fatalf("download without cache: %q, %v", b, err)
	}
}

// Exercise the same authd lock and on-demand bridge across independent rclone
// processes. Only the token, SMH and object-storage requests are simulated.
func TestBisync(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is not on PATH")
	}
	t.Setenv("RCLONE_FORCE", "true")
	service := new(auth.Service)
	srv := httptest.NewServer(protect("", service.Handler()))
	defer srv.Close()
	const root = "Documents/PCDoc"
	const name = "工作 notes.md"
	const remote = root + "/" + name
	cloud := &testCloud{t: t, root: root, files: map[string][]byte{
		root + "/RCLONE_TEST": {}, remote: []byte("c0"), root + "/keep": []byte("other"),
	}}
	write := func(dir, n, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, n), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(dir, n, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil || string(b) != want {
			t.Fatalf("%s = %q, %v; want %q", n, b, err, want)
		}
	}
	a, b := t.TempDir(), t.TempDir()
	homes := map[string]string{a: t.TempDir(), b: t.TempDir()}
	sync := func(dir string, opts ...string) error {
		setClientHome(t, homes[dir])
		return bisync(t.Context(), append(opts, dir, root, srv.URL), cloud)
	}
	must := func(dir string, opts ...string) {
		t.Helper()
		if err := sync(dir, opts...); err != nil {
			t.Fatalf("bisync %v: %v", opts, err)
		}
	}
	write(a, "keep", "local")
	if err := sync(a, "--resync"); err == nil {
		t.Fatal("initialized without local RCLONE_TEST")
	}
	check(a, "keep", "local")
	for _, dir := range []string{a, b} {
		write(dir, "RCLONE_TEST", "")
	}
	delete(cloud.files, root+"/RCLONE_TEST")
	if err := sync(a, "--resync"); err == nil {
		t.Fatal("initialized without remote RCLONE_TEST")
	}
	check(a, "keep", "local")
	cloud.files[root+"/RCLONE_TEST"] = []byte{}
	if err := sync(a); err == nil {
		t.Fatal("initialized without --resync")
	}
	must(a, "--dry-run", "--resync")
	check(a, "keep", "local")
	if string(cloud.files[root+"/keep"]) != "other" {
		t.Fatal("preview changed cloud file")
	}
	if _, err := os.Stat(filepath.Join(a, name)); !os.IsNotExist(err) {
		t.Fatal("preview wrote local file")
	}
	must(a, "--resync")
	check(a, "keep", "other")
	check(a, name, "c0")
	write(a, "keep", "again")
	must(a, "--resync")
	check(a, "keep", "other")
	var backups []string
	if err := filepath.WalkDir(homes[a], func(p string, d os.DirEntry, err error) error {
		if err != nil || d.Name() != "keep" {
			return err
		}
		data, err := os.ReadFile(p)
		backups = append(backups, string(data))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(backups)
	if !slices.Equal(backups, []string{"again", "local"}) {
		t.Fatalf("local versions after two resyncs: %q", backups)
	}
	must(b, "--resync")
	check(b, name, "c0")
	before := cloud.downloads
	must(a)
	if cloud.downloads != before {
		t.Fatalf("warm sync downloaded %d objects", cloud.downloads-before)
	}
	cloud.missingCRC = remote
	must(a)
	if cloud.downloads-before != 1 {
		t.Fatalf("one missing checksum downloaded %d objects", cloud.downloads-before)
	}
	cloud.missingCRC = ""
	// The remote clock and sizes never change.
	cloud.files[remote] = []byte("c1")
	must(a)
	check(a, name, "c1")
	must(b)
	write(a, name, "a2")
	write(b, name, "b2")
	setClientHome(t, homes[a])
	stall := &stalledUpload{testCloud: cloud, started: make(chan struct{}), resume: make(chan struct{}), stopped: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bisync(ctx, []string{a, root, srv.URL}, stall) }()
	select {
	case <-stall.started:
	case err := <-done:
		t.Fatalf("first run ended before uploading: %v", err)
	case <-ctx.Done():
		t.Fatal("first upload never started")
	}
	issued := cloud.issued
	if err := sync(b); err == nil || !strings.Contains(err.Error(), "another bisync") || cloud.issued != issued {
		t.Errorf("competing run was not rejected before token issuance: %v", err)
	}
	close(stall.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	must(b)
	must(a)
	for _, dir := range []string{a, b} {
		check(dir, name, "a2")
		check(dir, "工作 notes.local1.md", "b2")
	}
	before = cloud.downloads
	must(a)
	must(b)
	if cloud.downloads != before {
		t.Fatalf("warm clients downloaded %d objects after conflict", cloud.downloads-before)
	}
	if err := os.Rename(filepath.Join(a, name), filepath.Join(a, "renamed.md")); err != nil {
		t.Fatal(err)
	}
	if err := sync(a); err == nil || string(cloud.files[remote]) != "a2" || cloud.files[root+"/renamed.md"] != nil {
		t.Fatal("rename guard failed")
	}
	if err := os.Rename(filepath.Join(a, "renamed.md"), filepath.Join(a, name)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(a, name)); err != nil {
		t.Fatal(err)
	}
	if err := sync(a); err == nil || string(cloud.files[remote]) != "a2" {
		t.Fatal("deletion guard failed")
	}
	must(a, "--max-delete", "30", "--dry-run")
	if string(cloud.files[remote]) != "a2" {
		t.Fatal("preview propagated a deletion")
	}
	must(a, "--max-delete", "30")
	if _, ok := cloud.files[remote]; ok {
		t.Fatal("approved delete did not propagate")
	}
}
