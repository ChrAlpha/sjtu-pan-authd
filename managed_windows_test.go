package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/credential"
	"golang.org/x/sys/windows"
)

// Seal the same synthetic inputs used to create the fixture's existing crypt
// tree. The client must find them through the production Recovery reference.
func sealRecovery(t *testing.T, home string) string {
	t.Helper()
	t.Setenv("LOCALAPPDATA", home)
	name := credential.Path("sjtu-pan-recovery")
	if name != filepath.Join(home, "SJTU-Pan-Tools", "Recovery", "Recovery.dpapi") {
		t.Fatal("credential path escaped the test home")
	}
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"format":"SJTU-Recovery-rclone-manual-v1","password":"synthetic-Recovery","password2":"independent-Recovery"}`)
	in := windows.DataBlob{Size: uint32(len(raw)), Data: &raw[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		t.Fatal(err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	if err := os.WriteFile(name, unsafe.Slice(out.Data, out.Size), 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestManagedWindows(t *testing.T) {
	f := newFixture(t, "Recovery")
	// Keep notifications unavailable even if a regression triggers an error.
	rclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(rclone))
	if _, err := exec.LookPath("powershell.exe"); err == nil {
		t.Fatal("expected an isolated rclone directory")
	}
	sealed := sealRecovery(t, f.home)
	saved, err := os.ReadFile(sealed)
	if err != nil {
		t.Fatal(err)
	}
	f.config = strings.Replace(f.config, "'recovery'", "'sjtu-pan-recovery'", 1)
	f.config = strings.Replace(f.config, "[sync]\n", "[sync]\ndebounce = '200ms'\npoll_interval = '2s'\n", 1)
	put(t, f.home, "sync.toml", f.config)
	p := f.profile()
	for _, flag := range []string{"--dry-run", "--resync"} {
		if err := bisync(t.Context(), []string{"--config", f.file, flag}, f.cloud); err != nil {
			t.Fatal(flag, err)
		}
	}
	var last report
	if err := readJSON(p.statusFile(), &last); err != nil || last.Result != "ok" {
		t.Fatal("missing initial baseline")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	done := make(chan struct{})
	var stopped error
	go func() {
		defer close(done)
		stopped = watchOrStatus(ctx, "watch", f.file, f.cloud)
	}()
	defer func() {
		cancel()
		<-done
		if !errors.Is(stopped, context.Canceled) {
			t.Errorf("watch exited: %v", stopped)
		}
	}()
	wait := func() {
		t.Helper()
		for {
			select {
			case <-done:
				t.Fatal("watch stopped early")
			case <-ctx.Done():
				t.Fatal("timed out waiting for watch")
			case <-time.After(50 * time.Millisecond):
			}
			var current report
			if readJSON(p.statusFile(), &current) != nil || !current.Attempt.After(last.Attempt) || current.Result == "running" {
				continue
			}
			if current.Result != "ok" || len(current.Phases) != 2 {
				t.Fatalf("watch failed: %s", current.Result)
			}
			for _, phase := range current.Phases {
				if phase.Result != "ok" || phase.LastSuccess == nil || phase.LastSuccess.Before(current.Attempt) {
					t.Fatal("missing stage success")
				}
			}
			last = current
			return
		}
	}
	wait() // Startup.
	put(t, f.root, "新增/本机.md", "local")
	put(t, f.root, "Recovery/nested/private.txt", "vault update")
	wait() // Debounced edits.
	f.cloud.mu.Lock()
	uploaded := string(f.cloud.files["Sync/新增/本机.md"]) == "local" && f.cloud.stats["Recovery"].Uploads == 1
	f.cloud.files["Sync/Rime/dict"] = []byte("v2")
	f.cloud.mu.Unlock()
	if !uploaded {
		t.Fatal("missing plain or encrypted upload")
	}
	wait() // Poll without a local edit.
	cancel()
	<-done
	if get(t, f.root, "Rime/dict") != "v2" {
		t.Fatal("missing remote update")
	}
	if err := watchOrStatus(t.Context(), "status", f.file, f.cloud); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(sealed); err != nil || !bytes.Equal(saved, after) {
		t.Fatal("sealed input changed")
	}
}
