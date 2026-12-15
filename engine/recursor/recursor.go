package recursor

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/hints"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/transport"
	"codeberg.org/pawal/gonemaster/share"
)

var namedRoot = share.NamedRoot

// recurseCacheEntry holds a cached recursion result. resp is nil for
// negative entries; expires is zero for non-expiring (positive) entries.
// err caches typed errors (notably *CNAMEError) so cache hits return the
// same error contract as the cold lookup.
type recurseCacheEntry struct {
	resp    *packet.Packet
	err     error
	expires time.Time
}

// Recursor holds root hints and fake delegations.
type Recursor struct {
	fakeAddresses    map[string]map[string][]netip.Addr
	client           *transport.Client
	recurseCache     map[string]map[string]map[string]*recurseCacheEntry
	recurseCount     int
	inflight         map[string]*inflightLookup
	negativeCacheTTL time.Duration
	undelegatedRoot  bool
	referrals        map[string]referralEntry
	referralClaims   map[string]*referralClaim
	outcomes         map[string]AddressOutcome
	cacheMu          sync.Mutex
}

// SetNegativeCacheTTL controls the lifetime of cached "no answer" entries.
// Zero (default) disables negative caching.
func (r *Recursor) SetNegativeCacheTTL(ttl time.Duration) {
	if r == nil {
		return
	}
	r.cacheMu.Lock()
	r.negativeCacheTTL = ttl
	r.cacheMu.Unlock()
}

// New creates a Recursor and initializes it with root hints.
func New() (*Recursor, error) {
	r := &Recursor{
		fakeAddresses: map[string]map[string][]netip.Addr{},
		client:        &transport.Client{},
		recurseCache:  map[string]map[string]map[string]*recurseCacheEntry{},
		inflight:      map[string]*inflightLookup{},
	}

	rootHints, err := hints.ParseHints(namedRoot)
	if err != nil {
		return nil, err
	}

	if err := r.AddFakeAddresses(".", rootHints); err != nil {
		return nil, err
	}

	return r, nil
}

// AddFakeAddresses stores fake addresses for a domain.
func (r *Recursor) AddFakeAddresses(domain string, data map[string][]string) error {
	if r.fakeAddresses == nil {
		r.fakeAddresses = map[string]map[string][]netip.Addr{}
	}

	domain = strings.ToLower(domain)
	if domain == "." {
		r.clearReferrals()
	}
	if r.fakeAddresses[domain] == nil {
		r.fakeAddresses[domain] = map[string][]netip.Addr{}
	}

	for name, ips := range data {
		name = dnsname.New(name).StringLower()
		if _, ok := r.fakeAddresses[domain][name]; !ok {
			r.fakeAddresses[domain][name] = []netip.Addr{}
		}
		addrs := r.fakeAddresses[domain][name]
		for _, ip := range ips {
			addr, err := netip.ParseAddr(ip)
			if err != nil {
				return fmt.Errorf("invalid IP %q for %s: %w", ip, name, err)
			}
			addrs = append(addrs, addr)
		}
		// Sorted in byte order of the presentation form, as nameserver.CapAddresses sorts.
		slices.SortFunc(addrs, func(a, b netip.Addr) int { return strings.Compare(a.String(), b.String()) })
		r.fakeAddresses[domain][name] = slices.Compact(addrs)
	}

	return nil
}

// HasFakeAddresses reports whether a domain has fake address data.
func (r *Recursor) HasFakeAddresses(domain string) bool {
	domain = strings.ToLower(domain)
	_, ok := r.fakeAddresses[domain]
	return ok
}

// GetFakeAddresses returns fake addresses for a domain and nameserver name.
func (r *Recursor) GetFakeAddresses(domain string, nsname string) []netip.Addr {
	domain = strings.ToLower(domain)
	nsname = dnsname.New(nsname).StringLower()
	if r.fakeAddresses[domain] == nil {
		return nil
	}

	addrs := r.fakeAddresses[domain][nsname]
	out := make([]netip.Addr, len(addrs))
	copy(out, addrs)
	return out
}

// GetFakeNames returns fake nameserver names for a domain.
func (r *Recursor) GetFakeNames(domain string) []string {
	domain = strings.ToLower(domain)
	entries := r.fakeAddresses[domain]
	if entries == nil {
		return nil
	}

	out := make([]string, 0, len(entries))
	for name := range entries {
		out = append(out, name)
	}
	return out
}

// RemoveFakeAddresses deletes fake address data for a domain.
func (r *Recursor) RemoveFakeAddresses(domain string) {
	domain = strings.ToLower(domain)
	if domain == "." {
		r.clearReferrals()
	}
	delete(r.fakeAddresses, domain)
}

// SetUndelegatedRoot replaces the root hints with undelegated delegation data.
func (r *Recursor) SetUndelegatedRoot(data map[string][]string) error {
	r.RemoveFakeAddresses(".")
	r.undelegatedRoot = true
	return r.AddFakeAddresses(".", data)
}

// Undelegated reports whether a domain carries undelegated delegation data.
// The root always has fake addresses, so it counts only once overridden.
func (r *Recursor) Undelegated(domain string) bool {
	if r == nil {
		return false
	}
	if strings.ToLower(domain) == "." {
		return r.undelegatedRoot
	}
	return r.HasFakeAddresses(domain)
}

// RootServers returns nameservers initialized from root hints.
func (r *Recursor) RootServers(ctx context.Context) ([]nameserver.Nameserver, error) {
	var servers []nameserver.Nameserver
	names := r.GetFakeNames(".")
	sort.Strings(names)
	for _, name := range names {
		addrs := r.GetFakeAddresses(".", name)
		for _, addr := range addrs {
			ns, err := nameserver.NewWithContext(ctx, name, addr.String(), r.client)
			if err != nil {
				return nil, err
			}
			servers = append(servers, ns)
		}
	}
	return servers, nil
}

// Client returns the transport client used by the recursor.
func (r *Recursor) Client() *transport.Client {
	if r == nil || r.client == nil {
		return &transport.Client{}
	}
	return r.client
}
