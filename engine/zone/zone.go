package zone

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/internal/parallel"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/recursor"
)

// Zone represents a DNS zone under test.
type Zone struct {
	// Name is the canonical zone name.
	Name     dnsname.Name
	recursor *recursor.Recursor

	parent    *Zone
	parentSet bool

	glueNames    []dnsname.Name
	glueNamesSet bool

	glue    []nameserver.Nameserver
	glueSet bool
	// glueCNAME holds the CNAME errors of the glue names left out of glue.
	glueCNAME []error

	nsNames    []dnsname.Name
	nsNamesSet bool

	ns    []nameserver.Nameserver
	nsSet bool
	// nsCNAME holds the CNAME errors of the apex NS names left out of ns.
	nsCNAME []error

	glueAddresses    []dns.RR
	glueAddressesSet bool
}

func (z *Zone) isUndelegated() bool {
	if z == nil || z.recursor == nil {
		return false
	}
	return z.recursor.Undelegated(z.Name.String())
}

// New creates a Zone from a domain name.
func New(name string) (Zone, error) {
	return NewWithRecursor(name, nil)
}

// NewWithRecursor creates a Zone with an explicit recursor.
func NewWithRecursor(name string, r *recursor.Recursor) (Zone, error) {
	if name == "" {
		return Zone{}, fmt.Errorf("zone name must not be empty")
	}
	if r == nil {
		var err error
		r, err = recursor.New()
		if err != nil {
			return Zone{}, err
		}
	}
	return Zone{Name: dnsname.New(name), recursor: r}, nil
}

// Recursor returns the recursor associated with the zone.
func (z *Zone) Recursor() *recursor.Recursor {
	if z == nil {
		return nil
	}
	return z.recursor
}

// Parent returns the parent zone for this zone.
func (z *Zone) Parent(ctx context.Context) (*Zone, error) {
	if z.parentSet {
		return z.parent, nil
	}
	if z.Name.String() == "." {
		z.parent = z
		z.parentSet = true
		return z.parent, nil
	}
	if z.recursor == nil {
		return nil, fmt.Errorf("missing recursor")
	}

	pname, _, err := z.recursor.Parent(ctx, z.Name.String())
	if err != nil {
		return nil, err
	}
	if pname == "" {
		z.parentSet = true
		return nil, nil
	}
	parentZone, err := NewWithRecursor(pname, z.recursor)
	if err != nil {
		return nil, err
	}
	z.parent = &parentZone
	z.parentSet = true
	return z.parent, nil
}

// GlueNames returns glue NS names from the parent zone.
func (z *Zone) GlueNames(ctx context.Context) ([]dnsname.Name, error) {
	if z.glueNamesSet {
		return append([]dnsname.Name{}, z.glueNames...), nil
	}
	if z.isUndelegated() {
		fakeNames := z.recursor.GetFakeNames(z.Name.String())
		sort.Strings(fakeNames)
		names := make([]dnsname.Name, 0, len(fakeNames))
		for _, name := range fakeNames {
			names = append(names, dnsname.New(name))
		}
		z.glueNames = names
		z.glueNamesSet = true
		return append([]dnsname.Name{}, z.glueNames...), nil
	}

	parent, err := z.Parent(ctx)
	if err != nil || parent == nil {
		z.glueNamesSet = true
		return nil, err
	}

	resp, err := parent.QueryPersistent(ctx, z.Name.String(), "NS", nil)
	if err != nil {
		return nil, err
	}
	if resp.Msg == nil {
		z.glueNamesSet = true
		return nil, nil
	}

	records := resp.GetRecordsForName("NS", z.Name)
	seen := map[string]dnsname.Name{}
	for _, rr := range records {
		nsRR, ok := rr.(*dns.NS)
		if !ok {
			continue
		}
		nsName := dnsname.New(strings.ToLower(nsRR.Ns))
		seen[nsName.String()] = nsName
	}

	keys := nameserver.CapNames(ctx, z.Name.String(), slices.Sorted(maps.Keys(seen)))
	var names []dnsname.Name
	for _, key := range keys {
		names = append(names, seen[key])
	}

	z.glueNames = names
	z.glueNamesSet = true
	return append([]dnsname.Name{}, z.glueNames...), nil
}

// Glue returns glue nameserver objects for the zone.
func (z *Zone) Glue(ctx context.Context) ([]nameserver.Nameserver, error) {
	if z.glueSet {
		return append([]nameserver.Nameserver{}, z.glue...), nil
	}
	if z.recursor == nil {
		return nil, fmt.Errorf("missing recursor")
	}

	glueNames, err := z.GlueNames(ctx)
	if err != nil {
		return nil, err
	}

	var servers []nameserver.Nameserver
	var cnameErrs []error
	if z.recursor.HasFakeAddresses(z.Name.String()) {
		for _, nsName := range glueNames {
			for _, addr := range z.recursor.GetFakeAddresses(z.Name.String(), nsName.String()) {
				ns, err := nameserver.NewWithContext(ctx, nsName.String(), addr.String(), z.recursor.Client())
				if err != nil {
					return nil, err
				}
				servers = append(servers, ns)
			}
		}
	} else {
		for _, nsName := range glueNames {
			addrs, err := z.recursor.GetAddressesFor(ctx, nsName.String())
			if isCNAMEError(err) {
				cnameErrs = append(cnameErrs, err)
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, addr := range addrs {
				ns, err := nameserver.NewWithContext(ctx, nsName.String(), addr.String(), z.recursor.Client())
				if err != nil {
					return nil, err
				}
				servers = append(servers, ns)
			}
		}
	}

	z.glue = servers
	z.glueCNAME = cnameErrs
	z.glueSet = true
	return append([]nameserver.Nameserver{}, z.glue...), nil
}

// NSNames returns nameserver names for the zone.
func (z *Zone) NSNames(ctx context.Context) ([]dnsname.Name, error) {
	if z.nsNamesSet {
		return append([]dnsname.Name{}, z.nsNames...), nil
	}
	if z.recursor == nil {
		return nil, fmt.Errorf("missing recursor")
	}
	if z.isUndelegated() {
		names, err := z.GlueNames(ctx)
		if err != nil {
			return nil, err
		}
		z.nsNames = names
		z.nsNamesSet = true
		return append([]dnsname.Name{}, z.nsNames...), nil
	}

	if z.Name.String() == "." {
		servers, err := z.NS(ctx)
		if err != nil {
			return nil, err
		}
		seen := map[string]dnsname.Name{}
		for _, ns := range servers {
			name := dnsname.New(strings.ToLower(ns.Name.String()))
			seen[name.String()] = name
		}
		keys := slices.Sorted(maps.Keys(seen))
		var names []dnsname.Name
		for _, key := range keys {
			names = append(names, seen[key])
		}
		z.nsNames = names
		z.nsNamesSet = true
		return append([]dnsname.Name{}, z.nsNames...), nil
	}

	glue, err := z.Glue(ctx)
	if err != nil {
		return nil, err
	}
	var resp packet.Packet
	for _, ns := range glue {
		r, err := ns.QueryWithOptions(ctx, z.Name.String(), "NS", nil)
		if err != nil {
			continue
		}
		if r.Msg != nil && r.Type() == "answer" && r.Rcode() == "NOERROR" {
			resp = r
			break
		}
	}
	if resp.Msg == nil {
		z.nsNamesSet = true
		return nil, nil
	}

	records := resp.GetRecordsForName("NS", z.Name)
	seen := map[string]dnsname.Name{}
	for _, rr := range records {
		nsRR, ok := rr.(*dns.NS)
		if !ok {
			continue
		}
		nsName := dnsname.New(strings.ToLower(nsRR.Ns))
		seen[nsName.String()] = nsName
	}
	keys := nameserver.CapNames(ctx, z.Name.String(), slices.Sorted(maps.Keys(seen)))
	var names []dnsname.Name
	for _, key := range keys {
		names = append(names, seen[key])
	}

	z.nsNames = names
	z.nsNamesSet = true
	return append([]dnsname.Name{}, z.nsNames...), nil
}

// ApexNSNames returns the union of NS names reported at the zone apex by
// every authoritative server, deduplicated case-insensitively and sorted.
// Differs from NSNames, which stops at the first successful response.
func (z *Zone) ApexNSNames(ctx context.Context) ([]dnsname.Name, error) {
	if z == nil {
		return nil, fmt.Errorf("zone is nil")
	}

	responses, err := z.QueryAll(ctx, z.Name.String(), "NS", nil)
	if err != nil {
		return nil, err
	}

	seen := map[string]dnsname.Name{}
	for _, resp := range responses {
		if resp.Msg == nil {
			continue
		}
		for _, rr := range resp.GetRecordsForName("NS", z.Name) {
			nsRR, ok := rr.(*dns.NS)
			if !ok {
				continue
			}
			name := dnsname.New(strings.ToLower(nsRR.Ns))
			seen[name.String()] = name
		}
	}

	keys := nameserver.CapNames(ctx, z.Name.String(), slices.Sorted(maps.Keys(seen)))
	out := make([]dnsname.Name, 0, len(keys))
	for _, key := range keys {
		out = append(out, seen[key])
	}
	return out, nil
}

// NS returns nameserver objects for the zone.
func (z *Zone) NS(ctx context.Context) ([]nameserver.Nameserver, error) {
	if z.nsSet {
		return append([]nameserver.Nameserver{}, z.ns...), nil
	}
	if z.recursor == nil {
		return nil, fmt.Errorf("missing recursor")
	}
	if z.isUndelegated() {
		glue, err := z.Glue(ctx)
		if err != nil {
			return nil, err
		}
		z.ns = glue
		z.nsSet = true
		return append([]nameserver.Nameserver{}, z.ns...), nil
	}

	if z.Name.String() == "." {
		root, err := z.recursor.RootServers(ctx)
		if err != nil {
			return nil, err
		}
		z.ns = root
		z.nsSet = true
		return append([]nameserver.Nameserver{}, z.ns...), nil
	}

	names, err := z.NSNames(ctx)
	if err != nil {
		return nil, err
	}
	var servers []nameserver.Nameserver
	var cnameErrs []error
	for _, nsName := range names {
		addrs, err := z.recursor.GetAddressesFor(ctx, nsName.String())
		if isCNAMEError(err) {
			cnameErrs = append(cnameErrs, err)
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			ns, err := nameserver.NewWithContext(ctx, nsName.String(), addr.String(), z.recursor.Client())
			if err != nil {
				return nil, err
			}
			servers = append(servers, ns)
		}
	}
	z.ns = servers
	z.nsCNAME = cnameErrs
	z.nsSet = true
	return append([]nameserver.Nameserver{}, z.ns...), nil
}

// GlueCNAMEErrors returns the CNAME errors of the glue names that Glue left out.
func (z *Zone) GlueCNAMEErrors() []error {
	return append([]error{}, z.glueCNAME...)
}

// NSCNAMEErrors returns the CNAME errors of the apex NS names that NS left out.
func (z *Zone) NSCNAMEErrors() []error {
	return append([]error{}, z.nsCNAME...)
}

func isCNAMEError(err error) bool {
	return err != nil && recursor.IgnoreCNAMEError(err) == nil
}

// CachedParent returns the memoized parent zone; the bool is false when parent
// resolution has not run. Never triggers a lookup.
func (z *Zone) CachedParent() (*Zone, bool) {
	if z == nil {
		return nil, false
	}
	return z.parent, z.parentSet
}

// CachedNS returns the memoized nameserver set; the bool is false when NS
// resolution has not run. Never triggers a lookup.
func (z *Zone) CachedNS() ([]nameserver.Nameserver, bool) {
	if z == nil || !z.nsSet {
		return nil, false
	}
	return append([]nameserver.Nameserver{}, z.ns...), true
}

// GlueAddresses returns glue A/AAAA records from the parent.
func (z *Zone) GlueAddresses(ctx context.Context) ([]dns.RR, error) {
	if z.glueAddressesSet {
		return append([]dns.RR{}, z.glueAddresses...), nil
	}
	parent, err := z.Parent(ctx)
	if err != nil || parent == nil {
		z.glueAddressesSet = true
		return nil, err
	}

	resp, err := parent.QueryOne(ctx, z.Name.String(), "NS", nil)
	if err != nil {
		return nil, err
	}
	if resp.Msg == nil {
		return nil, fmt.Errorf("failed to get glue addresses")
	}

	addresses := append([]dns.RR{}, resp.GetRecords("A")...)
	addresses = append(addresses, resp.GetRecords("AAAA")...)
	z.glueAddresses = addresses
	z.glueAddressesSet = true
	return append([]dns.RR{}, z.glueAddresses...), nil
}

// QueryOne returns the first response from the zone's nameservers.
func (z *Zone) QueryOne(ctx context.Context, name string, qtype string, opts *nameserver.QueryOptions) (packet.Packet, error) {
	servers, err := z.NS(ctx)
	if err != nil {
		return packet.Packet{}, err
	}
	prof := profile.FromContext(ctx)
	for _, ns := range servers {
		if ipDisabled(prof, ns.Address) {
			continue
		}
		resp, err := ns.QueryWithOptions(ctx, name, qtype, opts)
		if err != nil {
			continue
		}
		if resp.Msg != nil {
			return resp, nil
		}
	}
	return packet.Packet{}, nil
}

// QueryAll returns responses from all nameservers in the zone.
func (z *Zone) QueryAll(ctx context.Context, name string, qtype string, opts *nameserver.QueryOptions) ([]packet.Packet, error) {
	servers, err := z.NS(ctx)
	if err != nil {
		return nil, err
	}

	prof := profile.FromContext(ctx)
	parallelism := prof.Resolver.Defaults.Parallel
	if parallelism <= 1 {
		var res []packet.Packet
		for _, ns := range servers {
			if ipDisabled(prof, ns.Address) {
				continue
			}
			resp, _ := ns.QueryWithOptions(ctx, name, qtype, opts)
			res = append(res, resp)
		}
		return res, nil
	}

	targets := make([]nameserver.Nameserver, 0, len(servers))
	for _, ns := range servers {
		if ipDisabled(prof, ns.Address) {
			continue
		}
		targets = append(targets, ns)
	}
	if len(targets) == 0 {
		return nil, nil
	}

	tasks := make([]parallel.Task[packet.Packet], len(targets))
	for i, ns := range targets {
		tasks[i] = func(ctx context.Context) (packet.Packet, error) {
			resp, _ := ns.QueryWithOptions(ctx, name, qtype, opts)
			return resp, nil
		}
	}

	results := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: parallelism, CancelOnError: false})
	res := make([]packet.Packet, 0, len(results))
	for _, result := range results {
		res = append(res, result.Value)
	}
	return res, nil
}

// QueryAuth returns the first response with AA set.
func (z *Zone) QueryAuth(ctx context.Context, name string, qtype string, opts *nameserver.QueryOptions) (packet.Packet, error) {
	servers, err := z.NS(ctx)
	if err != nil {
		return packet.Packet{}, err
	}
	prof := profile.FromContext(ctx)
	for _, ns := range servers {
		if ipDisabled(prof, ns.Address) {
			continue
		}
		resp, err := ns.QueryWithOptions(ctx, name, qtype, opts)
		if err != nil {
			continue
		}
		if resp.Msg != nil && resp.AA() {
			return resp, nil
		}
	}
	return packet.Packet{}, nil
}

// QueryAuthOrFirst returns the first response with AA set, else the first response.
func (z *Zone) QueryAuthOrFirst(ctx context.Context, name string, qtype string, opts *nameserver.QueryOptions) (packet.Packet, error) {
	servers, err := z.NS(ctx)
	if err != nil {
		return packet.Packet{}, err
	}
	prof := profile.FromContext(ctx)
	var first packet.Packet
	for _, ns := range servers {
		if ipDisabled(prof, ns.Address) {
			continue
		}
		resp, err := ns.QueryWithOptions(ctx, name, qtype, opts)
		if err != nil || resp.Msg == nil {
			continue
		}
		if resp.AA() {
			return resp, nil
		}
		if first.Msg == nil {
			first = resp
		}
	}
	return first, nil
}

// QueryPersistent returns the first response containing the requested RR type.
func (z *Zone) QueryPersistent(ctx context.Context, name string, qtype string, opts *nameserver.QueryOptions) (packet.Packet, error) {
	servers, err := z.NS(ctx)
	if err != nil {
		return packet.Packet{}, err
	}
	target := dnsname.New(name)
	prof := profile.FromContext(ctx)
	for _, ns := range servers {
		if ipDisabled(prof, ns.Address) {
			continue
		}
		resp, err := ns.QueryWithOptions(ctx, name, qtype, opts)
		if err != nil {
			continue
		}
		if resp.Msg != nil && len(resp.GetRecordsForName(qtype, target)) > 0 {
			return resp, nil
		}
	}
	return packet.Packet{}, nil
}

func ipDisabled(prof *profile.Profile, addr netip.Addr) bool {
	if prof == nil {
		return false
	}
	if addr.Is4() && !prof.Net.IPv4 {
		return true
	}
	if addr.Is6() && !prof.Net.IPv6 {
		return true
	}
	return false
}
