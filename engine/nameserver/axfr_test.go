package nameserver

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/logger"
)

// closeConn records the first Close of a connection.
type closeConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// axfrPeer is the server end of a transfer pipe.
type axfrPeer struct {
	msgs   [][]dns.RR
	gap    time.Duration // before each message but the first
	hangUp bool          // close after the last message, else wait for the client to close
}

// serve answers the transfer query on conn.
func (p axfrPeer) serve(t *testing.T, conn net.Conn) {
	defer conn.Close()
	q := new(dns.Msg)
	if _, err := q.ReadFrom(conn); err != nil {
		t.Errorf("read transfer query: %v", err)
		return
	}
	if err := q.Unpack(); err != nil {
		t.Errorf("unpack transfer query: %v", err)
		return
	}
	for i, rrs := range p.msgs {
		if i > 0 {
			time.Sleep(p.gap) // fake clock in the synctest bubble
		}
		r := dnstest.Response(dnstest.Reply(), dnstest.Question("example", dns.TypeAXFR), dnstest.Answers(rrs...)).Msg
		r.ID = q.ID
		if err := r.Pack(); err != nil {
			t.Errorf("pack transfer message: %v", err)
			return
		}
		if _, err := conn.Write(r.Data); err != nil {
			return
		}
	}
	if !p.hangUp {
		_, _ = io.Copy(io.Discard, conn)
	}
}

func axfrA(i int) dns.RR {
	return dnstest.ARR("example", fmt.Sprintf("192.0.2.%d", i))
}

func TestTransferAXFR(t *testing.T) {
	soa := dnstest.SOARR("example")
	defaults := transferBounds{records: maxTransferRecords, octets: maxTransferOctets, time: 20 * time.Second}
	slow := [][]dns.RR{{soa, axfrA(1)}}
	for i := 2; i <= 8; i++ {
		slow = append(slow, []dns.RR{axfrA(i)})
	}
	for _, tc := range []struct {
		name      string
		peer      axfrPeer
		bounds    transferBounds
		stopAt    int
		wantErr   error
		wantRRs   int
		wantTime  time.Duration
		wantBound string
		wantLimit int
	}{
		{name: "complete", peer: axfrPeer{msgs: [][]dns.RR{{soa, axfrA(1)}, {axfrA(2), soa}}}, bounds: defaults, wantRRs: 4},
		{name: "callback stops", peer: axfrPeer{msgs: [][]dns.RR{{soa, axfrA(1)}}}, bounds: defaults, stopAt: 1, wantRRs: 1},
		{name: "ends before terminating SOA", peer: axfrPeer{msgs: [][]dns.RR{{soa, axfrA(1)}}, hangUp: true}, bounds: defaults, wantErr: errTransferIncomplete, wantRRs: 2},
		{name: "record bound", peer: axfrPeer{msgs: [][]dns.RR{{soa, axfrA(1), axfrA(2)}, {axfrA(3), soa}}}, bounds: transferBounds{records: 3, octets: maxTransferOctets, time: 20 * time.Second}, wantErr: errTransferBound, wantRRs: 3, wantBound: boundTransferRecords, wantLimit: 3},
		{name: "octet bound", peer: axfrPeer{msgs: [][]dns.RR{{soa, axfrA(1), axfrA(2), axfrA(3), axfrA(4), axfrA(5)}}}, bounds: transferBounds{records: maxTransferRecords, octets: 100, time: 20 * time.Second}, wantErr: errTransferBound, wantBound: boundTransferOctets, wantLimit: 100},
		{name: "transfer time", peer: axfrPeer{msgs: slow, gap: 3 * time.Second}, bounds: defaults, wantErr: errTransferTime, wantRRs: 8, wantTime: 20 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, _ := testContext(t)
				client, server := net.Pipe()
				conn := &closeConn{Conn: client, closed: make(chan struct{})}
				done := make(chan struct{})
				go func() {
					defer close(done)
					tc.peer.serve(t, server)
				}()

				dnsClient := dns.NewClient()
				dnsClient.ReadTimeout = 5 * time.Second
				msg := new(dns.Msg)
				dnsutil.SetQuestion(msg, "example.", dns.TypeAXFR)
				var got []dns.RR
				start := time.Now()
				err := transferAXFR(ctx, dnsClient, conn, msg, "example", tc.bounds, func(rr dns.RR) bool {
					got = append(got, rr)
					return len(got) != tc.stopAt
				})
				elapsed := time.Since(start)

				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if len(got) != tc.wantRRs {
					t.Fatalf("records delivered = %d, want %d", len(got), tc.wantRRs)
				}
				if elapsed != tc.wantTime {
					t.Fatalf("transfer returned after %v, want %v", elapsed, tc.wantTime)
				}
				select {
				case <-conn.closed:
				default:
					t.Fatal("connection open after the transfer returned")
				}
				log := logger.FromContext(ctx)
				if tc.wantBound == "" {
					if n := dnstest.CountTag(log.Entries(), "LIMIT_REACHED"); n != 0 {
						t.Fatalf("LIMIT_REACHED entries = %d, want 0", n)
					}
				} else {
					requireLimit(t, log, tc.wantBound, "example", tc.wantLimit, tc.wantLimit+1)
				}
				<-done
			})
		})
	}
}
