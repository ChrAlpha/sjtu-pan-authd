package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func (c client) attempt(ctx context.Context, file string, opt options, backoff time.Duration) (error, time.Duration) {
	p, err := profileAt(file)
	if err != nil {
		return err, -1
	}
	var rep report
	err = p.read()
	if err == nil {
		err = p.outside()
	}
	if err != nil {
		// If the configuration is gone, only update an existing status file.
		if !opt.dry && readJSON(p.statusFile(), &rep) == nil {
			rep.Attempt, rep.Result, rep.Retry = time.Now(), err.Error(), nil
			saveJSON(p.statusFile(), rep)
		}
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
	rep.Attempt, rep.Retry, rep.Result = time.Now(), nil, "running"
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
		delay = -1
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
	if err = rejectOverlap(p.state, p.dir, p.Sync.Local, p.Sync.Remote); err != nil {
		return err
	}
	p.approved.IDs, err = p.identify()
	if err != nil {
		return err
	}
	if boundary.Scan(p.Sync.Local, p.paths, p.Filters.Exclude) != nil {
		return errBoundary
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
		pinned := func(ctx context.Context, rejected string) (space.Token, error) {
			next, e := source(ctx, rejected)
			if e == nil && spaceKey(next) != key {
				return space.Token{}, os.ErrPermission
			}
			return next, e
		}
		drive := cloudDrive(c.transport, pinned, md5Dir(tok))
		result = c.sync(held, p, drive, key, registered, stages, rep)
		return result
	})
	if err != nil && err != result {
		return authFailure(err)
	}
	return result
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
			return errNetwork
		}
		s.failed = s.inspect(ctx, c.load)
		rep.Phases[s.i].Plan = s.plan
		if s.failed != nil {
			rep.Phases[s.i].Result = s.failed.Error()
			if !registered || opt.resync || s.failed != errCredential && s.failed != errCrypt {
				return s.failed
			}
			partial = true
		}
	}
	if err := p.checkLocal(); err != nil {
		return err
	}
	if !registered && !opt.dry {
		p.approved.Space = key
		if err := p.enroll(); err != nil {
			return err
		}
	}
	for _, s := range stages {
		if ctx.Err() != nil {
			return errNetwork
		}
		if s.failed != nil {
			continue
		}
		if err := p.checkLocal(); err != nil {
			return err
		}
		if boundary.Scan(p.Sync.Local, p.paths, p.Filters.Exclude) != nil {
			return errBoundary
		}
		if err := p.checkRemote(ctx, drive); err != nil {
			return err
		}
		status := &rep.Phases[s.i]
		if err := s.execute(ctx); err != nil {
			status.Result = err.Error()
			if ctx.Err() != nil {
				return errNetwork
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
	if partial {
		return errPartial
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
	if err := p.read(); err != nil {
		return err
	}
	if err := p.outside(); err != nil {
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
	return schedule.Run(ctx, p.Sync.Local, p.debounce, p.poll, func(ctx context.Context) time.Duration {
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
