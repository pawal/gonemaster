package nameserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/transport"
)

// errCachedAXFRFailure marks a restored no-transfer entry as a failure.
var errCachedAXFRFailure = errors.New("cached AXFR failure")

// errEmptyTransfer marks a transfer that ended without a record.
var errEmptyTransfer = errors.New("AXFR ended without records")

// Bounds of one zone transfer.
const (
	maxTransferRecords = 100000
	maxTransferOctets  = 16 << 20
	transferTimeouts   = 4
)

// Bound names in LIMIT_REACHED for a zone transfer.
const (
	boundTransferRecords = "records_per_transfer"
	boundTransferOctets  = "octets_per_transfer"
)

var (
	errTransferIncomplete = errors.New("AXFR ended before the terminating SOA")
	errTransferTime       = errors.New("AXFR passed its transfer time")
	errTransferBound      = errors.New("AXFR reached a transfer bound")
)

// transferBounds limits one zone transfer.
type transferBounds struct {
	records int
	octets  int
	time    time.Duration
}

// AXFR performs a zone transfer and streams RRs to the callback. A per-run cache,
// when present, is consulted first and the streamed result recorded on a miss.
func (ns Nameserver) AXFR(ctx context.Context, domain string, callback func(dns.RR) bool, class string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if class == "" {
		class = "IN"
	}
	class = strings.ToUpper(class)

	store := CacheFromContext(ctx)
	address := ns.Address.String()
	if store != nil {
		if rec, ok := store.axfrLookup(address, domain, class); ok {
			return replayAXFR(rec, callback)
		}
	}

	prof := profile.FromContext(ctx)
	if prof.NoNetwork {
		ns.cache.recordMiss(ctx, ns.String(), "AXFR "+domain+" "+class)
		return fmt.Errorf("external AXFR query for %s attempted to %s while running with no_network", domain, ns.String())
	}
	if ns.Address.Is4() && !prof.Net.IPv4 {
		return nil
	}
	if ns.Address.Is6() && !prof.Net.IPv6 {
		return nil
	}
	if (ns.state == nil || ns.state.axfrFunc == nil) && ns.blockNonGlobal(ctx, prof, loggerFromContextOrFallback(ctx, ns.log), "AXFR|"+domain+"|"+class) {
		return nil
	}

	var collected []dns.RR
	recording := func(rr dns.RR) bool {
		collected = append(collected, rr)
		if callback == nil {
			return true
		}
		return callback(rr)
	}

	err := ns.transferIn(ctx, domain, class, recording, prof)
	if err == nil && len(collected) == 0 {
		err = errEmptyTransfer
	}

	if store != nil {
		switch {
		case err != nil:
			store.axfrStore(address, domain, class, nil, true)
		case len(collected) > 0:
			store.axfrStore(address, domain, class, collected, false)
		}
	}
	return err
}

// replayAXFR delivers a cached transfer, or a failure for a no-transfer entry.
func replayAXFR(rec *axfrRecord, callback func(dns.RR) bool) error {
	if rec == nil || rec.noTransfer {
		return errCachedAXFRFailure
	}
	for _, rr := range rec.rrs {
		if callback != nil && !callback(rr) {
			return nil
		}
	}
	return nil
}

// transferIn runs the live transfer (or the test hook), without caching.
func (ns Nameserver) transferIn(ctx context.Context, domain string, class string, callback func(dns.RR) bool, prof *profile.Profile) error {
	if ns.state != nil && ns.state.axfrFunc != nil {
		return ns.state.axfrFunc(ctx, domain, callback, class)
	}

	qclass, ok := dns.StringToClass[class]
	if !ok {
		return fmt.Errorf("unknown query class %q", class)
	}

	base := transport.Client{}
	if ns.Client != nil {
		base = *ns.Client
	}
	base.SetUseTCP(true)
	base.SetRecursionDesired(false)
	base.ApplyProfileDefaults(prof)
	applyProfileSourceAddress(&base, ns.Address, prof)

	msg := new(dns.Msg)
	dnsutil.SetQuestion(msg, dnsutil.Fqdn(domain), dns.TypeAXFR)
	msg.Question[0].Header().Class = qclass
	msg.RecursionDesired = false

	client := dns.NewClient()
	if base.Timeout > 0 {
		client.Transport.ReadTimeout = base.Timeout
		client.Transport.WriteTimeout = base.Timeout
	}
	dialer, err := base.Dialer("tcp")
	if err != nil {
		return err
	}

	raw, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ns.Address.String(), "53"))
	if err != nil {
		return err
	}
	bounds := transferBounds{records: maxTransferRecords, octets: maxTransferOctets, time: transferTimeouts * client.ReadTimeout}
	return transferAXFR(ctx, client, raw, msg, domain, bounds, callback)
}

// transferAXFR runs the transfer msg asks for on raw, within bounds, and closes raw.
func transferAXFR(ctx context.Context, client *dns.Client, raw net.Conn, msg *dns.Msg, domain string, bounds transferBounds, callback func(dns.RR) bool) error {
	ctx, cancel := context.WithTimeoutCause(ctx, bounds.time, errTransferTime)
	defer cancel()

	conn := &transferConn{Conn: raw, limit: bounds.octets}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	ch, err := client.TransferInWithConn(ctx, msg, conn, nil)
	if err != nil {
		_ = conn.Close()
		return transferErr(ctx, err)
	}
	defer func() {
		cancel()
		_ = conn.Close()
		for range ch {
		}
	}()

	records := 0
	var last dns.RR
	for env := range ch {
		if env.Error != nil {
			if conn.refused {
				LimitReached(ctx, boundTransferOctets, domain, bounds.octets, bounds.octets+1)
				return errTransferBound
			}
			return transferErr(ctx, env.Error)
		}
		for _, rr := range env.Answer {
			records++
			if records > bounds.records {
				LimitReached(ctx, boundTransferRecords, domain, bounds.records, records)
				return errTransferBound
			}
			if callback != nil && !callback(rr) {
				return nil
			}
			last = rr
		}
	}
	if _, ok := last.(*dns.SOA); !ok || records < 2 {
		return transferErr(ctx, errTransferIncomplete)
	}
	return nil
}

// transferErr returns the cause of a done transfer context, else err.
func transferErr(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// transferConn reads at most limit octets from a transfer connection.
type transferConn struct {
	net.Conn
	limit   int
	read    int
	refused bool
}

func (c *transferConn) Read(p []byte) (int, error) {
	if c.read >= c.limit {
		c.refused = true
		return 0, errTransferBound
	}
	if len(p) > c.limit-c.read {
		p = p[:c.limit-c.read]
	}
	n, err := c.Conn.Read(p)
	c.read += n
	return n, err
}
