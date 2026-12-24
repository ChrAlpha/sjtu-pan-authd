package boundary

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func mkdir(t *testing.T, root, path string) string {
	t.Helper()
	dir := filepath.Join(root, path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestIdentity(t *testing.T) {
	root := t.TempDir()
	dir := mkdir(t, root, "Recovery")
	first, err := Identity(dir)
	if err != nil {
		t.Fatal(err)
	}
	mkdir(t, dir, "child")
	retained := filepath.Join(root, "moved")
	if err := os.Rename(dir, retained); err != nil {
		t.Fatal(err)
	}
	if moved, err := Identity(retained); err != nil || first != moved {
		t.Fatalf("identity changed on rename: %v", err)
	}
	mkdir(t, root, "Recovery")
	if next, err := Identity(dir); err != nil || first == next {
		t.Fatalf("recreated directory indistinguishable: %v", err)
	}
	if _, err := FileID(dir); err == nil {
		t.Fatal("directory passed as file")
	}
	if _, err := Identity("."); err == nil {
		t.Fatal("relative paths accepted")
	}
}

func TestScan(t *testing.T) {
	if Key("SÉCRET/ß") != Key("se\u0301cret/SS") {
		t.Fatal("case or Unicode variant mismatch")
	}
	root := t.TempDir()
	for _, path := range []string{"Recovery", "folder/cafe\u0301", "PCDoc/new", "Rime"} {
		mkdir(t, root, path)
	}
	if err := Walk(root, []string{"Recovery", "folder/cafe\u0301"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"recovery", "folder/café", "missing"} {
		if err := Walk(root, []string{path}, nil, nil); err == nil {
			t.Errorf("accepted absent or alias path %q", path)
		}
	}
	// Simulate a retained ciphertext tree containing a linked file.
	history := mkdir(t, root, "reCoVery-PrEvious-sample")
	file := filepath.Join(history, "old")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := FileID(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(history, "copy")); err != nil {
		t.Fatal(err)
	}
	if err := Walk(root, nil, []string{"Recovery-previous-*"}, nil); err != nil {
		t.Fatal("scanned history:", err)
	}
	if err := Walk(root, nil, nil, nil); err == nil {
		t.Fatal("linked file went unnoticed")
	}
	if _, err := FileID(file); err == nil {
		t.Fatal("allowed non-unique file identity")
	}
	if err := os.Link(file, filepath.Join(root, "PCDoc", "copy")); err != nil {
		t.Fatal(err)
	}
	if err := Walk(root, nil, []string{"Recovery-previous-*"}, nil); err == nil {
		t.Fatal("link crossing the boundary went unnoticed")
	}
}

func TestRejectDirectoryAlias(t *testing.T) {
	root := t.TempDir()
	target := mkdir(t, root, "Recovery")
	mkdir(t, target, "child")
	alias := filepath.Join(root, "ordinary")
	if runtime.GOOS == "windows" {
		if err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/j", alias, target).Run(); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{alias, filepath.Join(alias, "child")} {
		if _, err := Identity(dir); err == nil {
			t.Fatal("accepted directory alias")
		}
	}
	if err := Walk(root, []string{"Recovery"}, nil, nil); err == nil {
		t.Fatal("alias inside the tree went unnoticed")
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync.lock")
	unlock, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := Lock(path); !errors.Is(err, ErrBusy) {
		if second != nil {
			second()
		}
		t.Errorf("competing run: %v", err)
	}
	unlock()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	unlock, err = Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
