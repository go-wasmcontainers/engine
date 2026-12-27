package netdriver

import (
	"context"
	"net/netip"
	"strings"
)

// A container's loopback is its own, whatever networks it is on: Multi
// answers it itself, so no network driver (a relay least of all) is ever
// handed a loopback address. With no network at all there is none: every
// call answers ENETDOWN.
//
// A container with a network inside the engine uses that network, whose
// endpoint maps loopback to its own address. One with none (only relay
// networks) uses its private network on loopPrefix, where every listener
// and datagram socket of the Multi is open too. A link-local range: the
// source of an accepted connection is never a loopback address, which a
// server may trust more than a published port's clients.
var loopPrefix = netip.MustParsePrefix("169.254.127.0/30")

// newLoopback is a Multi's private network and its only endpoint on it.
// Neither call can fail: the prefix and the name are fixed.
func newLoopback() Endpoint {
	n, _ := NewLocal(loopPrefix)
	ep, _ := n.Attach(context.Background(), "loopback")
	return ep
}

// self is the endpoint that answers a for this container itself (loopback,
// unspecified, or the private network's own range), nil when a is
// somewhere else.
func (m *Multi) self(eps []NamedEndpoint, a netip.Addr) Endpoint {
	a = a.Unmap()
	if loopPrefix.Contains(a) && route(eps, a) != nil {
		return nil // an attached network that holds the range keeps it
	}
	if loopPrefix.Contains(a) {
		return m.lo
	}
	if !a.IsLoopback() && !a.IsUnspecified() {
		return nil
	}
	for _, e := range eps {
		if !IsRemote(e.Endpoint) {
			return e.Endpoint
		}
	}
	return m.lo
}

// localhost reports the name a container resolves without asking anybody.
func localhost(name string) bool {
	return strings.EqualFold(strings.TrimSuffix(name, "."), "localhost")
}
