package nameserver

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/packet"
)

// QueryCacheMaxEntries caps the number of cached DNS responses per nameserver
// address. When the limit is reached, the oldest entries are evicted. 0 means
// unbounded (not recommended for long-lived server processes).
var QueryCacheMaxEntries = 256

type queryCache struct {
	mu           sync.Mutex
	data         map[string]*packet.Packet
	order        []string // FIFO insertion order for bounded eviction
	met          *cacheMetrics
	inflight     map[string]*inflightQuery
	observers    map[*cacheMetrics]struct{}
	onWaiterJoin func() // optional; called without lock when a waiter joins an existing inflight entry
	// unlogged are the imported malformed entries no run has logged yet.
	unlogged map[string]bool
}

type errorCache struct {
	mu   sync.Mutex
	data map[string]time.Time
	met  *cacheMetrics
}

type cacheMetrics struct {
	hits      uint64
	misses    uint64
	evictions uint64
}

// CacheMetrics exposes aggregate cache hit/miss/eviction counters.
type CacheMetrics struct {
	// Hits is the number of cache hits observed.
	Hits uint64
	// Misses is the number of cache misses observed.
	Misses uint64
	// Evictions is the number of cached entries evicted.
	Evictions uint64
}

func (m *cacheMetrics) hit() {
	if m == nil {
		return
	}
	atomic.AddUint64(&m.hits, 1)
}

func (m *cacheMetrics) miss() {
	if m == nil {
		return
	}
	atomic.AddUint64(&m.misses, 1)
}

func (m *cacheMetrics) evict(n int) {
	if m == nil || n <= 0 {
		return
	}
	atomic.AddUint64(&m.evictions, uint64(n))
}

func (m *cacheMetrics) snapshot() CacheMetrics {
	if m == nil {
		return CacheMetrics{}
	}
	return CacheMetrics{
		Hits:      atomic.LoadUint64(&m.hits),
		Misses:    atomic.LoadUint64(&m.misses),
		Evictions: atomic.LoadUint64(&m.evictions),
	}
}

// reset zeroes the counters field by field. A whole-struct assignment would
// race with the atomic loads in snapshot.
func (m *cacheMetrics) reset() {
	if m == nil {
		return
	}
	atomic.StoreUint64(&m.hits, 0)
	atomic.StoreUint64(&m.misses, 0)
	atomic.StoreUint64(&m.evictions, 0)
}

func (c *errorCache) shouldSkip(key string) (bool, time.Duration) {
	if c == nil {
		return false, 0
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.observeMissLocked()
		return false, 0
	}
	expiry, ok := c.data[key]
	if !ok {
		c.observeMissLocked()
		return false, 0
	}
	if now.After(expiry) {
		delete(c.data, key)
		c.observeEvictLocked(1)
		c.observeMissLocked()
		return false, 0
	}
	c.observeHitLocked()
	return true, expiry.Sub(now)
}

func (c *errorCache) set(key string, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.data = map[string]time.Time{}
	}
	now := time.Now()
	// Sweep expired entries opportunistically: the wide cache key admits
	// many distinct entries per address, and stale ones are otherwise only
	// reaped lazily on shouldSkip lookups for that exact key.
	evicted := 0
	for k, expiry := range c.data {
		if now.After(expiry) {
			delete(c.data, k)
			evicted++
		}
	}
	if evicted > 0 {
		c.observeEvictLocked(evicted)
	}
	c.data[key] = now.Add(ttl)
}

func (c *errorCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.observeEvictLocked(len(c.data))
	c.data = map[string]time.Time{}
	c.mu.Unlock()
}

func (c *queryCache) get(key string) (*packet.Packet, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.observeMissLocked()
		return nil, false
	}
	value, ok := c.data[key]
	if ok {
		c.observeHitLocked()
	} else {
		c.observeMissLocked()
	}
	return value, ok
}

// markUnlogged notes an imported malformed entry, logged by the first read.
func (c *queryCache) markUnlogged(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unlogged == nil {
		c.unlogged = map[string]bool{}
	}
	c.unlogged[key] = true
}

// takeUnlogged reports once that key is an imported malformed entry.
func (c *queryCache) takeUnlogged(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ok := c.unlogged[key]
	delete(c.unlogged, key)
	return ok
}

func (c *queryCache) has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.data[key]
	return ok
}

func (c *queryCache) set(key string, value *packet.Packet) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		c.data = map[string]*packet.Packet{}
	}
	if _, exists := c.data[key]; !exists {
		c.order = append(c.order, key)
	}
	c.data[key] = value

	// Evict oldest entries if over the cap.
	if max := QueryCacheMaxEntries; max > 0 && len(c.data) > max {
		drop := len(c.data) - max
		for i := 0; i < drop && i < len(c.order); i++ {
			oldKey := c.order[i]
			delete(c.data, oldKey)
		}
		c.order = c.order[drop:]
		c.observeEvictLocked(drop)
	}
}

// remove deletes the entry of key.
func (c *queryCache) remove(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.data[key]; !ok {
		return
	}
	delete(c.data, key)
	c.order = slices.DeleteFunc(c.order, func(k string) bool { return k == key })
}

func (c *queryCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.observeEvictLocked(len(c.data))
	c.data = map[string]*packet.Packet{}
	c.order = nil
	c.inflight = map[string]*inflightQuery{}
	c.mu.Unlock()
}

// clearData evicts cached packets but keeps the inflight map so concurrent
// query coalescing continues to work.
func (c *queryCache) clearData() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.observeEvictLocked(len(c.data))
	c.data = map[string]*packet.Packet{}
	c.order = nil
	c.mu.Unlock()
}

func (c *queryCache) addObserver(observer *cacheMetrics) {
	if c == nil || observer == nil {
		return
	}
	c.mu.Lock()
	if c.observers == nil {
		c.observers = map[*cacheMetrics]struct{}{}
	}
	c.observers[observer] = struct{}{}
	c.mu.Unlock()
}

func (c *queryCache) removeObserver(observer *cacheMetrics) {
	if c == nil || observer == nil {
		return
	}
	c.mu.Lock()
	delete(c.observers, observer)
	c.mu.Unlock()
}

func (c *queryCache) observeHitLocked() {
	if c.met != nil {
		c.met.hit()
	}
	for observer := range c.observers {
		observer.hit()
	}
}

func (c *queryCache) observeMissLocked() {
	if c.met != nil {
		c.met.miss()
	}
	for observer := range c.observers {
		observer.miss()
	}
}

func (c *queryCache) observeEvictLocked(n int) {
	if c.met != nil {
		c.met.evict(n)
	}
	for observer := range c.observers {
		observer.evict(n)
	}
}

func (c *errorCache) observeHitLocked() {
	if c.met != nil {
		c.met.hit()
	}
}

func (c *errorCache) observeMissLocked() {
	if c.met != nil {
		c.met.miss()
	}
}

func (c *errorCache) observeEvictLocked(n int) {
	if c.met != nil {
		c.met.evict(n)
	}
}

type inflightQuery struct {
	done      chan struct{}
	resp      *packet.Packet
	err       error
	abandoned bool
}

func (c *queryCache) waitOrRegister(key string) (*inflightQuery, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	if c.inflight == nil {
		c.inflight = map[string]*inflightQuery{}
	}
	if inflight, ok := c.inflight[key]; ok {
		hook := c.onWaiterJoin
		c.mu.Unlock()
		if hook != nil {
			hook()
		}
		return inflight, true
	}
	inflight := &inflightQuery{done: make(chan struct{})}
	c.inflight[key] = inflight
	c.mu.Unlock()
	return inflight, false
}

func (c *queryCache) finish(key string, resp *packet.Packet, err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	inflight := c.inflight[key]
	if inflight != nil {
		inflight.resp = resp
		inflight.err = err
		close(inflight.done)
		delete(c.inflight, key)
	}
	c.mu.Unlock()
}

// abandon wakes the waiters of a leader that panicked or was cancelled, so they retry.
func (c *queryCache) abandon(key string, inflight *inflightQuery) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[key] != inflight {
		return
	}
	inflight.abandoned = true
	close(inflight.done)
	delete(c.inflight, key)
}

// runCache is one run's view of the query cache of an address.
type runCache struct {
	*queryCache // responses, shared with other runs

	failures queryCache // nil entries of queries this run got no response to
}

// get returns the run's own failure before a shared response.
func (c *runCache) get(key string) (*packet.Packet, bool) {
	if c.failures.has(key) {
		return c.failures.get(key)
	}
	return c.queryCache.get(key)
}

// set shares a response with other runs and keeps a nil value in this run.
func (c *runCache) set(key string, value *packet.Packet) {
	if value == nil {
		c.failures.set(key, nil)
		return
	}
	c.queryCache.set(key, value)
	c.failures.remove(key)
}

type delegation struct {
	authority  []dns.RR
	additional []dns.RR
}

// DSData represents parameters for a fake DS record.
type DSData struct {
	// KeyTag is the DS key tag value.
	KeyTag uint16
	// Algorithm is the DNSSEC algorithm number.
	Algorithm uint8
	// DigestType is the DS digest type number.
	DigestType uint8
	// Digest is the uppercase hexadecimal digest text.
	Digest string
}

type nsState struct {
	cache           *runCache
	errorCache      *errorCache
	reachability    *reachabilityCache
	concurrencyCap  *nameserverConcurrencyCap
	fakeDelegations map[string]delegation
	fakeDS          map[string][]dns.RR
	blacklisted     map[bool]bool
	fastFail        fastFailTracker
	latency         latencyTracker
	queryFunc       func(ctx context.Context, name string, qtype string, qclass string, opts *QueryOptions) (packet.Packet, error)
	axfrFunc        func(ctx context.Context, domain string, callback func(dns.RR) bool, class string) error
	// blockLogged holds the keys NON_GLOBAL_QUERY_BLOCKED was logged for.
	blockLogged sync.Map
}

// CacheStore keeps nameserver objects and per-address query/error caches.
type CacheStore struct {
	mu                sync.Mutex
	objectCache       map[string]map[string]*Nameserver
	cacheByAddress    map[string]*queryCache
	runCacheByAddr    map[string]*runCache // never shared, unlike cacheByAddress
	errorCacheByAddr  map[string]*errorCache
	concurrencyByAddr map[string]*nameserverConcurrencyCap
	observedQueries   map[string]*queryCache
	addrLastAccess    map[string]time.Time // when each address was last used
	warmAddrTTL       time.Duration        // evict addresses idle longer than this
	sharedParent      *CacheStore
	reachability      *reachabilityCache
	queryMetrics      cacheMetrics
	errorMetrics      cacheMetrics
	queryTimes        map[string][]time.Duration
	queryTimeouts     map[string]int
	queryRefused      map[string]int
	axfrMu            sync.Mutex
	axfrCache         map[string]*axfrRecord
	limits            *runLimits
	misses            []cacheMiss     // queries no_network stopped
	cancelled         map[string]bool // questions of queries cancelled before an answer
}

// NewCacheStore creates an empty nameserver cache store.
func NewCacheStore() *CacheStore {
	return &CacheStore{
		objectCache:       map[string]map[string]*Nameserver{},
		cacheByAddress:    map[string]*queryCache{},
		runCacheByAddr:    map[string]*runCache{},
		errorCacheByAddr:  map[string]*errorCache{},
		concurrencyByAddr: map[string]*nameserverConcurrencyCap{},
		observedQueries:   map[string]*queryCache{},
		addrLastAccess:    map[string]time.Time{},
		reachability:      newReachabilityCache(),
		queryTimes:        map[string][]time.Duration{},
		queryTimeouts:     map[string]int{},
		queryRefused:      map[string]int{},
		limits:            newRunLimits(),
	}
}

// SetWarmAddrTTL sets the maximum idle time for warmed addresses. Addresses
// not accessed within this duration are evicted during MergeWarmDataFrom.
func (c *CacheStore) SetWarmAddrTTL(ttl time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.warmAddrTTL = ttl
	c.mu.Unlock()
}

// RecordQueryTime appends a query duration for the given nameserver key.
func (c *CacheStore) RecordQueryTime(key string, d time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.queryTimes[key] = append(c.queryTimes[key], d)
	c.mu.Unlock()
}

// QueryTimings returns a copy of the accumulated per-nameserver query times.
func (c *CacheStore) QueryTimings() map[string][]time.Duration {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string][]time.Duration, len(c.queryTimes))
	for k, v := range c.queryTimes {
		cp := make([]time.Duration, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

// RecordQueryTimeout counts a timed-out query, kept apart from queryTimes so
// the waited budget never pollutes response-time statistics.
func (c *CacheStore) RecordQueryTimeout(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.queryTimeouts == nil {
		c.queryTimeouts = map[string]int{}
	}
	c.queryTimeouts[key]++
	c.mu.Unlock()
}

// QueryTimeouts returns a copy of the per-nameserver timed-out query counts.
func (c *CacheStore) QueryTimeouts() map[string]int {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int, len(c.queryTimeouts))
	for k, v := range c.queryTimeouts {
		out[k] = v
	}
	return out
}

// RecordQueryRefused counts a REFUSED response, run-local like the timeouts.
func (c *CacheStore) RecordQueryRefused(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.queryRefused == nil {
		c.queryRefused = map[string]int{}
	}
	c.queryRefused[key]++
	c.mu.Unlock()
}

type cacheMiss struct{ server, key string }

// recordMiss keeps a query that no_network stopped, unless ctx is CacheOnly.
func (c *CacheStore) recordMiss(ctx context.Context, server, key string) {
	if c == nil || ctx.Value(cacheOnlyKey{}) != nil {
		return
	}
	c.mu.Lock()
	c.misses = append(c.misses, cacheMiss{server, key})
	c.mu.Unlock()
}

// recordCancelled keeps the question of a query cancelled before an answer.
func (c *CacheStore) recordCancelled(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.cancelled == nil {
		c.cancelled = map[string]bool{}
	}
	c.cancelled[key] = true
	c.mu.Unlock()
}

// RecordCancelled keeps a question with default query options that a cancelled lookup left unanswered.
func (c *CacheStore) RecordCancelled(name string, qtype string, qclass string) {
	if key, _, _, err := buildCacheKey(name, qtype, qclass, nil); err == nil {
		c.recordCancelled(key)
	}
}

// queryCachesLocked returns the shared caches and the run's failures. Must be called with c.mu held.
func (c *CacheStore) queryCachesLocked() []*queryCache {
	caches := slices.Collect(maps.Values(c.cacheByAddress))
	for _, run := range c.runCacheByAddr {
		caches = append(caches, &run.failures)
	}
	return caches
}

// CancelledKeys returns the cancelled questions no address has cached, sorted.
func (c *CacheStore) CancelledKeys() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	keys := slices.Sorted(maps.Keys(c.cancelled))
	caches := c.queryCachesLocked()
	c.mu.Unlock()
	return slices.DeleteFunc(keys, func(key string) bool {
		return slices.ContainsFunc(caches, func(q *queryCache) bool { return q.has(key) })
	})
}

// ImportCancelledKeys adds the questions a saved run cancelled.
func (c *CacheStore) ImportCancelledKeys(keys []string) {
	for _, key := range keys {
		c.recordCancelled(key)
	}
}

// Misses returns the queries no_network stopped whose question no address has cached and the saved run did not cancel, sorted, without duplicates.
func (c *CacheStore) Misses() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	misses := slices.Clone(c.misses)
	caches := c.queryCachesLocked()
	cancelled := maps.Clone(c.cancelled)
	c.mu.Unlock()
	var out []string
	for _, m := range misses {
		if !cancelled[m.key] && !slices.ContainsFunc(caches, func(q *queryCache) bool { return q.has(m.key) }) {
			out = append(out, m.server+" "+m.key)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Referral returns a referral cached at one of addresses to the deepest cut strictly above name.
func (c *CacheStore) Referral(addresses []string, name dnsname.Name) (packet.Packet, bool) {
	var best packet.Packet
	depth := 0
	for _, address := range addresses {
		c.mu.Lock()
		cache := c.cacheByAddress[address]
		c.mu.Unlock()
		if cache == nil {
			continue
		}
		cache.mu.Lock()
		for _, key := range slices.Sorted(maps.Keys(cache.data)) {
			p := cache.data[key]
			if p == nil || p.Type() != "referral" {
				continue
			}
			cut := dnsname.New(p.GetRecords("NS", "authority")[0].Header().Name)
			n := len(cut.Labels())
			if n > depth && n < len(name.Labels()) && cut.Common(name) == n {
				best, depth = *p, n
			}
		}
		cache.mu.Unlock()
	}
	return best, depth > 0
}

// QueryRefused returns a copy of the per-nameserver REFUSED response counts.
func (c *CacheStore) QueryRefused() map[string]int {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int, len(c.queryRefused))
	for k, v := range c.queryRefused {
		out[k] = v
	}
	return out
}

// touchAddrLocked updates the last-access time for addr. Must be called with
// c.mu held.
func (c *CacheStore) touchAddrLocked(addr string) {
	if c.addrLastAccess != nil {
		c.addrLastAccess[addr] = time.Now()
	}
}

func (c *CacheStore) cacheForAddress(addr string) *queryCache {
	cache, _ := c.cacheForAddressWithStatus(addr)
	return cache
}

func (c *CacheStore) cacheForAddressWithStatus(addr string) (*queryCache, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	if cache := c.cacheByAddress[addr]; cache != nil {
		c.touchAddrLocked(addr)
		c.mu.Unlock()
		return cache, false
	}
	parent := c.sharedParent
	c.mu.Unlock()

	var parentCache *queryCache
	if parent != nil {
		parentCache = parent.cacheForAddress(addr)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if cache := c.cacheByAddress[addr]; cache != nil {
		c.touchAddrLocked(addr)
		return cache, false
	}
	if parentCache != nil {
		parentCache.addObserver(&c.queryMetrics)
		c.cacheByAddress[addr] = parentCache
		c.observedQueries[addr] = parentCache
		c.touchAddrLocked(addr)
		return parentCache, false
	}
	cache := &queryCache{data: map[string]*packet.Packet{}, met: &c.queryMetrics}
	c.cacheByAddress[addr] = cache
	c.touchAddrLocked(addr)
	return cache, true
}

// runCacheForAddress returns the run's view of the query cache for addr and
// whether that query cache is new.
func (c *CacheStore) runCacheForAddress(addr string) (*runCache, bool) {
	shared, created := c.cacheForAddressWithStatus(addr)
	c.mu.Lock()
	defer c.mu.Unlock()
	run := c.runCacheByAddr[addr]
	if run == nil {
		run = &runCache{queryCache: shared, failures: queryCache{met: &c.queryMetrics}}
		c.runCacheByAddr[addr] = run
	}
	return run, created
}

// errorCacheForAddress returns a per-store error cache. The error cache
// is intentionally not shared via the parent chain: a transient failure
// in one run must not blackout the address for concurrent or future runs.
func (c *CacheStore) errorCacheForAddress(addr string) *errorCache {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cache := c.errorCacheByAddr[addr]; cache != nil {
		c.touchAddrLocked(addr)
		return cache
	}
	cache := &errorCache{data: map[string]time.Time{}, met: &c.errorMetrics}
	c.errorCacheByAddr[addr] = cache
	c.touchAddrLocked(addr)
	return cache
}

func (c *CacheStore) concurrencyCapForAddress(addr string) *nameserverConcurrencyCap {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if cap := c.concurrencyByAddr[addr]; cap != nil {
		c.mu.Unlock()
		return cap
	}
	parent := c.sharedParent
	c.mu.Unlock()

	var parentCap *nameserverConcurrencyCap
	if parent != nil {
		parentCap = parent.concurrencyCapForAddress(addr)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if cap := c.concurrencyByAddr[addr]; cap != nil {
		return cap
	}
	if parentCap != nil {
		c.concurrencyByAddr[addr] = parentCap
		return parentCap
	}
	cap := &nameserverConcurrencyCap{}
	c.concurrencyByAddr[addr] = cap
	return cap
}

func (c *CacheStore) cachedNameserver(nameKey string, addr string) *Nameserver {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	byName := c.objectCache[nameKey]
	if byName == nil {
		return nil
	}
	return byName[addr]
}

func (c *CacheStore) storeNameserver(nameKey string, addr string, ns *Nameserver) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.objectCache[nameKey] == nil {
		c.objectCache[nameKey] = map[string]*Nameserver{}
	}
	c.objectCache[nameKey][addr] = ns
}

// SnapshotForRun returns a run-local cache store that reuses warmed query/error
// caches from c while starting with an empty nameserver object cache.
func (c *CacheStore) SnapshotForRun() *CacheStore {
	if c == nil {
		return NewCacheStore()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snapshot := &CacheStore{
		objectCache:       map[string]map[string]*Nameserver{},
		cacheByAddress:    make(map[string]*queryCache, len(c.cacheByAddress)),
		runCacheByAddr:    map[string]*runCache{},
		errorCacheByAddr:  map[string]*errorCache{},
		concurrencyByAddr: make(map[string]*nameserverConcurrencyCap, len(c.concurrencyByAddr)),
		observedQueries:   map[string]*queryCache{},
		addrLastAccess:    map[string]time.Time{},
		sharedParent:      c,
		// Deliberately a fresh cache, not the parent's: a hard network error
		// in one run must not blackout the address for concurrent or future
		// runs. Warmed query data is shared, derived failure state is not.
		reachability:  newReachabilityCache(),
		queryTimes:    map[string][]time.Duration{},
		queryTimeouts: map[string]int{},
		queryRefused:  map[string]int{},
		limits:        newRunLimits(),
	}
	return snapshot
}

// DetachSharedMetricObservers stops forwarding shared-parent cache metrics into
// this store. It should be called when a SnapshotForRun-derived store is no
// longer in use.
func (c *CacheStore) DetachSharedMetricObservers() {
	if c == nil {
		return
	}
	c.mu.Lock()
	queryObservers := make([]*queryCache, 0, len(c.observedQueries))
	for _, cache := range c.observedQueries {
		queryObservers = append(queryObservers, cache)
	}
	c.observedQueries = map[string]*queryCache{}
	c.mu.Unlock()

	for _, cache := range queryObservers {
		cache.removeObserver(&c.queryMetrics)
	}
}

// MergeWarmDataFrom merges warmed query caches and concurrency caps from
// other into c. Error caches are intentionally NOT merged: they reflect
// transient run-local failures and must not poison subsequent runs. The
// reachability cache is not merged either, and for the same reason.
//
// Nameserver object instances are also not merged to avoid sharing
// mutable adaptation state across runs. Before merging, addresses in c
// that have not been accessed within warmAddrTTL are evicted.
func (c *CacheStore) MergeWarmDataFrom(other *CacheStore) {
	if c == nil || other == nil || c == other {
		return
	}

	other.mu.Lock()
	queryByAddress := make(map[string]*queryCache, len(other.cacheByAddress))
	maps.Copy(queryByAddress, other.cacheByAddress)
	concurrencyByAddress := make(map[string]*nameserverConcurrencyCap, len(other.concurrencyByAddr))
	maps.Copy(concurrencyByAddress, other.concurrencyByAddr)
	otherAccess := make(map[string]time.Time, len(other.addrLastAccess))
	maps.Copy(otherAccess, other.addrLastAccess)
	other.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	for addr, t := range otherAccess {
		if existing, ok := c.addrLastAccess[addr]; !ok || t.After(existing) {
			c.addrLastAccess[addr] = t
		}
	}

	c.evictStaleAddrsLocked()

	for addr, cache := range queryByAddress {
		if cache == nil {
			continue
		}
		if _, ok := c.cacheByAddress[addr]; ok {
			continue
		}
		cache.mu.Lock()
		cache.met = &c.queryMetrics
		cache.mu.Unlock()
		c.cacheByAddress[addr] = cache
		if _, ok := c.addrLastAccess[addr]; !ok {
			c.addrLastAccess[addr] = time.Now()
		}
	}
	for addr, cap := range concurrencyByAddress {
		if cap == nil {
			continue
		}
		if _, ok := c.concurrencyByAddr[addr]; ok {
			continue
		}
		c.concurrencyByAddr[addr] = cap
	}
}

// evictStaleAddrsLocked clears cached packet data from addresses that haven't
// been accessed within warmAddrTTL. The cache structures themselves are kept
// alive so inflight coalescing and concurrency caps continue to work across
// concurrent snapshots. Must be called with c.mu held.
func (c *CacheStore) evictStaleAddrsLocked() {
	if c.warmAddrTTL <= 0 || len(c.addrLastAccess) == 0 {
		return
	}
	cutoff := time.Now().Add(-c.warmAddrTTL)
	for addr, lastAccess := range c.addrLastAccess {
		if lastAccess.Before(cutoff) {
			if cache := c.cacheByAddress[addr]; cache != nil {
				cache.clearData()
			}
			if cache := c.errorCacheByAddr[addr]; cache != nil {
				cache.clear()
			}
			delete(c.addrLastAccess, addr)
		}
	}
}

// Empty clears nameserver object caches and query caches. The reachability
// cache is left alone: it is owner-scoped policy, not cached response data.
func (c *CacheStore) Empty() {
	if c == nil {
		return
	}
	c.mu.Lock()
	for _, cache := range c.queryCachesLocked() {
		cache.clear()
	}
	for _, cache := range c.errorCacheByAddr {
		cache.clear()
	}
	c.cacheByAddress = map[string]*queryCache{}
	c.runCacheByAddr = map[string]*runCache{}
	c.errorCacheByAddr = map[string]*errorCache{}
	c.objectCache = map[string]map[string]*Nameserver{}
	c.addrLastAccess = map[string]time.Time{}
	c.mu.Unlock()
}

// QueryMetrics returns aggregated metrics for query caches.
func (c *CacheStore) QueryMetrics() CacheMetrics {
	if c == nil {
		return CacheMetrics{}
	}
	return c.queryMetrics.snapshot()
}

// ErrorMetrics returns aggregated metrics for error caches.
func (c *CacheStore) ErrorMetrics() CacheMetrics {
	if c == nil {
		return CacheMetrics{}
	}
	return c.errorMetrics.snapshot()
}

// ReachabilityMetrics returns metrics for the reachability backoff cache.
func (c *CacheStore) ReachabilityMetrics() CacheMetrics {
	if c == nil {
		return CacheMetrics{}
	}
	return c.reachability.metrics()
}

// reachabilityBackoff returns the store's backoff cache. The field is set at
// construction and never reassigned, so no lock is needed.
func (c *CacheStore) reachabilityBackoff() *reachabilityCache {
	if c == nil {
		return nil
	}
	return c.reachability
}

// AddressCacheCount returns the number of per-address query caches accessible
// from c, including those inherited from the parent chain.
func (c *CacheStore) AddressCacheCount() int {
	if c == nil {
		return 0
	}
	seen := map[string]bool{}
	for cur := c; cur != nil; {
		cur.mu.Lock()
		for addr := range cur.cacheByAddress {
			seen[addr] = true
		}
		parent := cur.sharedParent
		cur.mu.Unlock()
		cur = parent
	}
	return len(seen)
}

// ErrorCacheCount returns the number of per-address error caches accessible
// from c, including those inherited from the parent chain.
func (c *CacheStore) ErrorCacheCount() int {
	if c == nil {
		return 0
	}
	seen := map[string]bool{}
	for cur := c; cur != nil; {
		cur.mu.Lock()
		for addr := range cur.errorCacheByAddr {
			seen[addr] = true
		}
		parent := cur.sharedParent
		cur.mu.Unlock()
		cur = parent
	}
	return len(seen)
}

// NameserverObjectCount returns the number of cached nameserver objects held by c
// (does not include parent chain - object caches are per-run only).
func (c *CacheStore) NameserverObjectCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, byAddr := range c.objectCache {
		total += len(byAddr)
	}
	return total
}

// SetWaiterJoinHookForAddr installs a hook that is called (without lock) each
// time waitOrRegister finds an existing inflight entry for the query cache
// associated with addr. Intended for use in tests to detect inflight coalescing.
func (c *CacheStore) SetWaiterJoinHookForAddr(addr string, f func()) {
	qc := c.cacheForAddress(addr)
	if qc == nil {
		return
	}
	qc.mu.Lock()
	qc.onWaiterJoin = f
	qc.mu.Unlock()
}

func (ns *Nameserver) ensureState() {
	if ns == nil || ns.state != nil {
		return
	}
	cache := ns.cache
	if cache == nil {
		panic("nameserver: ensureState on a Nameserver with nil cache; construct via NewWithContext or NewWithCache")
	}
	addrKey := ns.Address.String()
	queryCache, _ := cache.runCacheForAddress(addrKey)
	ns.state = &nsState{
		cache:           queryCache,
		errorCache:      cache.errorCacheForAddress(addrKey),
		reachability:    cache.reachabilityBackoff(),
		concurrencyCap:  cache.concurrencyCapForAddress(addrKey),
		fakeDelegations: map[string]delegation{},
		fakeDS:          map[string][]dns.RR{},
		blacklisted:     map[bool]bool{},
	}
}

// SetQueryHook overrides the network query path (useful for tests).
func (ns *Nameserver) SetQueryHook(hook func(ctx context.Context, name string, qtype string, qclass string, opts *QueryOptions) (packet.Packet, error)) {
	if ns == nil {
		return
	}
	ns.ensureState()
	ns.state.queryFunc = hook
}

// SetAXFRHook overrides the AXFR network path (useful for tests).
func (ns *Nameserver) SetAXFRHook(hook func(ctx context.Context, domain string, callback func(dns.RR) bool, class string) error) {
	if ns == nil {
		return
	}
	ns.ensureState()
	ns.state.axfrFunc = hook
}
