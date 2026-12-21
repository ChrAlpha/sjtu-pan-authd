package main

import (
	"errors"
	"net"
	"net/http"
	"net/url"
)

func local(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return host == "127.0.0.1" || host == "localhost"
}

func authURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		!(u.Scheme == "https" || u.Scheme == "http" && local(u.Host)) {
		return "", errors.New("authd URL must be an HTTPS origin or a loopback HTTP origin")
	}
	return u.Scheme + "://" + u.Host, nil
}

// Both servers bind to loopback. In Serve mode the proxy supplies identity
// and strips client-supplied Tailscale headers. Local processes are trusted.
func protect(owner string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed := local(r.Host) && r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("Tailscale-User-Login") == ""
		scheme := "http"
		if owner != "" {
			allowed = r.Header.Get("Tailscale-User-Login") == owner
			scheme = "https"
		}
		origin := r.Header.Get("Origin")
		site := r.Header.Get("Sec-Fetch-Site")
		if !allowed || origin != "" && origin != scheme+"://"+r.Host || site != "" && site != "none" && site != "same-origin" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// Downloaded HTML files must not be able to script a local service.
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
		next.ServeHTTP(w, r)
	})
}
