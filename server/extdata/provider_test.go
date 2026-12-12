package extdata

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"codeberg.org/pawal/gonemaster/internal/apitest"
)

// testOrigin is the origin the in-process transport serves.
const testOrigin = "http://extdata.test"

// testConfig is an enabled config whose fetches h serves in process.
func testConfig(h http.Handler) Config {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.allowInsecure = true
	cfg.Transport = apitest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Result(), nil
	})
	cfg.Sources = Sources{IANATLDs: testOrigin + "/tlds", RDAPBootstrap: testOrigin + "/bootstrap"}
	return cfg
}

// newTestProvider runs a provider on testConfig(h) with its fetch worker.
func newTestProvider(t *testing.T, h http.Handler, tune func(*Config)) *Provider {
	t.Helper()
	cfg := testConfig(h)
	if tune != nil {
		tune(&cfg)
	}
	p := New(cfg)
	go p.worker(t.Context())
	return p
}

// seedBootstrapAt puts a hand-built bootstrap in the cache so record fetches
// resolve to the test server instead of a registry.
func seedBootstrapAt(t *testing.T, p *Provider, base string) {
	t.Helper()
	p.store(datasetKey(datasetRDAPBootstrap), kindDataset, Item{
		Value:     &RDAPBootstrap{byTLD: map[string][]string{"se": {base}}},
		FetchedAt: p.now(),
	}, "", "")
}

// fixtureHandler serves the dataset and RDAP fixtures, counting hits per path.
func fixtureHandler(t *testing.T) (http.Handler, func(string) int) {
	t.Helper()
	var mu sync.Mutex
	hits := map[string]int{}
	mux := http.NewServeMux()
	serve := func(path, contentType, fixture string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write(readFixture(t, fixture))
		})
	}
	serve("/tlds", "text/plain", "tlds-alpha-by-domain.txt")
	serve("/bootstrap", "application/json", "rdap-dns.json")
	serve("/rdap/domain/example.se", "application/rdap+json", "rdap-domain-cctld.json")
	counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		mux.ServeHTTP(w, r)
	})
	return counted, func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[path]
	}
}

func TestLookupDisabledProviderServesNothing(t *testing.T) {
	p := New(DefaultConfig())
	item, state := p.Lookup(datasetKey(datasetIANATLDs))
	if state != StateDisabled || item.Value != nil {
		t.Fatalf("state/value = %q/%v, want disabled and nothing", state, item.Value)
	}
	if p.Enabled() {
		t.Error("Enabled() = true on a disabled provider")
	}
	if status := p.Status(); status.Enabled {
		t.Error("Status().Enabled = true on a disabled provider")
	}
}

func TestLookupUnknownKey(t *testing.T) {
	p := enabledProvider()
	if _, state := p.Lookup("nonsense:key"); state != StateUnavailable {
		t.Fatalf("state = %q, want unavailable for an unknown key kind", state)
	}
	if _, state := p.Lookup(datasetKey("no_such_dataset")); state != StateUnavailable {
		t.Fatalf("state = %q, want unavailable for an unknown dataset", state)
	}
}

func TestLookupMissEnqueuesOnceUnderConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hits := fixtureHandler(t)
		p := newTestProvider(t, h, nil)

		key := datasetKey(datasetIANATLDs)
		if _, state := p.Lookup(key); state != StatePending {
			t.Fatalf("first state = %q, want pending", state)
		}
		// Hammer the same key while the single fetch is in flight.
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				for range 20 {
					p.Lookup(key)
				}
			})
		}
		wg.Wait()
		synctest.Wait()

		if got := hits("/tlds"); got != 1 {
			t.Fatalf("fetches = %d, want 1: concurrent lookups must share one fetch", got)
		}
		list, state := p.TLDs()
		if state != StateFresh || !list.Has("se") {
			t.Fatalf("TLDs() = %v/%q, want a loaded list", list, state)
		}
	})
}

func TestLookupStaleServesAndRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hits := fixtureHandler(t)
		p := newTestProvider(t, h, func(c *Config) { c.RefreshInterval = time.Hour })

		key := datasetKey(datasetIANATLDs)
		p.Lookup(key)
		synctest.Wait()
		if _, state := p.Lookup(key); state != StateFresh {
			t.Fatalf("state after the first load = %q, want fresh", state)
		}

		time.Sleep(2 * time.Hour)
		item, state := p.Lookup(key)
		if state != StateStale {
			t.Fatalf("state = %q, want stale past the refresh interval", state)
		}
		if item.Value == nil {
			t.Fatal("a stale lookup must still serve the cached value")
		}
		synctest.Wait()
		if got := hits("/tlds"); got != 2 {
			t.Fatalf("fetches = %d, want 2: one initial load and one refresh", got)
		}
		if _, state := p.Lookup(key); state != StateFresh {
			t.Fatalf("state after refresh = %q, want fresh", state)
		}
	})
}

func TestLookupNegativeTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		p := newTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(http.StatusInternalServerError)
		}), func(c *Config) { c.NegativeTTL = 10 * time.Minute })

		key := datasetKey(datasetIANATLDs)
		p.Lookup(key)
		synctest.Wait()
		// Inside the negative TTL nothing is retried.
		for range 5 {
			if _, state := p.Lookup(key); state != StateUnavailable {
				t.Fatalf("state = %q, want unavailable inside the negative TTL", state)
			}
		}
		synctest.Wait()
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1 inside the negative TTL", attempts)
		}

		time.Sleep(11 * time.Minute)
		if _, state := p.Lookup(key); state != StatePending {
			t.Fatalf("state = %q, want pending once the negative TTL expires", state)
		}
		synctest.Wait()
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2 after the negative TTL", attempts)
		}
		if status := p.Status(); status.LastError == "" || status.LastErrorAt == nil {
			t.Fatalf("status = %+v, want the last fetch error reported", status)
		}
	})
}

func TestStaleRefreshBacksOffAfterAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		p := newTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts == 1 {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write(readFixture(t, "tlds-alpha-by-domain.txt"))
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}), func(c *Config) {
			c.RefreshInterval = time.Hour
			c.NegativeTTL = 10 * time.Minute
		})

		key := datasetKey(datasetIANATLDs)
		p.Lookup(key)
		synctest.Wait()

		time.Sleep(2 * time.Hour)
		p.Lookup(key)
		synctest.Wait()
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2 after the failing refresh", attempts)
		}

		// Repeated views must not re-contact a source that just failed.
		for range 10 {
			item, state := p.Lookup(key)
			if state != StateStale || item.Value == nil {
				t.Fatalf("state/value = %q/%v, want the cached value served as stale", state, item.Value)
			}
		}
		synctest.Wait()
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2 inside the negative TTL", attempts)
		}

		time.Sleep(11 * time.Minute)
		p.Lookup(key)
		synctest.Wait()
		if attempts != 3 {
			t.Fatalf("attempts = %d, want 3 once the negative TTL expires", attempts)
		}
	})
}

func TestTokenBucketDropsFetchesPastTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hits := fixtureHandler(t)
		p := newTestProvider(t, h, func(c *Config) { c.MaxRequestsPerMinute = 1 })

		p.Lookup(datasetKey(datasetIANATLDs))
		synctest.Wait()
		if got := hits("/tlds"); got != 1 {
			t.Fatalf("tld list fetches = %d, want 1", got)
		}

		// The bucket is empty, so the second dataset is dropped rather than fetched.
		key := datasetKey(datasetRDAPBootstrap)
		p.Lookup(key)
		synctest.Wait()
		if got := hits("/bootstrap"); got != 0 {
			t.Fatalf("bootstrap fetches = %d, want 0 while the bucket is empty", got)
		}
		if _, state := p.Lookup(key); state != StatePending {
			t.Fatalf("state = %q, want pending: a dropped fetch leaves no entry", state)
		}
		synctest.Wait()

		time.Sleep(time.Minute)
		p.Lookup(key)
		synctest.Wait()
		if got := hits("/bootstrap"); got != 1 {
			t.Fatalf("bootstrap fetches = %d, want 1 once the bucket refills", got)
		}
	})
}

func TestRecordLookupStoresSummary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hits := fixtureHandler(t)
		p := newTestProvider(t, h, nil)
		seedBootstrapAt(t, p, testOrigin+"/rdap/")

		if _, _, state := p.RDAPDomain("example.se"); state != StatePending {
			t.Fatalf("state = %q, want pending on a cache miss", state)
		}
		synctest.Wait()
		summary, fetchedAt, state := p.RDAPDomain("EXAMPLE.SE.")
		if state != StateFresh {
			t.Fatalf("state = %q, want fresh once the record is stored", state)
		}
		if fetchedAt.IsZero() {
			t.Error("fetch time = zero, want the time the record was stored")
		}
		if summary == nil || summary.Registrar == "" {
			t.Fatalf("summary = %+v, want a parsed record for the normalized name", summary)
		}
		if got := hits("/rdap/domain/example.se"); got != 1 {
			t.Fatalf("record fetches = %d, want 1", got)
		}
		if status := p.Status(); status.CachedRecords != 1 {
			t.Fatalf("cached_records = %d, want 1", status.CachedRecords)
		}
	})
}

func TestRecordLookupWithoutBootstrapEntryNeverFetches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hits := fixtureHandler(t)
		p := newTestProvider(t, h, nil)
		seedBootstrapAt(t, p, testOrigin+"/rdap/")

		if _, _, state := p.RDAPDomain("example.com"); state != StateUnavailable {
			t.Fatalf("state = %q, want unavailable when no registry serves the TLD", state)
		}
		synctest.Wait()
		if got := hits("/rdap/domain/example.com"); got != 0 {
			t.Fatalf("fetches = %d, want 0", got)
		}
	})
}

func TestEvictionCapsRecordsAndKeepsDatasets(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.MaxCachedRecords = 2
	p := New(cfg)
	p.store(datasetKey(datasetIANATLDs), kindDataset, Item{Value: &TLDList{}, FetchedAt: p.now()}, "", "")
	for _, name := range []string{"a.se", "b.se", "c.se"} {
		p.store(RDAPDomainKey(name), kindRecord, Item{Value: &RDAPDomainSummary{LDHName: name}, FetchedAt: p.now()}, "", "")
	}
	p.mu.Lock()
	records, entries := p.records, len(p.entries)
	p.mu.Unlock()
	if records != 2 {
		t.Fatalf("records = %d, want the cap of 2", records)
	}
	// The dataset survives eviction; the oldest record does not.
	if entries != 3 {
		t.Fatalf("entries = %d, want 2 records plus the pinned dataset", entries)
	}
	if _, ok := p.cachedValue(RDAPDomainKey("a.se")); ok {
		t.Error("the least recently used record was not evicted")
	}
	if _, ok := p.cachedValue(datasetKey(datasetIANATLDs)); !ok {
		t.Error("a dataset must never be evicted")
	}
}

func TestStartPrimesDatasetsAndStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hits := fixtureHandler(t)
		p := New(testConfig(h))

		ctx, cancel := context.WithCancel(t.Context())
		p.Start(ctx)
		synctest.Wait()
		if hits("/tlds") != 1 || hits("/bootstrap") != 1 {
			t.Fatalf("fetches = %d/%d, want one each at startup", hits("/tlds"), hits("/bootstrap"))
		}

		status := p.Status()
		if len(status.Datasets) != 2 {
			t.Fatalf("status datasets = %+v, want both", status.Datasets)
		}
		for _, ds := range status.Datasets {
			if ds.State != string(StateFresh) || ds.FetchedAt == nil || ds.Entries == 0 {
				t.Errorf("dataset %s = %+v, want a fresh loaded entry", ds.Name, ds)
			}
		}
		if status.Datasets[0].Version != "2026090700" {
			t.Errorf("tld list version = %q, want the file serial", status.Datasets[0].Version)
		}

		cancel()
		synctest.Wait()
		// After shutdown the worker is gone, so nothing new is fetched.
		time.Sleep(48 * time.Hour)
		p.Lookup(datasetKey(datasetIANATLDs))
		synctest.Wait()
		if got := hits("/tlds"); got != 1 {
			t.Fatalf("fetches after cancel = %d, want 1", got)
		}
	})
}

func TestStartOnDisabledProviderDoesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hits := fixtureHandler(t)
		cfg := testConfig(h)
		cfg.Enabled = false
		p := New(cfg)
		p.Start(t.Context())
		synctest.Wait()
		if got := hits("/tlds"); got != 0 {
			t.Fatalf("fetches = %d, want 0 while disabled", got)
		}
	})
}
