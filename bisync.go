package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/rclonecmd"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

func bisync(ctx context.Context, args []string, transport http.RoundTripper) error {
	flags := flag.NewFlagSet("bisync", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	config := flags.String("config", "", "managed sync configuration")
	verify := flags.Bool("verify", false, "fully read encrypted content")
	dryRun := flags.Bool("dry-run", false, "preview only")
	resync := flags.Bool("resync", false, "rebuild listings, preferring cloud files")
	maxDelete := flags.Int("max-delete", 0, "maximum percentage of deletions")
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Println(usage)
		return nil
	}
	if err == nil && *config != "" && flags.NArg() == 0 && *maxDelete >= 0 && *maxDelete <= 100 {
		return managedOnce(ctx, *config, transport, options{dry: *dryRun, resync: *resync, maxDelete: *maxDelete, verify: *verify})
	}
	if err != nil || *config != "" || *verify || flags.NArg() < 2 || flags.NArg() > 3 || *maxDelete < 0 || *maxDelete > 100 || flags.Arg(0) == "" {
		return errors.New(usage)
	}
	localDir, err := filepath.Abs(flags.Arg(0))
	if err != nil {
		return err
	}
	local, err := os.Stat(localDir)
	if err != nil {
		return err
	}
	if !local.IsDir() {
		return errors.New("LOCAL_DIR must be a directory")
	}
	remote := strings.TrimSuffix(flags.Arg(1), "/")
	if !fs.ValidPath(remote) || remote == "." || strings.Contains(remote, `\`) {
		return errors.New("PAN_DIR must be a relative directory in your personal space, e.g. Documents/PCDoc")
	}
	base := "http://" + authAddr
	if flags.NArg() == 3 {
		base, err = authURL(flags.Arg(2))
		if err != nil {
			return err
		}
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	// A sync of the state directory would include live listings, backups
	// and (on the authd host) the private login session.
	stateDir := filepath.Join(dir, "sjtu-pan-authd")
	inside, err := containsDir(localDir, local, stateDir)
	if err != nil {
		return err
	}
	if inside {
		return errors.New("LOCAL_DIR must not contain the sjtu-pan-authd configuration directory")
	}
	if err := checkOverlap(filepath.Join(stateDir, "managed"), "", localDir, remote, nil); err != nil {
		return err
	}
	return space.WithBisyncLock(ctx, base, transport, func(ctx context.Context) error {
		if err := checkOverlap(filepath.Join(stateDir, "managed"), "", localDir, remote, nil); err != nil {
			return err
		}
		source := space.Remote(base, transport)
		tok, err := source(ctx, "")
		if err != nil {
			return err
		}
		// Keep baselines separate even when rclone maps distinct paths to the
		// same filename, and stable across temporary DAV ports and token renewals.
		pair := sha256.Sum256([]byte(spaceKey(tok) + "\x00" + localDir + "\x00" + remote))
		workDir := filepath.Join(stateDir, "bisync", fmt.Sprintf("%x", pair))
		if err := os.MkdirAll(workDir, 0700); err != nil {
			return err
		}
		cacheDir := md5Dir(tok)
		if cacheDir != "" {
			// Don't create new sync inputs while hashing the current ones.
			if inside, err := containsDir(localDir, local, cacheDir); err != nil || inside {
				cacheDir = ""
			}
		}
		return withDAV(ctx, davHandler(transport, source, cacheDir), func(url string) error {
			opt := options{dry: *dryRun, resync: *resync, maxDelete: *maxDelete}
			args, err := opt.bisyncArgs(localDir, ":webdav:"+remote, workDir, workDir)
			if err != nil {
				return err
			}
			cmd := rclonecmd.Command(ctx, append(args, "--webdav-url", url, "--webdav-vendor", "owncloud")...)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			return cmd.Run()
		})
	})
}

type options struct {
	dry, resync, verify bool
	maxDelete           int
}

func (o options) bisyncArgs(local, remote, work, backups string) ([]string, error) {
	args := []string{"bisync", local, remote, "--workdir", work,
		"--compare", "size,checksum", "--download-hash", "--no-update-modtime",
		"--conflict-resolve", "path2", "--conflict-loser", "num",
		"--conflict-suffix", "local,remote", "--suffix-keep-extension",
		"--check-access", "--max-delete", strconv.Itoa(o.maxDelete), "--resilient", "--recover",
		"--max-lock", "2m",
	}
	if o.dry {
		args = append(args, "--dry-run")
	}
	if o.resync {
		backup := filepath.Join(work, "before-resync-preview")
		if !o.dry {
			var err error
			backup, err = os.MkdirTemp(backups, "before-resync-")
			if err != nil {
				return nil, err
			}
			if work == backups {
				fmt.Fprintln(os.Stderr, "Backup directory for replaced local files:", backup)
			}
		}
		args = append(args, "--resync-mode", "path2", "--backup-dir1", backup)
	}
	return args, nil
}

func withDAV(ctx context.Context, h http.Handler, run func(string) error) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           protect("", h),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second,
	}
	go srv.Serve(ln)
	defer srv.Close()
	return run("http://" + ln.Addr().String() + "/")
}

// containsDir checks both the spelling and the physical location. Rclone
// follows a link used as its root. On first use, only a prefix of dir may
// exist, so resolve that prefix before walking its physical parents.
func containsDir(root string, info os.FileInfo, dir string) (bool, error) {
	if rel, err := filepath.Rel(root, dir); err == nil && filepath.IsLocal(rel) {
		return true, nil
	}
	resolved, err := filepath.EvalSymlinks(dir)
	for errors.Is(err, fs.ErrNotExist) && dir != filepath.Dir(dir) {
		dir = filepath.Dir(dir)
		resolved, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return false, err
	}
	for {
		ancestor, err := os.Stat(resolved)
		if err != nil {
			return false, err
		}
		if os.SameFile(info, ancestor) {
			return true, nil
		}
		parent := filepath.Dir(resolved)
		if parent == resolved {
			return false, nil
		}
		resolved = parent
	}
}
