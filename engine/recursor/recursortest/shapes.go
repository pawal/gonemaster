package recursortest

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/internal/nstest"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/recursor"
)

// The fake root server every fixture zone is delegated from.
const (
	RootName = "a.root"
	RootAddr = "192.0.2.1"
)

// Zone is a zone delegated from the fake root.
type Zone struct {
	Name string
	NS   []string
	// Glue maps a server name to its address; the root referral includes each as an A RR.
	Glue map[string]string
	// Answer is the response of every server in Glue.
	Answer func(qname string, qtype string) packet.Packet
}

// Shape is a set of zones in which the address lookup of Outer gives no address.
type Shape struct {
	Name  string
	Outer string
	Zones []Zone
}

// Shapes returns one fixture per way a nameserver name fails to resolve.
func Shapes() []Shape {
	mutual := []Zone{
		{Name: "mx", NS: []string{"ns.my"}},
		{Name: "my", NS: []string{"ns.mx"}},
	}
	return []Shape{
		{Name: "cname self-loop", Outer: "ns.self", Zones: []Zone{
			served("self", "192.0.2.11", cnameAnswer("ns.self", "ns.self")),
		}},
		{Name: "cname ring", Outer: "ns.ra", Zones: []Zone{
			served("ra", "192.0.2.21", cnameAnswer("ns.ra", "ns.rb")),
			served("rb", "192.0.2.22", cnameAnswer("ns.rb", "ns.rc")),
			served("rc", "192.0.2.23", cnameAnswer("ns.rc", "ns.ra")),
		}},
		{Name: "mutual glueless delegation", Outer: "ns.mx", Zones: mutual},
		{Name: "delegation ring", Outer: "ns.ga", Zones: []Zone{
			{Name: "ga", NS: []string{"ns.gb"}},
			{Name: "gb", NS: []string{"ns.gc"}},
			{Name: "gc", NS: []string{"ns.ga"}},
		}},
		{Name: "fan-out", Outer: "ns1.fa", Zones: []Zone{
			{Name: "fa", NS: []string{"ns1.fb", "ns2.fb", "ns3.fb", "ns4.fb"}},
			{Name: "fb", NS: []string{"ns1.fa", "ns2.fa", "ns3.fa", "ns4.fa"}},
		}},
		{Name: "nxdomain", Outer: "ns.nx", Zones: []Zone{
			served("nx", "192.0.2.31", rcodeAnswer("nx", dns.RcodeNameError)),
		}},
		{Name: "refused", Outer: "ns.rf", Zones: []Zone{
			served("rf", "192.0.2.41", rcodeAnswer("rf", dns.RcodeRefused)),
		}},
		{Name: "cname into a looping zone", Outer: "ns.cw", Zones: append([]Zone{
			served("cw", "192.0.2.51", cnameAnswer("ns.cw", "ns.mx")),
		}, mutual...)},
		{Name: "nodata", Outer: "ns.nd", Zones: []Zone{
			served("nd", "192.0.2.61", rcodeAnswer("nd", dns.RcodeSuccess)),
		}},
		{Name: "no response", Outer: "ns.nr", Zones: []Zone{
			served("nr", "192.0.2.71", silent),
		}},
		{Name: "recovered loop on an infrastructure name", Outer: "ns.lame", Zones: []Zone{
			{Name: "lame", NS: []string{"ns.infra", "ns.lame"}, Glue: map[string]string{"ns.lame": "192.0.2.91"}, Answer: silent},
			{Name: "infra", NS: []string{"ns.cdn", "ns.okz"}, Glue: map[string]string{"ns.infra": "192.0.2.92"}, Answer: rcodeAnswer("infra", dns.RcodeServerFailure)},
			{Name: "cdn", NS: []string{"ns.infra"}},
			{Name: "okz", NS: []string{"ns.okz"}, Glue: map[string]string{"ns.okz": "192.0.2.93"}, Answer: addressAnswer(map[string]string{"ns.okz": "192.0.2.93", "ns.infra": "192.0.2.92"})},
		}},
		{Name: "mutual delegation with unanswering sibling glue", Outer: "ns.sy", Zones: []Zone{
			{Name: "sx", NS: []string{"ns.sy"}, Glue: map[string]string{"ns.sy": "192.0.2.97"}, Answer: silent},
			{Name: "sy", NS: []string{"ns.sx"}, Glue: map[string]string{"ns.sx": "192.0.2.98"}, Answer: silent},
		}},
		{Name: "revisit of a missing name", Outer: "ns.am", Zones: []Zone{
			{Name: "am", NS: []string{"ns.am", "ns.tt"}, Glue: map[string]string{"ns.am": "192.0.2.95"}, Answer: silent},
			served("tt", "192.0.2.96", rcodeAnswer("tt", dns.RcodeNameError)),
		}},
	}
}

// Recursor returns a recursor that walks from the fake root to zones, and a count of the queries the servers receive.
func Recursor(t testing.TB, ctx context.Context, zones ...Zone) (*recursor.Recursor, *atomic.Int64) {
	t.Helper()
	r := nstest.RootRecursor(t, map[string][]string{RootName: {RootAddr}})
	var queries atomic.Int64
	nstest.HookedNS(t, ctx, r, RootName, RootAddr, func(_ context.Context, qname string, _ string, _ string, _ *nameserver.QueryOptions) (packet.Packet, error) {
		queries.Add(1)
		return rootAnswer(zones, qname), nil
	})
	for _, zone := range zones {
		for _, name := range slices.Sorted(maps.Keys(zone.Glue)) {
			nstest.HookedNS(t, ctx, r, name, zone.Glue[name], func(_ context.Context, qname string, qtype string, _ string, _ *nameserver.QueryOptions) (packet.Packet, error) {
				queries.Add(1)
				return zone.Answer(normalize(qname), strings.ToUpper(qtype)), nil
			})
		}
	}
	return r, &queries
}

// served returns zone name with one glued server a.<name> at addr.
func served(name string, addr string, answer func(string, string) packet.Packet) Zone {
	server := "a." + name
	return Zone{Name: name, NS: []string{server}, Glue: map[string]string{server: addr}, Answer: answer}
}

// silent answers no query, as a server that does not respond.
func silent(string, string) packet.Packet {
	return packet.Packet{}
}

// addressAnswer answers the A query of each name in addrs with its address, and any other query with NODATA.
func addressAnswer(addrs map[string]string) func(string, string) packet.Packet {
	return func(qname string, qtype string) packet.Packet {
		if addr, ok := addrs[qname]; ok && qtype == "A" {
			return dnstest.Response(dnstest.Answers(dnstest.ARR(qname, addr)))
		}
		return dnstest.NoData(qname)
	}
}

// cnameAnswer answers owner with a CNAME RR to target and any other name with NXDOMAIN.
func cnameAnswer(owner string, target string) func(string, string) packet.Packet {
	return func(qname string, _ string) packet.Packet {
		if qname != owner {
			return dnstest.Response(dnstest.NXDOMAIN())
		}
		return dnstest.Response(dnstest.Answers(dnstest.CNAMERR(owner, target)))
	}
}

// rcodeAnswer answers every query with rcode and the SOA RR of zone.
func rcodeAnswer(zone string, rcode uint16) func(string, string) packet.Packet {
	return func(string, string) packet.Packet {
		return dnstest.Response(dnstest.Rcode(rcode), dnstest.Authority(dnstest.SOARR(zone)))
	}
}

// rootAnswer refers qname to the deepest zone containing it, with glue, or denies it.
func rootAnswer(zones []Zone, qname string) packet.Packet {
	name := normalize(qname)
	var best *Zone
	for i := range zones {
		zone := &zones[i]
		if name != zone.Name && !strings.HasSuffix(name, "."+zone.Name) {
			continue
		}
		if best == nil || len(zone.Name) > len(best.Name) {
			best = zone
		}
	}
	if best == nil {
		return dnstest.Response(dnstest.NXDOMAIN(), dnstest.Authority(dnstest.SOARR(".")))
	}
	p := dnstest.Referral(best.Name, best.NS...)
	for _, server := range slices.Sorted(maps.Keys(best.Glue)) {
		p = dnstest.From(p, dnstest.Additional(dnstest.ARR(server, best.Glue[server])))
	}
	return p
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, "."))
}
