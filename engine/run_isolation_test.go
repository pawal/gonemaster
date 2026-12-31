package engine

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/asnlookup"
	"codeberg.org/pawal/gonemaster/engine/badkeys"
	"codeberg.org/pawal/gonemaster/engine/cachefile"
	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/recursor"
)

// Fake time to a captured response, and to the failure of a query the capture run cancelled.
const (
	replyTime = 10 * time.Millisecond
	lateTime  = 2 * time.Second
)

type nsKey struct{ name, address string }

// fakeNetwork answers queries from the capture of a golden zone.
type fakeNetwork struct {
	zone      goldenZone
	source    *nameserver.CacheStore
	servers   []nsKey // every nameserver object a run creates
	blocklist string
	loader    *badkeys.Loader
}

func newFakeNetwork(t *testing.T, zone goldenZone, blocklist string) *fakeNetwork {
	t.Helper()
	n := &fakeNetwork{zone: zone, source: nameserver.NewCacheStore(), blocklist: blocklist, loader: &badkeys.Loader{}}
	var mu sync.Mutex
	req := n.request(t.Context(), n.source)
	n.restore(t, &req, n.source)
	req.NoNetwork = true
	req.LogCallback = func(e *logger.Entry) error {
		if e.Tag == "NS_CREATED" {
			mu.Lock()
			defer mu.Unlock()
			n.servers = append(n.servers, nsKey{e.Args["ns"].(string), e.Args["address"].(string)})
		}
		return nil
	}
	if _, err := Run(req); err != nil {
		t.Fatal(err)
	}
	if len(n.servers) == 0 {
		t.Fatal("no nameserver objects in the replay")
	}
	return n
}

// restore fills store from the capture and gives req the captured recursor and ASN caches.
func (n *fakeNetwork) restore(t *testing.T, req *RunRequest, store *nameserver.CacheStore) {
	t.Helper()
	rec, err := recursor.New()
	if err != nil {
		t.Error(err)
		return
	}
	req.Recursor, req.ASNCache = rec, asnlookup.NewCache()
	if err := cachefile.Restore(n.zone.file(".cache.json.gz"), store, rec, req.ASNCache, cachefile.WithStrict()); err != nil {
		t.Error(err)
	}
}

// request returns the full plan for the zone; its source addresses are unusable, so a query past the hooks fails locally.
func (n *fakeNetwork) request(ctx context.Context, store *nameserver.CacheStore) RunRequest {
	source4, source6 := "192.0.2.1", "2001:db8::1"
	return RunRequest{
		Domain:          n.zone.Domain,
		MinLevel:        "DEBUG",
		Now:             n.zone.CapturedAt,
		Seed:            n.zone.Seed,
		SkipIPv6Detect:  true,
		SourceAddr4:     &source4,
		SourceAddr6:     &source6,
		BadkeysPath:     &n.blocklist,
		Badkeys:         n.loader,
		NameserverCache: store,
		Context:         ctx,
	}
}

// run runs the full plan on a snapshot of base; the nameserver at silent does not answer. It returns the findings without System entries.
func (n *fakeNetwork) run(t *testing.T, ctx context.Context, base *nameserver.CacheStore, silent string) []string {
	t.Helper()
	offline, prof, _ := dnstest.Context(t)
	prof.NoNetwork = true
	offline = nameserver.WithCache(offline, n.source)
	store := base.SnapshotForRun()
	for _, key := range n.servers {
		captured, err := nameserver.NewWithCache(n.source, key.name, key.address, nil)
		if err != nil {
			t.Error(err)
			return nil
		}
		ns, err := nameserver.NewWithCache(store, key.name, key.address, nil)
		if err != nil {
			t.Error(err)
			return nil
		}
		ns.SetQueryHook(func(ctx context.Context, name, qtype, _ string, opts *nameserver.QueryOptions) (packet.Packet, error) {
			resp, err := captured.QueryWithOptions(offline, name, qtype, opts)
			wait := replyTime
			if err != nil {
				wait = lateTime
			}
			if key.address == silent {
				resp, err = packet.Packet{}, context.DeadlineExceeded
			}
			select {
			case <-time.After(wait):
				return resp, err
			case <-ctx.Done():
				return packet.Packet{}, ctx.Err()
			}
		})
		ns.SetAXFRHook(func(_ context.Context, domain string, callback func(dns.RR) bool, class string) error {
			return captured.AXFR(offline, domain, callback, class)
		})
	}
	req := n.request(ctx, store)
	n.restore(t, &req, nameserver.NewCacheStore())
	entries, err := Run(req)
	if err != nil && ctx.Err() == nil {
		t.Error(err)
	}
	entries = slices.DeleteFunc(entries, func(e LogEntry) bool { return e.Module == "System" })
	lines := goldenLines(t, entries)
	slices.Sort(lines)
	return slices.Compact(lines)
}

// together runs the full plan six times at once on snapshots of base.
func (n *fakeNetwork) together(t *testing.T, base *nameserver.CacheStore) [][]string {
	t.Helper()
	findings := make([][]string, 6)
	var wg sync.WaitGroup
	for i := range findings {
		wg.Go(func() { findings[i] = n.run(t, t.Context(), base, "") })
	}
	wg.Wait()
	return findings
}

// requireEqualRuns fails when a run has other findings than want.
func requireEqualRuns(t *testing.T, want []string, runs [][]string) {
	t.Helper()
	for i, got := range runs {
		if diff := goldenDiff(want, got); len(diff) > 0 {
			t.Errorf("run %d differs:\n%s", i, strings.Join(diff, "\n"))
		}
	}
}

// TestConcurrentRunsFullPlan runs the full plan of a zone several times over one shared cache; each run has the findings of a run alone.
func TestConcurrentRunsFullPlan(t *testing.T) {
	zones := goldenZones(t)
	blocklist := goldenBlocklist(t)
	cases := []struct {
		domain string
		silent string // a nameserver address of the zone
	}{
		{domain: "d4a13n3.rootcanary.net", silent: "192.174.68.100"},
		{domain: "mjolby.se", silent: "91.237.67.1"},
		{domain: "et", silent: "196.188.116.180"},
	}
	for _, tc := range cases {
		i := slices.IndexFunc(zones, func(z goldenZone) bool { return z.Domain == tc.domain })
		if i < 0 {
			t.Fatalf("%s is not in corpus.json", tc.domain)
		}
		zone := zones[i]
		raw, err := os.ReadFile(zone.file(".golden"))
		if err != nil {
			t.Fatal(err)
		}
		want := slices.DeleteFunc(strings.Split(strings.TrimSpace(string(raw)), "\n"), func(line string) bool {
			return strings.HasPrefix(line, "System ")
		})

		bubble := func(name string, f func(*testing.T, *fakeNetwork, *nameserver.CacheStore)) {
			t.Run(tc.domain+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f(t, newFakeNetwork(t, zone, blocklist), nameserver.NewCacheStore())
				})
			})
		}
		bubble("equal runs", func(t *testing.T, n *fakeNetwork, base *nameserver.CacheStore) {
			requireEqualRuns(t, want, n.together(t, base))
		})
		bubble("after a run with a silent nameserver", func(t *testing.T, n *fakeNetwork, base *nameserver.CacheStore) {
			if len(goldenDiff(want, n.run(t, t.Context(), base, tc.silent))) == 0 {
				t.Error("the silent nameserver changes no finding")
			}
			requireEqualRuns(t, want, n.together(t, base))
		})
		bubble("beside a cancelled run", func(t *testing.T, n *fakeNetwork, base *nameserver.CacheStore) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second+replyTime/2)
			defer cancel()
			var wg sync.WaitGroup
			wg.Go(func() {
				if len(goldenDiff(want, n.run(t, ctx, base, ""))) == 0 {
					t.Error("the cancelled run ended before it was cancelled")
				}
			})
			requireEqualRuns(t, want, n.together(t, base))
			wg.Wait()
		})
	}
}
