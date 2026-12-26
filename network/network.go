// Package network names the networks containers join, as Docker's
// `network` commands do: "bridge" (the default) and the networks created
// by `wctr network create` are in-engine networks (netdriver.Local, with
// DNS by container name on every one of them, "bridge" included); "none"
// is no network; and drivers registered by the host — a class network
// through the relay — appear under their own names.
package network

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-wasmcontainers/engine/netdriver"
	"github.com/go-wasmcontainers/engine/state"
)

// Names the engine reserves.
const (
	Bridge = "bridge"
	None   = "none"
	Host   = "host"
)

var (
	// ErrNotFound is a network that does not exist.
	ErrNotFound = errors.New("network: not found")
	// ErrExists is a create of a name in use.
	ErrExists = errors.New("network: already exists")
	// ErrInUse is a remove of a network a container uses.
	ErrInUse = errors.New("network: in use")
	// ErrInvalid is a bad name or an operation a network refuses.
	ErrInvalid = errors.New("network: invalid")
)

var nameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// MaxNetworks bounds the networks `network create` may make.
const MaxNetworks = 64

// Network is what `network ls` and `inspect` show.
type Network struct {
	Name    string
	ID      string
	Driver  string // "bridge" (in-engine), "null", or a host driver's name
	Subnet  string // empty for none and host drivers
	Created time.Time
	Labels  map[string]string
	// Builtin networks cannot be removed.
	Builtin bool
	// Internal is Docker's `internal: true`: no route out of the engine,
	// enforced at attach and at every dial (see AddDriverWith); a container
	// whose networks are all internal publishes no port.
	Internal bool
	// Egress is the network's way out of the engine, read-only: set by List
	// and Get from what the driver reports at that moment, never stored. A
	// relay reports what its Welcome said at join (Counters.AsOf), not a live
	// feed. It describes; attach and dial decide.
	Egress netdriver.NetworkEgress
}

// Options configures a Manager.
type Options struct {
	// Store keeps created networks across restarts (nil: memory only).
	Store state.Store
	// Drivers are host-provided networks by name (e.g. "class" through the
	// relay). Their names are reserved.
	Drivers map[string]netdriver.NetworkDriver
	// DriverName describes a host driver in `network ls` (default
	// "remote").
	DriverName string
	// Internal names the Drivers that are internal networks (Docker's
	// `internal: true`). A driver there must declare that it has no egress
	// (netdriver.Confined), else New fails with ErrEgress; a name that is
	// not a driver fails with ErrInvalid.
	Internal map[string]bool
}

type entry struct {
	Network
	drv netdriver.NetworkDriver
}

// Manager holds the engine's networks.
type Manager struct {
	opt    Options
	mu     sync.Mutex
	by     map[string]*entry
	hosted []string        // added by AddDriver
	sealed map[string]bool // hosted names that were ever internal: they stay so
	// sealedKeys are the store keys of those records, whether or not their
	// value could be read: a name whose key is here is sealed.
	sealedKeys map[string]bool
	// trips: the egress notice of each network (see tripFor).
	trips map[*entry]*atomic.Bool
}

// sealedUnknown is the value of a sealed record whose name was lost to
// damage: its key (the hash of the name) still seals that name.
const sealedUnknown = "?"

func (m *Manager) isSealed(name string) bool {
	return m.sealed[name] || m.sealedKeys[sealedKey(name)]
}

type record struct {
	Name    string            `json:"name"`
	ID      string            `json:"id"`
	Subnet  string            `json:"subnet"`
	Created time.Time         `json:"created"`
	Labels  map[string]string `json:"labels,omitempty"`
	// Internal is stored only when set, so records written before it
	// existed read back as not internal.
	Internal bool `json:"internal,omitempty"`
}

// New returns a manager with "bridge" and "none", the host drivers, and
// the networks created before (from Store); a damaged record is skipped
// and reported.
func New(opt Options) (*Manager, []string, error) {
	m := &Manager{opt: opt, by: map[string]*entry{}, sealed: map[string]bool{}, sealedKeys: map[string]bool{}}
	var repaired []string
	for name := range opt.Internal {
		if opt.Drivers[name] == nil {
			return nil, nil, fmt.Errorf("%w: Internal names %q, which is not a driver", ErrInvalid, name)
		}
	}
	if opt.Store != nil {
		keys, err := opt.Store.Keys("sealed/")
		if err != nil {
			return nil, nil, err
		}
		for _, k := range keys {
			// The KEY is the record: it is the hash of the name, so a value
			// that cannot be read or does not match still means "some
			// network was internal". Fail closed: the name whose key this is
			// stays sealed, and the daemon still starts.
			m.sealedKeys[k] = true
			b, err := opt.Store.Get(k)
			if err == nil && string(b) == sealedUnknown {
				continue // repaired by an earlier start: the key alone holds the name
			}
			if err == nil {
				if n := string(b); nameRE.MatchString(n) && sealedKey(n) == k {
					m.sealed[n] = true
					continue
				}
				err = errors.New("value does not match its key")
			}
			msg := fmt.Sprintf("sealed record %s damaged (%v), its network stays internal", k, err)
			// Rewritten once, so the report does not repeat at every start;
			// a store that refuses it keeps reporting.
			if perr := opt.Store.Put(k, []byte(sealedUnknown)); perr == nil {
				msg += "; record rewritten"
			}
			repaired = append(repaired, msg)
		}
	}
	br, err := netdriver.NewLocal(netdriver.DefaultPrefix)
	if err != nil {
		return nil, nil, err
	}
	epoch := time.Unix(0, 0).UTC()
	m.by[Bridge] = &entry{Network{Name: Bridge, ID: idFor(Bridge), Driver: "bridge", Subnet: netdriver.DefaultPrefix.String(), Created: epoch, Builtin: true}, br}
	m.by[None] = &entry{Network: Network{Name: None, ID: idFor(None), Driver: "null", Created: epoch, Builtin: true}}
	dn := opt.DriverName
	if dn == "" {
		dn = "remote"
	}
	for name, d := range opt.Drivers {
		if !nameRE.MatchString(name) || m.by[name] != nil || name == Host {
			return nil, nil, fmt.Errorf("%w: driver name %q", ErrInvalid, name)
		}
		internal := opt.Internal[name] || m.isSealed(name)
		if internal {
			if err := admit(name, d); err != nil {
				return nil, nil, err
			}
			if err := refuseRemote(name, d); err != nil {
				return nil, nil, err
			}
			if err := m.seal(name); err != nil {
				return nil, nil, err
			}
		}
		m.by[name] = &entry{Network{Name: name, ID: idFor(name), Driver: dn, Created: epoch, Builtin: true, Internal: internal}, d}
	}
	if opt.Store != nil {
		keys, err := opt.Store.Keys("network/")
		if err != nil {
			return nil, nil, err
		}
		sort.Strings(keys)
		for _, k := range keys {
			b, err := opt.Store.Get(k)
			var r record
			if err == nil {
				err = json.Unmarshal(b, &r)
			}
			var pfx netip.Prefix
			if err == nil {
				pfx, err = netip.ParsePrefix(r.Subnet)
			}
			if err == nil && (!nameRE.MatchString(r.Name) || m.by[r.Name] != nil || "network/"+keyName(r.Name) != k) {
				err = errors.New("bad name")
			}
			var drv *netdriver.Local
			if err == nil {
				drv, err = netdriver.NewLocal(pfx)
			}
			if err != nil {
				repaired = append(repaired, fmt.Sprintf("network record %s dropped: %v", k, err))
				opt.Store.Delete(k)
				continue
			}
			m.by[r.Name] = &entry{Network{Name: r.Name, ID: r.ID, Driver: "bridge", Subnet: pfx.String(), Created: r.Created, Labels: r.Labels, Internal: r.Internal}, drv}
		}
	}
	return m, repaired, nil
}

// sealedKey is where the name of a network that was ever internal is kept.
func sealedKey(name string) string { return "sealed/" + keyName(name) }

// seal records that name is internal for good, in memory and in the Store
// (the engine's restart must not forget it). A Store that cannot record it
// refuses: an internal network whose flag would be lost is not one.
func (m *Manager) seal(name string) error {
	if m.isSealed(name) {
		return nil
	}
	if m.opt.Store != nil {
		if err := m.opt.Store.Put(sealedKey(name), []byte(name)); err != nil {
			return fmt.Errorf("network %s: recording that it is internal: %w", name, err)
		}
	}
	m.sealed[name] = true
	return nil
}

// keyName makes a state key's name part from a network name: keys are
// lower case and bounded (128 bytes), names are neither, so the name's
// SHA-256 (the record holds the name).
func keyName(name string) string {
	h := sha256.Sum256([]byte(name))
	return hex.EncodeToString(h[:])
}

func idFor(name string) string {
	b := make([]byte, 32)
	copy(b, name)
	return hex.EncodeToString(b)
}

func newID() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Default is the network a container joins when it names none.
func (m *Manager) Default() string { return Bridge }

// List returns the networks, by name.
func (m *Manager) List() []Network {
	m.mu.Lock()
	es := make([]entry, 0, len(m.by))
	for _, e := range m.by {
		es = append(es, *e)
	}
	m.mu.Unlock()
	// The drivers are asked outside the manager's lock.
	out := make([]Network, 0, len(es))
	for _, e := range es {
		out = append(out, e.view())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get finds a network by name, ID or unique ID prefix.
func (m *Manager) Get(ref string) (Network, error) {
	m.mu.Lock()
	e, err := m.find(ref)
	if err != nil {
		m.mu.Unlock()
		return Network{}, err
	}
	c := *e
	m.mu.Unlock()
	return c.view(), nil
}

func (m *Manager) find(ref string) (*entry, error) {
	if e := m.by[ref]; e != nil {
		return e, nil
	}
	var found *entry
	if len(ref) >= 3 {
		for _, e := range m.by {
			if len(e.ID) >= len(ref) && e.ID[:len(ref)] == ref {
				if found != nil {
					return nil, fmt.Errorf("%w: %q is ambiguous", ErrInvalid, ref)
				}
				found = e
			}
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	return found, nil
}

// Create makes an in-engine network on the next free /16 of 10.89.0.0
// onwards.
func (m *Manager) Create(name string, labels map[string]string) (Network, error) {
	return m.CreateWith(name, labels, false)
}

// CreateWith is Create with Docker's `internal` flag: an internal network
// has no route out of the engine.
func (m *Manager) CreateWith(name string, labels map[string]string, internal bool) (Network, error) {
	if !nameRE.MatchString(name) || name == Host {
		return Network{}, fmt.Errorf("%w: invalid network name %q", ErrInvalid, name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.by[name] != nil {
		return Network{}, fmt.Errorf("%w: network with name %s already exists", ErrExists, name)
	}
	created := 0
	used := map[string]bool{}
	for _, e := range m.by {
		if !e.Builtin {
			created++
		}
		used[e.Subnet] = true
	}
	if created >= MaxNetworks {
		return Network{}, fmt.Errorf("%w: at most %d networks", ErrInvalid, MaxNetworks)
	}
	var pfx netip.Prefix
	for i := 89; i < 89+MaxNetworks+1; i++ {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i), 0, 0}), 16)
		if !used[p.String()] {
			pfx = p
			break
		}
	}
	drv, err := netdriver.NewLocal(pfx)
	if err != nil {
		return Network{}, err
	}
	n := Network{Name: name, ID: newID(), Driver: "bridge", Subnet: pfx.String(), Created: time.Now().UTC(), Labels: labels, Internal: internal}
	if m.opt.Store != nil {
		b, _ := json.Marshal(record{Name: n.Name, ID: n.ID, Subnet: n.Subnet, Created: n.Created, Labels: labels, Internal: internal})
		if err := m.opt.Store.Put("network/"+keyName(name), b); err != nil {
			return Network{}, err
		}
	}
	m.by[name] = &entry{n, drv}
	return n, nil
}

// Remove deletes a created network that no container uses.
func (m *Manager) Remove(ref string, inUse func(name string) bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, err := m.find(ref)
	if err != nil {
		return err
	}
	if e.Builtin {
		return fmt.Errorf("%w: %s is a pre-defined network and cannot be removed", ErrInvalid, e.Name)
	}
	if inUse != nil && inUse(e.Name) {
		return fmt.Errorf("%w: network %s has active endpoints", ErrInUse, e.Name)
	}
	if m.opt.Store != nil {
		if err := m.opt.Store.Delete("network/" + keyName(e.Name)); err != nil {
			return err
		}
	}
	delete(m.by, e.Name)
	delete(m.trips, e)
	e.drv.Close()
	return nil
}

// tripFor is the network's egress verdict, shared by all its endpoints: set by
// the driver's notice, never cleared, so an endpoint attached after the notice
// is born tripped.
func (m *Manager) tripFor(e *entry) *atomic.Bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.by[e.Name] != e {
		// Removed since it was found (Remove / RemoveDriver raced Attach):
		// no entry is re-created, and the endpoint is born tripped.
		t := new(atomic.Bool)
		t.Store(true)
		return t
	}
	if m.trips == nil {
		m.trips = map[*entry]*atomic.Bool{}
	}
	t := m.trips[e]
	if t == nil {
		t = new(atomic.Bool)
		m.trips[e] = t
	}
	return t
}

// Attach puts a container on a network ("" = the default) under its DNS
// name and its aliases; it is container.Options.Network. A network whose
// driver has no aliases refuses a container that asks for some.
func (m *Manager) Attach(ctx context.Context, network, name string, aliases []string) (netdriver.Endpoint, error) {
	if network == "" {
		network = m.Default()
	}
	m.mu.Lock()
	e, err := m.find(network)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if e.drv == nil || e.Name == Bridge { // Docker's rule: not on the default network
		if len(aliases) > 0 {
			return nil, fmt.Errorf("%w: network-scoped aliases are only supported for user-defined networks", ErrInvalid)
		}
		if e.drv == nil {
			return nil, nil
		}
	}
	if e.Internal {
		// Asked before the driver is: a driver that has learnt egress is
		// not called at all.
		if err := admit(e.Name, e.drv); err != nil {
			return nil, err
		}
		if err := refuseRemote(e.Name, e.drv); err != nil {
			return nil, err
		}
	}
	var ep netdriver.Endpoint
	if ad, ok := e.drv.(netdriver.AliasDriver); ok {
		ep, err = ad.AttachAliases(ctx, name, aliases)
	} else if len(aliases) > 0 {
		return nil, fmt.Errorf("%w: network %s (%s) has no aliases", ErrInvalid, e.Name, e.Driver)
	} else {
		ep, err = e.drv.Attach(ctx, name)
	}
	if err != nil || ep == nil || !e.Internal {
		return ep, err
	}
	return seal(e.Name, e.drv, ep, m.tripFor(e))
}

// Prune removes every created network that no container uses and whose
// labels match keep (nil: all), and returns their names.
func (m *Manager) Prune(inUse func(name string) bool, keep func(labels map[string]string) bool) []string {
	m.mu.Lock()
	var names []string
	for name, e := range m.by {
		if !e.Builtin && (keep == nil || keep(e.Labels)) {
			names = append(names, name)
		}
	}
	m.mu.Unlock()
	sort.Strings(names)
	var gone []string
	for _, n := range names {
		if m.Remove(n, inUse) == nil {
			gone = append(gone, n)
		}
	}
	return gone
}

// refuseRemote refuses, on an internal network, a driver run by somebody else
// (netdriver.Remote on the DRIVER) whatever it declares: Attach would send it
// the container's name before the endpoint's own Remote check could refuse.
func refuseRemote(name string, d netdriver.NetworkDriver) error {
	if r, ok := d.(netdriver.Remote); ok && r.Remote() {
		return fmt.Errorf("%w: network %s is internal and its driver is remote: %w", ErrInvalid, name, ErrEgress)
	}
	return nil
}

// AddDriver adds a host-provided network at run time (a class joined from
// a page); driverName describes it in `network ls`. RemoveDriver hands it
// back; Remove refuses it.
func (m *Manager) AddDriver(name, driverName string, d netdriver.NetworkDriver) (Network, error) {
	return m.AddDriverWith(name, driverName, d, false)
}

// AddDriverWith is AddDriver with the network's `internal` flag. An
// internal network accepts only a driver that POSITIVELY declares it has no
// egress (netdriver.Confined: a *netdriver.Local, or an EgressDriver whose
// EgressEnabled is false); a driver that says nothing, or a wrapper that
// hides the method, is refused (ErrEgress). The declaration is asked again
// at every Attach and every Dial/Resolve/Listen of the endpoint, and an
// endpoint, or a driver, that reports Remote is refused, so egress learnt later (a relay's
// Welcome) closes the network instead of opening it
// (playground-egress-threat-model.md section 11). A name that was ever
// internal stays internal when re-added after RemoveDriver.
func (m *Manager) AddDriverWith(name, driverName string, d netdriver.NetworkDriver, internal bool) (Network, error) {
	if !nameRE.MatchString(name) || name == Host || d == nil {
		return Network{}, fmt.Errorf("%w: driver name %q", ErrInvalid, name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.by[name] != nil {
		return Network{}, fmt.Errorf("%w: network with name %s already exists", ErrExists, name)
	}
	internal = internal || m.isSealed(name)
	if internal {
		if err := admit(name, d); err != nil {
			return Network{}, err
		}
		if err := refuseRemote(name, d); err != nil {
			return Network{}, err
		}
		if err := m.seal(name); err != nil {
			return Network{}, err
		}
	}
	n := Network{Name: name, ID: idFor(name), Driver: driverName, Created: time.Now().UTC(), Builtin: true, Internal: internal}
	m.by[name] = &entry{n, d}
	m.hosted = append(m.hosted, name)
	return n, nil
}

// RemoveDriver takes a network added by AddDriver away and returns its
// driver (the caller closes it): containers on it keep their sockets until
// they exit, and a later start of one fails with "network not found".
func (m *Manager) RemoveDriver(name string) (netdriver.NetworkDriver, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, h := range m.hosted {
		if h == name {
			e := m.by[name]
			delete(m.by, name)
			delete(m.trips, e)
			m.hosted = append(m.hosted[:i], m.hosted[i+1:]...)
			return e.drv, nil
		}
	}
	return nil, fmt.Errorf("%w: %s was not added at run time", ErrNotFound, name)
}

// Close closes every network.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.by {
		if e.drv != nil {
			e.drv.Close()
		}
	}
}
