package nameserver

import (
	"context"
	"fmt"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/packet"
)

func failingHook(context.Context, string, string, string, *QueryOptions) (packet.Packet, error) {
	return packet.Packet{}, hardHookErr()
}

func answeringHook(context.Context, string, string, string, *QueryOptions) (packet.Packet, error) {
	return dnstest.Response(), nil
}

// exportedNoMessage returns NoMessage of the only entry store exports.
func exportedNoMessage(t *testing.T, store *CacheStore) bool {
	t.Helper()
	entries, err := store.ExportEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want one", entries)
	}
	return entries[0].NoMessage
}

func TestRunExportsItsOwnFailure(t *testing.T) {
	for name, newStore := range map[string]func(*CacheStore) *CacheStore{
		"new store": func(*CacheStore) *CacheStore { return NewCacheStore() },
		"snapshot":  (*CacheStore).SnapshotForRun,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, _ := testContext(t)
			base := NewCacheStore()
			store := newStore(base)
			failing := hookedNS(t, store, "ns.example", "192.0.2.70", failingHook)
			if _, err := failing.Query(ctx, "a.example", "A"); err == nil {
				t.Fatal("no error from the failed query")
			}
			answering := hookedNS(t, base.SnapshotForRun(), "ns.example", "192.0.2.70", answeringHook)
			if resp, err := answering.Query(ctx, "a.example", "A"); err != nil || resp.Msg == nil {
				t.Fatalf("other run: message %v, error %v; want an answer", resp.Msg, err)
			}

			if !exportedNoMessage(t, store) {
				t.Error("the export has the response of the other run")
			}
			if exportedNoMessage(t, base) {
				t.Error("the base store has the failure of the run")
			}
		})
	}
}

func TestRunFailureIsNotMergedBack(t *testing.T) {
	ctx, _ := testContext(t)
	base := NewCacheStore()
	run := base.SnapshotForRun()
	_, _ = hookedNS(t, run, "ns.example", "192.0.2.71", failingHook).Query(ctx, "a.example", "A")
	base.MergeWarmDataFrom(run)

	next := hookedNS(t, base.SnapshotForRun(), "ns.example", "192.0.2.71", answeringHook)
	if resp, err := next.Query(ctx, "a.example", "A"); err != nil || resp.Msg == nil {
		t.Fatalf("next run: message %v, error %v; want an answer", resp.Msg, err)
	}
}

func TestRunCacheResponseReplacesFailure(t *testing.T) {
	run, _ := NewCacheStore().runCacheForAddress("192.0.2.72")
	resp := dnstest.Response()
	run.set("k", nil)
	if value, ok := run.get("k"); !ok || value != nil {
		t.Fatalf("get after a failure = %v, %t; want a nil entry", value, ok)
	}
	run.set("k", &resp)
	if value, ok := run.get("k"); !ok || value != &resp {
		t.Fatalf("get after a response = %v, %t; want the response", value, ok)
	}
}

func TestRunCacheFailuresAreCapped(t *testing.T) {
	run, _ := NewCacheStore().runCacheForAddress("192.0.2.73")
	resp := dnstest.Response()
	run.set("k0", nil)
	run.set("k0", &resp)
	for i := range QueryCacheMaxEntries + 1 {
		run.set(fmt.Sprintf("k%d", i+1), nil)
	}
	if run.failures.has("k1") || !run.failures.has("k2") {
		t.Error("want only the oldest failure evicted")
	}
	if got := len(run.failures.order); got != QueryCacheMaxEntries {
		t.Errorf("order has %d keys, want %d", got, QueryCacheMaxEntries)
	}
}
