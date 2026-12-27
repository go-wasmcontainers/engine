//go:build !js

package relaynet

import "net/http"

func refuseInFetch(r *http.Request, _ http.RoundTripper) *http.Request { return r }

func fetchFailed(error) bool { return false }
