// Package space defines the personal space shared by authd and the local DAV client.
package space

import (
	"context"
	"io"
	"net/http"
	"time"
)

// Token is the entire credential shared with DAV nodes.
type Token struct {
	LibraryID   string    `json:"libraryId"`
	SpaceID     string    `json:"spaceId"`
	AccessToken string    `json:"accessToken"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

// Source returns the current token. A non-empty rejected value asks the
// source to replace that access token if it is still current.
type Source func(ctx context.Context, rejected string) (Token, error)

type Entry struct {
	Name        string
	Dir         bool
	Size        int64
	Modified    time.Time
	DirectoryID string // stable directory metadata, if supplied by the provider
	MD5         string // lowercase hex of a file's content when known
}

// Drive operates on absolute, decoded slash paths in a single personal space.
// Errors use fs.ErrNotExist, fs.ErrExist and fs.ErrPermission as applicable.
type Drive interface {
	Stat(ctx context.Context, path string) (Entry, error)
	List(ctx context.Context, path string) ([]Entry, error)
	Download(ctx context.Context, path, byteRange string) (*http.Response, error)
	Upload(ctx context.Context, path string, body io.Reader, size int64) error
	Mkdir(ctx context.Context, path string) error
	Remove(ctx context.Context, path string) error
	Copy(ctx context.Context, src, dst string, overwrite bool) error
	Move(ctx context.Context, src, dst string, overwrite bool) error
}

func (t Token) Valid() bool {
	return t.LibraryID != "" && t.SpaceID != "" && t.AccessToken != "" && time.Now().Before(t.ExpiresAt)
}

// Refresh a little ahead of expiry so a token survives the next network hop.
func (t Token) Fresh() bool {
	return t.Valid() && time.Until(t.ExpiresAt) > time.Minute
}
