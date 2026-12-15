package recursor

import (
	"context"
	"errors"
	"net/netip"
	"sync"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/packet"
)

// Reasons an address lookup gave no address.
const (
	OutcomeCNAME      = "cname"
	OutcomeNXDOMAIN   = "nxdomain"
	OutcomeNoData     = "nodata"
	OutcomeLoop       = "loop"
	OutcomeLimit      = "limit"
	OutcomeRcode      = "rcode"
	OutcomeNoResponse = "no-response"
)

// AddressOutcome is why the last address lookup of a name gave no address.
type AddressOutcome struct {
	Reason   string
	LoopName string
	Detail   string
}

// namePath lists the names whose address lookups enclose a walk, innermost first.
type namePath struct {
	name   string
	parent *namePath
}

func (p *namePath) has(name string) bool {
	for ; p != nil; p = p.parent {
		if p.name == name {
			return true
		}
	}
	return false
}

// loopCauses records the loop each NS name without an address on one chain failed on.
type loopCauses struct {
	mu sync.Mutex
	m  map[string]string
}

func (c *loopCauses) record(name string, loop string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]string{}
	}
	c.m[name] = loop
}

func (c *loopCauses) get(name string) string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[name]
}

// nsSet is one NS set a walk asks: whether a query went to it, and the lowest loop its unreachable servers failed on.
type nsSet struct {
	mu    sync.Mutex
	asked bool
	loop  string
}

func (s *nsSet) markAsked() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.asked = true
	s.mu.Unlock()
}

func (s *nsSet) recordLoop(name string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.loop = lowest(s.loop, name)
	s.mu.Unlock()
}

// cause is the loop the set failed on: none when a query went to one of its servers.
func (s *nsSet) cause() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asked {
		return ""
	}
	return s.loop
}

// lowest returns the lower of two names in byte order, ignoring an empty one.
func lowest(a string, b string) string {
	if a == "" || (b != "" && b < a) {
		return b
	}
	return a
}

// walkLoop is the loop a walk that ended without an answer failed on, or "".
func walkLoop(resp packet.Packet, state *recurseState) string {
	if state == nil {
		return ""
	}
	if rcode := resp.Rcode(); rcode == "NOERROR" || rcode == "NXDOMAIN" {
		return ""
	}
	state.lock()
	stop, set := state.loopStop, state.set
	state.unlock()
	if stop != "" {
		return stop
	}
	return set.cause()
}

// addressLookup is the result of the A and AAAA lookups of one name.
type addressLookup struct {
	addrs []netip.Addr
	a     packet.Packet
	aaaa  packet.Packet
	loop  string
}

// AddressOutcome returns why the last address lookup of name in this run gave no address.
func (r *Recursor) AddressOutcome(name string) (AddressOutcome, bool) {
	if r == nil {
		return AddressOutcome{}, false
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	outcome, ok := r.outcomes[dnsname.New(name).StringLower()]
	return outcome, ok
}

// recordOutcome stores the outcome of a lookup of name, or drops it when the lookup gave addresses.
func (r *Recursor) recordOutcome(ctx context.Context, name string, res addressLookup, err error) {
	key := dnsname.New(name).StringLower()
	outcome, ok := classifyLookup(res, err, budgetSpent(ctx))
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if len(res.addrs) > 0 {
		delete(r.outcomes, key)
		return
	}
	if !ok {
		return
	}
	if r.outcomes == nil {
		r.outcomes = map[string]AddressOutcome{}
	}
	r.outcomes[key] = outcome
}

// classifyLookup names the cause of an empty lookup: answers first, then why the walk found none.
func classifyLookup(res addressLookup, err error, spent bool) (AddressOutcome, bool) {
	if err != nil {
		var ce *CNAMEError
		if !errors.As(err, &ce) {
			return AddressOutcome{}, false
		}
		detail := ce.Detail
		if detail == "" {
			detail = ce.Reason.String()
		}
		return AddressOutcome{Reason: OutcomeCNAME, Detail: detail}, true
	}
	a, aaaa := res.a.Rcode(), res.aaaa.Rcode()
	switch {
	case a == "NXDOMAIN" || aaaa == "NXDOMAIN":
		return AddressOutcome{Reason: OutcomeNXDOMAIN}, true
	case a == "NOERROR" && aaaa == "NOERROR":
		return AddressOutcome{Reason: OutcomeNoData}, true
	case res.loop != "":
		return AddressOutcome{Reason: OutcomeLoop, LoopName: res.loop}, true
	case spent:
		return AddressOutcome{Reason: OutcomeLimit}, true
	case a != "" && a != "NOERROR":
		return AddressOutcome{Reason: OutcomeRcode, Detail: a}, true
	case aaaa != "" && aaaa != "NOERROR":
		return AddressOutcome{Reason: OutcomeRcode, Detail: aaaa}, true
	}
	return AddressOutcome{Reason: OutcomeNoResponse}, true
}
