//go:build !windows && !darwin

package credential

import "context"

func Path(string) string { return "" }

func read(context.Context, string) (string, string, error) {
	return "", "", unavailable
}
