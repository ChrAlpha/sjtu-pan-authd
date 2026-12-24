package main

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/boundary"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/credential"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/dav"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/rclonecmd"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

// Publish both rclone listings and the verified inventory as a single
// checkpoint. An interruption cannot advance one side of the baseline.
type checkpoint struct {
	Files    inventory
	Listings map[string][]byte
	Success  time.Time
	Checksum string
}

type stage struct {
	p             *profile
	i             int
	drive         space.Drive
	opt           options
	last          checkpoint
	owners        map[string]int
	keys          credential.Pair
	env           []string
	local, remote inventory
	plan          changes
	failed        error
	stop          context.CancelCauseFunc
}

func (s *stage) file() string { return filepath.Join(s.p.dir, fmt.Sprintf("stage-%d.json", s.i)) }

func (s *stage) load() error {
	if err := readJSON(s.file(), &s.last); err != nil {
		return errState
	}
	sum := s.last.Checksum
	s.last.Checksum = ""
	if fingerprint(s.last) != sum || len(s.last.Listings) != 2 || s.last.Files[marker].Sum == "" {
		return errState
	}
	for name, r := range s.last.Files {
		if s.i == 0 && s.p.excluded(name) {
			return errState
		}
		s.owners[r.LocalID] = s.i
	}
	return nil
}

func (s *stage) commit(work string) error {
	entries, err := os.ReadDir(work)
	if err != nil {
		return errState
	}
	next := s.snapshot(map[string][]byte{})
	for _, d := range entries {
		if strings.HasSuffix(d.Name(), ".lst") {
			b, err := os.ReadFile(filepath.Join(work, d.Name()))
			if err != nil || len(b) == 0 {
				return errState
			}
			next.Listings[d.Name()] = b
		}
	}
	if len(next.Listings) != 2 {
		return errState
	}
	return s.publish(next)
}

func (s *stage) snapshot(listings map[string][]byte) checkpoint {
	next := checkpoint{Files: s.remote, Listings: listings, Success: time.Now()}
	for name, r := range next.Files {
		r.LocalID = s.local[name].LocalID
		next.Files[name] = r
	}
	return next
}

func (s *stage) publish(next checkpoint) error {
	next.Checksum = fingerprint(next)
	return saveJSON(s.file(), next)
}

// Restrict each temporary bridge independently of the rclone filters. Never
// allow a MOVE/COPY destination to escape the source stage.
func (s *stage) allowed(raw string) bool {
	name := path.Clean("/" + raw)
	root := s.p.remote(s.i)
	if !below(name, root) {
		return false
	}
	if s.i == 0 && name != root && s.p.excluded(strings.TrimPrefix(name, root+"/")) {
		return false
	}
	return true
}

func (s *stage) bridge(ctx context.Context, write bool, fn func(string) error) error {
	h := dav.New(s.drive)
	gate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read := r.Method == "OPTIONS" || r.Method == "GET" || r.Method == "HEAD" || r.Method == "PROPFIND"
		if !s.allowed(r.URL.Path) || !read && (!write || path.Clean(r.URL.Path) == s.p.remote(s.i)) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if dst := r.Header.Get("Destination"); dst != "" {
			u, err := url.Parse(dst)
			if err != nil || !s.allowed(u.Path) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		// Only forward ordinary uploads from files inspected as ordinary.
		// A numbered conflict rename keeps its file ID. A new edit arriving
		// after preflight can safely wait for the next round.
		if s.i == 0 && r.Method == "PUT" {
			rel := strings.TrimPrefix(path.Clean(r.URL.Path), s.p.remote(0)+"/")
			id, err := boundary.FileID(filepath.Join(s.p.local(0), filepath.FromSlash(rel)))
			owner, known := s.owners[id]
			if err != nil || !known || owner != 0 {
				s.stop(errBoundary)
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		if !read || r.Method == "GET" {
			// --backup-dir1 can temporarily move a local marker during a
			// cloud-first resync. Require it again before any upstream mutation.
			if err := s.p.checkLocal(!read || !s.opt.resync); err != nil {
				s.stop(err)
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
	return withDAV(ctx, gate, func(url string) error {
		if s.i != 0 {
			s.env = vaultEnv(url, s.p.remote(s.i), s.keys)
			defer func() { s.env = nil }()
		}
		return fn(url)
	})
}

func (s *stage) inspect(ctx context.Context, load func(context.Context, string) (credential.Pair, error)) error {
	var err error
	s.local, err = s.localFiles(ctx)
	if err != nil {
		return err
	}
	if !s.opt.resync && s.opt.maxDelete == 0 {
		for name := range s.last.Files {
			if _, ok := s.local[name]; !ok {
				s.plan.Delete++
			}
		}
	}
	if s.plan.Delete > 0 && !s.opt.dry {
		return errDelete
	}
	if s.i == 0 {
		s.remote, err = s.plainFiles(ctx)
	} else {
		raw, e := s.remoteEntries(ctx)
		if e != nil {
			return e
		}
		// A missing ciphertext marker is a boundary failure, even if the
		// credential store is locked. Do not mistake it for a bad password.
		if len(raw) == 0 {
			return errMarker
		}
		if old := s.last.Files[marker].CipherPath; old != "" {
			if e, ok := raw[old]; !ok || e.Dir {
				return errMarker
			}
		}
		if !s.opt.resync && s.opt.maxDelete == 0 {
			for _, old := range s.last.Files {
				if _, ok := raw[old.CipherPath]; !ok && !s.opt.dry {
					s.plan.Delete++
					return errDelete
				}
			}
		}
		s.keys, e = load(ctx, s.p.Encrypted[s.i-1].Credential)
		if e != nil || s.keys.Password == "" || s.keys.Password2 == "" {
			return errCredential
		}
		err = s.bridge(ctx, false, func(string) error {
			var e error
			s.remote, e = s.cryptFiles(ctx, raw, s.opt.resync || s.opt.verify)
			return e
		})
	}
	if err != nil {
		return err
	}
	for _, pair := range [][2]inventory{{s.local, s.remote}, {s.remote, s.local}} {
		for name := range pair[0] {
			if path.Base(name) == marker && pair[1][name].Sum == "" {
				return errMarker
			}
		}
	}
	previous := s.last.Files
	if s.opt.resync {
		previous = nil
	}
	s.plan = compare(previous, s.local, s.remote)
	if s.plan.Delete > 0 && s.opt.maxDelete == 0 {
		return errDelete
	}
	return nil
}

func (s *stage) execute(ctx context.Context) error {
	if !s.opt.resync && s.plan == (changes{}) && sameBaseline(s.local, s.last.Files) {
		if !s.opt.dry {
			next := s.snapshot(s.last.Listings)
			if !maps.Equal(next.Files, s.last.Files) {
				return s.publish(next)
			}
		}
		return nil
	}
	work, err := os.MkdirTemp(s.p.state, "run-")
	if err != nil {
		return errState
	}
	defer func() {
		// A killed child can leave its private rclone lock. Keep interrupted
		// work for inspection, never remove a stranded lock to force a retry.
		entries, err := os.ReadDir(work)
		if err != nil {
			return
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".lck") {
				return
			}
		}
		os.RemoveAll(work)
	}()
	if !s.opt.resync {
		for name, b := range s.last.Listings {
			if filepath.Base(name) != name || os.WriteFile(filepath.Join(work, name), b, 0600) != nil {
				return errState
			}
		}
	}
	return s.bridge(ctx, !s.opt.dry, func(url string) error {
		target := "vault:"
		if s.i == 0 {
			target = ":webdav:" + s.p.Sync.Remote
		}
		backups := s.p.backupDir(s.i)
		if s.opt.resync && !s.opt.dry && os.MkdirAll(backups, 0700) != nil {
			return errState
		}
		args, err := s.opt.bisyncArgs(s.p.local(s.i), target, work, backups)
		if err != nil {
			return errState
		}
		if s.i == 0 {
			rules := filepath.Join(work, "filters")
			if os.WriteFile(rules, []byte(s.p.rules), 0600) != nil {
				return errState
			}
			// rclone stores this sidecar beside --filters-file. The registered
			// rules were checked byte-for-byte before restoring this snapshot.
			if !s.opt.resync && os.WriteFile(rules+".md5", fmt.Appendf(nil, "%x", md5.Sum([]byte(s.p.rules))), 0600) != nil {
				return errState
			}
			args = append(args, "--webdav-url", url, "--webdav-vendor", "owncloud", "--filters-file", rules, "--ignore-case")
		}
		cmd := rclonecmd.Command(ctx, args...)
		cmd.Env = append(cmd.Env, s.env...)
		if err := cmd.Run(); err != nil {
			if e := s.p.checkLocal(true); e != nil {
				return e
			}
			return errTransfer
		}
		if s.opt.dry {
			return nil
		}
		if err := s.p.checkLocal(true); err != nil {
			return err
		}
		if s.i == 0 {
			s.remote, err = s.plainFiles(ctx)
		} else {
			raw, e := s.remoteEntries(ctx)
			if e != nil {
				return e
			}
			s.remote, err = s.cryptFiles(ctx, raw, true)
		}
		if err != nil {
			return err
		}
		s.local, err = s.localFiles(ctx)
		if err != nil {
			return err
		}
		if !sameBaseline(s.local, s.remote) {
			return errVerify
		}
		if !s.opt.resync && s.opt.maxDelete == 0 {
			for name := range s.last.Files {
				if _, ok := s.remote[name]; !ok {
					return errVerify
				}
			}
		}
		if ctx.Err() != nil {
			return errNetwork
		}
		return s.commit(work)
	})
}

func sameBaseline(a, b inventory) bool {
	if len(a) != len(b) {
		return false
	}
	for name, r := range a {
		if b[name].Sum != r.Sum {
			return false
		}
	}
	return true
}

func (p *profile) checkLocal(markers bool) error {
	ids, err := p.identify(markers)
	if err != nil {
		return err
	}
	if !slices.Equal(ids, p.approved.IDs) {
		return errBoundary
	}
	q := &profile{file: p.file}
	if q.read() != nil || q.approved.Policy != p.approved.Policy || q.Sync.Local != p.Sync.Local || q.Sync.Remote != p.Sync.Remote {
		return errConfig
	}
	if p.approved.Space != "" {
		if ok, err := p.registered(); err != nil || !ok {
			return errBoundary
		}
	}
	return nil
}

func (p *profile) checkRemote(ctx context.Context, d space.Drive, stages []*stage) error {
	var ids []string
	for i := 0; i <= len(p.paths); i++ {
		root := p.remote(i)
		e, err := d.Stat(ctx, root)
		if err != nil {
			return driveError(err)
		}
		ids = append(ids, e.DirectoryID)
		if !e.Dir {
			return errBoundary
		}
	}
	if p.approved.RemoteIDs == nil {
		p.approved.RemoteIDs = ids
	} else if !slices.Equal(p.approved.RemoteIDs, ids) {
		return errBoundary
	}
	for _, s := range stages {
		name := marker
		if s.i != 0 {
			name = s.remote[marker].CipherPath
			if name == "" {
				name = s.last.Files[marker].CipherPath
			}
			if name == "" {
				continue
			} // First enrollment needs the crypt inventory.
		}
		e, err := d.Stat(ctx, p.remote(s.i)+"/"+name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return driveError(err)
		}
		if err != nil || e.Dir {
			return errMarker
		}
	}
	return nil
}
