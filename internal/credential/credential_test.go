package credential

import (
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestInvalidInputs(t *testing.T) {
	for _, ref := range []string{"", "../a", `C:\a`, "ref.salt", "ref name", "-ref", "REF"} {
		if Valid(ref) {
			t.Fatal("invalid credential reference accepted")
		}
	}
	if !Valid("sjtu-pan-recovery") || !Valid("vault_2") {
		t.Fatal("invalid credential reference validation")
	}
	for _, raw := range []string{"", " a", "a ", "a\nb", "a\rb", "a\x00b"} {
		if val, err := Obscure(t.Context(), raw); err != unavailable || val != "" {
			t.Fatal("invalid crypt parameter accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := LoadContext(ctx, "synthetic"); err != unavailable {
		t.Fatal("canceled credential read succeeded")
	}
}

func TestObscure(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is not on PATH")
	}
	logPath := t.TempDir() + "/log"
	t.Setenv("RCLONE_LOG_FILE", logPath)
	raw := rand.Text()
	result, err := Obscure(t.Context(), raw)
	if err != nil || result == "" || strings.Contains(result, raw) {
		t.Fatal("failed to obscure synthetic input")
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatal("inherited log path")
	}
}
