package nameserver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/transport"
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

// passedDeadline is a context whose deadline has passed before its timer fired.
type passedDeadline struct{ context.Context }

func (passedDeadline) Deadline() (time.Time, bool) { return time.Now(), true }

func TestRunWaitingOnAQueryOfAnotherRun(t *testing.T) {
	raceLost := errors.New("test: parallel race lost")
	malformed := &transport.MalformedResponse{Reason: transport.ReasonMultipleOPT, Protocol: "udp"}
	cases := []struct {
		name  string
		end   error // cancels the first run's query
		late  bool  // the first run is past its deadline
		err   error // result of the first run's query
		again error // result of asking again in the waiting run
		calls int   // queries of the waiting run
	}{
		{name: "cancelled", end: context.Canceled, calls: 1},
		{name: "lost a race", end: raceLost, calls: 1},
		{name: "past the deadline", late: true, err: timeoutHookErr(), calls: 1},
		{name: "timeout", err: timeoutHookErr()},
		{name: "refused connection", err: hardHookErr()},
		{name: "empty reply"},
		{name: "malformed response", err: malformed, again: malformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, _ := testContext(t)
				firstCtx, cancel := context.WithCancelCause(ctx)
				defer cancel(nil)
				if tc.late {
					firstCtx = passedDeadline{firstCtx}
				}
				base := NewCacheStore()
				release := make(chan struct{})
				first := hookedNS(t, base.SnapshotForRun(), "ns.example", "192.0.2.74", func(ctx context.Context, _, _, _ string, _ *QueryOptions) (packet.Packet, error) {
					select {
					case <-ctx.Done():
						return packet.Packet{}, ctx.Err()
					case <-release:
						return packet.Packet{}, tc.err
					}
				})
				calls := 0
				waiting := hookedNS(t, base.SnapshotForRun(), "ns.example", "192.0.2.74", func(context.Context, string, string, string, *QueryOptions) (packet.Packet, error) {
					calls++
					return dnstest.Response(), nil
				})

				var wg sync.WaitGroup
				var resp packet.Packet
				var err error
				wg.Go(func() { _, _ = first.Query(firstCtx, "a.example", "A") })
				synctest.Wait()
				wg.Go(func() { resp, err = waiting.Query(ctx, "a.example", "A") })
				synctest.Wait()
				if tc.end != nil {
					cancel(tc.end)
				} else {
					close(release)
				}
				wg.Wait()

				wantErr := tc.err
				if tc.calls > 0 {
					wantErr = nil
				}
				if calls != tc.calls || fmt.Sprint(err) != fmt.Sprint(wantErr) || (resp.Msg != nil) != (tc.calls > 0) {
					t.Fatalf("waiting run: message %v, error %v, %d queries; want error %v, %d queries", resp.Msg, err, calls, wantErr, tc.calls)
				}

				again, err := waiting.Query(ctx, "a.example", "A")
				if calls != tc.calls || fmt.Sprint(err) != fmt.Sprint(tc.again) || (again.Msg != nil) != (tc.calls > 0) {
					t.Fatalf("asked again: message %v, error %v, %d queries; want error %v, %d queries", again.Msg, err, calls, tc.again, tc.calls)
				}
			})
		})
	}
}

func TestRunWaitingOnACancelledCapWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, prof := testContext(t)
		prof.Resolver.Defaults.NameserverConcurrency = 1
		base := NewCacheStore()
		release := make(chan struct{})
		slow := func(context.Context, string, string, string, *QueryOptions) (packet.Packet, error) {
			<-release
			return dnstest.Response(), nil
		}
		first := hookedNS(t, base.SnapshotForRun(), "ns.example", "192.0.2.75", slow)
		waiting := hookedNS(t, base.SnapshotForRun(), "ns.example", "192.0.2.75", answeringHook)
		firstCtx, cancel := context.WithCancel(ctx)

		var wg sync.WaitGroup
		var resp packet.Packet
		var err error
		wg.Go(func() { _, _ = first.Query(ctx, "busy.example", "A") })
		synctest.Wait()
		wg.Go(func() { _, _ = first.Query(firstCtx, "a.example", "A") })
		synctest.Wait()
		wg.Go(func() { resp, err = waiting.Query(ctx, "a.example", "A") })
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(release)
		wg.Wait()

		if err != nil || resp.Msg == nil {
			t.Fatalf("waiting run: message %v, error %v; want an answer", resp.Msg, err)
		}
	})
}
