package recursor

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/internal/parallel"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
)

var recurseCacheMaxEntries = 10000

// Recurse performs a recursive lookup using root servers.
func (r *Recursor) Recurse(ctx context.Context, name string, qtype string, qclass string) (packet.Packet, error) {
	return r.recurseWithNameservers(withBudget(ctx, name), name, qtype, qclass, nil)
}

// RecurseWithNameservers performs a recursive lookup using a specific nameserver set.
func (r *Recursor) RecurseWithNameservers(ctx context.Context, name string, qtype string, qclass string, ns []nameserver.Nameserver) (packet.Packet, error) {
	return r.recurseWithNameservers(withBudget(ctx, name), name, qtype, qclass, ns)
}

// Parent resolves the parent zone name for a domain.
func (r *Recursor) Parent(ctx context.Context, name string) (string, packet.Packet, error) {
	ctx = withBudget(ctx, name)
	nameObj := dnsname.New(name)
	if nameObj.String() == "." {
		return ".", packet.Packet{}, nil
	}

	root, err := r.RootServers(ctx)
	if err != nil {
		return "", packet.Packet{}, err
	}

	queryers := make([]queryer, 0, len(root))
	for _, server := range root {
		queryers = append(queryers, server)
	}

	state := &recurseState{
		ns:            queryers,
		atRoot:        true,
		skipReferrals: true,
	}

	resp, state, err := r.recurse(ctx, nameObj.String(), "SOA", "IN", state)
	if err != nil {
		return "", resp, err
	}
	if len(state.trace) == 0 {
		if len(nameObj.Labels()) == 1 {
			if nextHigher, ok := nameObj.NextHigher(); ok {
				return nextHigher.String(), resp, nil
			}
		}
		return "", resp, nil
	}

	pname := state.trace[0].zoneName
	pnameObj := dnsname.New(pname)
	// The server that answered holds the deepest zone covering the name.
	probeSource := state.answerSource
	if strings.EqualFold(pnameObj.String(), nameObj.String()) {
		// The name is a zone of its own, so its servers hold nothing above it;
		// the server that delegated to it does.
		probeSource = state.trace[0].source
		if len(state.trace) > 1 {
			pname = state.trace[1].zoneName
			pnameObj = dnsname.New(pname)
		} else if nextHigher, ok := nameObj.NextHigher(); ok {
			// When the trace only contains the child zone itself, fall
			// back to next higher.
			pname = nextHigher.String()
			pnameObj = nextHigher
		}
	}

	// A zone between the last delegation and the name is invisible to the walk
	// when the same servers serve both, so no referral is traversed. Ask for the
	// intermediate SOA to find it, and ask a server that holds the zone above.
	if nextHigher, ok := nameObj.NextHigher(); ok {
		if !strings.EqualFold(nextHigher.String(), pnameObj.String()) {
			source := probeSource
			if source == nil {
				source = state.trace[0].source
			}
			if source != nil {
				pp, err := ask(ctx, nil, source, nextHigher.String(), "SOA", "IN")
				if err == nil && pp.Msg != nil && pp.AA() {
					if soa := firstSOAOwner(pp); soa != "" {
						pname = soa
					}
				}
			}
		}
	}

	return pname, resp, nil
}

// GetAddressesFor resolves A and AAAA addresses for a nameserver name.
func (r *Recursor) GetAddressesFor(ctx context.Context, name string) ([]netip.Addr, error) {
	ctx = withBudget(ctx, name)
	res, err := r.getAddressesFor(ctx, name, "", &recurseState{causes: &loopCauses{}})
	r.recordOutcome(ctx, name, res, err)
	return res.addrs, err
}

func cloneInProgressMap(src map[string]map[string]bool) map[string]map[string]bool {
	if src == nil {
		return map[string]map[string]bool{}
	}
	dst := make(map[string]map[string]bool, len(src))
	for key, inner := range src {
		copied := make(map[string]bool, len(inner))
		maps.Copy(copied, inner)
		dst[key] = copied
	}
	return dst
}

func cloneGlueMap(src map[string]map[netip.Addr]bool) map[string]map[netip.Addr]bool {
	if src == nil {
		return map[string]map[netip.Addr]bool{}
	}
	dst := make(map[string]map[netip.Addr]bool, len(src))
	for key, inner := range src {
		copied := make(map[netip.Addr]bool, len(inner))
		maps.Copy(copied, inner)
		dst[key] = copied
	}
	return dst
}

func mergeInProgressMaps(dst map[string]map[string]bool, src map[string]map[string]bool) {
	if dst == nil || src == nil {
		return
	}
	for key, inner := range src {
		if dst[key] == nil {
			dst[key] = map[string]bool{}
		}
		for innerKey := range inner {
			dst[key][innerKey] = true
		}
	}
}

func mergeGlueMaps(dst map[string]map[netip.Addr]bool, src map[string]map[netip.Addr]bool) {
	if dst == nil || src == nil {
		return
	}
	for key, inner := range src {
		if dst[key] == nil {
			dst[key] = map[netip.Addr]bool{}
		}
		for innerKey := range inner {
			dst[key][innerKey] = true
		}
	}
}

func snapshotStateMaps(state *recurseState) (map[string]map[string]bool, map[string]map[netip.Addr]bool) {
	if state == nil {
		return map[string]map[string]bool{}, map[string]map[netip.Addr]bool{}
	}
	state.ensureLock()
	state.lock()
	inProgress := cloneInProgressMap(state.inProgress)
	glue := cloneGlueMap(state.glue)
	state.unlock()
	return inProgress, glue
}

func (r *Recursor) getAddressesFor(ctx context.Context, name string, via string, state *recurseState) (addressLookup, error) {
	// A cancelled A walk leaves the AAAA walk unstarted.
	defer recordCancelled(ctx, name, "IN", "A", "AAAA")
	if state == nil {
		state = &recurseState{}
	}
	state.ensureLock()
	state.lock()
	if state.inProgress == nil {
		state.inProgress = map[string]map[string]bool{}
	}
	if state.glue == nil {
		state.glue = map[string]map[netip.Addr]bool{}
	}
	// CNAME hops so far, carried into the nested lookups.
	tcount := state.tcount
	state.unlock()
	key := strings.ToLower(dnsname.New(name).String())
	path := &namePath{name: key, parent: state.path}
	var aState, aaaaState *recurseState

	var pa, paaaa packet.Packet
	var err error

	parallelism := max(profile.FromContext(ctx).Resolver.Defaults.Parallel, 1)
	if profile.FromContext(ctx).Resolver.Defaults.Unordered || isUnorderedContext(ctx) {
		parallelism = 1
	}
	// A nested lookup shares the started names of its chain, so its two walks run in turn.
	if state.path != nil {
		parallelism = 1
	}
	if parallelism == 1 {
		pa, aState, err = r.recurseFromRoot(ctx, name, "A", "IN", func() *recurseState {
			return &recurseState{
				count:      state.count,
				tcount:     tcount,
				seen:       map[string]bool{},
				inProgress: state.inProgress,
				glue:       state.glue,
				mu:         state.mu,
				via:        via,
				path:       path,
				causes:     state.causes,
			}
		})
		if err != nil {
			return addressLookup{}, err
		}
		if pa.NoSuchName() {
			state.causes.record(key, "")
			return addressLookup{a: pa}, nil
		}
		paaaa, aaaaState, err = r.recurseFromRoot(ctx, name, "AAAA", "IN", func() *recurseState {
			return &recurseState{
				count:      state.count,
				tcount:     tcount,
				seen:       map[string]bool{},
				inProgress: state.inProgress,
				glue:       state.glue,
				mu:         state.mu,
				via:        via,
				path:       path,
				causes:     state.causes,
			}
		})
		if err != nil {
			return addressLookup{}, err
		}
	} else {
		type addrResult struct {
			resp  packet.Packet
			state *recurseState
		}
		baseInProgress, baseGlue := snapshotStateMaps(state)

		tasks := []parallel.Task[addrResult]{
			func(ctx context.Context) (addrResult, error) {
				resp, nextState, err := r.recurseFromRoot(ctx, name, "A", "IN", func() *recurseState {
					return &recurseState{
						count:      state.count,
						tcount:     tcount,
						seen:       map[string]bool{},
						inProgress: cloneInProgressMap(baseInProgress),
						glue:       cloneGlueMap(baseGlue),
						via:        via,
						path:       path,
						causes:     state.causes,
					}
				})
				return addrResult{resp: resp, state: nextState}, err
			},
			func(ctx context.Context) (addrResult, error) {
				resp, nextState, err := r.recurseFromRoot(ctx, name, "AAAA", "IN", func() *recurseState {
					return &recurseState{
						count:      state.count,
						tcount:     tcount,
						seen:       map[string]bool{},
						inProgress: cloneInProgressMap(baseInProgress),
						glue:       cloneGlueMap(baseGlue),
						via:        via,
						path:       path,
						causes:     state.causes,
					}
				})
				return addrResult{resp: resp, state: nextState}, err
			},
		}

		results := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: 2, CancelOnError: false})

		if results[0].Value.state != nil {
			srcInProgress, srcGlue := snapshotStateMaps(results[0].Value.state)
			state.lock()
			mergeInProgressMaps(state.inProgress, srcInProgress)
			mergeGlueMaps(state.glue, srcGlue)
			state.unlock()
		}
		if results[0].Err != nil {
			return addressLookup{}, results[0].Err
		}
		pa, aState = results[0].Value.resp, results[0].Value.state
		if pa.NoSuchName() {
			state.causes.record(key, "")
			return addressLookup{a: pa}, nil
		}

		if results[1].Value.state != nil {
			srcInProgress, srcGlue := snapshotStateMaps(results[1].Value.state)
			state.lock()
			mergeInProgressMaps(state.inProgress, srcInProgress)
			mergeGlueMaps(state.glue, srcGlue)
			state.unlock()
		}
		if results[1].Err != nil {
			return addressLookup{}, results[1].Err
		}
		paaaa, aaaaState = results[1].Value.resp, results[1].Value.state
	}

	var res []netip.Addr
	target := dnsname.New(name)
	cnames := map[string]bool{}
	collectCNAMEs(pa, target, cnames)
	collectCNAMEs(paaaa, target, cnames)

	res = append(res, collectAddresses(pa, target, cnames)...)
	res = append(res, collectAddresses(paaaa, target, cnames)...)
	out := addressLookup{addrs: nameserver.CapAddresses(ctx, key, res), a: pa, aaaa: paaaa}
	if len(out.addrs) == 0 {
		out.loop = lowest(walkLoop(pa, aState), walkLoop(paaaa, aaaaState))
		state.causes.record(key, out.loop)
	}
	return out, nil
}

// ClearCache clears the recursive cache.
func (r *Recursor) ClearCache() {
	r.cacheMu.Lock()
	r.recurseCache = map[string]map[string]map[string]*recurseCacheEntry{}
	r.recurseCount = 0
	r.referrals = nil
	r.cacheMu.Unlock()
}

// PrimeCacheError stores err so the next Recurse for (name, qtype, IN)
// against root returns it. For tests and saved-cache replay.
func (r *Recursor) PrimeCacheError(name, qtype string, err error) {
	if r == nil || err == nil {
		return
	}
	key := cacheNameKey(dnsname.New(name), nil)
	r.cacheStoreNegative(key, strings.ToUpper(qtype), "IN", err)
}

func (r *Recursor) recurseWithNameservers(ctx context.Context, name string, qtype string, qclass string, ns []nameserver.Nameserver) (resp packet.Packet, err error) {
	if qtype == "" {
		qtype = "A"
	}
	if qclass == "" {
		qclass = "IN"
	}
	qtype = strings.ToUpper(qtype)
	qclass = strings.ToUpper(qclass)

	nameObj := dnsname.New(name)
	key := cacheNameKey(nameObj, ns)
	runLog := logger.FromContext(ctx)
	if cached, cachedErr, ok := r.cacheLookup(key, qtype, qclass); ok {
		cached.Log = runLog
		return cached, cachedErr
	}
	if cached, cachedErr, cachedOK, inflight, wait := r.cacheLookupOrWaitOrRegister(key, qtype, qclass); wait {
		if ctx == nil {
			<-inflight.done
			if inflight.resp == nil {
				return packet.Packet{}, inflight.err
			}
			copyResp := *inflight.resp
			copyResp.Log = runLog
			return copyResp, inflight.err
		}
		select {
		case <-inflight.done:
			if inflight.resp == nil {
				return packet.Packet{}, inflight.err
			}
			copyResp := *inflight.resp
			copyResp.Log = runLog
			return copyResp, inflight.err
		case <-ctx.Done():
			return packet.Packet{}, ctx.Err()
		}
	} else if cachedOK {
		cached.Log = runLog
		return cached, cachedErr
	}
	defer func() {
		var infResp *packet.Packet
		if err == nil {
			copyResp := resp
			infResp = &copyResp
		}
		r.finishInflightLookup(key, qtype, qclass, infResp, err)
	}()

	if ns == nil {
		resp, _, err = r.recurseFromRoot(ctx, name, qtype, qclass, func() *recurseState { return &recurseState{} })
	} else {
		queryers := make([]queryer, 0, len(ns))
		for _, server := range ns {
			queryers = append(queryers, server)
		}
		resp, _, err = r.recurse(ctx, name, qtype, qclass, &recurseState{ns: queryers})
	}
	// A result cut short by the query budget is not cached.
	if budgetSpent(ctx) {
		if err != nil {
			return packet.Packet{}, err
		}
		resp.Log = runLog
		return resp, nil
	}
	if err != nil {
		if ctx == nil || ctx.Err() == nil {
			r.cacheStoreNegative(key, qtype, qclass, err)
		}
		return packet.Packet{}, err
	}
	if resp.Msg == nil {
		if ctx == nil || ctx.Err() == nil {
			r.cacheStoreNegative(key, qtype, qclass, nil)
		}
		resp.Log = runLog
		return resp, nil
	}
	cached := resp
	cached.Log = nil
	r.cacheStore(key, qtype, qclass, cached)
	resp.Log = runLog
	return resp, nil
}

type inflightLookup struct {
	done chan struct{}
	resp *packet.Packet
	err  error
}

func cacheNameKey(name dnsname.Name, ns []nameserver.Nameserver) string {
	if len(ns) == 0 {
		return "root|" + name.String()
	}
	parts := make([]string, 0, len(ns))
	for _, server := range ns {
		parts = append(parts, strings.ToLower(server.Name.String())+"@"+server.Address.String())
	}
	sort.Strings(parts)
	return "ns|" + strings.Join(parts, ",") + "|" + name.String()
}

func recurseLookupKey(name string, qtype string, qclass string) string {
	return name + "|" + qtype + "|" + qclass
}

func (r *Recursor) cacheLookupLocked(name string, qtype string, qclass string) (packet.Packet, error, bool) {
	if r.recurseCache == nil {
		return packet.Packet{}, nil, false
	}
	byType, ok := r.recurseCache[name]
	if !ok {
		return packet.Packet{}, nil, false
	}
	byClass, ok := byType[qtype]
	if !ok {
		return packet.Packet{}, nil, false
	}
	entry, ok := byClass[qclass]
	if !ok {
		return packet.Packet{}, nil, false
	}
	if entry == nil {
		r.evictCacheEntryLocked(name, qtype, qclass)
		return packet.Packet{}, nil, false
	}
	if !entry.expires.IsZero() && !time.Now().Before(entry.expires) {
		r.evictCacheEntryLocked(name, qtype, qclass)
		return packet.Packet{}, nil, false
	}
	if entry.resp == nil {
		// Negative cache hit: return an empty packet plus any cached err so
		// callers skip re-issuing the lookup and observe the same contract.
		return packet.Packet{}, entry.err, true
	}
	return *entry.resp, entry.err, true
}

func (r *Recursor) evictCacheEntryLocked(name string, qtype string, qclass string) {
	byType, ok := r.recurseCache[name]
	if !ok {
		return
	}
	byClass, ok := byType[qtype]
	if !ok {
		return
	}
	if _, ok := byClass[qclass]; ok {
		delete(byClass, qclass)
		if r.recurseCount > 0 {
			r.recurseCount--
		}
	}
	if len(byClass) == 0 {
		delete(byType, qtype)
	}
	if len(byType) == 0 {
		delete(r.recurseCache, name)
	}
}

func (r *Recursor) cacheLookupOrWaitOrRegister(name string, qtype string, qclass string) (packet.Packet, error, bool, *inflightLookup, bool) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()

	if cached, cachedErr, ok := r.cacheLookupLocked(name, qtype, qclass); ok {
		return cached, cachedErr, true, nil, false
	}
	if r.inflight == nil {
		r.inflight = map[string]*inflightLookup{}
	}
	key := recurseLookupKey(name, qtype, qclass)
	if inflight, ok := r.inflight[key]; ok {
		return packet.Packet{}, nil, false, inflight, true
	}
	r.inflight[key] = &inflightLookup{done: make(chan struct{})}
	return packet.Packet{}, nil, false, nil, false
}

func (r *Recursor) finishInflightLookup(name string, qtype string, qclass string, resp *packet.Packet, err error) {
	r.cacheMu.Lock()
	if r.inflight != nil {
		key := recurseLookupKey(name, qtype, qclass)
		if inflight := r.inflight[key]; inflight != nil {
			inflight.resp = resp
			inflight.err = err
			close(inflight.done)
			delete(r.inflight, key)
		}
	}
	r.cacheMu.Unlock()
}

func (r *Recursor) cacheLookup(name string, qtype string, qclass string) (packet.Packet, error, bool) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()

	return r.cacheLookupLocked(name, qtype, qclass)
}

func (r *Recursor) cacheStore(name string, qtype string, qclass string, resp packet.Packet) {
	if resp.Msg == nil {
		// Indeterminate lookups are stored separately via cacheStoreNegative.
		return
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	copyResp := resp
	r.storeEntryLocked(name, qtype, qclass, &recurseCacheEntry{resp: &copyResp})
}

// cacheStoreNegative stores a "no answer" entry for the supplied lookup,
// expiring after r.negativeCacheTTL. When err is non-nil the entry is
// always stored so the typed error is re-served on cache hits.
func (r *Recursor) cacheStoreNegative(name string, qtype string, qclass string, err error) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	entry := &recurseCacheEntry{err: err}
	if err != nil {
		// Cache typed errors (e.g. *CNAMEError) with the same TTL semantics.
		// Use a far-future expiry when negativeCacheTTL is zero so the entry
		// persists for the run.
		if r.negativeCacheTTL > 0 {
			entry.expires = time.Now().Add(r.negativeCacheTTL)
		}
	} else {
		if r.negativeCacheTTL <= 0 {
			return
		}
		entry.expires = time.Now().Add(r.negativeCacheTTL)
	}
	r.storeEntryLocked(name, qtype, qclass, entry)
}

func (r *Recursor) storeEntryLocked(name string, qtype string, qclass string, entry *recurseCacheEntry) {
	if r.recurseCache == nil {
		r.recurseCache = map[string]map[string]map[string]*recurseCacheEntry{}
	}
	if r.recurseCache[name] == nil {
		r.recurseCache[name] = map[string]map[string]*recurseCacheEntry{}
	}
	if r.recurseCache[name][qtype] == nil {
		r.recurseCache[name][qtype] = map[string]*recurseCacheEntry{}
	}
	if _, exists := r.recurseCache[name][qtype][qclass]; !exists {
		r.recurseCount++
	}
	if recurseCacheMaxEntries > 0 && r.recurseCount > recurseCacheMaxEntries {
		// Keep cache bounded for long-running processes.
		r.recurseCache = map[string]map[string]map[string]*recurseCacheEntry{}
		r.recurseCount = 1
		r.recurseCache[name] = map[string]map[string]*recurseCacheEntry{
			qtype: {
				qclass: entry,
			},
		}
		return
	}
	r.recurseCache[name][qtype][qclass] = entry
}

func (r *Recursor) getNSFrom(ctx context.Context, resp packet.Packet, state *recurseState) ([]queryer, error) {
	nsRecords := resp.GetRecords("NS", "authority")
	if len(nsRecords) == 0 {
		return nil, nil
	}
	owner := strings.ToLower(dnsname.New(nsRecords[0].Header().Name).String())

	if state == nil {
		state = &recurseState{}
	}
	state.ensureLock()
	state.lock()
	if state.glue == nil {
		state.glue = map[string]map[netip.Addr]bool{}
	}
	state.unlock()

	byKey := map[string]string{}
	glueAllowed := map[string]bool{}
	for _, rr := range nsRecords {
		nsRR, ok := rr.(*dns.NS)
		if !ok {
			continue
		}
		zoneName := dnsname.New(nsRR.Hdr.Name)
		// An NS RR of another owner is not part of the referral.
		if strings.ToLower(zoneName.String()) != owner {
			continue
		}
		nsName := dnsname.New(nsRR.Ns)
		key := strings.ToLower(nsName.String())
		if _, ok := byKey[key]; !ok {
			byKey[key] = nsName.String()
		}
		if zoneName.IsInBailiwick(nsName) {
			glueAllowed[key] = true
		}
	}
	var names []string
	for _, key := range nameserver.CapNames(ctx, owner, slices.Sorted(maps.Keys(byKey))) {
		names = append(names, byKey[key])
	}

	sibling := siblingGlue(resp, byKey, glueAllowed, state.cut)

	state.lock()
	for _, rr := range resp.GetRecords("A") {
		if a, ok := rr.(*dns.A); ok {
			ownerName := dnsname.New(rr.Header().Name)
			owner := strings.ToLower(ownerName.String())
			if !glueAllowed[owner] {
				continue
			}
			if a.Addr.IsValid() {
				if state.glue[owner] == nil {
					state.glue[owner] = map[netip.Addr]bool{}
				}
				state.glue[owner][a.Addr] = true
			}
		}
	}
	for _, rr := range resp.GetRecords("AAAA") {
		if aaaa, ok := rr.(*dns.AAAA); ok {
			ownerName := dnsname.New(rr.Header().Name)
			owner := strings.ToLower(ownerName.String())
			if !glueAllowed[owner] {
				continue
			}
			if aaaa.Addr.IsValid() {
				if state.glue[owner] == nil {
					state.glue[owner] = map[netip.Addr]bool{}
				}
				state.glue[owner][aaaa.Addr] = true
			}
		}
	}
	state.unlock()

	var withGlue []nameserver.Nameserver
	var extra []string
	glueSnapshot := make(map[string][]netip.Addr, len(names))
	state.lock()
	for _, name := range names {
		nameObj := dnsname.New(name)
		key := strings.ToLower(nameObj.String())
		if addrs, ok := state.glue[key]; ok && len(addrs) > 0 {
			glueSnapshot[key] = slices.Collect(maps.Keys(addrs))
		}
	}
	state.unlock()

	for _, name := range names {
		nameObj := dnsname.New(name)
		key := strings.ToLower(nameObj.String())
		if addrs, ok := glueSnapshot[key]; ok && len(addrs) > 0 {
			for _, addr := range nameserver.CapAddresses(ctx, key, addrs) {
				ns, err := nameserver.NewWithContext(ctx, name, addr.String(), r.client)
				if err != nil {
					return nil, fmt.Errorf("create nameserver for %s: %w", name, err)
				}
				withGlue = append(withGlue, ns)
			}
		} else {
			extra = append(extra, name)
		}
	}

	sort.Slice(withGlue, func(i, j int) bool {
		left := strings.ToLower(withGlue[i].Name.String())
		right := strings.ToLower(withGlue[j].Name.String())
		if left == right {
			return withGlue[i].Address.String() < withGlue[j].Address.String()
		}
		return left < right
	})
	sort.Strings(extra)

	set := &nsSet{}
	state.lock()
	state.set = set
	state.unlock()
	out := make([]queryer, 0, len(withGlue)+len(extra))
	for _, ns := range withGlue {
		out = append(out, ns)
	}
	for _, name := range extra {
		key := strings.ToLower(dnsname.New(name).String())
		out = append(out, lazyNameserver{name: name, zone: owner, recursor: r, state: state, set: set, sibling: sibling[key]})
	}
	return out, nil
}

type lazyNameserver struct {
	name     string
	zone     string
	recursor *Recursor
	state    *recurseState
	set      *nsSet
	// sibling is the glue of the referral for a name outside the referral zone.
	sibling []netip.Addr
}

// siblingGlue returns the additional section addresses of the NS names below parent that are not in the referral zone.
func siblingGlue(resp packet.Packet, nsNames map[string]string, inDomain map[string]bool, parent string) map[string][]netip.Addr {
	out := map[string][]netip.Addr{}
	if parent == "" {
		return out
	}
	parentName := dnsname.New(parent)
	add := func(owner string, addr netip.Addr) {
		ownerName := dnsname.New(owner)
		key := strings.ToLower(ownerName.String())
		if _, ok := nsNames[key]; !ok || inDomain[key] || !parentName.IsInBailiwick(ownerName) {
			return
		}
		if !addr.IsValid() || slices.Contains(out[key], addr) {
			return
		}
		out[key] = append(out[key], addr)
	}
	for _, rr := range resp.GetRecords("A", "additional") {
		if a, ok := rr.(*dns.A); ok {
			add(rr.Header().Name, a.Addr)
		}
	}
	for _, rr := range resp.GetRecords("AAAA", "additional") {
		if aaaa, ok := rr.(*dns.AAAA); ok {
			add(rr.Header().Name, aaaa.Addr)
		}
	}
	for key := range out {
		slices.SortFunc(out[key], netip.Addr.Compare)
	}
	return out
}

// QueryWithClass resolves addresses for the lazy nameserver and forwards the query.
func (l lazyNameserver) QueryWithClass(ctx context.Context, qname string, qtype string, qclass string) (packet.Packet, error) {
	if l.recursor == nil {
		return packet.Packet{}, fmt.Errorf("missing recursor for %s", l.name)
	}
	nameObj := dnsname.New(l.name)
	nameKey := strings.ToLower(nameObj.String())

	parallelism := max(profile.FromContext(ctx).Resolver.Defaults.Parallel, 1)
	if profile.FromContext(ctx).Resolver.Defaults.Unordered || isUnorderedContext(ctx) {
		parallelism = 1
	}
	queryAddresses := func(addrs []netip.Addr) (packet.Packet, error) {
		if len(addrs) == 0 {
			return packet.Packet{}, nil
		}
		if parallelism <= 1 || len(addrs) == 1 {
			for _, addr := range addrs {
				if !spendQuery(ctx) {
					return packet.Packet{}, nil
				}
				l.set.markAsked()
				ns, err := nameserver.NewWithContext(ctx, l.name, addr.String(), l.recursor.client)
				if err != nil {
					continue
				}
				resp, err := ns.QueryWithClass(ctx, qname, qtype, qclass)
				if err == nil && resp.Msg != nil {
					return resp, nil
				}
			}
			return packet.Packet{}, nil
		}

		tasks := make([]parallel.Task[packet.Packet], len(addrs))
		for i, addr := range addrs {
			tasks[i] = func(ctx context.Context) (packet.Packet, error) {
				if !spendQuery(ctx) {
					return packet.Packet{}, nil
				}
				l.set.markAsked()
				ns, err := nameserver.NewWithContext(ctx, l.name, addr.String(), l.recursor.client)
				if err != nil {
					return packet.Packet{}, err
				}
				return ns.QueryWithClass(ctx, qname, qtype, qclass)
			}
		}

		results := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: parallelism, CancelOnError: false})
		for _, res := range results {
			if res.Err == nil && res.Value.Msg != nil {
				return res.Value, nil
			}
		}
		return packet.Packet{}, nil
	}

	var cachedAddrs []netip.Addr
	if l.state != nil {
		l.state.ensureLock()
		l.state.lock()
		if l.state.glue == nil {
			l.state.glue = map[string]map[netip.Addr]bool{}
		}
		if addrs, ok := l.state.glue[nameKey]; ok {
			if len(addrs) > 0 {
				cachedAddrs = make([]netip.Addr, 0, len(addrs))
				for addr := range addrs {
					cachedAddrs = append(cachedAddrs, addr)
				}
			}
		} else {
			l.state.glue[nameKey] = map[netip.Addr]bool{}
		}
		l.state.unlock()
	}
	if len(cachedAddrs) > 0 {
		return queryAddresses(nameserver.CapAddresses(ctx, nameKey, cachedAddrs))
	}

	res, err := l.recursor.getAddressesFor(ctx, l.name, l.zone, l.state)
	if err != nil {
		return packet.Packet{}, err
	}
	addrs := res.addrs
	if len(addrs) == 0 && len(l.sibling) > 0 {
		// The sibling glue stands in for the failed lookup, so the name is no loop cause.
		l.state.causes.record(nameKey, "")
		return queryAddresses(nameserver.CapAddresses(ctx, nameKey, l.sibling))
	}
	if len(addrs) == 0 {
		l.set.recordLoop(res.loop)
	}
	if l.state != nil {
		l.state.ensureLock()
		l.state.lock()
		if l.state.glue == nil {
			l.state.glue = map[string]map[netip.Addr]bool{}
		}
		if l.state.glue[nameKey] == nil {
			l.state.glue[nameKey] = map[netip.Addr]bool{}
		}
		for _, addr := range addrs {
			l.state.glue[nameKey][addr] = true
		}
		l.state.unlock()
	}
	return queryAddresses(addrs)
}

func collectCNAMEs(resp packet.Packet, target dnsname.Name, out map[string]bool) {
	if !answers(resp) {
		return
	}
	for _, rr := range resp.GetRecordsForName("CNAME", target, "answer") {
		if cname, ok := rr.(*dns.CNAME); ok {
			targetName := dnsname.New(cname.Target)
			key := strings.ToLower(targetName.String())
			out[key] = true
		}
	}
}

func collectAddresses(resp packet.Packet, target dnsname.Name, cnames map[string]bool) []netip.Addr {
	if !answers(resp) {
		return nil
	}

	var out []netip.Addr
	targetKey := strings.ToLower(target.String())
	for _, rr := range resp.GetRecords("A", "answer") {
		if a, ok := rr.(*dns.A); ok {
			ownerName := dnsname.New(rr.Header().Name)
			owner := strings.ToLower(ownerName.String())
			if owner == targetKey || cnames[owner] {
				if a.Addr.IsValid() {
					out = append(out, a.Addr)
				}
			}
		}
	}
	for _, rr := range resp.GetRecords("AAAA", "answer") {
		if aaaa, ok := rr.(*dns.AAAA); ok {
			ownerName := dnsname.New(rr.Header().Name)
			owner := strings.ToLower(ownerName.String())
			if owner == targetKey || cnames[owner] {
				if aaaa.Addr.IsValid() {
					out = append(out, aaaa.Addr)
				}
			}
		}
	}
	return out
}

// answers reports whether resp has RCODE NOERROR; a name error or a server failure gives no addresses (RFC 1034 section 5.3.3).
func answers(resp packet.Packet) bool {
	return resp.Rcode() == "NOERROR"
}

func firstSOAOwner(resp packet.Packet) string {
	records := resp.GetRecords("SOA", "answer")
	if len(records) == 0 {
		return ""
	}
	owner := records[0].Header().Name
	ownerName := dnsname.New(owner)
	return ownerName.String()
}
