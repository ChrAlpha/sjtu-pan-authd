// Package smh implements space.Drive on the SMH API of pan.sjtu.edu.cn.
//
// Metadata requests go to the SMH API with the short-lived space access
// token. File content moves directly between the caller and object storage
// through redirects and signed upload URLs issued by SMH.
package smh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

const (
	baseURL = "https://pan.sjtu.edu.cn"

	pageSize = 1000

	// Upload sizing follows the official client: simple uploads up to 32 MiB,
	// then multipart uploads of at least 5 MiB parts and at most 10000 parts,
	// with signatures requested 100 parts at a time and renewed 5 minutes
	// before they expire.
	simpleLimit = 32 << 20
	minPartSize = 5 << 20
	maxParts    = 10000
	partBatch   = 100
	renewBefore = 5 * time.Minute
)

var crcTable = crc64.MakeTable(crc64.ECMA)

// Client is a space.Drive for the personal space described by its token
// source. The HTTP client must follow redirects for downloads.
type Client struct {
	http   *http.Client
	source space.Source
	cache  md5Cache
}

var _ space.Drive = (*Client)(nil)

// New returns a Client that keeps the MD5 of completely transferred content
// in cacheDir to report it on entries. An empty cacheDir disables MD5s.
func New(client *http.Client, source space.Source, cacheDir string) *Client {
	return &Client{http: client, source: source, cache: md5Cache(cacheDir)}
}

func (c *Client) Stat(ctx context.Context, p string) (space.Entry, error) {
	rel, err := relPath(p)
	if err != nil {
		return space.Entry{}, err
	}
	var it item
	if err := c.do(ctx, request{method: http.MethodGet, kind: "directory", path: rel, action: "info"}, &it); err != nil {
		return space.Entry{}, err
	}
	e, err := it.entry(c.cache)
	if err != nil {
		return space.Entry{}, err
	}
	if p == "/" {
		// The space root may not report a type.
		return space.Entry{Dir: true, Modified: e.Modified}, nil
	}
	e.Name = path.Base(p)
	return e, nil
}

func (c *Client) List(ctx context.Context, p string) ([]space.Entry, error) {
	rel, err := relPath(p)
	if err != nil {
		return nil, err
	}
	var entries []space.Entry
	for page := 1; ; page++ {
		var res struct {
			Contents []item `json:"contents"`
			TotalNum int    `json:"totalNum"`
		}
		q := url.Values{
			"page":          {strconv.Itoa(page)},
			"page_size":     {strconv.Itoa(pageSize)},
			"order_by":      {"name"},
			"order_by_type": {"asc"},
		}
		if err := c.do(ctx, request{method: http.MethodGet, kind: "directory", path: rel, query: q}, &res); err != nil {
			return nil, err
		}
		for _, it := range res.Contents {
			e, err := it.entry(c.cache)
			if err != nil {
				return nil, err
			}
			entries = append(entries, e)
		}
		if len(entries) >= res.TotalNum {
			return entries, nil
		}
		if len(res.Contents) == 0 {
			return nil, fmt.Errorf("smh: listing %s ended after %d of %d entries", p, len(entries), res.TotalNum)
		}
	}
}

// Download returns the object response, including a bodyless 416 for an
// unsatisfiable range. The caller must close the response body. Reading a
// whole file to its end records its MD5.
func (c *Client) Download(ctx context.Context, p, byteRange string) (*http.Response, error) {
	rel, err := relPath(p)
	if err != nil {
		return nil, err
	}
	r := request{method: http.MethodGet, kind: "file", path: rel}
	if byteRange != "" {
		r.header = http.Header{"Range": {byteRange}}
	}
	resp, err := c.call(ctx, r)
	if err == nil && c.cache != "" && byteRange == "" && resp.StatusCode == http.StatusOK {
		resp.Body = &recorder{ReadCloser: resp.Body, d: newDigest(), want: resp.ContentLength, cache: c.cache}
	}
	return resp, err
}

// Upload stores exactly size bytes from body at p, replacing an existing
// file. The file only appears once every byte reached object storage and SMH
// confirmed the upload against its CRC-64, whereupon its MD5 is recorded.
func (c *Client) Upload(ctx context.Context, p string, body io.Reader, size int64) error {
	rel, err := relPath(p)
	if err != nil {
		return err
	}
	if size < 0 {
		return &fs.PathError{Op: "upload", Path: p, Err: fs.ErrInvalid}
	}
	d := newDigest()
	body = io.TeeReader(body, d)
	var key string
	if size <= simpleLimit {
		key, err = c.uploadSimple(ctx, rel, body, size)
	} else {
		key, err = c.uploadMultipart(ctx, rel, body, size)
	}
	if err != nil {
		return err
	}
	var res struct {
		Path json.RawMessage `json:"path"`
	}
	err = c.do(ctx, request{
		method: http.MethodPost,
		kind:   "file",
		path:   url.PathEscape(key),
		action: "confirm",
		query:  url.Values{"conflict_resolution_strategy": {"overwrite"}},
		body:   map[string]string{"crc64": strconv.FormatUint(d.crc.Sum64(), 10)},
	}, &res)
	if err != nil {
		return err
	}
	if len(res.Path) == 0 || string(res.Path) == "null" {
		return fmt.Errorf("smh: upload of %s was not confirmed", p)
	}
	d.record(c.cache)
	return nil
}

// ticket is the signed object storage target of an upload.
type ticket struct {
	ConfirmKey string            `json:"confirmKey"`
	Domain     string            `json:"domain"`
	Path       string            `json:"path"`
	UploadID   string            `json:"uploadId"`
	Headers    map[string]string `json:"headers"`
	Parts      map[string]struct {
		Headers map[string]string `json:"headers"`
	} `json:"parts"`
	Expiration string `json:"expiration"`
}

func (t *ticket) objectURL(q url.Values) string {
	u := url.URL{Scheme: "https", Host: t.Domain, Path: t.Path, RawQuery: q.Encode()}
	return u.String()
}

func (c *Client) uploadSimple(ctx context.Context, rel string, body io.Reader, size int64) (string, error) {
	var t ticket
	err := c.do(ctx, request{
		method: http.MethodPut,
		kind:   "file",
		path:   rel,
		query:  url.Values{"conflict_resolution_strategy": {"overwrite"}, "filesize": {strconv.FormatInt(size, 10)}},
		body:   struct{}{},
	}, &t)
	if err != nil {
		return "", err
	}
	if t.ConfirmKey == "" || t.Domain == "" || t.Path == "" {
		return "", errors.New("smh: incomplete upload ticket")
	}
	return t.ConfirmKey, c.putObject(ctx, t.objectURL(nil), t.Headers, body, size)
}

func (c *Client) uploadMultipart(ctx context.Context, rel string, body io.Reader, size int64) (string, error) {
	chunk := partSize(size)
	parts := int(1 + (size-1)/chunk)
	var t ticket
	err := c.do(ctx, request{
		method: http.MethodPost,
		kind:   "file",
		path:   rel,
		action: "multipart",
		query:  url.Values{"conflict_resolution_strategy": {"overwrite"}, "filesize": {strconv.FormatInt(size, 10)}},
		body:   map[string]string{"partNumberRange": partRange(1, parts)},
	}, &t)
	if err != nil {
		return "", err
	}
	if t.ConfirmKey == "" || t.Domain == "" || t.Path == "" || t.UploadID == "" {
		return "", errors.New("smh: incomplete upload ticket")
	}
	for n := 1; n <= parts; n++ {
		part, ok := t.Parts[strconv.Itoa(n)]
		if exp, err := time.Parse(time.RFC3339, t.Expiration); !ok || err != nil || time.Until(exp) < renewBefore {
			var renewed ticket
			err := c.do(ctx, request{
				method: http.MethodPost,
				kind:   "file",
				path:   url.PathEscape(t.ConfirmKey),
				action: "renew",
				body:   map[string]string{"partNumberRange": partRange(n, parts)},
			}, &renewed)
			if err != nil {
				return "", err
			}
			t.Parts, t.Expiration = renewed.Parts, renewed.Expiration
			if part, ok = t.Parts[strconv.Itoa(n)]; !ok {
				return "", fmt.Errorf("smh: no upload signature for part %d", n)
			}
		}
		u := t.objectURL(url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {t.UploadID}})
		if err := c.putObject(ctx, u, part.Headers, body, min(chunk, size-int64(n-1)*chunk)); err != nil {
			return "", err
		}
	}
	return t.ConfirmKey, nil
}

// partSize is the smallest whole MiB of at least minPartSize that splits size
// into at most maxParts parts.
func partSize(size int64) int64 {
	const mib = 1 << 20
	return max(minPartSize, (1+(size-1)/(maxParts*mib))*mib)
}

func partRange(from, parts int) string {
	return fmt.Sprintf("%d-%d", from, min(from+partBatch-1, parts))
}

// putObject streams exactly n bytes of body to a signed object storage URL.
func (c *Client) putObject(ctx context.Context, u string, header map[string]string, body io.Reader, n int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, http.NoBody)
	if err != nil {
		return redact(err)
	}
	if n > 0 {
		req.Body = io.NopCloser(io.LimitReader(body, n))
		req.ContentLength = n
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return redact(err)
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("smh: object storage rejected upload: %s", resp.Status)
	}
	return nil
}

func (c *Client) Mkdir(ctx context.Context, p string) error {
	rel, err := relPath(p)
	if err != nil {
		return err
	}
	return c.do(ctx, request{
		method: http.MethodPut,
		kind:   "directory",
		path:   rel,
		query:  url.Values{"conflict_resolution_strategy": {"ask"}},
	}, nil)
}

// Remove moves the file or directory at p to the recycle bin.
func (c *Client) Remove(ctx context.Context, p string) error {
	if p == "/" {
		return &fs.PathError{Op: "remove", Path: p, Err: fs.ErrPermission}
	}
	e, err := c.Stat(ctx, p)
	if err != nil {
		return err
	}
	rel, _ := relPath(p)
	return c.do(ctx, request{method: http.MethodDelete, kind: kind(e), path: rel, query: url.Values{"permanent": {"0"}}}, nil)
}

// Move renames src to dst in a single SMH operation, which either replaces
// an existing dst (overwrite) or fails with fs.ErrExist.
func (c *Client) Move(ctx context.Context, src, dst string, overwrite bool) error {
	return c.transfer(ctx, src, dst, overwrite, "from")
}

func (c *Client) Copy(ctx context.Context, src, dst string, overwrite bool) error {
	return c.transfer(ctx, src, dst, overwrite, "copyFrom")
}

func (c *Client) transfer(ctx context.Context, src, dst string, overwrite bool, field string) error {
	if src == "/" || dst == "/" {
		return &fs.PathError{Op: "transfer", Path: src, Err: fs.ErrPermission}
	}
	rel, err := relPath(dst)
	if err != nil {
		return err
	}
	if src == dst || strings.HasPrefix(dst, src+"/") || strings.HasPrefix(src, dst+"/") {
		return &fs.PathError{Op: "transfer", Path: src, Err: fs.ErrInvalid}
	}
	e, err := c.Stat(ctx, src)
	if err != nil {
		return err
	}
	strategy := "ask"
	if overwrite {
		strategy = "overwrite"
	}
	return c.do(ctx, request{
		method: http.MethodPut,
		kind:   kind(e),
		path:   rel,
		query:  url.Values{"conflict_resolution_strategy": {strategy}},
		body:   map[string]string{field: strings.TrimPrefix(src, "/")},
	}, nil)
}

func kind(e space.Entry) string {
	if e.Dir {
		return "directory"
	}
	return "file"
}

// relPath escapes an absolute, clean drive path relative to the space root.
func relPath(p string) (string, error) {
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return "", &fs.PathError{Op: "smh", Path: p, Err: fs.ErrInvalid}
	}
	if p == "/" {
		return "", nil
	}
	segs := strings.Split(p[1:], "/")
	for i, s := range segs {
		segs[i] = strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
	}
	return strings.Join(segs, "/"), nil
}

type item struct {
	Name             string          `json:"name"`
	Type             string          `json:"type"`
	Size             json.Number     `json:"size"`
	ModificationTime time.Time       `json:"modificationTime"`
	Inode            json.RawMessage `json:"inode"`
	CreationTime     json.RawMessage `json:"creationTime"`
	// CRC64 is a decimal string or number when present. Anything else only
	// leaves the MD5 unknown.
	CRC64 json.RawMessage `json:"crc64"`
}

func (it item) entry(cache md5Cache) (space.Entry, error) {
	e := space.Entry{Name: it.Name, Dir: it.Type == "dir", Modified: it.ModificationTime}
	if e.Dir && (len(it.Inode) > 0 || len(it.CreationTime) > 0) {
		e.DirectoryID = string(it.Inode) + "/" + string(it.CreationTime)
	}
	if it.Size != "" {
		size, err := it.Size.Int64()
		if err != nil {
			return space.Entry{}, fmt.Errorf("smh: size of %q: %w", it.Name, err)
		}
		e.Size = size
		if crc, err := strconv.ParseUint(strings.Trim(string(it.CRC64), `"`), 10, 64); err == nil && !e.Dir {
			e.MD5 = cache.get(size, crc)
		}
	}
	return e, nil
}

// request is an SMH API call on kind ("file" or "directory") at the escaped
// space-relative path. action is a bare query flag such as "info".
type request struct {
	method, kind, path, action string
	query                      url.Values
	header                     http.Header
	body                       any
}

type apiError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string {
	return fmt.Sprintf("smh: %d %s: %s", e.Status, e.Code, e.Message)
}

func (e *apiError) Unwrap() error {
	switch e.Status {
	case http.StatusNotFound:
		return fs.ErrNotExist
	case http.StatusConflict:
		return fs.ErrExist
	case http.StatusUnauthorized, http.StatusForbidden:
		return fs.ErrPermission
	}
	return nil
}

func (e *apiError) tokenRejected() bool {
	return e.Code == "InvalidAccessToken" || e.Code == "AccessTokenNotMatchSpace"
}

// do performs r and decodes a JSON response into out unless out is nil.
func (c *Client) do(ctx context.Context, r request, out any) error {
	resp, err := c.call(ctx, r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("smh: decode %s response: %w", r.kind, err)
	}
	return nil
}

// call performs r and returns a download or 2xx response. When SMH rejects the
// access token, the request was not executed, so it is repeated once with a
// replacement token.
func (c *Client) call(ctx context.Context, r request) (*http.Response, error) {
	var payload []byte
	if r.body != nil {
		var err error
		if payload, err = json.Marshal(r.body); err != nil {
			return nil, err
		}
	}
	rejected := ""
	for attempt := 0; ; attempt++ {
		tok, err := c.source(ctx, rejected)
		if err != nil {
			return nil, err
		}
		q := url.Values{}
		for k, v := range r.query {
			q[k] = v
		}
		q.Set("access_token", tok.AccessToken)
		rawQuery := q.Encode()
		if r.action != "" {
			rawQuery = r.action + "&" + rawQuery
		}
		u := baseURL + "/api/v1/" + r.kind + "/" + url.PathEscape(tok.LibraryID) + "/" + url.PathEscape(tok.SpaceID) + "/" + r.path + "?" + rawQuery
		req, err := http.NewRequestWithContext(ctx, r.method, u, http.NoBody)
		if err != nil {
			return nil, redact(err)
		}
		if payload != nil {
			req.Body = io.NopCloser(bytes.NewReader(payload))
			req.ContentLength = int64(len(payload))
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range r.header {
			req.Header[k] = v
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, redact(err)
		}
		if resp.StatusCode/100 == 2 {
			return resp, nil
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && r.header.Get("Range") != "" {
			// Preserve Content-Range for clients resuming a download, but never
			// relay the storage provider's error body.
			resp.Body.Close()
			resp.Body, resp.ContentLength = http.NoBody, 0
			resp.Header.Del("Content-Length")
			return resp, nil
		}
		e := &apiError{Status: resp.StatusCode}
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(e)
		resp.Body.Close()
		if attempt == 0 && e.tokenRejected() {
			rejected = tok.AccessToken
			continue
		}
		return nil, e
	}
}

// redact drops query strings, which carry access tokens and signatures, from
// URLs in transport errors.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, perr := url.Parse(ue.URL); perr == nil {
			u.RawQuery = ""
			ue.URL = u.String()
		} else {
			ue.URL = ""
		}
	}
	return err
}
