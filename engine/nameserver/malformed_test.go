package nameserver

import (
	"context"
	"errors"
	"slices"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/transport"
)

// malformedHook answers every query with a malformed TCP reply and counts the queries.
func malformedHook(calls *int) queryHook {
	return func(context.Context, string, string, string, *QueryOptions) (packet.Packet, error) {
		*calls++
		return packet.Packet{}, &transport.MalformedResponse{Reason: "multiple_opt", Protocol: "tcp", Data: []byte{1}}
	}
}

func requireMalformed(t *testing.T, pkt packet.Packet, err error) *transport.MalformedResponse {
	t.Helper()
	malformed, ok := errors.AsType[*transport.MalformedResponse](err)
	if !ok || pkt.Msg != nil {
		t.Fatalf("packet = %v, error = %v, want no message and a *MalformedResponse", pkt.Msg, err)
	}
	if malformed.Reason != "multiple_opt" || malformed.Protocol != "tcp" {
		t.Fatalf("reason, protocol = %q, %q, want multiple_opt, tcp", malformed.Reason, malformed.Protocol)
	}
	return malformed
}

func malformedTags(log *logger.Logger) []string {
	var tags []string
	for _, entry := range log.Entries() {
		if entry.Tag == "MALFORMED_RESPONSE" || entry.Tag == "BLACKLISTING" {
			tags = append(tags, entry.Tag)
		}
	}
	return tags
}

func TestMalformedSOABlacklisting(t *testing.T) {
	version := uint8(0)
	tests := []struct {
		name string
		opts *QueryOptions
		want []string
	}{
		{name: "plain", want: []string{"MALFORMED_RESPONSE", "BLACKLISTING"}},
		{name: "EDNS", opts: &QueryOptions{EDNSDetails: &transport.EDNSDetails{Version: &version}}, want: []string{"MALFORMED_RESPONSE"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := testContext(t)
			var calls int
			ns := newNS(t, ctx, "ns.example", "192.0.2.90")
			ns.SetQueryHook(malformedHook(&calls))
			pkt, err := ns.QueryWithOptions(ctx, "example", "SOA", tt.opts)
			requireMalformed(t, pkt, err)
			if got := malformedTags(logger.FromContext(ctx)); !slices.Equal(got, tt.want) {
				t.Fatalf("tags = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMalformedResponseReplaysTypedError(t *testing.T) {
	ctx, _ := testContext(t)
	var calls int
	ns := newNS(t, ctx, "ns.example", "192.0.2.90")
	ns.SetQueryHook(malformedHook(&calls))

	pkt, err := ns.QueryWithOptions(ctx, "example", "A", nil)
	if live := requireMalformed(t, pkt, err); len(live.Data) != 1 {
		t.Fatalf("live data = %x, want one octet", live.Data)
	}
	pkt, err = ns.QueryWithOptions(ctx, "example", "A", nil)
	if cached := requireMalformed(t, pkt, err); cached.Data != nil {
		t.Fatalf("cached data = %x, want none", cached.Data)
	}
	if tags := malformedTags(logger.FromContext(ctx)); calls != 1 || len(tags) != 1 {
		t.Fatalf("queries = %d, entries = %q, want one of each", calls, tags)
	}
	pkt, err = ns.QueryWithOptions(ctx, "other.example", "A", nil)
	requireMalformed(t, pkt, err)
	if calls != 2 {
		t.Fatalf("queries = %d, want 2 for two names", calls)
	}
}

func TestMalformedMarkerRoundTrip(t *testing.T) {
	ctx, _ := testContext(t)
	var calls int
	ns := newNS(t, ctx, "ns.example", "192.0.2.90")
	ns.SetQueryHook(malformedHook(&calls))
	_, _ = ns.QueryWithOptions(ctx, "example", "A", nil)

	entries, err := CacheFromContext(ctx).ExportEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !entries[0].NoMessage || entries[0].Protocol != "tcp" || entries[0].Malformed != "multiple_opt" {
		t.Fatalf("entries = %+v, want one marker with the protocol and the reason", entries)
	}

	restored := NewCacheStore()
	if err := restored.ImportEntries(entries); err != nil {
		t.Fatal(err)
	}
	replay := hookedNS(t, restored, "ns.example", "192.0.2.90", malformedHook(&calls))
	pkt, err := replay.QueryWithOptions(ctx, "example", "A", nil)
	requireMalformed(t, pkt, err)
	if calls != 1 {
		t.Fatalf("queries = %d, want none after the import", calls-1)
	}
}

func TestMalformedResponseIsNoNetworkFault(t *testing.T) {
	for _, reason := range transport.MalformedReasons {
		err := &transport.MalformedResponse{Reason: reason}
		if isTimeoutPatternError(err) || isHardNetworkError(err) {
			t.Errorf("%v is a timeout or a hard network error", err)
		}
	}
}

func TestContract_MalformedResponseArgs(t *testing.T) {
	ctx, _ := testContext(t)
	var calls int
	ns := newNS(t, ctx, "ns.example", "192.0.2.90")
	ns.SetQueryHook(malformedHook(&calls))
	_, _ = ns.QueryWithOptions(ctx, "example", "A", nil)

	entry := dnstest.RequireEntryByTag(t, logger.FromContext(ctx).Entries(), "MALFORMED_RESPONSE")
	requireNoArgSchema(t, entry)
	for key, want := range map[string]string{
		"ns": "ns.example", "address": "192.0.2.90", "query_name": "example", "query_type": "A",
		"query_class": "IN", "protocol": "tcp", "reason": "multiple_opt",
	} {
		requireStringArg(t, entry, key, want)
	}
	if len(entry.Args) != 7 {
		t.Fatalf("args = %v, want 7", entry.Args)
	}
}

// The first read of an imported malformed entry logs MALFORMED_RESPONSE; later and cache-only reads do not.
func TestImportedMalformedEntryIsLoggedOnce(t *testing.T) {
	restored := NewCacheStore()
	if err := restored.ImportEntries([]Entry{{Address: "192.0.2.90", Key: importedKey(t), NoMessage: true, Protocol: "tcp", Malformed: "multiple_opt"}}); err != nil {
		t.Fatal(err)
	}
	ctx, prof := testContext(t)
	prof.NoNetwork = true
	ns := newCacheNS(t, restored, "ns.example", "192.0.2.90")

	pkt, err := ns.QueryWithOptions(CacheOnly(ctx), "example", "A", nil)
	requireMalformed(t, pkt, err)
	if got := malformedTags(logger.FromContext(ctx)); len(got) != 0 {
		t.Fatalf("tags after a cache-only read = %v, want none", got)
	}
	for range 2 {
		pkt, err = ns.QueryWithOptions(ctx, "example", "A", nil)
		requireMalformed(t, pkt, err)
	}
	if got := malformedTags(logger.FromContext(ctx)); !slices.Equal(got, []string{"MALFORMED_RESPONSE"}) {
		t.Fatalf("tags = %v, want one MALFORMED_RESPONSE", got)
	}
	entry := dnstest.RequireEntryByTag(t, logger.FromContext(ctx).Entries(), "MALFORMED_RESPONSE")
	for key, want := range map[string]string{"ns": "ns.example", "address": "192.0.2.90", "query_name": "example", "protocol": "tcp", "reason": "multiple_opt"} {
		requireStringArg(t, entry, key, want)
	}
}

// importedKey is the cache key of an "example A" query with default options.
func importedKey(t *testing.T) string {
	t.Helper()
	key, _, _, err := buildCacheKey("example", "A", "IN", nil)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
