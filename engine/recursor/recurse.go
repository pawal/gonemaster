package recursor

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/constants"
	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/internal/parallel"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
)

type queryer interface {
	QueryWithClass(ctx context.Context, qname string, qtype string, qclass string) (packet.Packet, error)
}

type recurseState struct {
	muInit     sync.Mutex
	mu         *sync.Mutex
	ns         []queryer
	count      int
	common     int
	seen       map[string]bool
	inProgress map[string]map[string]bool
	tseen      map[string]bool
	tcount     int
	qname      dnsname.Name
	qnameSet   bool
	candidate  packet.Packet
	nsFrom     func(context.Context, packet.Packet, *recurseState) ([]queryer, error)
	trace      []traceEntry
	glue       map[string]map[netip.Addr]bool
	// answerSource is the server that gave the final answer. It is authoritative
	// for the deepest zone serving the name, which a server that only delegated
	// towards it is not.
	answerSource queryer
	// atRoot marks that ns holds the root servers, so the next referral is cached.
	atRoot bool
	// skipReferrals keeps the walk from starting at a cached root referral.
	skipReferrals bool
	// claim is held during the root step so concurrent walks wait for its referral.
	claim *referralClaim
	// cut is the zone of the servers in ns; empty when unknown.
	cut string
	// via is the zone whose referral named the NS name this lookup resolves.
	via string
	// path lists the address lookups enclosing this walk; a stop on one of them is a loop.
	path *namePath
	// causes is shared by every lookup on the chain of one address lookup.
	causes *loopCauses
	// set is the NS set the walk asks now.
	set *nsSet
	// loopStop is the loop the walk stopped on.
	loopStop string
}

type traceEntry struct {
	zoneName   string
	source     queryer
	answerFrom string
}

func (state *recurseState) ensureLock() {
	if state == nil {
		return
	}
	state.muInit.Lock()
	if state.mu == nil {
		state.mu = &sync.Mutex{}
	}
	state.muInit.Unlock()
}

func (state *recurseState) lock() {
	if state == nil {
		return
	}
	state.ensureLock()
	state.mu.Lock()
}

func (state *recurseState) unlock() {
	if state == nil {
		return
	}
	state.muInit.Lock()
	mu := state.mu
	state.muInit.Unlock()
	if mu == nil {
		return
	}
	mu.Unlock()
}

func (state *recurseState) currentSet() *nsSet {
	state.lock()
	defer state.unlock()
	return state.set
}

func (state *recurseState) isInProgress(name string, qtype string) bool {
	state.lock()
	defer state.unlock()
	return state.inProgress[strings.ToLower(dnsname.New(name).String())][strings.ToUpper(qtype)]
}

// stopCause is the loop a stop on name is: name itself when an enclosing lookup resolves it, else the loop its own lookup failed on.
func stopCause(state *recurseState, name string) string {
	enclosing := state.path
	if enclosing != nil && enclosing.name == name {
		enclosing = enclosing.parent
	}
	if enclosing.has(name) {
		return name
	}
	return state.causes.get(name)
}

func (state *recurseState) clearInProgress(name string, qtype string) {
	state.lock()
	defer state.unlock()
	delete(state.inProgress[strings.ToLower(dnsname.New(name).String())], strings.ToUpper(qtype))
}

func (r *Recursor) recurse(ctx context.Context, name string, qtype string, qclass string, state *recurseState) (packet.Packet, *recurseState, error) {
	if state == nil {
		state = &recurseState{}
	}
	state.ensureLock()
	if !state.qnameSet {
		state.qname = dnsname.New(name)
		state.qnameSet = true
	}
	if state.nsFrom == nil {
		state.nsFrom = r.getNSFrom
	}
	if state.seen == nil {
		state.seen = map[string]bool{}
	}
	if state.trace == nil {
		state.trace = []traceEntry{}
	}
	state.lock()
	if state.inProgress == nil {
		state.inProgress = map[string]map[string]bool{}
	}
	if state.tseen == nil {
		state.tseen = map[string]bool{}
	}
	if state.glue == nil {
		state.glue = map[string]map[netip.Addr]bool{}
	}
	state.unlock()

	if qtype == "" {
		qtype = "A"
	}
	if qclass == "" {
		qclass = "IN"
	}
	qtype = strings.ToUpper(qtype)
	qclass = strings.ToUpper(qclass)

	nameObj := dnsname.New(name)
	logRecursorSystem(ctx, "RECURSE", map[string]any{
		"name":  nameObj.String(),
		"type":  qtype,
		"class": qclass,
	})

	nameKey := strings.ToLower(nameObj.String())
	state.lock()
	if state.inProgress[nameKey] == nil {
		state.inProgress[nameKey] = map[string]bool{}
	}
	if state.inProgress[nameKey][qtype] {
		state.loopStop = stopCause(state, nameKey)
		state.unlock()
		args := map[string]any{
			"caller":                  "gonemaster.recursor._recurse",
			"intermediate_query_name": nameObj.String(),
		}
		if state.via != "" {
			args["zone_name"] = state.via
		}
		logRecursorSystem(ctx, "LOOP_PROTECTION", args)
		return packet.Packet{}, state, nil
	}
	state.inProgress[nameKey][qtype] = true
	state.unlock()

	if profile.FromContext(ctx).Resolver.Defaults.Unordered {
		return r.recurseUnordered(ctx, name, qtype, qclass, state)
	}
	return r.recurseOrdered(ctx, name, qtype, qclass, state)
}

func (r *Recursor) recurseOrdered(ctx context.Context, name string, qtype string, qclass string, state *recurseState) (packet.Packet, *recurseState, error) {
	nameObj := dnsname.New(name)
	parallelism := max(profile.FromContext(ctx).Resolver.Defaults.Parallel, 1)
	parentLogger := logger.FromContext(ctx)
	for len(state.ns) > 0 {
		batchSize := 1
		// With the network off a batch would ask servers the live run never reached.
		if parallelism > 1 && !profile.FromContext(ctx).NoNetwork {
			batchSize = min(parallelism, len(state.ns))
		}

		batch := make([]queryer, 0, batchSize)
		for i := 0; i < batchSize; i++ {
			idx := len(state.ns) - 1
			batch = append(batch, state.ns[idx])
			state.ns = state.ns[:idx]
		}
		set := state.currentSet()

		if len(batch) == 1 {
			logRecursorSystem(ctx, "RECURSE_QUERY", recurseQueryArgs(batch[0], nameObj, qtype, qclass))
			resp, err := ask(ctx, set, batch[0], name, qtype, qclass)
			out, nextState, action, actionErr := r.processOrderedResponse(ctx, nameObj, qtype, qclass, state, batch[0], resp, err)
			state = nextState
			if actionErr != nil {
				return packet.Packet{}, state, actionErr
			}
			if action == orderedActionReturn {
				return out, state, nil
			}
			if action == orderedActionRedirect {
				continue
			}
			continue
		}

		results := make([]orderedQueryResult, len(batch))
		done := make([]chan struct{}, len(batch))
		ctxBatch, cancelBatch := context.WithCancelCause(ctx)
		var caught parallel.Catcher
		for i, ns := range batch {
			done[i] = make(chan struct{})
			go func(i int, ns queryer) {
				defer close(done[i])
				defer caught.Capture()
				queryCtx := ctxBatch
				var taskLogger *logger.Logger
				if parentLogger != nil {
					taskLogger = logger.New()
					taskLogger.CopyConfigFrom(parentLogger)
					taskLogger.CopyStartTimeFrom(parentLogger)
					queryCtx = logger.WithContext(queryCtx, taskLogger)
				}
				logRecursorSystem(queryCtx, "RECURSE_QUERY", recurseQueryArgs(ns, nameObj, qtype, qclass))
				resp, err := ask(queryCtx, set, ns, name, qtype, qclass)
				result := orderedQueryResult{
					ns:   ns,
					resp: resp,
					err:  err,
				}
				if taskLogger != nil {
					result.logs = taskLogger.Entries()
				}
				results[i] = result
			}(i, ns)
		}

		processed := 0
		redirected := false
		var returnResp packet.Packet
		var returnErr error
		returnNow := false

		for i := 0; i < len(batch); i++ {
			<-done[i]
			processed = i + 1
			if caught.Caught() {
				cancelBatch(ErrRaceLost)
				break
			}

			if parentLogger != nil && len(results[i].logs) > 0 {
				_ = parentLogger.Append(results[i].logs...)
			}

			out, nextState, action, actionErr := r.processOrderedResponse(ctx, nameObj, qtype, qclass, state, results[i].ns, results[i].resp, results[i].err)
			state = nextState
			if actionErr != nil {
				returnErr = actionErr
				returnNow = true
				cancelBatch(ErrRaceLost)
				break
			}
			if action == orderedActionReturn {
				returnResp = out
				returnNow = true
				cancelBatch(ErrRaceLost)
				break
			}
			if action == orderedActionRedirect {
				redirected = true
				cancelBatch(ErrRaceLost)
				break
			}
		}

		for i := processed; i < len(batch); i++ {
			<-done[i]
		}
		cancelBatch(ErrRaceLost)
		caught.Rethrow()

		if returnErr != nil {
			return packet.Packet{}, state, returnErr
		}
		if returnNow {
			return returnResp, state, nil
		}
		if redirected {
			continue
		}
	}

	if state.candidate.Msg != nil {
		return state.candidate, state, nil
	}
	return packet.Packet{}, state, nil
}

type orderedAction int

const (
	orderedActionContinue orderedAction = iota
	orderedActionReturn
	orderedActionRedirect
)

type orderedQueryResult struct {
	ns   queryer
	resp packet.Packet
	err  error
	logs []*logger.Entry
}

func (r *Recursor) processOrderedResponse(ctx context.Context, nameObj dnsname.Name, qtype string, qclass string, state *recurseState, ns queryer, resp packet.Packet, err error) (packet.Packet, *recurseState, orderedAction, error) {
	if err != nil || resp.Msg == nil {
		return packet.Packet{}, state, orderedActionContinue, nil
	}

	if resp.Rcode() == "REFUSED" || resp.Rcode() == "SERVFAIL" {
		state.candidate = resp
		return packet.Packet{}, state, orderedActionContinue, nil
	}

	if resp.NoSuchRecord() || resp.NoSuchName() {
		state.answerSource = ns
		return resp, state, orderedActionReturn, nil
	}

	if resp.Type() == "answer" {
		if !resp.HasRRsOfTypeForName(qtype, nameObj, "answer") && len(resp.GetRecordsForName("CNAME", nameObj, "answer")) > 0 {
			cnameResp, nextState, err := r.resolveCNAME(ctx, nameObj, qtype, qclass, resp, state)
			return cnameResp, nextState, orderedActionReturn, err
		}
		state.answerSource = ns
		return resp, state, orderedActionReturn, nil
	}

	if resp.IsRedirect() {
		zname, ok := redirectName(resp)
		if !ok {
			return packet.Packet{}, state, orderedActionContinue, nil
		}
		if zname == "." || !followsTowards(zname, state.qname) {
			return packet.Packet{}, state, orderedActionContinue, nil
		}
		zkey := strings.ToLower(zname)
		if state.seen[zkey] {
			return packet.Packet{}, state, orderedActionContinue, nil
		}
		state.seen[zkey] = true

		common := dnsname.New(zname).Common(state.qname)
		if common < state.common {
			return packet.Packet{}, state, orderedActionContinue, nil
		}
		state.common = common
		if state.atRoot {
			state.atRoot = false
			r.storeReferral(zname, resp, state.qname)
			r.releaseClaim(state)
		}

		next, err := state.nsFrom(ctx, resp, state)
		if err != nil {
			return packet.Packet{}, state, orderedActionReturn, err
		}
		state.ns = next
		state.cut = zkey
		state.count++
		if state.count > 20 {
			state.lock()
			state.loopStop = strings.ToLower(nameObj.String())
			state.unlock()
			logRecursorSystem(ctx, "LOOP_PROTECTION", map[string]any{
				"caller":          "gonemaster.recursor._recurse",
				"child_zone_name": nameObj.String(),
				"zone_name":       zname,
			})
			return packet.Packet{}, state, orderedActionReturn, nil
		}
		state.trace = append([]traceEntry{{
			zoneName:   zname,
			source:     ns,
			answerFrom: resp.AnswerFrom,
		}}, state.trace...)
		return packet.Packet{}, state, orderedActionRedirect, nil
	}

	return packet.Packet{}, state, orderedActionContinue, nil
}

type unorderedResult struct {
	ns   queryer
	resp packet.Packet
	err  error
}

func (r *Recursor) recurseUnordered(ctx context.Context, name string, qtype string, qclass string, state *recurseState) (packet.Packet, *recurseState, error) {
	depth := unorderedDepth(ctx)
	nameObj := dnsname.New(name)
	for len(state.ns) > 0 {
		nss := state.ns
		state.ns = nil
		// With the network off a miss returns at once, so a batch would ask servers the live run cancelled.
		if profile.FromContext(ctx).NoNetwork {
			nss, state.ns = nss[:1], nss[1:]
		}
		set := state.currentSet()

		if len(nss) == 0 {
			break
		}
		parallelism := max(profile.FromContext(ctx).Resolver.Defaults.Parallel, 1)
		if depth > 0 {
			parallelism = 1
		}
		workers := max(min(parallelism, len(nss)), 1)
		jobs := make(chan queryer)
		results := make(chan unorderedResult, len(nss))

		defaults := profile.FromContext(ctx).Resolver.Defaults
		batchTimeout := time.Duration(defaults.Timeout) * time.Second
		if defaults.Retry > 0 {
			batchTimeout = batchTimeout * time.Duration(defaults.Retry+1)
		}
		// Outer cause-aware cancel so a race-loss can be observed by callers
		// via context.Cause(ctx) == ErrRaceLost (not just a generic Canceled).
		ctxBatch, cancelCause := context.WithCancelCause(ctx)
		var stopTimeout context.CancelFunc = func() {}
		if batchTimeout > 0 {
			ctxBatch, stopTimeout = context.WithTimeout(ctxBatch, batchTimeout)
		}
		cancel := func() {
			cancelCause(ErrRaceLost)
			stopTimeout()
		}
		ctxBatch = withUnorderedContext(ctxBatch)
		ctxBatch = withUnorderedDepth(ctxBatch, depth+1)
		ctxBatch = withUnorderedContext(ctxBatch)
		var caught parallel.Catcher
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				defer caught.Capture()
				for ns := range jobs {
					logRecursorSystem(ctxBatch, "RECURSE_QUERY", recurseQueryArgs(ns, nameObj, qtype, qclass))
					resp, err := ask(ctxBatch, set, ns, name, qtype, qclass)
					select {
					case results <- unorderedResult{ns: ns, resp: resp, err: err}:
					case <-ctxBatch.Done():
						return
					}
				}
			}()
		}

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(results)
			close(done)
		}()
		go func() {
			defer close(jobs)
			for _, ns := range nss {
				select {
				case <-ctxBatch.Done():
					return
				case jobs <- ns:
				}
			}
		}()

		redirected := false
		var redirectResp packet.Packet
		var redirectNS queryer
		var redirectZName string
		var redirectCommon int
		decided := false
		needsCNAME := false
		var decidedResp packet.Packet
	loop:
		for {
			select {
			case <-ctxBatch.Done():
				break loop
			case res, ok := <-results:
				if !ok {
					break loop
				}
				if res.err != nil || res.resp.Msg == nil {
					continue
				}

				resp := res.resp
				if resp.Rcode() == "REFUSED" || resp.Rcode() == "SERVFAIL" {
					if state.candidate.Msg == nil {
						state.candidate = resp
					}
					continue
				}

				if resp.NoSuchRecord() || resp.NoSuchName() {
					decided = true
					decidedResp = resp
					state.answerSource = res.ns
					cancel()
					break loop
				}

				if resp.Type() == "answer" {
					if !resp.HasRRsOfTypeForName(qtype, nameObj, "answer") && len(resp.GetRecordsForName("CNAME", nameObj, "answer")) > 0 {
						decided = true
						needsCNAME = true
						decidedResp = resp
						cancel()
						break loop
					}
					decided = true
					decidedResp = resp
					state.answerSource = res.ns
					cancel()
					break loop
				}

				if resp.IsRedirect() {
					zname, ok := redirectName(resp)
					if !ok || zname == "." || !followsTowards(zname, state.qname) {
						continue
					}
					zkey := strings.ToLower(zname)
					if state.seen[zkey] {
						continue
					}

					common := dnsname.New(zname).Common(state.qname)
					if common < state.common {
						continue
					}

					redirected = true
					redirectResp = resp
					redirectNS = res.ns
					redirectZName = zname
					redirectCommon = common
					cancel()
					break loop
				}
			}
		}

		cancel()
		<-done
		caught.Rethrow()

		if decided {
			if needsCNAME {
				cnameCtx := ctx
				if profile.FromContext(ctx).Resolver.Defaults.Unordered {
					cnameCtx = withUnorderedContext(cnameCtx)
					cnameCtx = withUnorderedDepth(cnameCtx, depth+1)
				}
				cnameResp, nextState, err := r.resolveCNAME(cnameCtx, nameObj, qtype, qclass, decidedResp, state)
				return cnameResp, nextState, err
			}
			return decidedResp, state, nil
		}
		if redirected {
			zkey := strings.ToLower(redirectZName)
			state.seen[zkey] = true
			state.common = redirectCommon
			if state.atRoot {
				state.atRoot = false
				r.storeReferral(redirectZName, redirectResp, state.qname)
				r.releaseClaim(state)
			}

			next, err := state.nsFrom(ctx, redirectResp, state)
			if err != nil {
				return packet.Packet{}, state, err
			}
			state.ns = next
			state.cut = zkey
			state.count++
			if state.count > 20 {
				state.lock()
				state.loopStop = strings.ToLower(nameObj.String())
				state.unlock()
				logRecursorSystem(ctx, "LOOP_PROTECTION", map[string]any{
					"caller":          "gonemaster.recursor._recurse",
					"child_zone_name": nameObj.String(),
					"zone_name":       redirectZName,
				})
				return packet.Packet{}, state, nil
			}
			state.trace = append([]traceEntry{{
				zoneName:   redirectZName,
				source:     redirectNS,
				answerFrom: redirectResp.AnswerFrom,
			}}, state.trace...)
			continue
		}
	}

	if state.candidate.Msg != nil {
		return state.candidate, state, nil
	}
	return packet.Packet{}, state, nil
}

func recurseQueryArgs(ns queryer, name dnsname.Name, qtype string, qclass string) map[string]any {
	source, nsName, nsAddress := describeQuerySource(ns)
	return map[string]any{
		"source":  source,
		"ns":      nsName,
		"address": nsAddress,
		"name":    name.String(),
		"type":    qtype,
		"class":   qclass,
	}
}

func describeQuerySource(ns queryer) (string, string, string) {
	switch value := ns.(type) {
	case nameserver.Nameserver:
		return value.String(), value.Name.String(), value.Address.String()
	case *nameserver.Nameserver:
		if value == nil {
			return "<nil>", "", ""
		}
		return value.String(), value.Name.String(), value.Address.String()
	case lazyNameserver:
		return value.name, value.name, ""
	case *lazyNameserver:
		if value == nil {
			return "<nil>", "", ""
		}
		return value.name, value.name, ""
	default:
		return fmt.Sprintf("%v", ns), "", ""
	}
}

func logRecursorSystem(ctx context.Context, tag string, args map[string]any) {
	log := logger.FromContext(ctx)
	if log == nil {
		return
	}
	_, _ = log.Add(tag, args, "System", "")
}

// followsTowards reports whether a referral to zone leads towards qname, the zone at or above it (RFC 1034 section 5.3.3).
func followsTowards(zone string, qname dnsname.Name) bool {
	return dnsname.New(zone).IsInBailiwick(qname)
}

func redirectName(resp packet.Packet) (string, bool) {
	records := resp.GetRecords("NS")
	if len(records) == 0 {
		return "", false
	}
	owner := records[0].Header().Name
	ownerName := dnsname.New(owner)
	return ownerName.String(), true
}

func (r *Recursor) resolveCNAME(ctx context.Context, name dnsname.Name, qtype string, qclass string, resp packet.Packet, state *recurseState) (packet.Packet, *recurseState, error) {
	r.releaseClaim(state)
	cnameRRs := resp.GetRecords("CNAME", "answer")
	if len(cnameRRs) == 0 {
		return resp, state, nil
	}

	unique := make([]*dns.CNAME, 0, len(cnameRRs))
	seen := map[string]bool{}
	for _, rr := range cnameRRs {
		cname, ok := rr.(*dns.CNAME)
		if !ok {
			continue
		}
		key := strconv.Itoa(int(cname.Hdr.Class)) + "/CNAME/" + strings.ToLower(cname.Hdr.Name) + "/" + strings.ToLower(cname.Target)
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, cname)
	}

	if len(unique) > constants.CNAMEMaxRecords {
		return packet.Packet{}, state, &CNAMEError{Reason: CNAMETooMany, Name: name.String()}
	}

	cnames := map[string]string{}
	seenTargets := map[string]bool{}
	forbiddenTargets := map[string]bool{}
	for _, rr := range unique {
		ownerName := dnsname.New(rr.Hdr.Name)
		targetName := dnsname.New(rr.Target)
		ownerKey := strings.ToLower(ownerName.String())
		targetKey := strings.ToLower(targetName.String())

		if forbiddenTargets[ownerKey] {
			return packet.Packet{}, state, &CNAMEError{Reason: CNAMEUnresolved, Name: name.String(), Target: targetKey, Detail: "loop"}
		}
		if ownerKey == targetKey || seenTargets[targetKey] || forbiddenTargets[targetKey] {
			return packet.Packet{}, state, &CNAMEError{Reason: CNAMEUnresolved, Name: name.String(), Target: targetKey, Detail: "loop"}
		}

		seenTargets[targetKey] = true
		forbiddenTargets[ownerKey] = true
		cnames[ownerKey] = targetKey
	}

	targetKey := strings.ToLower(name.String())
	counter := 0
	for {
		next, ok := cnames[targetKey]
		if !ok {
			break
		}
		// Bound here is CNAMEMaxRecords (single-answer cap), not chain-length-across-hops.
		if counter > constants.CNAMEMaxRecords {
			return packet.Packet{}, state, &CNAMEError{Reason: CNAMETooMany, Name: name.String(), Target: targetKey}
		}
		targetKey = next
		counter++
	}

	if counter != len(unique) {
		return packet.Packet{}, state, &CNAMEError{Reason: CNAMEUnresolved, Name: name.String(), Target: targetKey, Detail: "broken-chain"}
	}

	if len(resp.GetRecords(qtype, "answer")) > 0 {
		targetName := dnsname.New(targetKey)
		if resp.HasRRsOfTypeForName(qtype, targetName, "answer") {
			return resp, state, nil
		}
		return packet.Packet{}, state, &CNAMEError{Reason: CNAMEUnresolved, Name: name.String(), Target: targetKey, Detail: "qtype-mismatch"}
	}

	if state == nil {
		state = &recurseState{}
	}
	state.ensureLock()
	state.lock()
	if state.inProgress == nil {
		state.inProgress = map[string]map[string]bool{}
	}
	if state.tseen == nil {
		state.tseen = map[string]bool{}
	}
	if state.inProgress[targetKey] != nil && state.inProgress[targetKey][qtype] {
		state.unlock()
		// Target already being resolved on this chain: a loop across responses.
		return packet.Packet{}, state, &CNAMEError{Reason: CNAMEUnresolved, Name: name.String(), Target: targetKey, Detail: "loop-outer"}
	}
	state.tseen[targetKey] = true
	state.tcount++
	tcount := state.tcount
	state.unlock()
	if tcount > constants.CNAMEMaxChainLength {
		return packet.Packet{}, state, &CNAMEError{Reason: CNAMEChainTooLong, Name: name.String(), Target: targetKey}
	}

	targetName := dnsname.New(targetKey)
	if !name.IsInBailiwick(targetName) {
		// Use a fresh inProgress map for CNAME resolution. The parent's
		// inProgress blocks re-resolution of nameserver addresses (e.g.
		// ns1.example A) that were already resolved during the parent
		// delegation walk. The CNAME target may need the same nameservers
		// via a different delegation path, so it must be able to resolve
		// them independently. CNAME-specific loop detection is handled
		// separately by tseen/tcount.
		return r.recurseFromRoot(ctx, targetName.String(), qtype, qclass, func() *recurseState {
			return &recurseState{
				seen:          map[string]bool{},
				inProgress:    map[string]map[string]bool{},
				tseen:         state.tseen,
				tcount:        tcount,
				mu:            state.mu,
				skipReferrals: state.skipReferrals,
				path:          &namePath{name: targetKey, parent: state.path},
				causes:        state.causes,
			}
		})
	}

	return resp, state, nil
}
