package relaynet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-wasmcontainers/relay/auth"
	"github.com/go-wasmcontainers/relay/driver"
	v1 "github.com/go-wasmcontainers/relay/gen/relayv1"
	"github.com/go-wasmcontainers/relay/relay"
)

type failing struct{ err error }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// TestTransportFailureIsReported: a request that got no answer is reported as
// the transport's own failure.
func TestTransportFailureIsReported(t *testing.T) {
	want := errors.New("no route to the relay")
	req, err := http.NewRequest(http.MethodPost, "http://relay.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("a failed request panicked: %v", p)
		}
	}()
	resp, err := noRedirect{failing{want}}.RoundTrip(req)
	if resp != nil || !errors.Is(err, want) {
		t.Errorf("got %v, %v", resp, err)
	}
}

// TestRefreshRefusesRedirects: a 307 or 308 to RefreshSession would re-send
// the session token to wherever Location points. The refresher runs in a
// synctest bubble, so its waits of minutes and hours cost no time; the servers
// are real and outside it.
func TestRefreshRefusesRedirects(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		var asked, leaked atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			leaked.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked.Add(1)
			http.Redirect(w, r, other.URL, status)
		}))
		synctest.Test(t, func(t *testing.T) {
			k, err := auth.NewKeys()
			if err != nil {
				t.Fatal(err)
			}
			rl, err := relay.New(relay.Config{Keys: k})
			if err != nil {
				t.Fatal(err)
			}
			class, err := rl.CreateClass(relay.ClassSpec{Name: "net101", Template: v1.Template_TEMPLATE_NEUTRON_DEFAULT})
			if err != nil {
				t.Fatal(err)
			}
			joined, err := rl.Join(class.JoinCode, "ann", nil)
			if err != nil {
				t.Fatal(err)
			}
			cl, err := rl.Authenticate(joined.Token)
			if err != nil {
				t.Fatal(err)
			}
			a, b := relay.Pipe()
			go rl.Serve(context.Background(), b, cl)
			s, err := driver.Dial(context.Background(), a)
			if err != nil {
				t.Fatal(err)
			}
			hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			ctx, stop := context.WithCancel(context.Background())
			j := &Joined{Driver: New(s), base: first.URL, hc: hc, token: joined.Token, stop: stop}
			done := make(chan struct{})
			go func() { defer close(done); j.refresh(ctx) }()
			// Two attempts: the first is then over, redirect and all.
			for asked.Load() < 2 {
				time.Sleep(time.Minute)
			}
			j.Close()
			<-done
			synctest.Wait()
			if got := j.Token(); got != joined.Token {
				t.Errorf("token changed to %q", got)
			}
		})
		if n := leaked.Load(); n != 0 {
			t.Errorf("%d: the redirect target received %d requests", status, n)
		}
		first.Close()
		other.Close()
	}
}
