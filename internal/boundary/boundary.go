// Package boundary checks the local filesystem before a managed sync.
package boundary

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var (
	ErrBusy   = errors.New("another local sync is running")
	errUnsafe = errors.New("unsafe or missing sync path")
	fold      = cases.Fold()
)

// Key compares mappings independently of Unicode composition and case.
func Key(s string) string {
	return norm.NFC.String(fold.String(norm.NFC.String(s)))
}

type node struct {
	id    string
	dir   bool
	mount uint64
}

// Identity returns a directory's physical identity. Never follow links in
// the root or its parents, even when the target is a real directory.
func Identity(path string) (string, error) {
	return identify(path, true)
}

// FileID requires an ordinary file with exactly one link.
func FileID(path string) (string, error) {
	return identify(path, false)
}

func identify(path string, dir bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errUnsafe
	}
	path = filepath.Clean(path)
	if parent := filepath.Dir(path); parent != path {
		if _, err := Identity(parent); err != nil {
			return "", err
		}
	}
	// macOS temporary directories live under the system /var alias.
	if runtime.GOOS == "darwin" && (path == "/var" || path == "/tmp") {
		if target, err := os.Readlink(path); err == nil && target == "private"+path {
			return Identity("/" + target)
		}
	}
	n, err := inspect(path)
	if err != nil {
		return "", err
	}
	if n.dir != dir {
		return "", errUnsafe
	}
	return n.id, nil
}

// Walk validates the tree and reports physical identities in the same pass.
// Excluded history and its children never enter the ownership inventory.
func Walk(root string, protected, excludes []string, visit func(rel, id string) error) error {
	root = filepath.Clean(root)
	id, err := Identity(root)
	if err != nil {
		return err
	}
	pending := make(map[string]string)
	for _, p := range protected {
		k := Key(p)
		if _, exists := pending[k]; exists {
			return errUnsafe
		}
		pending[k] = p
	}
	var history []*regexp.Regexp
	for _, pattern := range excludes {
		prefix, wildcard := strings.CutSuffix(pattern, "*")
		expr := "(?i)^" + regexp.QuoteMeta(prefix)
		if !wildcard {
			expr += "$"
		}
		history = append(history, regexp.MustCompile(expr))
	}
	dirs := make(map[string]bool)
	var mount uint64
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return errUnsafe
		}
		n, err := inspect(path)
		if err != nil || d.IsDir() != n.dir {
			return errUnsafe
		}
		if path == root {
			if n.id != id {
				return errUnsafe
			}
			mount = n.mount
		}
		if mount != n.mount {
			return errUnsafe
		}
		if n.dir {
			if dirs[n.id] {
				return errUnsafe
			}
			dirs[n.id] = true
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return errUnsafe
		}
		rel = filepath.ToSlash(rel)
		key := Key(rel)
		if want, ok := pending[key]; ok {
			if !n.dir || rel != want {
				return errUnsafe
			}
			pending[key] = "" // Keep spotting aliases after the exact match.
		}
		if n.dir && path != root && !strings.Contains(rel, "/") {
			for _, rule := range history {
				if rule.MatchString(rel) {
					return filepath.SkipDir
				}
			}
		}
		if visit != nil && path != root {
			return visit(rel, n.id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, missing := range pending {
		if missing != "" {
			return errUnsafe
		}
	}
	return nil
}

// Lock takes an exclusive nonblocking OS lock. Closing the descriptor,
// including on process exit, releases it without replacing the lock file.
func Lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
