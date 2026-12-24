package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/boundary"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/credential"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/schedule"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

// Only these fixed descriptions reach logs and status. Child stderr and
// upstream errors can include private names, origins and signed URLs.
var (
	errConfig     = errors.New("configuration missing or invalid")
	errBoundary   = errors.New("directory identity or protection rules changed")
	errOverlap    = errors.New("overlaps a managed root; use its configuration")
	errMarker     = errors.New("root access marker missing")
	errState      = errors.New("state or baseline missing or damaged; review required")
	errAuth       = errors.New("sign-in or authorization required")
	errNetwork    = errors.New("connection or shared lock lost")
	errBusy       = errors.New("another sync is running")
	errCredential = errors.New("credential unavailable")
	errCrypt      = errors.New("encrypted inventory or readback failed")
	errVerify     = errors.New("final inventories differ")
	errDelete     = errors.New("deletion or rename requires review")
	errTransfer   = errors.New("bisync transfer failed")
	errPartial    = errors.New("partial failure")
)

type phaseStatus struct {
	LastSuccess *time.Time `json:"last_success,omitempty"`
	Result      string     `json:"result"`
	Plan        changes    `json:"plan"`
}

type report struct {
	Attempt time.Time     `json:"last_attempt"`
	Partial bool          `json:"partial,omitempty"`
	Result  string        `json:"result"`
	Retry   *time.Time    `json:"next_retry,omitempty"`
	Phases  []phaseStatus `json:"stages"`
}

type client struct {
	transport http.RoundTripper
	load      func(context.Context, string) (credential.Pair, error)
}

func managedOnce(ctx context.Context, file string, t http.RoundTripper, opt options) error {
	c := client{t, credential.LoadContext}
	err, _ := c.attempt(ctx, file, opt, 0)
	return err
}

func (p *profile) statusFile() string {
	return filepath.Join(p.state, filepath.Base(p.dir)+".status.json")
}

func (p *profile) prepare(dry bool) error {
	err := p.read()
	if err == nil {
		err = p.outside()
	}
	if err == nil || dry {
		return err
	}
	// Report failed login startup using only an existing, private status
	// location. Never create state based on a rejected configuration.
	var rep report
	if _, e := boundary.Identity(p.state); e == nil && readJSON(p.statusFile(), &rep) == nil {
		rep.Attempt, rep.Result, rep.Retry, rep.Partial = time.Now(), err.Error(), nil, false
		for i := range rep.Phases {
			rep.Phases[i].Result = "pending"
			rep.Phases[i].Plan = changes{}
		}
		saveJSON(p.statusFile(), rep)
	}
	return err
}

func (c client) attempt(ctx context.Context, file string, opt options, backoff time.Duration) (error, time.Duration) {
	p, err := profileAt(file)
	if err != nil {
		return err, -1
	}
	var rep report
	if err := p.prepare(opt.dry); err != nil {
		return err, -1
	}
	if os.MkdirAll(p.state, 0700) != nil {
		return errState, -1
	}
	unlock, err := boundary.Lock(filepath.Join(p.state, "sync.lock"))
	if err != nil {
		if errors.Is(err, boundary.ErrBusy) {
			return errBusy, backoff
		}
		return errState, -1
	}
	defer unlock()
	readJSON(p.statusFile(), &rep)
	rep.Attempt, rep.Retry, rep.Result, rep.Partial = time.Now(), nil, "running", false
	if len(rep.Phases) != 1+len(p.paths) {
		rep.Phases = make([]phaseStatus, 1+len(p.paths))
	}
	for i := range rep.Phases {
		rep.Phases[i].Result = "pending"
		rep.Phases[i].Plan = changes{}
	}
	if !opt.dry && saveJSON(p.statusFile(), rep) != nil {
		return errState, -1
	}
	err = c.run(ctx, p, opt, &rep)
	rep.Result = "ok"
	var delay time.Duration
	if err != nil {
		rep.Result = err.Error()
		for _, stage := range rep.Phases {
			if stage.Result == "ok" {
				rep.Partial = true
				break
			}
		}
		delay = -1
		if err == errPartial {
			delay = 0
		}
		if backoff > 0 && (err == errBusy || err == errNetwork || err == errTransfer || err == errVerify) {
			delay = backoff
			retry := time.Now().Add(delay)
			rep.Retry = &retry
		}
	}
	if opt.dry || backoff == 0 {
		fmt.Printf("protected=%d exclusions=%d\n", len(p.paths), len(p.Filters.Exclude))
		json.NewEncoder(os.Stdout).Encode(rep)
	}
	if !opt.dry && saveJSON(p.statusFile(), rep) != nil {
		return errState, -1
	}
	return err, delay
}

func (c client) run(ctx context.Context, p *profile, opt options, rep *report) error {
	var err error
	if err = checkOverlap(p.state, p.dir, p.Sync.Local, p.Sync.Remote, p.ignored); err != nil {
		return err
	}
	p.approved.IDs, err = p.identify(true)
	if err != nil {
		return err
	}

	registered, err := p.registered()
	if err != nil {
		return err
	}
	if !registered && !opt.resync {
		if !opt.dry {
			return errState
		}
		opt.resync = true
	}
	stages := make([]*stage, len(rep.Phases))
	owners := map[string]int{}
	for i := range stages {
		s := &stage{p: p, i: i, opt: opt, owners: owners}
		stages[i] = s
		if registered {
			if err := s.load(); err != nil {
				if !opt.resync {
					return err
				}
				s.last = checkpoint{}
			}
		}
	}
	if registered {
		if err := p.loadProtection(owners); err != nil {
			return err
		}
	}
	if err := p.inspectTree(owners, registered && !opt.dry, false); err != nil {
		return err
	}
	var result error
	err = space.WithBisyncLock(ctx, p.Sync.AuthURL, c.transport, func(held context.Context) error {
		source := space.Remote(p.Sync.AuthURL, c.transport)
		tok, e := source(held, "")
		if e != nil {
			result = authFailure(e)
			return result
		}
		key := spaceKey(tok)
		if registered && key != p.approved.Space {
			result = errBoundary
			return result
		}
		round, stop := context.WithCancelCause(held)
		defer stop(nil)
		for _, s := range stages {
			s.stop = stop
		}
		pinned := func(ctx context.Context, rejected string) (space.Token, error) {
			next, e := source(ctx, rejected)
			if e != nil {
				stop(authFailure(e))
			}
			if e == nil && spaceKey(next) != key {
				stop(errBoundary)
				return space.Token{}, os.ErrPermission
			}
			return next, e
		}
		cache := md5Dir(tok)
		info, e := os.Stat(p.Sync.Local)
		if e != nil || cache == "" {
			result = errBoundary
			return result
		}
		if inside, e := containsDir(p.Sync.Local, info, cache); e != nil || inside {
			result = errBoundary
			return result
		}
		// Check the same frozen roots and marker paths at the last reversible
		// point, including the distinct SMH confirm after an object PUT.
		checks := cloudDrive(c.transport, pinned, "")
		beforeWrite := func(ctx context.Context) error {
			if err := p.checkLocal(true); err != nil {
				return err
			}
			return p.checkRemote(ctx, checks)
		}
		drive := cloudDrive(managedTransport{c.transport, stop, beforeWrite}, pinned, cache)
		result = c.sync(round, p, drive, key, registered, stages, rep)
		if held.Err() != nil {
			result = errNetwork
		} else if cause := context.Cause(round); cause != nil {
			result = cause
		}
		return result
	})
	if err != nil && err != result {
		return authFailure(err)
	}
	return result
}

// Preserve the cause across DAV and crypt. A failed ciphertext download
// during the marker check is otherwise indistinguishable from a bad key.
type managedTransport struct {
	base        http.RoundTripper
	stop        context.CancelCauseFunc
	beforeWrite func(context.Context) error
}

func (t managedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" && r.Method != "HEAD" {
		// In particular, recheck before confirming an in-flight upload.
		if err := t.beforeWrite(r.Context()); err != nil {
			t.stop(err)
			if r.Body != nil {
				r.Body.Close()
			}
			return nil, err
		}
	}
	resp, err := t.base.RoundTrip(r)
	if r.Context().Err() == nil && (err != nil || resp.StatusCode >= 500 || resp.StatusCode == 429) {
		t.stop(errNetwork)
	} else if err == nil && resp.Body != nil {
		resp.Body = &managedBody{resp.Body, r.Context(), t.stop}
	}
	return resp, err
}

type managedBody struct {
	io.ReadCloser
	ctx  context.Context
	stop context.CancelCauseFunc
}

func (b *managedBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if err != nil && err != io.EOF && b.ctx.Err() == nil {
		b.stop(errNetwork)
	}
	return n, err
}

func authFailure(err error) error {
	switch {
	case strings.Contains(err.Error(), "another bisync"):
		return errBusy
	case strings.Contains(err.Error(), "denied"), strings.Contains(err.Error(), "sign in"):
		return errAuth
	default:
		return errNetwork
	}
}

func (c client) sync(ctx context.Context, p *profile, drive space.Drive, key string, registered bool, stages []*stage, rep *report) error {
	p.markers = []string{p.remote(0) + "/" + marker}
	if err := p.checkRemote(ctx, drive); err != nil {
		return err
	}
	opt := stages[0].opt
	partial := false
	// Inspect encrypted trees before even hashing ordinary local content.
	for n := 1; n <= len(stages); n++ {
		s := stages[n%len(stages)]
		s.drive = drive
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		s.failed = s.inspect(ctx, c.load)
		rep.Phases[s.i].Plan = s.plan
		if s.i != 0 {
			name := s.remote[marker].CipherPath
			if name == "" {
				name = s.last.Files[marker].CipherPath
			}
			if name != "" {
				p.markers = append(p.markers, p.remote(s.i)+"/"+name)
			}
		}
		for _, r := range s.local {
			s.owners[r.LocalID] = s.i
		}
		if s.failed != nil {
			rep.Phases[s.i].Result = s.failed.Error()
			if !registered || opt.resync || s.failed != errCredential && s.failed != errCrypt {
				return s.failed
			}
			partial = true
		}
	}
	if err := p.checkLocal(true); err != nil {
		return err
	}
	if !registered && !opt.dry {
		p.approved.Space = key
		if err := p.enroll(); err != nil {
			return err
		}
	}
	if !opt.dry {
		// Cancel a blocked transfer even if no further DAV request arrives.
		monitored, cancel := context.WithCancelCause(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-monitored.Done():
					return
				case <-ticker.C:
					if e := p.checkLocal(!opt.resync); e != nil {
						cancel(e)
						return
					}
				}
			}
		}()
		defer func() { cancel(nil); <-done }()
		ctx = monitored
	}
	for _, s := range stages {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if s.failed != nil {
			continue
		}
		if err := p.checkLocal(true); err != nil {
			return err
		}

		if err := p.checkRemote(ctx, drive); err != nil {
			return err
		}
		if err := p.inspectTree(s.owners, !opt.dry, false); err != nil {
			return err
		}
		status := &rep.Phases[s.i]
		if err := s.execute(ctx); err != nil {
			status.Result = err.Error()
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if s.i > 0 && (err == errCrypt || err == errVerify) {
				partial = true
				continue
			}
			return err
		}
		if opt.dry {
			status.Result = "preview"
		} else {
			now := time.Now()
			status.LastSuccess = &now
			status.Result = "ok"
		}
	}
	if err := p.checkLocal(true); err != nil {
		return err
	}
	if err := p.checkRemote(ctx, drive); err != nil {
		return err
	}
	if partial {
		return errPartial
	}
	if !opt.dry {
		return p.inspectTree(stages[0].owners, true, true)
	}
	return nil
}

func watchOrStatus(ctx context.Context, command, file string, t http.RoundTripper) error {
	p, err := profileAt(file)
	if err != nil {
		return err
	}
	if command == "status" {
		var rep report
		if err := readJSON(p.statusFile(), &rep); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(rep)
	}
	if err := p.prepare(false); err != nil {
		notify(ctx)
		return err
	}
	if os.MkdirAll(p.state, 0700) != nil {
		return errState
	}
	unlock, err := boundary.Lock(filepath.Join(p.state, filepath.Base(p.dir)+".watch.lock"))
	if err != nil {
		return errBusy
	}
	defer unlock()
	c := client{t, credential.LoadContext}
	var previous error
	backoff := 5 * time.Second
	return schedule.Run(ctx, p.Sync.Local, p.debounce, p.poll, p.ignored, func(ctx context.Context) time.Duration {
		err, delay := c.attempt(ctx, file, options{}, backoff)
		if err != nil && err != previous && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, err)
			notify(ctx)
		}
		previous = err
		if delay > 0 {
			backoff = min(5*time.Minute, backoff*2)
		} else {
			backoff = 5 * time.Second
		}
		return delay
	})
}

func notify(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `display notification "Check sync status" with title "SJTU Pan"`).Run()
	case "windows":
		exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", `(New-Object -ComObject WScript.Shell).Popup('Check sync status', 8, 'SJTU Pan', 48)`).Run()
	}
}
