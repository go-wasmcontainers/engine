package relaynet

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"syscall/js"
	"testing"
)

type seen struct{ header string }

func (s *seen) RoundTrip(r *http.Request) (*http.Response, error) {
	s.header = r.Header.Get("js.fetch:redirect")
	return nil, errors.New("net/http: fetch() failed: TypeError")
}

// TestFetchIsToldNotToRedirect: in a browser CheckRedirect is never called.
func TestFetchIsToldNotToRedirect(t *testing.T) {
	var s seen
	req, err := http.NewRequest(http.MethodPost, "http://relay.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = refusing(&http.Client{Transport: &s}).Do(req)
	if s.header != "error" || req.Header.Get("js.fetch:redirect") != "" {
		t.Errorf("sent %q, caller's request has %q", s.header, req.Header.Get("js.fetch:redirect"))
	}
	if err == nil || !strings.Contains(err.Error(), "--relay") {
		t.Errorf("a refused fetch does not say what to do: %v", err)
	}

	was := underNode
	defer func() { underNode = was }()
	for _, node := range []bool{true, false} {
		underNode = node
		want := "error"
		if node || js.Global().Get("fetch").IsUndefined() {
			want = "" // Go's own path, which rejects the option's name
		}
		if got := refuseInFetch(req, &http.Transport{}).Header.Get("js.fetch:redirect"); got != want {
			t.Errorf("node %v: %q, want %q", node, got, want)
		}
		dialing := &http.Transport{DialContext: (&net.Dialer{}).DialContext}
		if got := refuseInFetch(req, dialing).Header.Get("js.fetch:redirect"); got != "" {
			t.Errorf("a dialing transport: %q", got)
		}
	}
}
