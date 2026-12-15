package zone

import (
	"errors"
	"slices"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/internal/testhelpers"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/recursor"
	"codeberg.org/pawal/gonemaster/engine/recursor/recursortest"
)

func TestNameserverListsLeaveOutCNAMENames(t *testing.T) {
	ctx, _, _ := testhelpers.Context(t)
	var zones []recursortest.Zone
	for _, shape := range recursortest.Shapes() {
		if shape.Name == "cname self-loop" {
			zones = shape.Zones
		}
	}
	if len(zones) == 0 {
		t.Fatalf("no cname self-loop shape")
	}
	zones = append(zones, recursortest.Zone{
		Name: "tested", NS: []string{"ns.self", "ns1.tested"}, Glue: map[string]string{"ns1.tested": "192.0.2.50"},
		Answer: func(qname string, qtype string) packet.Packet {
			switch {
			case qname == "tested" && qtype == "NS":
				return dnstest.Response(dnstest.Answers(dnstest.NSRR("tested", "ns.self"), dnstest.NSRR("tested", "ns1.tested")))
			case qname == "ns1.tested" && qtype == "A":
				return dnstest.Response(dnstest.Answers(dnstest.ARR(qname, "192.0.2.50")))
			}
			return dnstest.NoData(qname)
		},
	})
	r, _ := recursortest.Recursor(t, ctx, zones...)
	z, err := NewWithRecursor("tested", r)
	if err != nil {
		t.Fatalf("new zone: %v", err)
	}

	lists := []struct {
		name string
		get  func() ([]string, error)
		errs func() []error
	}{
		{"glue", func() ([]string, error) { return serverNames(z.Glue(ctx)) }, z.GlueCNAMEErrors},
		{"ns", func() ([]string, error) { return serverNames(z.NS(ctx)) }, z.NSCNAMEErrors},
	}
	for _, list := range lists {
		t.Run(list.name, func(t *testing.T) {
			names, err := list.get()
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if !slices.Equal(names, []string{"ns1.tested/192.0.2.50"}) {
				t.Fatalf("servers = %v, want [ns1.tested/192.0.2.50]", names)
			}
			errs := list.errs()
			if len(errs) != 1 {
				t.Fatalf("CNAME errors = %v, want 1", errs)
			}
			var ce *recursor.CNAMEError
			if !errors.As(errs[0], &ce) || ce.Name != "ns.self" {
				t.Fatalf("CNAME error = %v, want one for ns.self", errs[0])
			}
		})
	}
}

func serverNames[T interface{ String() string }](servers []T, err error) ([]string, error) {
	var out []string
	for _, s := range servers {
		out = append(out, s.String())
	}
	return out, err
}
