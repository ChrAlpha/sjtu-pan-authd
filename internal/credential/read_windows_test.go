package credential

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/rclonecmd"
	"golang.org/x/sys/windows"
)

func seal(t *testing.T, name string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	in := windows.DataBlob{Size: uint32(len(raw)), Data: &raw[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		t.Fatal(err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	if err := os.WriteFile(name, unsafe.Slice(out.Data, out.Size), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDPAPI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LOCALAPPDATA", home)
	const ref = "sjtu-pan-recovery"
	name := Path(ref)
	if name != filepath.Join(home, "SJTU-Pan-Tools", "Recovery", "Recovery.dpapi") {
		t.Fatal("wrong Recovery path")
	}
	if _, err := LoadContext(t.Context(), ref); err != unavailable {
		t.Fatal("missing file accepted")
	}
	seal(t, name, []byte(`{"format":"unexpected"}`))
	if _, err := LoadContext(t.Context(), ref); err != unavailable {
		t.Fatal("wrong format accepted")
	}
	raw := make([]byte, 64)
	rand.Read(raw)
	seal(t, name, raw)
	first, second, err := read(t.Context(), ref)
	if err != nil || first != fmt.Sprintf("%X", raw[:32]) || second != fmt.Sprintf("%X", raw[32:]) {
		t.Fatal("incompatible binary profile")
	}
	link := filepath.Join(home, "alias")
	if err := os.Link(name, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadContext(t.Context(), ref); err != unavailable {
		t.Fatal("hard link accepted")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is not on PATH")
	}

	// Write via the original binary format and read via an independent
	// JSON profile. No unsealed parameters are written to disk.
	vault := t.TempDir()
	run := func(ref string, args ...string) []byte {
		t.Helper()
		pair, err := LoadContext(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		cmd := rclonecmd.Command(t.Context(), args...)
		cmd.Env = append(cmd.Env, "RCLONE_CONFIG_VAULT_TYPE=crypt", "RCLONE_CONFIG_VAULT_REMOTE="+vault,
			"RCLONE_CONFIG_VAULT_PASSWORD="+pair.Password, "RCLONE_CONFIG_VAULT_PASSWORD2="+pair.Password2)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal("rclone failed")
		}
		return out
	}
	src := filepath.Join(home, "example")
	data := []byte("synthetic content")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	run(ref, "copyto", src, "vault:nested/example")
	const other = "vault2"
	profile := map[string]string{"format": "SJTU-Recovery-rclone-manual-v1", "password": first}
	raw, _ = json.Marshal(profile)
	seal(t, Path(other), raw)
	if _, err := LoadContext(t.Context(), other); err != unavailable {
		t.Fatal("missing salt accepted")
	}
	profile["password2"] = second
	raw, _ = json.Marshal(profile)
	seal(t, Path(other), raw)
	if !bytes.Equal(run(other, "cat", "vault:nested/example"), data) {
		t.Fatal("content mismatch after switching profiles")
	}
}
