package relaynet

import (
	"net/http"
	"strings"
	"syscall/js"
)

// underNode mirrors net/http's own test: under Node it does not use fetch.
var underNode = js.Global().Get("process").Type() == js.TypeObject &&
	strings.HasPrefix(js.Global().Get("process").Get("argv0").String(), "node")

// refuseInFetch sets net/http's fetch option "redirect: error". It is set
// only where net/http (roundtrip_js.go) will use fetch and so remove it:
// its own dialing path rejects it as a header name.
func refuseInFetch(r *http.Request, next http.RoundTripper) *http.Request {
	if t, ok := next.(*http.Transport); ok {
		// Dial and DialTLS are deprecated, and still looked at.
		if t.Dial != nil || t.DialContext != nil || t.DialTLS != nil || t.DialTLSContext != nil || underNode || js.Global().Get("fetch").IsUndefined() {
			return r
		}
	}
	r = r.Clone(r.Context()) // a RoundTripper leaves its request alone
	r.Header.Set("js.fetch:redirect", "error")
	return r
}

// fetchFailed reports fetch's one error for a refused redirect and for a
// network failure alike.
func fetchFailed(err error) bool { return strings.Contains(err.Error(), "fetch() failed") }
