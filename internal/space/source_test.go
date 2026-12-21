package space

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemote(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.RequestURI() != "/v1/space-token" || r.Method != "GET" || (r.Header.Get("Cache-Control") == "no-cache") != (n == 2 || n == 3) {
			t.Error("incorrect authd request")
		}
		deadline := time.Now().Add(time.Hour)
		if n == 3 {
			deadline = time.Now().Add(5 * time.Second)
		}
		json.NewEncoder(w).Encode(Token{"library", "personal", fmt.Sprint(n), deadline})
	}))
	defer server.Close()
	source := Remote(server.URL, nil)
	for i, rejected := range []string{"", "1", "2", ""} {
		var wg sync.WaitGroup
		count := 32
		if i == 2 {
			count = 1
		}
		for range count {
			wg.Go(func() {
				token, err := source(t.Context(), rejected)
				if err != nil || token.AccessToken != fmt.Sprint(i+1) {
					t.Errorf("unexpected token for batch %d, err %v", i, err)
				}
			})
		}
		wg.Wait()
	}
	if calls.Load() != 4 {
		t.Fatal("cache missed")
	}
}

func TestRemoteFailure(t *testing.T) {
	for _, code := range []int{200, 302, 401, 403, 502} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/private")
			http.Error(w, "private", code)
		}))
		source := Remote(server.URL, nil)
		_, err := source(t.Context(), "")
		server.Close()
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Error("unredacted error", code)
		}
	}
}
