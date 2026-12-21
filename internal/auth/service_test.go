package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Route the full login protocol, including the websocket upgrade, through
// a loopback server while preserving the production cookie and redirect rules.
type route struct{ dest *url.URL }

func (f route) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Host, r.URL.Scheme = f.dest.Host, f.dest.Scheme
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		res.Request = req
	}
	return res, err
}

type fixture struct {
	service   *Service
	exchanges atomic.Int32
	logins    atomic.Int32
	reject    atomic.Bool
	fail      atomic.Bool
	other     atomic.Bool
}

const subscriptionID = "12345678-0000-0000-0000-111111111111"

func setup(t *testing.T) *fixture {
	t.Helper()
	f := new(fixture)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/user/v1/sign-in/sso-login-redirect/xpw8ou8y":
			http.Redirect(w, r, account+"/oauth2/authorize", 303)
		case "/oauth2/authorize":
			if c, err := r.Cookie("JAAuthCookie"); err == nil && c.Value == "synthetic-session" {
				http.Redirect(w, r, pan+"/login?code=callback%2Bcode&state=mock", 302)
				return
			}
			fmt.Fprint(w, `socketUrl += "/jaccount/sub/`+subscriptionID+`";`)
		case "/jaccount/sub/" + subscriptionID:
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.CloseNow()
			ctx := r.Context()
			_, b, err := ws.Read(ctx)
			if err != nil || string(b) != `{"type":"UPDATE_QR_CODE"}` {
				t.Error("missing QR request")
				return
			}
			ws.Write(ctx, websocket.MessageText, []byte(`{"type":"UPDATE_QR_CODE","payload":{"ts":1,"sig":"test+"}}`))
			ws.Write(ctx, websocket.MessageText, []byte(`{"type":"LOGIN","payload":"success"}`))
		case "/jaccount/qrcode":
			if q.Get("sig") != "test+" || q.Get("ts") != "1" || q.Get("uuid") != subscriptionID {
				t.Error("incorrect QR query")
			}
			fmt.Fprint(w, "\x89PNG\r\n\x1a\n")
		case "/jaccount/expresslogin":
			if q.Get("uuid") != subscriptionID {
				t.Error("incorrect express login")
			}
			http.SetCookie(w, &http.Cookie{Name: "JAAuthCookie", Value: "synthetic-session", Path: "/", Secure: true})
			http.Redirect(w, r, account+"/oauth2/authorize", 302)
		case "/login":
			if r.Header.Get("Cookie") != "" {
				t.Error("jAccount cookie crossed hosts")
			}
		case "/user/v1/sign-in/verify-account-login/xpw8ou8y":
			if r.Method != "POST" || q.Get("credential") != "callback+code" || q.Get("type") != "sso" {
				t.Error("incorrect SSO exchange")
			}
			n := f.logins.Add(1)
			fmt.Fprintf(w, `{"userToken":"long-%d","expiresIn":3600}`, n)
		case "/user/v1/space/1/personal":
			if r.Method != "POST" || !strings.HasPrefix(q.Get("user_token"), "long-") {
				t.Error("incorrect user token")
			}
			n := f.exchanges.Add(1)
			if f.fail.Load() {
				http.Error(w, "upstream private diagnostic", 500)
				return
			}
			if f.reject.Load() && q.Get("user_token") == "long-1" {
				http.Error(w, `{"code":"InvalidUserToken"}`, 403)
				return
			}
			fmt.Fprintf(w, `{"libraryId":"lib","spaceId":"personal-%t","accessToken":"short-%d","expiresIn":7200,"userToken":"private"}`, f.other.Load(), n)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	dest, _ := url.Parse(server.URL)
	s, err := Open(filepath.Join(t.TempDir(), "authd", "session.json"), route{dest})
	if err != nil {
		t.Fatal(err)
	}
	f.service = s
	return f
}

func call(s *Service, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func login(t *testing.T, s *Service) {
	t.Helper()
	w := call(s, "POST", "/_auth")
	dec := json.NewDecoder(w.Body)
	var first, last event
	if dec.Decode(&first) != nil || len(first.QR) == 0 || dec.Decode(&last) != nil || !last.Done {
		t.Fatal("missing QR or login completion", first.Error, last.Error)
	}
}

func TestLoginAndRestart(t *testing.T) {
	f := setup(t)
	s := f.service
	if w := call(s, "GET", "/v1/space-token"); w.Code != 401 {
		t.Fatal(w.Code)
	}
	login(t, s)
	if w := call(s, "GET", "/_auth/status"); w.Code != 204 || w.Body.Len() != 0 {
		t.Error("status exposed credentials")
	}
	w := call(s, "GET", "/v1/space-token")
	var result map[string]any
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &result) != nil ||
		len(result) != 4 || result["libraryId"] != "lib" || result["spaceId"] != "personal-false" || result["accessToken"] != "short-1" || result["expiresAt"] == nil {
		t.Fatal("incorrect token response")
	}
	for path, mode := range map[string]os.FileMode{s.path: 0600, filepath.Dir(s.path): 0700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		got := info.Mode().Perm()
		if runtime.GOOS == "windows" {
			// Go mirrors the read-only attribute across all three permission
			// classes on Windows. These bits do not describe the file's ACL.
			got &= 0700
		}
		if got != mode {
			t.Errorf("state permissions = %o, want %o", got, mode)
		}
	}
	b, err := os.ReadFile(s.path)
	if err != nil || strings.Contains(string(b), "short-") {
		t.Error("invalid persisted data")
	}
	restarted, err := Open(s.path, s.transport)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			token, err := restarted.current(t.Context(), false)
			if err != nil || token.AccessToken != "short-2" {
				t.Error("concurrent refresh failed", err)
			}
		})
	}
	wg.Wait()
	if f.exchanges.Load() != 2 || f.logins.Load() != 1 {
		t.Fatal("duplicate refresh")
	}
	f.reject.Store(true)
	restarted.token.ExpiresAt = time.Now().Add(time.Second)
	if _, err := restarted.current(t.Context(), false); err != nil || f.logins.Load() != 2 {
		t.Fatal("failed to renew rejected user token", err)
	}
	restarted.session.UserExpiry = time.Now().Add(-time.Second)
	if _, err := restarted.current(t.Context(), true); err != nil || f.logins.Load() != 3 {
		t.Fatal("failed to renew expired user token", err)
	}
}

func TestHotLogin(t *testing.T) {
	f := setup(t)
	s := f.service
	login(t, s)
	err := s.signIn(t.Context(), func(img []byte) error {
		token, err := s.current(t.Context(), false)
		if err != nil || token.AccessToken != "short-1" {
			t.Error("scan interrupted active session")
		}
		return nil
	})
	if err != nil || s.token.AccessToken != "short-2" {
		t.Fatal("failed to replace login", err)
	}
	f.fail.Store(true)
	w := call(s, "POST", "/_auth")
	if !strings.Contains(w.Body.String(), errUpstream.Error()) || strings.Contains(w.Body.String(), "private") {
		t.Error("unredacted upstream failure")
	}
	f.fail.Store(false)
	f.other.Store(true)
	if err = s.signIn(t.Context(), func([]byte) error { return nil }); !errors.Is(err, errSpace) {
		t.Fatal("accepted a different account")
	}
	f.other.Store(false)
	prev, err := Open(s.path, s.transport)
	if err != nil || prev.session.UserToken != "long-2" {
		t.Fatal("lost previous login on disk")
	}
	s.path = filepath.Join(s.path, "not-a-directory")
	if err = s.signIn(t.Context(), func([]byte) error { return nil }); !errors.Is(err, errSave) {
		t.Fatal("accepted unsaved credentials")
	}
	if s.token.AccessToken != "short-2" || s.session.UserToken != "long-2" {
		t.Fatal("lost previous login")
	}
}

func TestLoginExpired(t *testing.T) {
	f := setup(t)
	s := f.service
	s.session.AuthCookie = "expired"
	if w := call(s, "GET", "/v1/space-token"); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestCancelLogin(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := f.service.signIn(ctx, func([]byte) error { cancel(); return io.ErrClosedPipe })
	if !errors.Is(err, io.ErrClosedPipe) || f.logins.Load() != 0 {
		t.Error("closed login still exchanged credentials")
	}
}
