// Package credential reads existing device-local rclone crypt parameters.
package credential

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/rclonecmd"
)

// Pair contains reversible rclone values for a single crypt subprocess.
// Never log or persist them.
type Pair struct {
	Password  string `json:"-"`
	Password2 string `json:"-"`
}

var (
	unavailable = errors.New("crypt credential unavailable or invalid")
	reference   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

// Valid excludes paths, Windows device names and the Keychain .salt suffix.
func Valid(ref string) bool {
	return reference.MatchString(ref) && filepath.IsLocal(ref)
}

func LoadContext(ctx context.Context, ref string) (Pair, error) {
	if !Valid(ref) || ctx.Err() != nil {
		return Pair{}, unavailable
	}
	first, second, err := read(ctx, ref)
	if err != nil {
		return Pair{}, unavailable
	}
	password, err := Obscure(ctx, first)
	if err != nil {
		return Pair{}, err
	}
	salt, err := Obscure(ctx, second)
	if err != nil {
		return Pair{}, err
	}
	return Pair{Password: password, Password2: salt}, nil
}

// Obscure uses stdin so neither parameter is visible in the process arguments.
func Obscure(ctx context.Context, raw string) (string, error) {
	if raw == "" || !utf8.ValidString(raw) || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\r\n\x00") {
		return "", unavailable
	}
	cmd := rclonecmd.Command(ctx, "obscure", "-")
	cmd.Stdin = strings.NewReader(raw)
	out, err := cmd.Output()
	result := strings.TrimSpace(string(out))
	if err != nil || result == "" {
		return "", unavailable
	}
	return result, nil
}
