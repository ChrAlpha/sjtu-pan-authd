package main

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func treeContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[name] = get(t, dir, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestManagedMigration(t *testing.T) {
	f := newFixture(t, "Recovery")
	rime := filepath.Join(f.root, "Rime")
	f.cloud.files["Sync/Rime/词库"] = []byte("old")
	legacy := func(home string, flags ...string) {
		t.Helper()
		setClientHome(t, home)
		if err := bisync(t.Context(), append(flags, rime, "Sync/Rime", f.url), f.cloud); err != nil {
			t.Fatal(err)
		}
	}
	legacy(f.home, "--resync")
	legacyDir := func(home string) string {
		t.Helper()
		setClientHome(t, home)
		dir, err := os.UserConfigDir()
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, "sjtu-pan-authd", "bisync")
	}
	old := legacyDir(f.home)
	cloneLegacy := func() string {
		t.Helper()
		home := t.TempDir()
		if err := os.CopyFS(legacyDir(home), os.DirFS(old)); err != nil {
			t.Fatal(err)
		}
		return home
	}

	// Two pending local edits must converge against the old pair before
	// cloud-first initialization of the new root can replace local versions.
	put(t, rime, "dict", "v2")
	put(t, rime, "词库", "new")
	previous, local, remote := treeContents(t, old), treeContents(t, f.root), maps.Clone(f.cloud.files)
	legacy(cloneLegacy(), "--dry-run")
	if len(previous) == 0 || !maps.Equal(previous, treeContents(t, old)) ||
		!maps.Equal(local, treeContents(t, f.root)) || !maps.EqualFunc(remote, f.cloud.files, bytes.Equal) {
		t.Fatal("legacy preview touched live state or data")
	}
	legacy(f.home)
	check := func(a, b string) {
		t.Helper()
		if get(t, rime, "dict") != a || get(t, rime, "词库") != b ||
			string(f.cloud.files["Sync/Rime/dict"]) != a || string(f.cloud.files["Sync/Rime/词库"]) != b {
			t.Fatal("lost dictionary changes")
		}
	}
	check("v2", "new")

	previous, remote = treeContents(t, old), maps.Clone(f.cloud.files)
	f.must(options{dry: true, verify: true})
	if !maps.Equal(previous, treeContents(t, old)) || !maps.Equal(local, treeContents(t, f.root)) ||
		!maps.EqualFunc(remote, f.cloud.files, bytes.Equal) {
		t.Fatal("managed preview touched live state or data")
	}
	f.must(options{resync: true})
	check("v2", "new")
	put(t, rime, "dict", "v3")
	put(t, f.root, "Extra/note", "managed")
	f.must(options{})
	f.cloud.files["Sync/Rime/词库"] = []byte("updated")
	f.must(options{})
	check("v3", "updated")
	if !maps.Equal(previous, treeContents(t, old)) || f.cloud.stats["Recovery"].Uploads != 0 || f.cloud.stats["history"].Requests != 0 {
		t.Fatal("migration modified old listings, touched history or rewrote ciphertext")
	}

	// Reconcile the post-cutover delta, then preview and resume on copies
	// of the old client state. The enrolled home must retain its guard.
	if err := bisync(t.Context(), []string{rime, "Sync/Rime", f.url}, f.cloud); err != errOverlap {
		t.Fatal("legacy command still active on managed root")
	}
	managed := f.profile().dir
	saved := treeContents(t, managed)
	local, remote = treeContents(t, f.root), maps.Clone(f.cloud.files)
	legacy(cloneLegacy(), "--dry-run")
	check("v3", "updated")
	restored := cloneLegacy()
	legacy(restored)
	if !maps.Equal(local, treeContents(t, f.root)) || !maps.EqualFunc(remote, f.cloud.files, bytes.Equal) {
		t.Fatal("reconciled state changed on restoring the legacy pair")
	}
	put(t, rime, "dict", "v4")
	put(t, f.root, "Extra/note", "offline")
	legacy(restored)
	check("v4", "updated")
	if string(f.cloud.files["Sync/Extra/note"]) != "managed" || !maps.Equal(saved, treeContents(t, managed)) ||
		!maps.Equal(previous, treeContents(t, old)) {
		t.Fatal("rollback changed files or listings outside the restored pair")
	}
}

func TestManagedDelete(t *testing.T) {
	f := newFixture(t, "Recovery")
	put(t, f.root, "Recovery/extra", "temporary")
	f.must(options{resync: true})
	p := f.profile()
	saved, remote := treeContents(t, p.dir), maps.Clone(f.cloud.files)
	for _, name := range []string{"Rime/dict", "Recovery/extra"} {
		if err := os.Remove(filepath.Join(f.root, name)); err != nil {
			t.Fatal(err)
		}
		if err := f.run(options{}); err != errDelete {
			t.Fatalf("expected deletion guard, got %v", err)
		}
	}
	local := treeContents(t, f.root)
	f.must(options{dry: true, maxDelete: 50})
	if !maps.Equal(saved, treeContents(t, p.dir)) || !maps.Equal(local, treeContents(t, f.root)) ||
		!maps.EqualFunc(remote, f.cloud.files, bytes.Equal) {
		t.Fatal("deletion guard or preview changed files or checkpoints")
	}
	f.must(options{maxDelete: 50})
	if _, ok := f.cloud.files["Sync/Rime/dict"]; ok || len(f.cloud.files) != len(remote)-2 {
		t.Fatal("approved deletions did not propagate")
	}
	f.must(options{verify: true})

	// Missing state requires explicit review and a new baseline.
	file := filepath.Join(p.dir, "stage-0.json")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	put(t, f.root, "pending", "preserve")
	remote = maps.Clone(f.cloud.files)
	if err := f.run(options{}); err != errState {
		t.Fatalf("missing baseline: %v", err)
	}
	f.must(options{dry: true, resync: true})
	if _, err := os.Stat(file); !os.IsNotExist(err) || !maps.EqualFunc(remote, f.cloud.files, bytes.Equal) {
		t.Fatal("unapproved rebuild")
	}
	f.must(options{resync: true})
	f.must(options{})
	if string(f.cloud.files["Sync/pending"]) != "preserve" {
		t.Fatal("missing change after explicit recovery")
	}
}
