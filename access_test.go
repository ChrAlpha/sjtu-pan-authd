package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAccess(t *testing.T) {
	for _, tc := range []struct {
		owner, host, login, origin, site string
		want                             int
	}{
		{"", "127.0.0.1:8766", "", "", "", 200},
		{"", "localhost:8765", "", "http://localhost:8765", "same-origin", 200},
		{"", "other.example", "", "", "", 403},
		{"", "localhost", "", "https://other.example", "", 403},
		{"", "localhost", "", "", "cross-site", 403},
		{"", "localhost", "owner", "", "", 403},
		{"owner", "localhost", "", "", "", 403},
		{"owner", "router.tail.ts.net", "other", "", "", 403},
		{"owner", "router.tail.ts.net", "owner", "https://router.tail.ts.net", "same-origin", 200},
		{"owner", "router.tail.ts.net", "owner", "https://other.example", "", 403},
	} {
		r := httptest.NewRequest("POST", "/_auth", nil)
		r.Host = tc.host
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Sec-Fetch-Site", tc.site)
		r.Header.Set("Tailscale-User-Login", tc.login)
		w := httptest.NewRecorder()
		protect(tc.owner, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })).ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%+v got %d", tc, w.Code)
		}
	}
}

func TestAuthURL(t *testing.T) {
	for _, input := range []string{"https://router.tail.ts.net:8443/", "http://127.0.0.1:8765", "http://localhost"} {
		if _, err := authURL(input); err != nil {
			t.Error(err)
		}
	}
	for _, input := range []string{"", "http://router/", "http://127.0.0.1.example/", "https://user@host/", "https://host/?q=x", "https://host/path"} {
		if _, err := authURL(input); err == nil {
			t.Error("invalid authd URL accepted")
		}
	}
}
