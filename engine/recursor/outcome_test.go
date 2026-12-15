package recursor_test

import (
	"errors"
	"sync/atomic"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/internal/testhelpers"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/recursor"
	"codeberg.org/pawal/gonemaster/engine/recursor/recursortest"
)

func TestAddressOutcomeShapes(t *testing.T) {
	want := map[string]recursor.AddressOutcome{
		"cname self-loop":            {Reason: "cname", Detail: "loop"},
		"cname ring":                 {Reason: "cname", Detail: "chain-too-long"},
		"mutual glueless delegation": {Reason: "loop", LoopName: "ns.mx"},
		"delegation ring":            {Reason: "loop", LoopName: "ns.ga"},
		"fan-out":                    {Reason: "loop", LoopName: "ns1.fa"},
		"nxdomain":                   {Reason: "nxdomain"},
		"refused":                    {Reason: "rcode", Detail: "REFUSED"},
		"cname into a looping zone":  {Reason: "loop", LoopName: "ns.mx"},
		"nodata":                     {Reason: "nodata"},
		"no response":                {Reason: "no-response"},
		"recovered loop on an infrastructure name":        {Reason: "rcode", Detail: "SERVFAIL"},
		"revisit of a missing name":                       {Reason: "no-response"},
		"mutual delegation with unanswering sibling glue": {Reason: "no-response"},
	}
	modes := []struct {
		name      string
		unordered bool
		parallel  int
	}{
		{"default", true, 8},
		{"ordered parallel", false, 2},
	}
	for _, mode := range modes {
		for _, shape := range recursortest.Shapes() {
			t.Run(mode.name+"/"+shape.Name, func(t *testing.T) {
				expected, ok := want[shape.Name]
				if !ok {
					t.Fatalf("no expected outcome for shape %q", shape.Name)
				}
				ctx, prof, _ := testhelpers.Context(t)
				if err := prof.Set("resolver.defaults.unordered", mode.unordered); err != nil {
					t.Fatalf("set unordered: %v", err)
				}
				if err := prof.Set("resolver.defaults.parallel", mode.parallel); err != nil {
					t.Fatalf("set parallel: %v", err)
				}
				r, _ := recursortest.Recursor(t, ctx, shape.Zones...)

				addrs, err := r.GetAddressesFor(ctx, shape.Outer)
				if len(addrs) != 0 {
					t.Fatalf("addresses = %v, want none", addrs)
				}
				var ce *recursor.CNAMEError
				switch {
				case expected.Reason == "cname" && !errors.As(err, &ce):
					t.Fatalf("error = %v, want a CNAME error", err)
				case expected.Reason != "cname" && err != nil:
					t.Fatalf("unexpected error: %v", err)
				}
				got, ok := r.AddressOutcome(shape.Outer)
				if !ok {
					t.Fatalf("no outcome recorded for %s", shape.Outer)
				}
				if got != expected {
					t.Fatalf("outcome = %+v, want %+v", got, expected)
				}
			})
		}
	}
}

func TestAddressOutcomeIgnoresStopsTheWalkRecoveredFrom(t *testing.T) {
	tests := []struct {
		shape    string
		stopName string
		stopZone string
		want     recursor.AddressOutcome
	}{
		{"recovered loop on an infrastructure name", "ns.infra", "cdn", recursor.AddressOutcome{Reason: "rcode", Detail: "SERVFAIL"}},
		{"revisit of a missing name", "ns.tt", "am", recursor.AddressOutcome{Reason: "no-response"}},
	}
	for _, tt := range tests {
		t.Run(tt.shape, func(t *testing.T) {
			var shape recursortest.Shape
			for _, candidate := range recursortest.Shapes() {
				if candidate.Name == tt.shape {
					shape = candidate
				}
			}
			if shape.Outer == "" {
				t.Fatalf("no shape %q", tt.shape)
			}
			ctx, _, log := testhelpers.Context(t)
			r, _ := recursortest.Recursor(t, ctx, shape.Zones...)
			_, _ = r.GetAddressesFor(ctx, shape.Outer)

			stopped := false
			for _, entry := range log.Entries() {
				if entry.Tag == "LOOP_PROTECTION" && entry.Args["intermediate_query_name"] == tt.stopName && entry.Args["zone_name"] == tt.stopZone {
					stopped = true
				}
			}
			if !stopped {
				t.Fatalf("no stop on %s in zone %s", tt.stopName, tt.stopZone)
			}
			if got, ok := r.AddressOutcome(shape.Outer); !ok || got != tt.want {
				t.Fatalf("outcome = %+v, %t, want %+v", got, ok, tt.want)
			}
		})
	}
}

func TestAddressOutcomeLookupRepeatSendsNoQuery(t *testing.T) {
	for _, shape := range recursortest.Shapes() {
		t.Run(shape.Name, func(t *testing.T) {
			ctx, _, _ := testhelpers.Context(t)
			r, queries := recursortest.Recursor(t, ctx, shape.Zones...)
			_, _ = r.GetAddressesFor(ctx, shape.Outer)
			first := queries.Load()
			if first == 0 {
				t.Fatalf("first lookup of %s sent no query", shape.Outer)
			}
			_, _ = r.GetAddressesFor(ctx, shape.Outer)
			if again := queries.Load() - first; again != 0 {
				t.Fatalf("second lookup of %s sent %d queries, want 0", shape.Outer, again)
			}
		})
	}
}

func TestAddressOutcomeAbsentForResolvedName(t *testing.T) {
	ctx, _, _ := testhelpers.Context(t)
	r, _ := recursortest.Recursor(t, ctx, recursortest.Zone{
		Name: "ok",
		NS:   []string{"ns.ok"},
		Glue: map[string]string{"ns.ok": "192.0.2.81"},
		Answer: func(qname string, qtype string) packet.Packet {
			if qtype == "A" {
				return dnstest.Response(dnstest.Answers(dnstest.ARR(qname, "192.0.2.81")))
			}
			return dnstest.NoData("ok")
		},
	})
	addrs, err := r.GetAddressesFor(ctx, "ns.ok")
	if err != nil {
		t.Fatalf("get addresses: %v", err)
	}
	if len(addrs) != 1 || addrs[0].String() != "192.0.2.81" {
		t.Fatalf("addresses = %v, want [192.0.2.81]", addrs)
	}
	if got, ok := r.AddressOutcome("ns.ok"); ok {
		t.Fatalf("outcome = %+v for a resolved name, want none", got)
	}
}

func TestSiblingGlueResolvesMutualDelegation(t *testing.T) {
	answer := func(addrs map[string]string) func(string, string) packet.Packet {
		return func(qname string, qtype string) packet.Packet {
			if addr, ok := addrs[qname]; ok && qtype == "A" {
				return dnstest.Response(dnstest.Answers(dnstest.ARR(qname, addr)))
			}
			return dnstest.NoData(qname)
		}
	}
	ctx, _, _ := testhelpers.Context(t)
	r, queries := recursortest.Recursor(t, ctx,
		recursortest.Zone{Name: "wa", NS: []string{"ns.wb"}, Glue: map[string]string{"ns.wb": "192.0.2.101"}, Answer: answer(map[string]string{"ns.wa": "192.0.2.102"})},
		recursortest.Zone{Name: "wb", NS: []string{"ns.wa"}, Glue: map[string]string{"ns.wa": "192.0.2.102"}, Answer: answer(map[string]string{"ns.wb": "192.0.2.101"})},
	)

	addrs, err := r.GetAddressesFor(ctx, "ns.wb")
	if err != nil {
		t.Fatalf("get addresses: %v", err)
	}
	if len(addrs) != 1 || addrs[0].String() != "192.0.2.101" {
		t.Fatalf("addresses = %v, want [192.0.2.101]", addrs)
	}
	if got, ok := r.AddressOutcome("ns.wb"); ok {
		t.Fatalf("outcome = %+v, want none", got)
	}
	first := queries.Load()
	if _, err := r.GetAddressesFor(ctx, "ns.wb"); err != nil {
		t.Fatalf("get addresses again: %v", err)
	}
	if again := queries.Load() - first; again != 0 {
		t.Fatalf("second lookup sent %d queries, want 0", again)
	}
}

func TestSiblingGlueUnusedWhenTheNameResolves(t *testing.T) {
	var glueQueries atomic.Int64
	ctx, _, _ := testhelpers.Context(t)
	r, _ := recursortest.Recursor(t, ctx,
		recursortest.Zone{Name: "ua", NS: []string{"ns.ub"}, Glue: map[string]string{"ns.ub": "192.0.2.111"}, Answer: func(string, string) packet.Packet {
			glueQueries.Add(1)
			return packet.Packet{}
		}},
		recursortest.Zone{Name: "ub", NS: []string{"a.ub"}, Glue: map[string]string{"a.ub": "192.0.2.112"}, Answer: func(qname string, qtype string) packet.Packet {
			if qname == "ns.ub" && qtype == "A" {
				return dnstest.Response(dnstest.Answers(dnstest.ARR(qname, "192.0.2.113")))
			}
			return dnstest.NoData(qname)
		}},
	)

	_, _ = r.GetAddressesFor(ctx, "www.ua")
	if got := glueQueries.Load(); got != 0 {
		t.Fatalf("queries to the sibling glue address = %d, want 0", got)
	}
}

func TestFanOutStaysBoundedInOrderedParallelMode(t *testing.T) {
	var shape recursortest.Shape
	for _, candidate := range recursortest.Shapes() {
		if candidate.Name == "fan-out" {
			shape = candidate
		}
	}
	if shape.Outer == "" {
		t.Fatalf("no fan-out shape")
	}
	ctx, prof, log := testhelpers.Context(t)
	if err := prof.Set("resolver.defaults.unordered", false); err != nil {
		t.Fatalf("set unordered: %v", err)
	}
	if err := prof.Set("resolver.defaults.parallel", 2); err != nil {
		t.Fatalf("set parallel: %v", err)
	}
	r, _ := recursortest.Recursor(t, ctx, shape.Zones...)
	_, _ = r.GetAddressesFor(ctx, shape.Outer)

	stops, limits := 0, 0
	for _, entry := range log.Entries() {
		switch entry.Tag {
		case "LOOP_PROTECTION":
			stops++
		case "LIMIT_REACHED":
			limits++
		}
	}
	if limits != 0 {
		t.Fatalf("LIMIT_REACHED entries = %d, want 0", limits)
	}
	// The count varies with the order of the parallel walks; it is above 100000 when nested lookups run in parallel.
	if stops == 0 || stops > 5000 {
		t.Fatalf("LOOP_PROTECTION entries = %d, want 1 to 5000", stops)
	}
}
