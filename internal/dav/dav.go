// Package dav serves a personal space over plain WebDAV for local clients such as rclone.
package dav

import (
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

const allow = "OPTIONS, PROPFIND, GET, HEAD, PUT, MKCOL, DELETE, MOVE, COPY"

type handler struct {
	drive space.Drive
}

// New returns a WebDAV handler for drive, served at the URL root.
// Host and browser access checks belong to the caller.
func New(drive space.Drive) http.Handler {
	return handler{drive}
}

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := path.Clean("/" + r.URL.Path)
	var status int
	switch r.Method {
	case "OPTIONS":
		w.Header().Set("DAV", "1")
		w.Header().Set("Allow", allow)
		status = http.StatusOK
	case "PROPFIND":
		status = h.propfind(w, r, p)
	case http.MethodGet:
		status = h.get(w, r, p)
	case http.MethodHead:
		status = h.head(w, r, p)
	case http.MethodPut:
		status = h.put(r, p)
	case "MKCOL":
		status = h.mkcol(r, p)
	case http.MethodDelete:
		status = h.delete(r, p)
	case "MOVE", "COPY":
		status = h.transfer(r, p)
	default:
		w.Header().Set("Allow", allow)
		status = http.StatusMethodNotAllowed
	}
	if status != 0 {
		w.WriteHeader(status)
	}
}

// driveStatus maps a drive error to a response status. Error text may carry
// signed URLs, so it never reaches the response.
func driveStatus(err error) int {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound
	case errors.Is(err, fs.ErrExist):
		return http.StatusConflict
	case errors.Is(err, fs.ErrPermission):
		return http.StatusForbidden
	default:
		return http.StatusBadGateway
	}
}

func (h handler) propfind(w http.ResponseWriter, r *http.Request, p string) int {
	depth := r.Header.Get("Depth")
	if depth != "0" && depth != "1" {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, xml.Header+`<D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>`)
		return 0
	}
	self, err := h.drive.Stat(r.Context(), p)
	if err != nil {
		return driveStatus(err)
	}
	ms := multistatus{NS: "DAV:", OC: "http://owncloud.org/ns", Responses: []response{newResponse(p, self)}}
	if self.Dir && depth == "1" {
		entries, err := h.drive.List(r.Context(), p)
		if err != nil {
			return driveStatus(err)
		}
		for _, e := range entries {
			ms.Responses = append(ms.Responses, newResponse(path.Join(p, e.Name), e))
		}
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	io.WriteString(w, xml.Header)
	xml.NewEncoder(w).Encode(ms)
	return 0
}

func (h handler) get(w http.ResponseWriter, r *http.Request, p string) int {
	resp, err := h.drive.Download(r.Context(), p, r.Header.Get("Range"))
	if err != nil {
		return driveStatus(err)
	}
	defer resp.Body.Close()
	for _, k := range []string{"Content-Type", "Content-Range", "Accept-Ranges", "Last-Modified"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		// Abort the connection so a truncated body is never seen as complete.
		panic(http.ErrAbortHandler)
	}
	return 0
}

func (h handler) head(w http.ResponseWriter, r *http.Request, p string) int {
	e, err := h.drive.Stat(r.Context(), p)
	if err != nil {
		return driveStatus(err)
	}
	if !e.Modified.IsZero() {
		w.Header().Set("Last-Modified", e.Modified.UTC().Format(http.TimeFormat))
	}
	if !e.Dir {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(e.Size, 10))
	}
	return http.StatusOK
}

func (h handler) put(r *http.Request, p string) int {
	if p == "/" {
		return http.StatusMethodNotAllowed
	}
	body, size := io.Reader(r.Body), r.ContentLength
	if size < 0 {
		// The drive needs the size up front, so spool unknown-length bodies.
		f, err := os.CreateTemp("", "sjtu-pan-dav-*")
		if err != nil {
			return http.StatusInternalServerError
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if size, err = io.Copy(f, r.Body); err != nil {
			return http.StatusInternalServerError
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return http.StatusInternalServerError
		}
		body = f
	}
	if err := h.drive.Upload(r.Context(), p, body, size); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return http.StatusConflict
		}
		return driveStatus(err)
	}
	return http.StatusCreated
}

func (h handler) mkcol(r *http.Request, p string) int {
	if r.ContentLength != 0 {
		return http.StatusUnsupportedMediaType
	}
	if p == "/" {
		return http.StatusMethodNotAllowed
	}
	switch err := h.drive.Mkdir(r.Context(), p); {
	case err == nil:
		return http.StatusCreated
	case errors.Is(err, fs.ErrExist):
		return http.StatusMethodNotAllowed
	case errors.Is(err, fs.ErrNotExist):
		return http.StatusConflict
	default:
		return driveStatus(err)
	}
}

func (h handler) delete(r *http.Request, p string) int {
	if p == "/" {
		return http.StatusForbidden
	}
	if err := h.drive.Remove(r.Context(), p); err != nil {
		return driveStatus(err)
	}
	return http.StatusNoContent
}

func (h handler) transfer(r *http.Request, src string) int {
	u, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || u.Path == "" {
		return http.StatusBadRequest
	}
	if u.Host != "" && u.Host != r.Host {
		return http.StatusBadGateway
	}
	var overwrite bool
	switch r.Header.Get("Overwrite") {
	case "", "T":
		overwrite = true
	case "F":
	default:
		return http.StatusBadRequest
	}
	dst := path.Clean("/" + u.Path)
	if src == "/" || dst == "/" || strings.HasPrefix(dst+"/", src+"/") {
		return http.StatusForbidden
	}
	transfer := h.drive.Move
	if r.Method == "COPY" {
		transfer = h.drive.Copy
	}
	if err := transfer(r.Context(), src, dst, overwrite); err != nil {
		if errors.Is(err, fs.ErrExist) && !overwrite {
			return http.StatusPreconditionFailed
		}
		return driveStatus(err)
	}
	return http.StatusCreated
}

type multistatus struct {
	XMLName   xml.Name   `xml:"D:multistatus"`
	NS        string     `xml:"xmlns:D,attr"`
	OC        string     `xml:"xmlns:oc,attr"`
	Responses []response `xml:"D:response"`
}

type response struct {
	Href   string `xml:"D:href"`
	Prop   prop   `xml:"D:propstat>D:prop"`
	Status string `xml:"D:propstat>D:status"`
}

type prop struct {
	ResourceType  resourceType `xml:"D:resourcetype"`
	ContentLength *int64       `xml:"D:getcontentlength,omitempty"`
	LastModified  string       `xml:"D:getlastmodified,omitempty"`
	// Checksums is the ownCloud property that rclone's owncloud vendor reads.
	Checksums *checksums `xml:"oc:checksums,omitempty"`
}

type checksums struct {
	Checksum string `xml:"oc:checksum"`
}

type resourceType struct {
	Collection *struct{} `xml:"D:collection"`
}

func newResponse(p string, e space.Entry) response {
	href := (&url.URL{Path: p}).EscapedPath()
	var pr prop
	if e.Dir {
		pr.ResourceType.Collection = &struct{}{}
		if p != "/" {
			href += "/"
		}
	} else {
		pr.ContentLength = &e.Size
		if e.MD5 != "" {
			pr.Checksums = &checksums{"MD5:" + e.MD5}
		}
	}
	if !e.Modified.IsZero() {
		pr.LastModified = e.Modified.UTC().Format(http.TimeFormat)
	}
	return response{Href: href, Prop: pr, Status: "HTTP/1.1 200 OK"}
}
