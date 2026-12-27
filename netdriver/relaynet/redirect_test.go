package relaynet_test

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-wasmcontainers/relay/auth"
	v1 "github.com/go-wasmcontainers/relay/gen/relayv1"
	"github.com/go-wasmcontainers/relay/relay"
	"github.com/go-wasmcontainers/relay/server"

	"github.com/go-wasmcontainers/engine/netdriver/relaynet"
)

// TestJoinRefusesRedirects: a 307 or 308 re-sends the POST body, which holds
// the join code, to wherever Location points. Nothing may arrive there, and
// the error names neither the code nor the place.
func TestJoinRefusesRedirects(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		var hits atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/elsewhere-marker", status)
		}))
		allow := func(*http.Request, []*http.Request) error { return nil }
		hc := &http.Client{CheckRedirect: allow}

		_, err := relaynet.Join(context.Background(), first.URL, "SECRET-JOIN-CODE", "ann", hc)
		if err == nil {
			t.Fatalf("%d: join succeeded", status)
		}
		for _, want := range []string{"redirect", "refused", "final address", "--relay"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%d: error lacks %q: %v", status, want, err)
			}
		}
		for _, leak := range []string{"SECRET-JOIN-CODE", "elsewhere-marker", other.URL} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%d: error contains %q: %v", status, leak, err)
			}
		}
		if n := hits.Load(); n != 0 {
			t.Errorf("%d: the redirect target received %d requests", status, n)
		}
		if hc.Transport != nil || hc.CheckRedirect == nil || hc.CheckRedirect(nil, nil) != nil {
			t.Errorf("%d: the caller's client was modified", status)
		}
		first.Close()
		other.Close()
	}
}

// TestJoinKeepsTimeoutAndJar: the client the API is called with is still the
// caller's, as far as its deadline and cookies go.
func TestJoinKeepsTimeoutAndJar(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sent"); err != nil || c.Value != "yes" {
			http.Error(w, "no cookie", http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "got", Value: "back", Path: "/"})
		w.Header().Set("Content-Type", "application/proto")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(u, []*http.Cookie{{Name: "sent", Value: "yes", Path: "/"}})
	hc := &http.Client{Jar: jar, Timeout: 500 * time.Millisecond}
	start := time.Now()
	_, err = relaynet.Join(context.Background(), srv.URL, "code", "ann", hc)
	if err == nil || time.Since(start) > 10*time.Second {
		t.Fatalf("want the client's timeout after 500ms, got %v after %v", err, time.Since(start))
	}
	found := false
	for _, c := range jar.Cookies(u) {
		found = found || c.Name == "got"
	}
	if !found {
		t.Errorf("the caller's jar did not get the cookie: %v", err)
	}
}

// TestJoinStillWorks joins a served relay and connects its data channel.
func TestJoinStillWorks(t *testing.T) {
	if runtime.GOOS == "js" {
		t.Skip("the data channel is the JavaScript WebSocket, which cannot reach Go's in-memory network")
	}
	k, err := auth.NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	r, err := relay.New(relay.Config{Keys: k})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := auth.RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(server.Config{Relay: r, AdminToken: tok})
	if err != nil {
		t.Fatal(err)
	}
	pub := httptest.NewTLSServer(s.Public())
	defer pub.Close()
	class, err := r.CreateClass(relay.ClassSpec{Name: "net101", Template: v1.Template_TEMPLATE_NEUTRON_DEFAULT})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	j, err := relaynet.Join(ctx, pub.URL, class.JoinCode, "ann", pub.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if j.Token() == "" {
		t.Error("no token")
	}
}
