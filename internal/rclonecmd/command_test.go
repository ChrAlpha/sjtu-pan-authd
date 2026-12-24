package rclonecmd

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestCommand(t *testing.T) {
	t.Setenv("rClOnE_FoRcE", "true")
	t.Setenv("RCLONE_CONFIG_VAULT_TYPE", "local")
	t.Setenv("KEEP_THIS", "ok")
	cmd := Command(t.Context(), "version")
	if !slices.Equal(cmd.Args[1:], []string{"--config", os.DevNull, "version"}) || !slices.Contains(cmd.Env, "KEEP_THIS=ok") {
		t.Fatal("unexpected rclone arguments or environment")
	}
	for _, e := range cmd.Env {
		if strings.HasPrefix(strings.ToUpper(e), "RCLONE_") {
			t.Fatal("inherited rclone option")
		}
	}
}
