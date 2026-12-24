package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/auth"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/dav"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/smh"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

const (
	authAddr = "127.0.0.1:8765"
	davAddr  = "127.0.0.1:8766"
	usage    = `Usage:
  sjtu-pan-authd authd [TAILSCALE_LOGIN]
  sjtu-pan-authd dav [AUTHD_URL]
  sjtu-pan-authd watch --config FILE
  sjtu-pan-authd status --config FILE
  sjtu-pan-authd bisync --config FILE [--dry-run] [--resync] [--verify] [--max-delete PERCENT]
  sjtu-pan-authd bisync [--dry-run] [--resync] [--max-delete PERCENT] LOCAL_DIR PAN_DIR [AUTHD_URL]

authd binds to 127.0.0.1:8765. Without an argument it accepts local clients.
For Tailscale Serve, supply your Tailscale login name and run on the same host:
  tailscale serve --https=8443 http://127.0.0.1:8765
Open /_auth on the resulting HTTPS origin and scan with My SJTU.
Only devices with that Serve user identity can connect. Trust local processes.

dav uses http://127.0.0.1:8765 by default. On other devices pass the HTTPS
origin printed by Serve. Point rclone at the local WebDAV endpoint:
  rclone lsd :webdav: --webdav-url http://127.0.0.1:8766/ --webdav-vendor other

bisync starts a temporary DAV bridge and runs rclone with exclusive access
among bisync jobs using the same authd. Put RCLONE_TEST on both sides first.
PAN_DIR is a space-relative path such as Documents/PCDoc. Preview with
--dry-run. Use --resync only to initialize or rebuild listings. Cloud files
win collisions, with replaced local files backed up in the printed directory.
Regular conflicts keep a numbered local copy. Deletes and renames stop the run
by default. Review with --dry-run --max-delete PERCENT (0 to 100) first.`
)

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println(usage)
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 30 * time.Second
	if len(args) > 0 && (args[0] == "bisync" || args[0] == "watch" || args[0] == "status") {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if args[0] == "bisync" {
			return bisync(ctx, args[1:], transport)
		}
		if len(args) != 3 || args[1] != "--config" {
			return errors.New(usage)
		}
		return watchOrStatus(ctx, args[0], args[2], transport)
	}
	if len(args) < 1 || len(args) > 2 {
		return errors.New(usage)
	}
	param := ""
	if len(args) == 2 {
		param = args[1]
		if param == "" || strings.HasPrefix(param, "-") {
			return errors.New(usage)
		}
	}

	switch args[0] {
	case "authd":
		dir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		path := filepath.Join(dir, "sjtu-pan-authd", "session.json")
		service, err := auth.Open(path, transport)
		if err != nil {
			return err
		}
		if param == "" {
			log.Printf("Sign in at http://%s/_auth", authAddr)
		} else {
			log.Print("Sign in at /_auth on the Tailscale Serve HTTPS origin")
		}
		log.Print("Session file: ", path)
		return serve(authAddr, protect(param, service.Handler()))
	case "dav":
		if param == "" {
			param = "http://" + authAddr
		}
		base, err := authURL(param)
		if err != nil {
			return err
		}
		handler := webDAV(base, transport)
		return serve(davAddr, protect("", handler))
	default:
		return errors.New(usage)
	}
}

func webDAV(base string, transport http.RoundTripper) http.Handler {
	source := space.Remote(base, transport)
	tok, err := source(context.Background(), "")
	if err != nil {
		log.Printf("%v (will retry on access)", err)
	}
	return davHandler(transport, source, md5Dir(tok))
}

func spaceKey(tok space.Token) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(tok.LibraryID+"\x00"+tok.SpaceID)))
}

func md5Dir(tok space.Token) string {
	if dir, err := os.UserCacheDir(); err == nil && tok.SpaceID != "" {
		return filepath.Join(dir, "sjtu-pan-authd", "md5", spaceKey(tok))
	}
	return ""
}

func davHandler(transport http.RoundTripper, source space.Source, cacheDir string) http.Handler {
	return dav.New(cloudDrive(transport, source, cacheDir))
}

func cloudDrive(transport http.RoundTripper, source space.Source, cacheDir string) *smh.Client {
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// The original download URL includes the space access token.
			req.Header.Del("Referer")
			// net/http may already have rewritten a redirected mutation to GET.
			if len(via) > 10 || via[0].Method != http.MethodGet || req.URL.Scheme != "https" {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	return smh.New(client, source, cacheDir)
}

func serve(addr string, h http.Handler) error {
	server := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	log.Printf("Listening on http://%s", addr)
	return server.ListenAndServe()
}
