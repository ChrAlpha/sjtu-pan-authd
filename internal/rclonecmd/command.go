// Package rclonecmd keeps rclone subprocesses independent of user configuration.
package rclonecmd

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// Command starts with no personal remotes or ambient options. Callers append
// only the environment variables required by the current stage.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "rclone", append([]string{"--config", os.DevNull}, args...)...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool {
		key, _, _ := strings.Cut(e, "=")
		return strings.HasPrefix(strings.ToUpper(key), "RCLONE_")
	})
	hideWindow(cmd)
	return cmd
}
