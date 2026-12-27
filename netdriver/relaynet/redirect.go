package relaynet

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/go-wasmcontainers/relay/gen/relayv1/relayv1connect"
)

// errRedirect names no Location: it is the answerer's text, and may hold
// whatever it was sent.
var errRedirect = errors.New("the relay answered with a redirect; redirects are refused: give the relay's final address with --relay")

// joinService is the only maker of the relay's API client. A join code or a
// session token is in the body of its calls, which a 307 or 308 makes
// net/http send again to wherever Location points.
func joinService(base string, hc *http.Client) relayv1connect.JoinServiceClient {
	return relayv1connect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(refusing(hc), strings.TrimSuffix(base, "/"))))
}

// refusing is a copy of hc (which is not modified) that follows no redirect.
func refusing(hc *http.Client) *http.Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	c := *hc
	c.Transport = noRedirect{hc.Transport}
	return &c
}

// noRedirect turns a 3xx into an error before the client sees it, so that
// neither its redirect policy nor the caller's is ever consulted.
type noRedirect struct{ next http.RoundTripper }

func (t noRedirect) RoundTrip(r *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	// Where fetch does the request, the browser follows redirects itself
	// and no status is seen here: it has to be told not to.
	r = refuseInFetch(r, next)
	resp, err := next.RoundTrip(r)
	if err != nil {
		if fetchFailed(err) {
			err = fmt.Errorf("%w (a redirect is refused: if the relay sends one, give its final address with --relay)", err)
		}
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d: %w", resp.StatusCode, errRedirect)
	}
	return resp, nil
}
