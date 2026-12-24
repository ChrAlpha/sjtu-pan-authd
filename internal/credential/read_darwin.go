package credential

import (
	"context"
	"os/exec"
	"strings"
)

func Path(string) string { return "" }

func read(ctx context.Context, ref string) (string, string, error) {
	get := func(account string) (string, error) {
		cmd := exec.CommandContext(ctx, "/usr/bin/security", "find-generic-password", "-s", "sjtu-pan-authd", "-a", account, "-w")
		out, err := cmd.Output()
		if err != nil {
			return "", unavailable
		}
		return strings.TrimSuffix(string(out), "\n"), nil
	}
	first, err := get(ref)
	if err != nil {
		return "", "", err
	}
	second, err := get(ref + ".salt")
	return first, second, err
}
