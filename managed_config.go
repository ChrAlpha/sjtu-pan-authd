package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/boundary"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/credential"
	"github.com/pelletier/go-toml/v2"
)

const marker = "RCLONE_TEST"
const history = "Recovery-previous-*"

type vault struct {
	Path       string `toml:"path"`
	Credential string `toml:"credential"`
}

type settings struct {
	Sync struct {
		Local    string `toml:"local"`
		Remote   string `toml:"remote"`
		AuthURL  string `toml:"authd_url"`
		Debounce string `toml:"debounce"`
		Poll     string `toml:"poll_interval"`
	} `toml:"sync"`
	Encrypted []vault `toml:"encrypted"`
	Filters   struct {
		Exclude []string `toml:"exclude"`
	} `toml:"filters"`
}

type profile struct {
	settings
	file, state, dir string
	debounce, poll   time.Duration
	paths            []string
	rules            string
	protected        map[string]int
	markers          []string
	approved         mapping
}

type mapping struct {
	Local, Remote, Space, Policy string
	// Physical IDs are ordered like the stages, with the ordinary root first.
	IDs       []string
	RemoteIDs []string
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func fingerprint(v any) string  { b, _ := json.Marshal(v); return digest(b) }

func profileAt(file string) (*profile, error) {
	abs, err := filepath.Abs(file)
	home, e := os.UserConfigDir()
	if err != nil || e != nil || file == "" {
		return nil, errConfig
	}
	state := filepath.Join(home, "sjtu-pan-authd", "managed")
	return &profile{file: abs, state: state, dir: filepath.Join(state, "roots", digest([]byte(abs)))}, nil
}

func literal(s string) bool {
	if !fs.ValidPath(s) || s == "." || strings.ContainsAny(s, "\\:*?[]{}\r\n\x00") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if strings.TrimSpace(part) != part || strings.HasSuffix(part, ".") || !filepath.IsLocal(part) {
			return false
		}
	}
	return true
}

func below(a, b string) bool { return a == b || strings.HasPrefix(a, b+"/") }
func overlap(a, b string) bool {
	a, b = boundary.Key(filepath.ToSlash(a)), boundary.Key(filepath.ToSlash(b))
	return below(a, b) || below(b, a)
}

func (p *profile) read() error {
	b, err := os.ReadFile(p.file)
	if err != nil || toml.NewDecoder(bytes.NewReader(b)).DisallowUnknownFields().Decode(&p.settings) != nil {
		return errConfig
	}
	s := &p.Sync
	if !filepath.IsAbs(s.Local) || !literal(s.Remote) || len(p.Encrypted) == 0 {
		return errConfig
	}
	s.Local = filepath.Clean(s.Local)
	if s.AuthURL == "" {
		s.AuthURL = "http://" + authAddr
	}
	if s.AuthURL, err = authURL(s.AuthURL); err != nil {
		return errConfig
	}
	p.debounce, p.poll = 10*time.Second, 5*time.Minute
	if s.Debounce != "" {
		p.debounce, err = time.ParseDuration(s.Debounce)
		if err != nil || p.debounce <= 0 {
			return errConfig
		}
	}
	if s.Poll != "" {
		p.poll, err = time.ParseDuration(s.Poll)
		if err != nil || p.poll <= 0 {
			return errConfig
		}
	}
	// Always protect historical ciphertext, including before first enrollment.
	requestedRules := fingerprint(p.Filters)
	found := false
	for _, x := range p.Filters.Exclude {
		prefix := strings.TrimSuffix(x, "*")
		if !literal(prefix) || strings.Contains(x, "/") || matches(x, marker) {
			return errConfig
		}
		if x == history {
			found = true
		}
	}
	if !found {
		p.Filters.Exclude = append(p.Filters.Exclude, history)
	}
	refs := map[string]bool{}
	recovery := false
	for _, v := range p.Encrypted {
		if !literal(v.Path) || refs[v.Credential] || !credential.Valid(v.Credential) || overlap(v.Path, marker) || p.excluded(v.Path) {
			return errConfig
		}
		for _, prev := range p.paths {
			if overlap(v.Path, prev) {
				return errConfig
			}
		}
		refs[v.Credential] = true
		if boundary.Key(v.Path) == "recovery" {
			recovery = true
		} else if overlap(v.Path, "Recovery") {
			return errConfig
		}
		p.paths = append(p.paths, v.Path)
	}
	if !recovery {
		p.Filters.Exclude = append(p.Filters.Exclude, "Recovery")
	}
	for _, pattern := range append(append([]string{}, p.paths...), p.Filters.Exclude...) {
		p.rules += "- /" + pattern + "/**\n- /" + pattern + "\n"
	}
	p.approved = mapping{Local: s.Local, Remote: s.Remote, Policy: fingerprint([]any{s.AuthURL, p.Encrypted, requestedRules, p.rules})}
	return nil
}

func matches(pattern, rel string) bool {
	first, _, _ := strings.Cut(boundary.Key(rel), "/")
	pattern = boundary.Key(pattern)
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(first, prefix)
	}
	return first == pattern
}
func (p *profile) ignored(rel string) bool {
	for _, x := range p.Filters.Exclude {
		if matches(x, rel) {
			return true
		}
	}
	return false
}

func (p *profile) excluded(rel string) bool {
	if p.ignored(rel) {
		return true
	}
	for _, x := range p.paths {
		if below(boundary.Key(rel), boundary.Key(x)) {
			return true
		}
	}
	return false
}

func (p *profile) local(i int) string {
	if i == 0 {
		return p.Sync.Local
	}
	return filepath.Join(p.Sync.Local, filepath.FromSlash(p.paths[i-1]))
}
func (p *profile) remote(i int) string {
	if i == 0 {
		return "/" + p.Sync.Remote
	}
	return "/" + p.Sync.Remote + "/" + p.paths[i-1]
}

func (p *profile) backupDir(i int) string { return filepath.Join(p.dir, fmt.Sprintf("backups-%d", i)) }

func (p *profile) outside() error {
	root := p.Sync.Local
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return errBoundary
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return errConfig
	}
	// A child directory can itself be a link even when its parent is safe.
	files := []string{p.file, filepath.Dir(p.state), p.state, p.dir, filepath.Join(cache, "sjtu-pan-authd", "md5"), os.TempDir()}
	for i := 0; i <= len(p.paths); i++ {
		files = append(files, p.backupDir(i))
	}
	for _, v := range p.Encrypted {
		if file := credential.Path(v.Credential); file != "" {
			files = append(files, file)
		}
	}
	for _, file := range files {
		if inside, err := containsDir(root, info, file); err != nil || inside {
			return errBoundary
		}
	}
	if _, err := boundary.FileID(p.file); err != nil {
		return errConfig
	}
	return nil
}

func (p *profile) identify(markers bool) ([]string, error) {
	var ids []string
	for i := 0; i <= len(p.paths); i++ {
		dir := p.local(i)
		id, err := boundary.Identity(dir)
		if err != nil {
			return nil, errBoundary
		}
		if markers {
			if _, err := boundary.FileID(filepath.Join(dir, marker)); err != nil {
				return nil, errMarker
			}
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func writeAtomic(file string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(file), ".new-")
	if err != nil {
		return errState
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if f.Close() != nil || err != nil || os.Rename(f.Name(), file) != nil {
		return errState
	}
	return nil
}

func saveJSON(file string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errState
	}
	return writeAtomic(file, append(b, '\n'))
}

func readJSON(file string, v any) error {
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, v) != nil {
		return errState
	}
	return nil
}

// The registry is independent of the TOML. Losing a configuration must not
// re-enable the positional command on a managed tree, parent or alias.
func checkOverlap(state, except, local, remote string, ignore func(string) bool) error {
	roots := filepath.Join(state, "roots")
	entries, err := os.ReadDir(roots)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errState
	}
	abs, err := filepath.EvalSymlinks(local)
	if err != nil {
		return errBoundary
	}
	ids := map[string]bool{}
	for _, d := range entries {
		dir := filepath.Join(roots, d.Name())
		if dir == except {
			continue
		}
		var m mapping
		if !d.IsDir() || readJSON(filepath.Join(dir, "mapping.json"), &m) != nil || m.Local == "" || m.Remote == "" || len(m.IDs) == 0 {
			return errState
		}
		if overlap(local, m.Local) || overlap(abs, m.Local) || overlap(remote, m.Remote) {
			return errOverlap
		}
		for _, id := range m.IDs {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return nil
	}
	check := func(dir string) error {
		id, err := boundary.Identity(dir)
		if err != nil {
			return errBoundary
		}
		if ids[id] {
			return errOverlap
		}
		return nil
	}
	for parent := filepath.Dir(abs); ; parent = filepath.Dir(parent) {
		if err := check(parent); err != nil {
			return err
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	// A registered root or vault may have moved below a different parent.
	return filepath.WalkDir(abs, func(name string, d os.DirEntry, err error) error {
		if err != nil {
			return errBoundary
		}
		if d.IsDir() {
			if ignore != nil && name != abs && filepath.Dir(name) == abs && ignore(d.Name()) {
				return filepath.SkipDir
			}
			return check(name)
		}
		return nil
	})
}

func (p *profile) registered() (bool, error) {
	if _, err := os.Stat(p.dir); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	var m mapping
	if err := readJSON(filepath.Join(p.dir, "mapping.json"), &m); err != nil {
		return false, err
	}
	rules, err := os.ReadFile(filepath.Join(p.dir, "filters"))
	if err != nil || string(rules) != p.rules {
		return false, errBoundary
	}
	if p.approved.Space == "" {
		p.approved.Space = m.Space
		p.approved.RemoteIDs = m.RemoteIDs
	}
	if m.Space == "" || len(m.RemoteIDs) != len(m.IDs) || fingerprint(m) != fingerprint(p.approved) {
		return false, errBoundary
	}
	return true, nil
}

func (p *profile) enroll() error {
	if os.MkdirAll(filepath.Dir(p.dir), 0700) != nil {
		return errState
	}
	tmp, err := os.MkdirTemp(p.state, "enroll-")
	if err != nil {
		return errState
	}
	defer os.RemoveAll(tmp)
	if saveJSON(filepath.Join(tmp, "mapping.json"), p.approved) != nil ||
		saveProtection(tmp, p.protected) != nil ||
		writeAtomic(filepath.Join(tmp, "filters"), []byte(p.rules)) != nil ||
		os.Rename(tmp, p.dir) != nil {
		return errState
	}
	return nil
}
