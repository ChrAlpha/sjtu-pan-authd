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
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

func bisync(ctx context.Context, args []string, transport http.RoundTripper) error {
	flags := flag.NewFlagSet("bisync", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dryRun := flags.Bool("dry-run", false, "preview only")
	resync := flags.Bool("resync", false, "rebuild listings, preferring cloud files")
	maxDelete := flags.Int("max-delete", 0, "maximum percentage of deletions")
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Println(usage)
		return nil
	}
	if err != nil || flags.NArg() < 2 || flags.NArg() > 3 || *maxDelete < 0 || *maxDelete > 100 || flags.Arg(0) == "" {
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
	return space.WithBisyncLock(ctx, base, transport, func(ctx context.Context) error {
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
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		srv := &http.Server{
			Handler:           protect("", davHandler(transport, source, cacheDir)),
			BaseContext:       func(net.Listener) context.Context { return ctx },
			ReadHeaderTimeout: 10 * time.Second,
		}
		go srv.Serve(ln)
		defer srv.Close()

		options := []string{"bisync", localDir, ":webdav:" + remote,
			"--config", os.DevNull, "--workdir", workDir,
			"--webdav-url", "http://" + ln.Addr().String() + "/", "--webdav-vendor", "owncloud",
			"--compare", "size,checksum", "--download-hash", "--no-update-modtime",
			"--conflict-resolve", "path2", "--conflict-loser", "num",
			"--conflict-suffix", "local,remote", "--suffix-keep-extension",
			"--check-access", "--max-delete", strconv.Itoa(*maxDelete), "--resilient", "--recover",
			// Killing rclone on lock loss can strand its local lock file.
			"--max-lock", "2m",
		}
		if *dryRun {
			options = append(options, "--dry-run")
		}
		if *resync {
			// Resync does not use the normal numbered conflict copies. Never
			// reuse a previous backup when rebuilding a pair's listings.
			backup := filepath.Join(workDir, "before-resync-preview")
			if !*dryRun {
				backup, err = os.MkdirTemp(workDir, "before-resync-")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stderr, "Backup directory for replaced local files:", backup)
			}
			options = append(options, "--resync-mode", "path2", "--backup-dir1", backup)
		}
		cmd := exec.CommandContext(ctx, "rclone", options...)
		// Inherited options like RCLONE_FORCE bypass --max-delete even
		// with an empty config file.
		cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool {
			key, _, _ := strings.Cut(e, "=")
			return strings.HasPrefix(strings.ToUpper(key), "RCLONE_")
		})
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	})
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
