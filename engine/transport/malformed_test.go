package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/querytrace"
)

// Offsets of the ID and of ARCOUNT in the header.
const (
	idOffset      = 0
	arcountOffset = 10
)

// addAt adds n to the 16-bit header field at offset.
func addAt(wire []byte, offset int, n uint16) {
	binary.BigEndian.PutUint16(wire[offset:], binary.BigEndian.Uint16(wire[offset:])+n)
}

// withExtra appends the wire form of additional records and raises ARCOUNT.
func withExtra(wire []byte, records ...[]byte) []byte {
	wire = slices.Concat(append([][]byte{wire}, records...)...)
	addAt(wire, arcountOffset, uint16(len(records)))
	return wire
}

var (
	optRR  = []byte{0, 0, 41, 4, 208, 0, 0, 0, 0, 0, 0}
	tsigRR = []byte{0, 0, 250, 0, 255, 0, 0, 0, 0, 0, 0}
)

// replyWire packs a reply to req with one A record.
func replyWire(t *testing.T, req *dns.Msg) []byte {
	t.Helper()
	resp := &dns.Msg{MsgHeader: req.MsgHeader, Question: req.Question}
	dnsutil.SetReply(resp)
	resp.Answer = []dns.RR{dnstest.ARR(req.Question[0].Header().Name, "192.0.2.10")}
	if err := resp.Pack(); err != nil {
		t.Errorf("pack reply: %v", err)
	}
	return slices.Clone(packet.Wire(resp))
}

func twoOPTs(wire []byte) []byte { return withExtra(wire, optRR, optRR) }

func TestClassifyUnpackError(t *testing.T) {
	// 130 records whose owner names each follow a chain of pointers.
	pointerFlood := func(wire []byte) []byte {
		target := uint16(12)
		for range 130 {
			at := uint16(len(wire))
			wire = withExtra(wire, []byte{1, 'x', 0xC0 | byte(target>>8), byte(target), 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 192, 0, 2, 1})
			target = at
		}
		return wire
	}
	// An HTTPS record with a three-octet ipv4hint.
	badHint := []byte{0, 0, 65, 0, 1, 0, 0, 0, 0, 0, 10, 0, 1, 0, 0, 4, 0, 3, 192, 0, 2}

	tests := []struct {
		name  string
		alter func([]byte) []byte
		want  string
		text  string
	}{
		{name: "valid", alter: func(w []byte) []byte { return w }},
		{name: "two OPT RRs", alter: twoOPTs, want: "multiple_opt", text: "multiple OPT RRs"},
		{name: "trailing octets", alter: func(w []byte) []byte { return append(w, 1, 2, 3) }, want: "trailing_octets", text: "3 more octets"},
		{name: "end cut", alter: func(w []byte) []byte { return w[:len(w)-5] }, want: "truncated", text: "overflow"},
		{name: "ARCOUNT too high", alter: func(w []byte) []byte { addAt(w, arcountOffset, 1); return w }, want: "truncated", text: "overflow"},
		{name: "two TSIG RRs", alter: func(w []byte) []byte { return withExtra(w, tsigRR, tsigRR) }, want: "unparseable", text: "multiple TSIG"},
		{name: "bad pointer", alter: func(w []byte) []byte { return withExtra(w, []byte{0xFF, 0xFF, 0, 1, 0, 1, 0, 0, 0, 0, 0, 0}) }, want: "unparseable", text: "pointer not to prior"},
		{name: "pointer budget", alter: pointerFlood, want: "unparseable", text: "too many compression pointers"},
		{name: "malformed SvcParam", alter: func(w []byte) []byte { return withExtra(w, badHint) }, text: "svcbipv4hint"},
		{name: "shorter than a header", alter: func(w []byte) []byte { return w[:11] }, text: "message size"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := packet.FromWire(tt.alter(replyWire(t, BuildQuery("example.com", dns.TypeA)))).Unpack()
			if (err != nil) != (tt.text != "") || (err != nil && !strings.Contains(err.Error(), tt.text)) {
				t.Fatalf("unpack error = %v, want text %q", err, tt.text)
			}
			if got := classifyUnpackError(err); got != tt.want {
				t.Fatalf("reason = %q, want %q", got, tt.want)
			}
		})
	}
	if got := classifyUnpackError(dns.ErrID); got != "" {
		t.Fatalf("reason of an ID mismatch = %q, want none", got)
	}
}

// retryingClient returns a client that makes three attempts.
func retryingClient() *Client {
	client := &Client{}
	client.SetFallback(true)
	client.SetRetries(2)
	client.SetTimeout(time.Second)
	client.SetRetrans(time.Second)
	return client
}

func requireMalformed(t *testing.T, err error, reason, protocol string) *MalformedResponse {
	t.Helper()
	malformed, ok := errors.AsType[*MalformedResponse](err)
	if !ok {
		t.Fatalf("error = %v, want a *MalformedResponse", err)
	}
	if malformed.Reason != reason || malformed.Protocol != protocol {
		t.Fatalf("reason, protocol = %q, %q, want %q, %q", malformed.Reason, malformed.Protocol, reason, protocol)
	}
	return malformed
}

// The tests below drive real sockets on the real clock.

func TestExchangeUnparseableUDPReply(t *testing.T) {
	oversized := func(w []byte) []byte {
		for len(w) <= 4096 {
			w = withExtra(w, []byte{0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 192, 0, 2, 1})
		}
		return w
	}
	tests := []struct {
		name     string
		alter    func([]byte) []byte
		reason   string
		attempts int
	}{
		{name: "two OPT RRs", alter: twoOPTs, reason: "multiple_opt", attempts: 1},
		{name: "above the receive buffer", alter: oversized, reason: "truncated", attempts: 1},
		{name: "another ID", alter: func(w []byte) []byte { addAt(w, idOffset, 1); return w }, attempts: 3},
		{name: "two OPT RRs and another ID", alter: func(w []byte) []byte { addAt(w, idOffset, 1); return twoOPTs(w) }, attempts: 3},
		{name: "two OPT RRs and QR clear", alter: func(w []byte) []byte { w[2] &^= 0x80; return twoOPTs(w) }, attempts: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int32
			sent := make(chan []byte, 3)
			addr, shutdown := startUDPDNSServer(t, func(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
				hits.Add(1)
				wire := tt.alter(replyWire(t, req))
				sent <- wire
				_, _ = packet.FromWire(wire).WriteTo(w)
			})
			defer shutdown()

			rec := &dnstest.RecordingTrace{}
			pkt, err := retryingClient().Exchange(querytrace.WithContext(t.Context(), rec), addr, BuildQuery("malformed.example", dns.TypeA))
			if err == nil || pkt.Msg != nil {
				t.Fatalf("packet = %v, error = %v, want no message and an error", pkt.Msg, err)
			}
			if got := int(hits.Load()); got != tt.attempts {
				t.Fatalf("queries = %d, want %d", got, tt.attempts)
			}
			events := rec.Attempts()
			if len(events) != tt.attempts {
				t.Fatalf("attempt events = %d, want %d", len(events), tt.attempts)
			}
			if events[0].Outcome != querytrace.OutcomeError {
				t.Fatalf("outcome = %q, want %q", events[0].Outcome, querytrace.OutcomeError)
			}
			if tt.reason == "" {
				if isMalformed(err) {
					t.Fatalf("error = %v, want no *MalformedResponse", err)
				}
				return
			}
			want := <-sent
			if got := requireMalformed(t, err, tt.reason, "udp").Data; !slices.Equal(got, want[:min(len(want), 4096)]) {
				t.Fatalf("data = %x, want %x", got, want)
			}
		})
	}
}

func TestExchangeUnparseableTCPFallbackReply(t *testing.T) {
	addr, listener, shutdownTCP := startTCPDNSServer(t, func(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
		_, _ = packet.FromWire(twoOPTs(replyWire(t, req))).WriteTo(w)
	}, nil)
	defer shutdownTCP()

	var hits atomic.Int32
	defer startUDPServerOnAddr(t, addr, func(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
		hits.Add(1)
		resp := &dns.Msg{MsgHeader: req.MsgHeader, Question: req.Question}
		dnsutil.SetReply(resp)
		resp.Truncated = true
		_, _ = resp.WriteTo(w)
	})()

	_, err := retryingClient().Exchange(t.Context(), addr, BuildQuery("malformed.example", dns.TypeA))
	requireMalformed(t, err, "multiple_opt", "tcp")
	if udp, tcp := hits.Load(), listener.accepts.Load(); udp != 1 || tcp != 1 {
		t.Fatalf("UDP queries, TCP connections = %d, %d, want 1, 1", udp, tcp)
	}
}

func TestMalformedResponseIsNotATimeout(t *testing.T) {
	for _, reason := range MalformedReasons {
		if err := (&MalformedResponse{Reason: reason, err: &dns.UnpackError{Err: "overflow name"}}); isTimeoutErr(err) {
			t.Errorf("%v is a timeout", err)
		}
	}
}

// setOpcode returns wire with the opcode field set.
func setOpcode(wire []byte, opcode uint8) []byte {
	wire[2] = wire[2]&^0x78 | opcode<<3
	return wire
}

func TestExchangeOpcodeMismatchIsNotRetried(t *testing.T) {
	noQuestion := func(w []byte) []byte { return append(slices.Clone(w[:4]), make([]byte, 8)...) }
	tests := []struct {
		name  string
		alter func([]byte) []byte
		text  string
	}{
		{name: "NOTIFY", alter: func(w []byte) []byte { return setOpcode(w, dns.OpcodeNotify) }, text: "NOTIFY"},
		{name: "UPDATE", alter: func(w []byte) []byte { return setOpcode(w, dns.OpcodeUpdate) }, text: "UPDATE"},
		{name: "STATUS", alter: func(w []byte) []byte { return setOpcode(w, 2) }, text: "STATUS"},
		{name: "unassigned", alter: func(w []byte) []byte { return setOpcode(w, 15) }, text: "OPCODE15"},
		{name: "no question section", alter: func(w []byte) []byte { return noQuestion(setOpcode(w, dns.OpcodeNotify)) }, text: "NOTIFY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int32
			sent := make(chan []byte, 3)
			addr, shutdown := startUDPDNSServer(t, func(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
				hits.Add(1)
				wire := tt.alter(replyWire(t, req))
				sent <- wire
				_, _ = packet.FromWire(wire).WriteTo(w)
			})
			defer shutdown()

			pkt, err := retryingClient().Exchange(t.Context(), addr, BuildQuery("opcode.example", dns.TypeA))
			malformed := requireMalformed(t, err, "opcode_mismatch", "udp")
			if want := <-sent; pkt.Msg != nil || !slices.Equal(malformed.Data, want) {
				t.Fatalf("packet = %v, data = %x, want no message and %x", pkt.Msg, malformed.Data, want)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("queries = %d, want 1", got)
			}
			if !strings.Contains(err.Error(), tt.text) {
				t.Fatalf("error = %q, want the opcode %q in it", err, tt.text)
			}
		})
	}
}

func TestExchangeOpcodeMismatchOverTCPFallback(t *testing.T) {
	addr, _, shutdownTCP := startTCPDNSServer(t, func(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
		_, _ = packet.FromWire(setOpcode(replyWire(t, req), dns.OpcodeNotify)).WriteTo(w)
	}, nil)
	defer shutdownTCP()
	defer startUDPServerOnAddr(t, addr, func(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
		resp := &dns.Msg{MsgHeader: req.MsgHeader, Question: req.Question}
		dnsutil.SetReply(resp)
		resp.Truncated = true
		_, _ = resp.WriteTo(w)
	})()

	_, err := retryingClient().Exchange(t.Context(), addr, BuildQuery("opcode.example", dns.TypeA))
	requireMalformed(t, err, "opcode_mismatch", "tcp")
}

func TestExchangeQuestionMismatchIsRetried(t *testing.T) {
	var hits atomic.Int32
	addr, shutdown := startUDPDNSServer(t, func(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
		hits.Add(1)
		other := BuildQuery("other.example", dns.TypeA)
		other.MsgHeader = req.MsgHeader
		_, _ = packet.FromWire(setOpcode(replyWire(t, other), dns.OpcodeNotify)).WriteTo(w)
	})
	defer shutdown()

	_, err := retryingClient().Exchange(t.Context(), addr, BuildQuery("opcode.example", dns.TypeA))
	if !errors.Is(err, ErrQuestionMismatch) || isMalformed(err) {
		t.Fatalf("error = %v, want ErrQuestionMismatch", err)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("queries = %d, want 3", got)
	}
}
