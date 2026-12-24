package main

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/auth"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/credential"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/rclonecmd"
)

type fixture struct {
	t                     *testing.T
	cloud                 *testCloud
	url, home, root, file string
	config                string
	keys                  map[string]credential.Pair
	c                     client
}

func put(t *testing.T, root, name, value string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}
func get(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newFixture(t *testing.T, vaults ...string) *fixture {
	t.Helper()
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is not on PATH")
	}
	f := &fixture{t: t, home: t.TempDir(), root: t.TempDir(), keys: map[string]credential.Pair{}}
	setClientHome(t, f.home)
	srv := httptest.NewServer(protect("", new(auth.Service).Handler()))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.file = filepath.Join(f.home, "sync.toml")
	f.cloud = &testCloud{t: t, root: "Sync", files: map[string][]byte{
		"Sync/RCLONE_TEST": {}, "Sync/PCDoc/RCLONE_TEST": {}, "Sync/Rime/RCLONE_TEST": {},
		"Sync/PCDoc/报告.md": []byte("old"), "Sync/Rime/dict": []byte("v1"),
		"Sync/Recovery-previous-old/path": []byte("past"), "Sync/rEcOvErY-pReViOuS-new/path": []byte("past"),
	}}
	f.c = client{f.cloud, func(_ context.Context, ref string) (credential.Pair, error) { return f.keys[ref], nil }}
	for _, dir := range []string{"", "PCDoc", "Rime"} {
		put(t, f.root, filepath.Join(dir, marker), "")
	}
	f.config = fmt.Sprintf("[sync]\nlocal = '%s'\nremote = 'Sync'\nauthd_url = '%s'\n", f.root, srv.URL)
	for _, name := range vaults {
		ref := strings.ToLower(name)
		f.config += fmt.Sprintf("[[encrypted]]\npath = '%s'\ncredential = '%s'\n", name, ref)
		password, err := credential.Obscure(t.Context(), "synthetic-"+name)
		if err != nil {
			t.Fatal(err)
		}
		salt, err := credential.Obscure(t.Context(), "independent-"+name)
		if err != nil {
			t.Fatal(err)
		}
		f.keys[ref] = credential.Pair{Password: password, Password2: salt}
		put(t, f.root, name+"/"+marker, "marker-"+name)
		put(t, f.root, name+"/nested/private.txt", "sensitive-"+name)
		// Prepare existing ciphertext directly with native crypt, outside DAV.
		raw := t.TempDir()
		cmd := rclonecmd.Command(t.Context(), "copy", filepath.Join(f.root, name), "prior:")
		cmd.Env = append(cmd.Env, "RCLONE_CONFIG_PRIOR_TYPE=crypt", "RCLONE_CONFIG_PRIOR_REMOTE="+raw,
			"RCLONE_CONFIG_PRIOR_PASSWORD="+password, "RCLONE_CONFIG_PRIOR_PASSWORD2="+salt,
			"RCLONE_CONFIG_PRIOR_DIRECTORY_NAME_ENCRYPTION=true", "RCLONE_CONFIG_PRIOR_FILENAME_ENCODING=base32", "RCLONE_CONFIG_PRIOR_FILENAME_ENCRYPTION=standard")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		if err := filepath.WalkDir(raw, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(raw, p)
			f.cloud.files["Sync/"+name+"/"+filepath.ToSlash(rel)], err = os.ReadFile(p)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.config += "[filters]\nexclude = ['Recovery-previous-*']\n"
	put(t, f.home, "sync.toml", f.config)
	return f
}

func (f *fixture) run(o options) error {
	setClientHome(f.t, f.home)
	err, _ := f.c.attempt(f.t.Context(), f.file, o, 0)
	return err
}
func (f *fixture) must(o options) {
	f.t.Helper()
	if err := f.run(o); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) profile() *profile {
	setClientHome(f.t, f.home)
	p, _ := profileAt(f.file)
	if err := p.read(); err != nil {
		f.t.Fatal(err)
	}
	return p
}
func (f *fixture) device() *fixture {
	other := *f
	other.root, other.home = f.t.TempDir(), f.t.TempDir()
	other.config = strings.Replace(f.config, f.root, other.root, 1)
	other.file = filepath.Join(other.home, "sync.toml")
	put(f.t, other.home, "sync.toml", other.config)
	for _, d := range []string{"", "PCDoc", "Rime", "Recovery"} {
		put(f.t, other.root, filepath.Join(d, marker), get(f.t, f.root, filepath.Join(d, marker)))
	}
	return &other
}

func TestManagedSync(t *testing.T) {
	f := newFixture(t, "Recovery", "Archive")
	old := maps.Clone(f.cloud.files)
	put(t, f.root, "root.md", "root")
	put(t, f.root, "rEcOvErY-previous-ignored/secret", "ignore")
	if err := os.Remove(filepath.Join(f.root, marker)); err != nil {
		t.Fatal(err)
	}
	if err := f.run(options{dry: true}); err != errMarker {
		t.Fatal(err)
	}
	put(t, f.root, marker, "")
	delete(f.cloud.files, "Sync/RCLONE_TEST")
	if err := f.run(options{dry: true}); err != errMarker {
		t.Fatal(err)
	}
	f.cloud.files["Sync/RCLONE_TEST"] = []byte{}
	f.must(options{dry: true})
	if !maps.EqualFunc(old, f.cloud.files, bytes.Equal) {
		t.Fatal("preview modified remote")
	}
	if _, err := os.Stat(f.profile().dir); !os.IsNotExist(err) {
		t.Fatal("preview enrolled root")
	}
	if _, err := os.Stat(filepath.Join(f.root, "Rime", "dict")); !os.IsNotExist(err) {
		t.Fatal("preview modified local")
	}
	f.must(options{resync: true})
	if get(t, f.root, "PCDoc/报告.md") != "old" || string(f.cloud.files["Sync/root.md"]) != "root" {
		t.Fatal("initial merge")
	}
	for k, b := range old {
		if !bytes.Equal(b, f.cloud.files[k]) {
			t.Fatal("changed existing cloud object")
		}
	}
	for _, k := range []string{"Recovery", "Archive"} {
		if f.cloud.stats[k].Uploads != 0 {
			t.Fatal("re-encrypted existing files")
		}
	}
	if f.cloud.stats["history"].Requests != 0 {
		t.Fatal("touched history")
	}
	f.cloud.stats = nil
	f.must(options{})
	if f.cloud.stats[""].Downloads != 0 || f.cloud.stats["Recovery"].Uploads != 0 {
		t.Fatal("unexpected warm transfers")
	}
	put(t, f.root, "新增/笔记.md", "note")
	put(t, f.root, "Archive/new", "sensitive-Archive")
	f.cloud.files["Sync/Rime/dict"] = []byte("v2")
	f.must(options{})
	if get(t, f.root, "Rime/dict") != "v2" || string(f.cloud.files["Sync/新增/笔记.md"]) != "note" {
		t.Fatal("bidirectional change")
	}
	for name, b := range f.cloud.files {
		if strings.Contains(name, "private") || strings.Contains(name, "nested") || bytes.Contains(b, []byte("sensitive-")) || bytes.Contains(b, []byte("marker-")) || string(b) == "ignore" {
			t.Fatal("ordinary path or plaintext leak")
		}
	}
	p := f.profile()
	var cp checkpoint
	if err := readJSON(filepath.Join(p.dir, "stage-0.json"), &cp); err != nil {
		t.Fatal(err)
	}
	for _, b := range cp.Listings {
		if bytes.Contains(bytes.ToLower(b), []byte("recovery")) || bytes.Contains(b, []byte("Archive")) {
			t.Fatal("protected entry in ordinary listing")
		}
	}
	for _, d := range []string{"Recovery-previous-old", "rEcOvErY-pReViOuS-new"} {
		if _, err := os.Stat(filepath.Join(f.root, d)); !os.IsNotExist(err) {
			t.Fatal("history downloaded")
		}
	}
}

func TestManagedTwoDevices(t *testing.T) {
	a := newFixture(t, "Recovery")
	a.must(options{resync: true})
	b := a.device()
	b.must(options{resync: true})
	for _, name := range []string{"PCDoc/报告.md", "Recovery/nested/private.txt"} {
		put(t, a.root, name, "AAA")
		put(t, b.root, name, "BBB")
	}
	put(t, a.root, "Recovery/新增.md", "additional")
	a.must(options{})
	b.must(options{})
	a.must(options{})
	for _, d := range []*fixture{a, b} {
		if get(t, d.root, "PCDoc/报告.md") != "AAA" || get(t, d.root, "PCDoc/报告.local1.md") != "BBB" ||
			get(t, d.root, "Recovery/nested/private.txt") != "AAA" || get(t, d.root, "Recovery/nested/private.local1.txt") != "BBB" ||
			get(t, d.root, "Recovery/新增.md") != "additional" {
			t.Fatal("missing versions")
		}
	}
}

func TestManagedBoundaries(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	p := f.profile()
	old := maps.Clone(f.cloud.files)
	put(t, f.root, "pending", "unpublished")
	t.Setenv("RCLONE_FORCE", "true")
	t.Setenv("RCLONE_DELETE_EXCLUDED", "true")
	for _, variant := range []string{"", strings.Replace(f.config, "Recovery'", "Other'", 1), strings.Split(f.config, "[[encrypted]]")[0], f.config + "unknown=true\n"} {
		put(t, f.home, "sync.toml", variant)
		if f.run(options{}) == nil {
			t.Fatal("accepted bad configuration")
		}
	}
	os.Remove(f.file)
	if f.run(options{}) != errConfig {
		t.Fatal("missing TOML")
	}
	for _, args := range [][]string{{f.root, "Other"}, {filepath.Join(f.root, "Recovery"), "Other"}, {t.TempDir(), "Sync/PCDoc"}} {
		if err := bisync(t.Context(), append(args, f.url), f.cloud); err != errOverlap {
			t.Fatalf("raw bypass: %v", err)
		}
	}
	put(t, f.home, "sync.toml", f.config)
	put(t, p.dir, "filters", "")
	if f.run(options{resync: true}) != errBoundary {
		t.Fatal("tampered filter")
	}
	put(t, p.dir, "filters", p.rules)
	saved := get(t, p.dir, "stage-1.json")
	put(t, p.dir, "stage-1.json", "{}")
	if f.run(options{}) != errState {
		t.Fatal("broken baseline")
	}
	put(t, p.dir, "stage-1.json", saved)
	src := filepath.Join(f.root, "Recovery")
	if err := os.Rename(src, src+"-renamed"); err != nil {
		t.Fatal(err)
	}
	put(t, src, marker, "marker-Recovery")
	if f.run(options{resync: true}) != errBoundary {
		t.Fatal("replaced directory")
	}
	if !maps.EqualFunc(old, f.cloud.files, bytes.Equal) {
		t.Fatal("write before preflight")
	}
}

func TestManagedPartial(t *testing.T) {
	f := newFixture(t, "Recovery", "Archive")
	f.must(options{resync: true})
	old := f.keys["recovery"]
	for i, bad := range []credential.Pair{{}, f.keys["archive"]} {
		f.keys["recovery"] = bad
		put(t, f.root, "pending", fmt.Sprint(i))
		if err := f.run(options{}); err != errPartial {
			t.Fatal(err)
		}
		if string(f.cloud.files["Sync/pending"]) != fmt.Sprint(i) {
			t.Fatal("safe changes blocked")
		}
	}
	f.keys["recovery"] = old
	f.cloud.files["Sync/Recovery/unreadable"] = []byte("unknown")
	if err := f.run(options{}); err != errPartial {
		t.Fatal(err)
	}
	p := f.profile()
	status := get(t, p.state, filepath.Base(p.statusFile()))
	for _, s := range []string{"private.txt", "sensitive-", old.Password, old.Password2, f.url} {
		if strings.Contains(status, s) {
			t.Fatal("sensitive status")
		}
	}
	if !strings.Contains(status, "partial failure") {
		t.Fatal("no visible failure")
	}
}

func TestManagedTraffic(t *testing.T) {
	f := newFixture(t, "Recovery")
	for _, run := range []string{"cold", "warm", "change", "missingCRC"} {
		f.cloud.stats = nil
		switch run {
		case "change":
			put(t, f.root, "Recovery/nested/private.txt", "changed")
			put(t, f.root, "PCDoc/报告.md", "new")
		case "missingCRC":
			f.cloud.missingCRC = "Sync/PCDoc/报告.md"
		}
		f.must(options{resync: run == "cold"})
		for _, k := range []string{"", "Recovery"} {
			t.Logf("%s %q %+v", run, k, f.cloud.stats[k])
		}
		if run == "warm" && (f.cloud.stats[""].Downloads != 0 || f.cloud.stats["Recovery"].Downloads > 1) {
			t.Fatal("cache missed")
		}
		if run == "missingCRC" && f.cloud.stats[""].Downloads == 0 {
			t.Fatal("checksum fallback skipped")
		}
	}
}

func TestManagedPolicy(t *testing.T) {
	home := t.TempDir()
	setClientHome(t, home)
	root := t.TempDir()
	for _, invalid := range []string{"../file", "/abs", "R*", "sub/..", "C:/escape", "R?", "R[0]", "R{1,2}", "Recovery-previous-1", "rEcOvErY", "Recovery/inside", "Café", "outer"} {
		config := fmt.Sprintf("[sync]\nlocal='%s'\nremote='Sync'\n", root)
		for i, rel := range []string{"Recovery", "Cafe\u0301", "outer/path", invalid} {
			config += fmt.Sprintf("[[encrypted]]\npath='%s'\ncredential='ref%d'\n", rel, i)
		}
		put(t, home, "sync.toml", config)
		p, _ := profileAt(filepath.Join(home, "sync.toml"))
		if p.read() != errConfig {
			t.Fatalf("accepted %q", invalid)
		}
	}
}

func TestManagedMoves(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	prior := maps.Clone(f.cloud.files)
	src := filepath.Join(f.root, "Recovery", "nested", "private.txt")
	dest := filepath.Join(f.root, "outside")
	if err := os.Link(src, dest); err != nil {
		t.Fatal(err)
	}
	if f.run(options{dry: true}) != errBoundary {
		t.Fatal("hard link crossed boundary")
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src, dest); err != nil {
		t.Fatal(err)
	}
	if err := f.run(options{maxDelete: 100}); err != errBoundary {
		t.Fatalf("authorized deletion allowed a move: %v", err)
	}
	if !maps.EqualFunc(prior, f.cloud.files, bytes.Equal) {
		t.Fatal("leaked moved data")
	}
	if err := os.Rename(dest, src); err != nil {
		t.Fatal(err)
	}
	put(t, f.root, "copied", get(t, f.root, "Recovery/nested/private.txt"))
	f.must(options{})
	if string(f.cloud.files["Sync/copied"]) != "sensitive-Recovery" {
		t.Fatal("explicit ordinary copy not uploaded")
	}
}

func TestManagedIsolation(t *testing.T) {
	f := newFixture(t, "Recovery")
	t.Setenv("RCLONE_DELETE_EXCLUDED", "true")
	t.Setenv("RCLONE_FORCE", "true")
	t.Setenv("RCLONE_CONFIG_VAULT_TYPE", "local")
	f.must(options{resync: true})
	p := f.profile()
	if err := filepath.WalkDir(filepath.Join(p.dir, "backups-0"), func(name string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if bytes.Contains([]byte(get(t, filepath.Dir(name), d.Name())), []byte("sensitive-Recovery")) {
			t.Fatal("protected bytes in ordinary backup")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original := treeContents(t, p.dir)
	put(t, f.root, "before", "pending")
	f.must(options{dry: true})
	if !maps.Equal(original, treeContents(t, p.dir)) {
		t.Fatal("preview touched published state")
	}
	var cp checkpoint
	if err := readJSON(filepath.Join(p.dir, "stage-1.json"), &cp); err != nil {
		t.Fatal(err)
	}
	object := "Sync/Recovery/" + cp.Files["nested/private.txt"].CipherPath
	damaged := bytes.Clone(f.cloud.files[object])
	damaged[len(damaged)-1] ^= 1
	f.cloud.files[object] = damaged
	if err := f.run(options{}); err != errPartial {
		t.Fatal(err)
	}
	if get(t, p.dir, "stage-1.json") != original["stage-1.json"] || !bytes.Equal(damaged, f.cloud.files[object]) {
		t.Fatal("corruption blessed or overwritten")
	}
	if string(f.cloud.files["Sync/before"]) != "pending" {
		t.Fatal("safe stage blocked")
	}
}

func TestManagedReplacementDuringUpload(t *testing.T) {
	f := newFixture(t, "Recovery")
	f.must(options{resync: true})
	put(t, f.root, "upload", "new")
	put(t, f.root, "Recovery/new", "new")
	stall := &stalledUpload{testCloud: f.cloud, started: make(chan struct{}), stopped: make(chan struct{})}
	f.c.transport = stall
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { err, _ := f.c.attempt(ctx, f.file, options{}, 0); done <- err }()
	select {
	case <-stall.started:
	case err := <-done:
		t.Fatalf("upload did not start: %v", err)
	case <-ctx.Done():
		t.Fatal("upload did not start")
	}
	src := filepath.Join(f.root, "Recovery")
	if err := os.Rename(src, src+"-moved"); err != nil {
		t.Fatal(err)
	}
	put(t, src, marker, "replacement")
	select {
	case <-stall.stopped:
	case <-ctx.Done():
		t.Fatal("upload survived directory replacement")
	}
	if err := <-done; err != errBoundary {
		t.Fatalf("replacement: %v", err)
	}
	if _, ok := f.cloud.files["Sync/upload"]; ok || f.cloud.stats["Recovery"].Uploads != 0 {
		t.Fatal("continued after replacement")
	}
}

func TestManagedLinkedState(t *testing.T) {
	f := newFixture(t, "Recovery")
	p := f.profile()
	if err := os.MkdirAll(filepath.Dir(p.state), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.root, p.state); err != nil {
		t.Skipf("directory links unavailable: %v", err)
	}
	before := treeContents(t, f.root)
	if err := f.run(options{dry: true}); err != errBoundary {
		t.Fatalf("state alias was accepted: %v", err)
	}
	if !maps.Equal(before, treeContents(t, f.root)) || f.cloud.issued != 0 {
		t.Fatal("accessed tree before validating state")
	}
}

func TestManagedNested(t *testing.T) {
	f := newFixture(t, "Recovery", "Archive")
	f.config = strings.Replace(f.config, "path = 'Archive'", "path = 'Shared/Archive'", 1)
	put(t, f.home, "sync.toml", f.config)
	put(t, f.root, "Shared/ordinary", "public")
	if err := os.Rename(filepath.Join(f.root, "Archive"), filepath.Join(f.root, "Shared", "Archive")); err != nil {
		t.Fatal(err)
	}
	for name, data := range maps.Clone(f.cloud.files) {
		if strings.HasPrefix(name, "Sync/Archive/") {
			f.cloud.files[strings.Replace(name, "Sync/Archive/", "Sync/Shared/Archive/", 1)] = data
			delete(f.cloud.files, name)
		}
	}
	f.must(options{resync: true})
	put(t, f.root, "Shared/Archive/nested/other", "sensitive-Archive")
	f.must(options{})
	if string(f.cloud.files["Sync/Shared/ordinary"]) != "public" {
		t.Fatal("ordinary sibling was skipped")
	}
	for name, data := range f.cloud.files {
		if strings.Contains(name, "/nested/") || bytes.Contains(data, []byte("sensitive-Archive")) {
			t.Fatal("protected nested content leaked")
		}
	}
}
