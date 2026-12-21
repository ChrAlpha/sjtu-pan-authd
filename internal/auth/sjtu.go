package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"time"

	"github.com/ChrAlpha/sjtu-pan-authd/internal/space"
)

const (
	pan     = "https://pan.sjtu.edu.cn"
	account = "https://jaccount.sjtu.edu.cn"
	// The SJTU tenant and its personal-space organization.
	signIn   = pan + "/user/v1/sign-in/sso-login-redirect/xpw8ou8y?auto_redirect=true&from=web"
	verify   = pan + "/user/v1/sign-in/verify-account-login/xpw8ou8y"
	personal = pan + "/user/v1/space/1/personal"
)

var (
	errLogin     = errors.New("sign in at /_auth")
	errUpstream  = errors.New("SJTU authentication service unavailable")
	subscription = regexp.MustCompile(`/jaccount/sub/([0-9a-fA-F-]{36})`)
)

// session stays on the authd host. Personal-space access tokens live in memory only.
type session struct {
	LibraryID   string
	SpaceID     string
	AuthCookie  string
	TrustCookie string
	UserToken   string
	UserExpiry  time.Time
}

func newClient(transport http.RoundTripper, s session) *http.Client {
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(account)
	for name, value := range map[string]string{"JAAuthCookie": s.AuthCookie, "JATrustCookie": s.TrustCookie} {
		if value != "" {
			jar.SetCookies(u, []*http.Cookie{{Name: name, Value: value, Path: "/", Secure: true}})
		}
	}
	return &http.Client{
		Jar: jar, Transport: transport, Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			req.Header.Del("Referer")
			if len(via) > 10 || req.URL.Scheme != "https" || (req.URL.Host != "pan.sjtu.edu.cn" && req.URL.Host != "jaccount.sjtu.edu.cn") {
				return errUpstream
			}
			return nil
		},
	}
}

// Never propagate a net/url error or an upstream body. Both can contain credentials.
func request(ctx context.Context, c *http.Client, method, target string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, errUpstream
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, errUpstream
	}
	return res, nil
}

func post(ctx context.Context, c *http.Client, target string, out any) error {
	res, err := request(ctx, c, http.MethodPost, target)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	dec := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var failure struct{ Code string }
		_ = dec.Decode(&failure)
		if res.StatusCode == http.StatusUnauthorized || failure.Code == "InvalidUserToken" {
			return errLogin
		}
		return errUpstream
	}
	if dec.Decode(out) != nil {
		return errUpstream
	}
	return nil
}

type showQR func([]byte) error

// Login follows Pan's SSO redirects in a fresh jar. During unattended renewal
// reaching the interactive page means the owner must scan again.
func (s *session) login(ctx context.Context, c *http.Client, show showQR) error {
	res, err := request(ctx, c, http.MethodGet, signIn)
	if err != nil {
		return err
	}
	if res.Request.URL.Host == "jaccount.sjtu.edu.cn" {
		body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		id := subscription.FindSubmatch(body)
		if err != nil || len(id) == 0 {
			return errUpstream
		}
		if show == nil {
			return errLogin
		}
		if err := scan(ctx, c, string(id[1]), show); err != nil {
			return err
		}
		res, err = request(ctx, c, http.MethodGet, account+"/jaccount/expresslogin?uuid="+string(id[1]))
		if err != nil {
			return err
		}
	}
	res.Body.Close()
	callback := res.Request.URL
	code := callback.Query().Get("code")
	if callback.Host != "pan.sjtu.edu.cn" || code == "" {
		return errLogin
	}
	var login struct {
		UserToken string
		ExpiresIn int64
	}
	q := url.Values{"device_id": {"sjtu-pan-authd"}, "type": {"sso"}, "credential": {code}}
	now := time.Now()
	if err := post(ctx, c, verify+"?"+q.Encode(), &login); err != nil {
		return err
	}
	if login.UserToken == "" || login.ExpiresIn <= 0 {
		return errUpstream
	}
	u, _ := url.Parse(account + "/oauth2/authorize")
	s.AuthCookie, s.TrustCookie = "", ""
	for _, cookie := range c.Jar.Cookies(u) {
		switch cookie.Name {
		case "JAAuthCookie":
			s.AuthCookie = cookie.Value
		case "JATrustCookie":
			s.TrustCookie = cookie.Value
		}
	}
	s.UserToken = login.UserToken
	s.UserExpiry = now.Add(time.Duration(login.ExpiresIn) * time.Second)
	return nil
}

func (s session) exchange(ctx context.Context, c *http.Client) (space.Token, error) {
	var result struct {
		AccessToken string
		LibraryID   string
		SpaceID     string
		ExpiresIn   int64
	}
	now := time.Now()
	if err := post(ctx, c, personal+"?user_token="+url.QueryEscape(s.UserToken), &result); err != nil {
		return space.Token{}, err
	}
	t := space.Token{LibraryID: result.LibraryID, SpaceID: result.SpaceID, AccessToken: result.AccessToken, ExpiresAt: now.Add(time.Duration(result.ExpiresIn) * time.Second)}
	if !t.Valid() {
		return space.Token{}, errUpstream
	}
	return t, nil
}
