package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/boundary"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/credential"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/rclonecmd"
	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

// Ordinary sums are MD5, crypt sums are SHA-256 of decrypted bytes. The
// ciphertext MD5 is only a change detector tied to a previous full read.
type record struct {
	Sum                            string
	LocalID, CipherPath, CipherMD5 string `json:",omitempty"`
}
type inventory map[string]record

func hashReader(h hash.Hash, r io.Reader) (string, error) {
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *stage) localFiles(ctx context.Context) (inventory, error) {
	root := s.p.local(s.i)
	result := inventory{}
	err := filepath.WalkDir(root, func(file string, d os.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errBoundary
		}
		if file == root {
			return nil
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return errBoundary
		}
		rel = filepath.ToSlash(rel)
		if s.i == 0 && s.p.excluded(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		id, err := boundary.FileID(file)
		if err != nil {
			return errBoundary
		}
		if from, ok := s.owners[id]; ok && from != s.i {
			return errBoundary
		}
		f, err := os.Open(file)
		if err != nil {
			return errBoundary
		}
		h := md5.New()
		if s.i != 0 {
			h = sha256.New()
		}
		sum, err := hashReader(h, f)
		f.Close()
		if err != nil {
			return errBoundary
		}
		result[rel] = record{Sum: sum, LocalID: id}
		return nil
	})
	if err != nil {
		return nil, errBoundary
	}
	if _, ok := result[marker]; !ok {
		return nil, errMarker
	}
	return result, nil
}

func (s *stage) remoteEntries(ctx context.Context) (map[string]space.Entry, error) {
	files := map[string]space.Entry{}
	var walk func(string) error
	walk = func(dir string) error {
		items, err := s.drive.List(ctx, path.Join(s.p.remote(s.i), dir))
		if err != nil {
			return driveError(err)
		}
		for _, item := range items {
			if !fs.ValidPath(item.Name) || item.Name == "." || strings.ContainsAny(item.Name, "/\\") {
				return errBoundary
			}
			rel := path.Join(dir, item.Name)
			if s.i == 0 && s.p.excluded(rel) {
				continue
			}
			if item.Dir {
				if s.i != 0 {
					files[rel] = item
				}
				if err := walk(rel); err != nil {
					return err
				}
			} else {
				files[rel] = item
			}
		}
		return nil
	}
	return files, walk("")
}

func driveError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return errBoundary
	}
	if errors.Is(err, fs.ErrPermission) {
		return errAuth
	}
	return errNetwork
}

func (s *stage) plainFiles(ctx context.Context) (inventory, error) {
	files, err := s.remoteEntries(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := files[marker]; !ok {
		return nil, errMarker
	}
	result := inventory{}
	for name, e := range files {
		sum := e.MD5
		if sum == "" {
			resp, err := s.drive.Download(ctx, path.Join(s.p.remote(0), name), "")
			if err != nil {
				return nil, driveError(err)
			}
			sum, err = hashReader(md5.New(), resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK {
				return nil, errNetwork
			}
		}
		result[name] = record{Sum: sum}
	}
	return result, nil
}

func vaultEnv(url, remote string, c credential.Pair) []string {
	return []string{
		"RCLONE_CONFIG_SJTUDAV_TYPE=webdav", "RCLONE_CONFIG_SJTUDAV_URL=" + url, "RCLONE_CONFIG_SJTUDAV_VENDOR=owncloud",
		"RCLONE_CONFIG_VAULT_TYPE=crypt", "RCLONE_CONFIG_VAULT_REMOTE=sjtudav:" + strings.TrimPrefix(remote, "/"),
		"RCLONE_CONFIG_VAULT_FILENAME_ENCRYPTION=standard", "RCLONE_CONFIG_VAULT_DIRECTORY_NAME_ENCRYPTION=true",
		"RCLONE_CONFIG_VAULT_FILENAME_ENCODING=base32", "RCLONE_CONFIG_VAULT_NO_DATA_ENCRYPTION=false",
		"RCLONE_CONFIG_VAULT_PASSWORD=" + c.Password, "RCLONE_CONFIG_VAULT_PASSWORD2=" + c.Password2,
	}
}

// A successful lsjson alone proves very little: crypt can silently omit
// undecodable names. Check the exact raw set, then read through crypt.
func (s *stage) cryptFiles(ctx context.Context, raw map[string]space.Entry, deep bool) (inventory, error) {
	cmd := rclonecmd.Command(ctx, "lsjson", "vault:", "--recursive", "--encrypted", "--no-mimetype", "--no-modtime")
	cmd.Env = append(cmd.Env, s.env...)
	out, err := cmd.Output()
	var listing []struct {
		Path, EncryptedPath string
		IsDir               bool
	}
	if err != nil || json.Unmarshal(out, &listing) != nil || len(raw) != len(listing) {
		return nil, errCrypt
	}
	seen := map[string]bool{}
	files := inventory{}
	var check bytes.Buffer
	for _, item := range listing {
		name, cipher := item.Path, item.EncryptedPath
		e, ok := raw[cipher]
		if !ok || e.Dir != item.IsDir || seen[cipher] || !fs.ValidPath(name) || strings.ContainsAny(name, "\r\n\\") || name == "." {
			return nil, errCrypt
		}
		seen[cipher] = true
		if item.IsDir {
			continue
		}
		if _, duplicate := files[name]; duplicate {
			return nil, errCrypt
		}
		prev := s.last.Files[name]
		r := record{CipherPath: cipher, CipherMD5: e.MD5}
		if !deep && name != marker && e.MD5 != "" && prev.CipherPath == cipher && prev.CipherMD5 == e.MD5 {
			r.Sum = prev.Sum
		} else {
			fmt.Fprintln(&check, name)
		}
		files[name] = r
	}

	if _, ok := files[marker]; !ok {
		return nil, errCrypt
	}
	cmd = rclonecmd.Command(ctx, "hashsum", "SHA256", "vault:", "--download", "--files-from-raw", "-", "--retries", "1", "--low-level-retries", "1")
	cmd.Env = append(cmd.Env, s.env...)
	cmd.Stdin = &check
	out, err = cmd.Output()
	if err != nil {
		return nil, errCrypt
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		sum, name, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "  ")
		r, exists := files[name]
		if !ok || !exists || len(sum) != sha256.Size*2 {
			return nil, errCrypt
		}
		r.Sum = sum
		files[name] = r
	}
	for _, r := range files {
		if r.Sum == "" {
			return nil, errCrypt
		}
	}
	return files, nil
}

type changes struct{ Upload, Download, Conflict, Delete int }

func compare(previous, local, remote inventory) changes {
	var c changes
	for name, l := range local {
		r, ok := remote[name]
		base := previous[name].Sum
		switch {
		case l.Sum == r.Sum:
		case !ok && base != "":
			c.Delete++
		case !ok || base == r.Sum:
			c.Upload++
		case base == l.Sum:
			c.Download++
		default:
			c.Conflict++
		}
	}
	for name := range remote {
		if _, ok := local[name]; !ok {
			if _, old := previous[name]; old {
				c.Delete++
			} else {
				c.Download++
			}
		}
	}
	for name := range previous {
		_, a := local[name]
		_, b := remote[name]
		if !a && !b {
			c.Delete++
		}
	}
	return c
}
