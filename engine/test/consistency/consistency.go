package consistency

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/constants"
	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/logargs"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/nsdiscovery"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/recursor"
	"codeberg.org/pawal/gonemaster/engine/test/internal/runner"
	"codeberg.org/pawal/gonemaster/engine/test/internal/testcase"
	"codeberg.org/pawal/gonemaster/engine/test/internal/testlogger"
	"codeberg.org/pawal/gonemaster/engine/transport"
	"codeberg.org/pawal/gonemaster/engine/util"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

const moduleName = "Consistency"

var (
	glueNameservers = nsdiscovery.GlueNameservers
	apexNameservers = nsdiscovery.ApexNameservers
	allNSNames      = nsdiscovery.AllNSNames
	allNameservers  = nsdiscovery.AllNameservers
	queryParentAll  = defaultQueryParentAll
	recurse         = defaultRecurse
	parentZoneName  = defaultParentZoneName
	parentServers   = defaultParentServers
)

// All runs the Consistency test cases in order.
func All(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	var results []*logger.Entry

	if util.ShouldRunTest(ctx, "consistency01") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return Consistency01(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "consistency02") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return Consistency02(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "consistency03") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return Consistency03(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "consistency04") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return Consistency04(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "consistency05") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return Consistency05(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "consistency06") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return Consistency06(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	return results, nil
}

// Metadata returns the set of tags emitted by Consistency test cases.
func Metadata() map[string][]string {
	return map[string][]string{
		"consistency01": {
			"NO_RESPONSE",
			"NO_RESPONSE_SOA_QUERY",
			"ONE_SOA_SERIAL",
			"MULTIPLE_SOA_SERIALS",
			"SOA_SERIAL",
			"SOA_SERIAL_VARIATION",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"consistency02": {
			"NO_RESPONSE",
			"NO_RESPONSE_SOA_QUERY",
			"ONE_SOA_RNAME",
			"MULTIPLE_SOA_RNAMES",
			"SOA_RNAME",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"consistency03": {
			"NO_RESPONSE",
			"NO_RESPONSE_SOA_QUERY",
			"ONE_SOA_TIME_PARAMETER_SET",
			"MULTIPLE_SOA_TIME_PARAMETER_SET",
			"SOA_TIME_PARAMETER_SET",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"consistency04": {
			"NO_RESPONSE",
			"NO_RESPONSE_NS_QUERY",
			"ONE_NS_SET",
			"MULTIPLE_NS_SET",
			"NS_SET",
			"INCONSISTENT_NS_TTL",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"consistency05": {
			"ADDRESSES_MATCH",
			"CHILD_NS_FAILED",
			"CHILD_ZONE_LAME",
			"DELEGATION_NS_SET",
			"EXTRA_ADDRESS_CHILD",
			"IN_DOMAIN_ADDR_MISMATCH",
			"IN_DOMAIN_GLUE_OMITTED",
			"MISSING_ADDRESS_CHILD",
			"MULTIPLE_DELEGATION_NS_SET",
			"NO_RESPONSE",
			"NOT_IN_DOMAIN_ADDR_MISMATCH",
			"SIBLING_GLUE_CYCLE",
			"SIBLING_GLUE_DEPENDENCY",
			"SIBLING_GLUE_OMITTED",
			"SIBLING_GLUE_PRESENT",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"consistency06": {
			"NO_RESPONSE",
			"NO_RESPONSE_SOA_QUERY",
			"ONE_SOA_MNAME",
			"MULTIPLE_SOA_MNAMES",
			"SOA_MNAME",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
	}
}

// Consistency01 runs the CONSISTENCY01 test case.
func Consistency01(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "Consistency01"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	nsnamesAndIP := map[string]bool{}
	serials := map[string][]string{}
	queryType := "SOA"

	list4, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	list5, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	type serialOutcome struct {
		key    string
		serial string
		skip   bool
	}

	ordered := make([]nameserver.Nameserver, 0, len(list4)+len(list5))
	for _, ns := range append(list4, list5...) {
		key := ns.String()
		if nsnamesAndIP[key] {
			continue
		}
		nsnamesAndIP[key] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		outcomes := make([]serialOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := serialOutcome{key: ns.String()}

				disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryType)
				if err != nil {
					return err
				}
				if disabled {
					outcome.skip = true
					outcomes[i] = outcome
					return nil
				}

				resp, err := ns.QueryWithOptions(ctx, z.Name.String(), queryType, nil)
				if err != nil || resp.Msg == nil {
					if _, err := buf.Add("NO_RESPONSE", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				records := resp.GetRecordsForName(queryType, z.Name)
				if len(records) == 0 {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}
				soa, ok := records[0].(*dns.SOA)
				if !ok {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				outcome.serial = fmt.Sprintf("%d", soa.Serial)
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.skip || outcome.serial == "" {
				continue
			}
			serials[outcome.serial] = append(serials[outcome.serial], outcome.key)
		}
	}

	// RFC 1982 ordering; a lexical string sort mis-ranks "9" vs "100" and the wrap boundary.
	type serialView struct {
		value uint32
		label string
	}
	observed := make([]serialView, 0, len(serials))
	for label := range serials {
		value, err := strconv.ParseUint(label, 10, 32)
		if err != nil {
			continue
		}
		observed = append(observed, serialView{value: uint32(value), label: label})
	}
	sort.Slice(observed, func(i, j int) bool { return observed[i].value < observed[j].value })

	for _, view := range observed {
		nsList := uniqueSortedValues(serials[view.label])
		args := map[string]any{
			"serial": view.label,
		}
		setTypedServersFromNames(args, strings.Join(nsList, ";"))
		if err := appendLog(ctx, &results, testcase, "SOA_SERIAL", args); err != nil {
			return results, err
		}
	}

	if len(observed) == 1 {
		if err := appendLog(ctx, &results, testcase, "ONE_SOA_SERIAL", map[string]any{
			"serial": observed[0].label,
		}); err != nil {
			return results, err
		}
	} else if len(observed) > 1 {
		if err := appendLog(ctx, &results, testcase, "MULTIPLE_SOA_SERIALS", map[string]any{
			"count": len(observed),
		}); err != nil {
			return results, err
		}

		newest, oldest := observed[0], observed[0]
		for _, view := range observed[1:] {
			if util.SerialGT(view.value, newest.value) {
				newest = view
			}
			if util.SerialGT(oldest.value, view.value) {
				oldest = view
			}
		}
		// Wrap-safe forward distance from oldest to newest.
		variation := newest.value - oldest.value
		if uint64(variation) > uint64(constants.SerialMaxVariation) {
			args := map[string]any{
				"serial_min":    oldest.label,
				"serial_max":    newest.label,
				"max_variation": constants.SerialMaxVariation,
			}
			// Lagging servers: those not serving the newest serial.
			var behind []string
			for _, view := range observed {
				if view.value == newest.value {
					continue
				}
				behind = append(behind, serials[view.label]...)
			}
			setTypedServerListAtKey(args, "servers_behind", strings.Join(uniqueSortedValues(behind), ";"))
			if err := appendLog(ctx, &results, testcase, "SOA_SERIAL_VARIATION", args); err != nil {
				return results, err
			}
		}
	}

	return appendTestCaseEnd(ctx, results, testcase)
}

// Consistency02 runs the CONSISTENCY02 test case.
func Consistency02(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "Consistency02"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	nsnamesAndIP := map[string]bool{}
	rnames := map[string][]string{}
	order := []string{}
	queryType := "SOA"

	list4, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	list5, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	type rnameOutcome struct {
		key   string
		rname string
		skip  bool
	}

	ordered := make([]nameserver.Nameserver, 0, len(list4)+len(list5))
	for _, ns := range append(list4, list5...) {
		key := ns.String()
		if nsnamesAndIP[key] {
			continue
		}
		nsnamesAndIP[key] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		outcomes := make([]rnameOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := rnameOutcome{key: ns.String()}

				disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryType)
				if err != nil {
					return err
				}
				if disabled {
					outcome.skip = true
					outcomes[i] = outcome
					return nil
				}

				resp, err := ns.QueryWithOptions(ctx, z.Name.String(), queryType, nil)
				if err != nil || resp.Msg == nil {
					if _, err := buf.Add("NO_RESPONSE", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				records := resp.GetRecordsForName(queryType, z.Name)
				if len(records) == 0 {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}
				soa, ok := records[0].(*dns.SOA)
				if !ok {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				outcome.rname = strings.ToLower(soa.Mbox)
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.skip || outcome.rname == "" {
				continue
			}
			if _, ok := rnames[outcome.rname]; !ok {
				order = append(order, outcome.rname)
			}
			rnames[outcome.rname] = append(rnames[outcome.rname], outcome.key)
		}
	}

	if len(order) == 1 {
		if err := appendLog(ctx, &results, testcase, "ONE_SOA_RNAME", map[string]any{
			"rname": order[0],
		}); err != nil {
			return results, err
		}
	} else if len(order) > 0 {
		if err := appendLog(ctx, &results, testcase, "MULTIPLE_SOA_RNAMES", map[string]any{
			"count": len(order),
		}); err != nil {
			return results, err
		}
		for _, rname := range order {
			args := map[string]any{
				"rname": rname,
			}
			setTypedServersFromNames(args, strings.Join(uniqueSortedValues(rnames[rname]), ";"))
			if err := appendLog(ctx, &results, testcase, "SOA_RNAME", args); err != nil {
				return results, err
			}
		}
	}

	return appendTestCaseEnd(ctx, results, testcase)
}

// Consistency03 runs the CONSISTENCY03 test case.
func Consistency03(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "Consistency03"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	nsnamesAndIP := map[string]bool{}
	timeSets := map[string][]string{}
	timeValues := map[string]timeParams{}
	order := []string{}
	queryType := "SOA"

	list4, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	list5, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	type timeOutcome struct {
		key    string
		setKey string
		params timeParams
		skip   bool
	}

	ordered := make([]nameserver.Nameserver, 0, len(list4)+len(list5))
	for _, ns := range append(list4, list5...) {
		key := ns.String()
		if nsnamesAndIP[key] {
			continue
		}
		nsnamesAndIP[key] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		outcomes := make([]timeOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := timeOutcome{key: ns.String()}

				disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryType)
				if err != nil {
					return err
				}
				if disabled {
					outcome.skip = true
					outcomes[i] = outcome
					return nil
				}

				resp, err := ns.QueryWithOptions(ctx, z.Name.String(), queryType, nil)
				if err != nil || resp.Msg == nil {
					if _, err := buf.Add("NO_RESPONSE", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				records := resp.GetRecordsForName(queryType, z.Name)
				if len(records) == 0 {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}
				soa, ok := records[0].(*dns.SOA)
				if !ok {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				params := timeParams{
					refresh: int(soa.Refresh),
					retry:   int(soa.Retry),
					expire:  int(soa.Expire),
					minimum: int(soa.Minttl),
				}
				outcome.params = params
				outcome.setKey = fmt.Sprintf("%d;%d;%d;%d", params.refresh, params.retry, params.expire, params.minimum)
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.skip || outcome.setKey == "" {
				continue
			}
			if _, ok := timeSets[outcome.setKey]; !ok {
				order = append(order, outcome.setKey)
				timeValues[outcome.setKey] = outcome.params
			}
			timeSets[outcome.setKey] = append(timeSets[outcome.setKey], outcome.key)
		}
	}

	if len(order) == 1 {
		params := timeValues[order[0]]
		if err := appendLog(ctx, &results, testcase, "ONE_SOA_TIME_PARAMETER_SET", map[string]any{
			"refresh": params.refresh,
			"retry":   params.retry,
			"expire":  params.expire,
			"minimum": params.minimum,
		}); err != nil {
			return results, err
		}
	} else if len(order) > 0 {
		if err := appendLog(ctx, &results, testcase, "MULTIPLE_SOA_TIME_PARAMETER_SET", map[string]any{
			"count": len(order),
		}); err != nil {
			return results, err
		}
		for _, setKey := range order {
			params := timeValues[setKey]
			nsList := uniqueSortedValues(timeSets[setKey])
			args := map[string]any{
				"refresh": params.refresh,
				"retry":   params.retry,
				"expire":  params.expire,
				"minimum": params.minimum,
			}
			setTypedServersFromNames(args, strings.Join(nsList, ";"))
			if err := appendLog(ctx, &results, testcase, "SOA_TIME_PARAMETER_SET", args); err != nil {
				return results, err
			}
		}
	}

	return appendTestCaseEnd(ctx, results, testcase)
}

// Consistency04 runs the CONSISTENCY04 test case.
func Consistency04(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "Consistency04"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	nsnamesAndIP := map[string]bool{}
	nsSets := map[string][]string{}
	ttlValues := map[uint32][]string{}
	order := []string{}
	queryType := "NS"

	list4, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	list5, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	type nsSetOutcome struct {
		key    string
		setKey string
		ttl    uint32
		hasTTL bool
		skip   bool
	}

	ordered := make([]nameserver.Nameserver, 0, len(list4)+len(list5))
	for _, ns := range append(list4, list5...) {
		key := ns.String()
		if nsnamesAndIP[key] {
			continue
		}
		nsnamesAndIP[key] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		outcomes := make([]nsSetOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsSetOutcome{key: ns.String()}

				disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryType)
				if err != nil {
					return err
				}
				if disabled {
					outcome.skip = true
					outcomes[i] = outcome
					return nil
				}

				resp, err := ns.QueryWithOptions(ctx, z.Name.String(), queryType, nil)
				if err != nil || resp.Msg == nil {
					if _, err := buf.Add("NO_RESPONSE", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				records := resp.GetRecordsForName(queryType, z.Name)
				if len(records) == 0 {
					if _, err := buf.Add("NO_RESPONSE_NS_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				var names []string
				var minTTL uint32
				haveTTL := false
				for _, rr := range records {
					nsRR, ok := rr.(*dns.NS)
					if !ok {
						continue
					}
					names = append(names, strings.ToLower(nsRR.Ns))
					if !haveTTL || nsRR.Hdr.TTL < minTTL {
						minTTL = nsRR.Hdr.TTL
						haveTTL = true
					}
				}
				if len(names) == 0 {
					if _, err := buf.Add("NO_RESPONSE_NS_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}
				sort.Strings(names)

				outcome.setKey = strings.Join(names, ";")
				outcome.ttl = minTTL
				outcome.hasTTL = haveTTL
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.skip || outcome.setKey == "" {
				continue
			}
			if _, ok := nsSets[outcome.setKey]; !ok {
				order = append(order, outcome.setKey)
			}
			nsSets[outcome.setKey] = append(nsSets[outcome.setKey], outcome.key)
			if outcome.hasTTL {
				ttlValues[outcome.ttl] = append(ttlValues[outcome.ttl], outcome.key)
			}
		}
	}

	if len(order) == 1 {
		args := map[string]any{}
		setTypedServersFromNames(args, order[0])
		if err := appendLog(ctx, &results, testcase, "ONE_NS_SET", args); err != nil {
			return results, err
		}
	} else if len(order) > 0 {
		if err := appendLog(ctx, &results, testcase, "MULTIPLE_NS_SET", map[string]any{
			"count": len(order),
		}); err != nil {
			return results, err
		}
		for _, setKey := range order {
			args := map[string]any{}
			setTypedServerListAtKey(args, "ns_set_servers", setKey)
			setTypedServersFromNames(args, strings.Join(uniqueSortedValues(nsSets[setKey]), ";"))
			if err := appendLog(ctx, &results, testcase, "NS_SET", args); err != nil {
				return results, err
			}
		}
	}

	if len(ttlValues) > 1 {
		ttls := slices.Sorted(maps.Keys(ttlValues))
		if err := appendLog(ctx, &results, testcase, "INCONSISTENT_NS_TTL", map[string]any{
			"count":   len(ttls),
			"ttl_min": int(ttls[0]),
			"ttl_max": int(ttls[len(ttls)-1]),
		}); err != nil {
			return results, err
		}
	}

	return appendTestCaseEnd(ctx, results, testcase)
}

// Consistency05 runs the CONSISTENCY05 test case.
func Consistency05(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "Consistency05"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	strictGlue := map[string]bool{}
	extendedGlue := map[string][]string{}
	parentGlues := map[string]dnsname.Name{}
	delegation := map[string]dnsname.Name{}

	nsResponses, err := queryParentAll(ctx, z, z.Name.String(), "NS")
	if err != nil {
		return results, err
	}

	// Glue comes only from a usable referral, and only for names that same
	// response delegates to.
	var referrals []referralGlue
	for _, resp := range nsResponses {
		authNames, ok := referralNSNames(z, resp)
		if !ok {
			continue
		}
		maps.Copy(delegation, authNames)
		ref := referralGlue{from: resp.AnswerFrom, size: referralSize(resp), names: authNames, items: map[string]bool{}}
		for _, key := range slices.Sorted(maps.Keys(authNames)) {
			nsName := authNames[key]
			for _, rr := range resp.GetRecordsForName("A", nsName, "additional") {
				aRR, ok := rr.(*dns.A)
				if !ok {
					continue
				}
				glueKey := strings.ToLower(rr.Header().Name) + "/" + aRR.Addr.String()
				parentGlues[glueKey] = nsName
				ref.items[glueKey] = true
			}
			for _, rr := range resp.GetRecordsForName("AAAA", nsName, "additional") {
				AAAArr, ok := rr.(*dns.AAAA)
				if !ok {
					continue
				}
				glueKey := strings.ToLower(rr.Header().Name) + "/" + AAAArr.Addr.String()
				parentGlues[glueKey] = nsName
				ref.items[glueKey] = true
			}
		}
		referrals = append(referrals, ref)
	}

	// Report when responding parents serve different delegation NS sets.
	setOrder, setServers := delegationNSSets(z, nsResponses)
	if len(setOrder) > 1 {
		if err := appendLog(ctx, &results, testcase, "MULTIPLE_DELEGATION_NS_SET", map[string]any{
			"count":    len(setOrder),
			"ns_names": disagreeingNSNames(setOrder),
		}); err != nil {
			return results, err
		}
		for _, setKey := range setOrder {
			args := map[string]any{}
			setTypedServerListAtKey(args, "ns_set_servers", setKey)
			setTypedServersFromNames(args, strings.Join(uniqueSortedValues(setServers[setKey]), ";"))
			if err := appendLog(ctx, &results, testcase, "DELEGATION_NS_SET", args); err != nil {
				return results, err
			}
		}
	}

	for nsString, nsName := range parentGlues {
		if z.Name.IsInBailiwick(nsName) {
			strictGlue[nsString] = true
			continue
		}
		nsKey := strings.ToLower(nsName.String())
		extendedGlue[nsKey] = append(extendedGlue[nsKey], nsString)
	}

	if sibling := siblingGlue(z, extendedGlue); len(sibling) > 0 {
		args := map[string]any{}
		setTypedServersFromAddrKeysAtKey(args, "servers", sibling)
		if err := appendLog(ctx, &results, testcase, "SIBLING_GLUE_PRESENT", args); err != nil {
			return results, err
		}
	}

	for _, ref := range glueOmissions(z, referrals, parentGlues) {
		if len(ref.inDomain) > 0 {
			args := map[string]any{"size": ref.size}
			logargs.SetNS(args, "", ref.from)
			setTypedServersFromAddrKeysAtKey(args, "servers", ref.inDomain)
			if err := appendLog(ctx, &results, testcase, "IN_DOMAIN_GLUE_OMITTED", args); err != nil {
				return results, err
			}
		}
		if len(ref.sibling) > 0 {
			args := map[string]any{"size": ref.size}
			logargs.SetNS(args, "", ref.from)
			setTypedServersFromAddrKeysAtKey(args, "servers", ref.sibling)
			if err := appendLog(ctx, &results, testcase, "SIBLING_GLUE_OMITTED", args); err != nil {
				return results, err
			}
		}
	}

	strictGlueServers := nameserversFromStrictGlue(ctx, z, strictGlue)

	ibNames, err := allNSNames(ctx, z)
	if err != nil {
		return results, err
	}
	var inBailiwickNames []dnsname.Name
	for _, name := range ibNames {
		if z.Name.IsInBailiwick(name) {
			inBailiwickNames = append(inBailiwickNames, name)
		}
	}

	ibNS, err := allNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	var inBailiwickServers []nameserver.Nameserver
	for _, ns := range ibNS {
		if ns.Address.Is4() && util.IPVersionOK(ctx, constants.IPVersion4) {
			inBailiwickServers = append(inBailiwickServers, ns)
			continue
		}
		if ns.Address.Is6() && util.IPVersionOK(ctx, constants.IPVersion6) {
			inBailiwickServers = append(inBailiwickServers, ns)
		}
	}

	// allNameservers resolved the delegation NS names: their outcomes and parent referrals are recorded.
	sibling, glue := siblingDependency(ctx, z, delegation, parentGlues)
	// SIBLING_GLUE_CYCLE only when no sibling glue resolves the cycle.
	if cycle := siblingCycle(z, delegation, parentGlues); len(cycle) > 0 && len(glue) == 0 {
		if err := appendLog(ctx, &results, testcase, "SIBLING_GLUE_CYCLE", map[string]any{"servers": cycle}); err != nil {
			return results, err
		}
	}
	if len(glue) > 0 {
		args := map[string]any{"domain": z.Name.String(), "zone": sibling.String()}
		setTypedServersFromAddrKeysAtKey(args, "servers", glue)
		if err := appendLog(ctx, &results, testcase, "SIBLING_GLUE_DEPENDENCY", args); err != nil {
			return results, err
		}
	}

	if len(inBailiwickServers) == 0 {
		inBailiwickServers = strictGlueServers
		inBailiwickNames = appendChildNSNamesFromServers(ctx, z, inBailiwickNames, strictGlueServers)
	}

	childIBStrings := map[string]bool{}
	allAddressLookupsFailed := len(inBailiwickNames) > 0
	for _, nsName := range inBailiwickNames {
		nameAddressLookupsFailed := true
		for _, ns := range inBailiwickServers {
			msgA, rrsA, err := getAddrRRs(ctx, ns, nsName, "A", z, testcase)
			if err != nil {
				return results, err
			}
			msgAAAA, rrsAAAA, err := getAddrRRs(ctx, ns, nsName, "AAAA", z, testcase)
			if err != nil {
				return results, err
			}

			if msgA != nil {
				results = append(results, msgA)
			}
			if msgAAAA != nil {
				results = append(results, msgAAAA)
			}
			if msgA == nil || msgAAAA == nil {
				nameAddressLookupsFailed = false
			}

			for _, rr := range append(rrsA, rrsAAAA...) {
				childIBStrings[addrKey(rr)] = true
			}
		}

		if !nameAddressLookupsFailed {
			allAddressLookupsFailed = false
		}
	}
	if allAddressLookupsFailed {
		if err := appendLog(ctx, &results, testcase, "CHILD_ZONE_LAME", map[string]any{}); err != nil {
			return results, err
		}
		return appendTestCaseEnd(ctx, results, testcase)
	}

	// Compare per NS name. Only names with glue take part: a name every
	// parent trimmed cannot be told from one that never had glue, and
	// Delegation01 reports glue missing from the delegation.
	glueByName := addrKeysByName(sortedKeys(strictGlue))
	childByName := addrKeysByName(sortedKeys(childIBStrings))

	ibFaults := 0
	ibExtraChild := []string{}
	for _, nsName := range slices.Sorted(maps.Keys(glueByName)) {
		glueAddrs := glueByName[nsName]
		childAddrs := childByName[nsName]

		if len(childAddrs) == 0 {
			ibFaults++
			if err := appendLog(ctx, &results, testcase, "MISSING_ADDRESS_CHILD", map[string]any{
				"ns": logargs.EndpointName(nsName),
			}); err != nil {
				return results, err
			}
			continue
		}

		unconfirmed := addrKeysNotIn(glueAddrs, childAddrs)
		if len(unconfirmed) > 0 {
			ibFaults++
			args := map[string]any{"ns": logargs.EndpointName(nsName)}
			setTypedServersFromAddrKeysAtKey(args, "parent_servers", unconfirmed)
			setTypedServersFromAddrKeysAtKey(args, "zone_servers", childAddrs)
			if err := appendLog(ctx, &results, testcase, "IN_DOMAIN_ADDR_MISMATCH", args); err != nil {
				return results, err
			}
			continue
		}

		ibExtraChild = append(ibExtraChild, addrKeysNotIn(childAddrs, glueAddrs)...)
	}

	if len(ibExtraChild) > 0 {
		addresses := addressesFromAddrKeys(ibExtraChild)
		if len(addresses) == 0 {
			addresses = append([]string(nil), ibExtraChild...)
			sort.Strings(addresses)
		}
		if err := appendLog(ctx, &results, testcase, "EXTRA_ADDRESS_CHILD", map[string]any{
			"addresses": addresses,
		}); err != nil {
			return results, err
		}
	}

	oobMismatch := []string{}
	glueKeys := slices.Sorted(maps.Keys(extendedGlue))

	for _, glueName := range glueKeys {
		glueStrings := append([]string{}, extendedGlue[glueName]...)
		childOOB := map[string]bool{}

		respA, errA := recurse(ctx, z, glueName, "A")
		if errA == nil && respA.Msg != nil {
			for _, rr := range respA.GetRecordsForName("A", dnsname.New(glueName), "answer") {
				childOOB[addrKey(rr)] = true
			}
		}

		respAAAA, errAAAA := recurse(ctx, z, glueName, "AAAA")
		if errAAAA == nil && respAAAA.Msg != nil {
			for _, rr := range respAAAA.GetRecordsForName("AAAA", dnsname.New(glueName), "answer") {
				childOOB[addrKey(rr)] = true
			}
		}

		settledA, settledAAAA := lookupSettled(respA, errA), lookupSettled(respAAAA, errAAAA)
		var mismatchForGlue []string
		for _, glueString := range glueStrings {
			if childOOB[glueString] || !glueFamilySettled(glueString, settledA, settledAAAA) {
				continue
			}
			mismatchForGlue = append(mismatchForGlue, glueString)
			oobMismatch = append(oobMismatch, glueString)
		}

		if len(mismatchForGlue) > 0 {
			sort.Strings(glueStrings)
			args := map[string]any{}
			setTypedServersFromAddrKeysAtKey(args, "parent_servers", glueStrings)
			setTypedServersFromAddrKeysAtKey(args, "zone_servers", sortedKeys(childOOB))
			if err := appendLog(ctx, &results, testcase, "NOT_IN_DOMAIN_ADDR_MISMATCH", args); err != nil {
				return results, err
			}
		}
	}

	if len(ibExtraChild) == 0 && ibFaults == 0 && len(oobMismatch) == 0 {
		if err := appendLog(ctx, &results, testcase, "ADDRESSES_MATCH", map[string]any{}); err != nil {
			return results, err
		}
	}

	return appendTestCaseEnd(ctx, results, testcase)
}

// Consistency06 runs the CONSISTENCY06 test case.
func Consistency06(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "Consistency06"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	nsnamesAndIP := map[string]bool{}
	mnames := map[string][]string{}
	order := []string{}
	queryType := "SOA"

	list4, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	list5, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	type mnameOutcome struct {
		key   string
		mname string
		skip  bool
	}

	ordered := make([]nameserver.Nameserver, 0, len(list4)+len(list5))
	for _, ns := range append(list4, list5...) {
		key := ns.String()
		if nsnamesAndIP[key] {
			continue
		}
		nsnamesAndIP[key] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		outcomes := make([]mnameOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := mnameOutcome{key: ns.String()}

				disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryType)
				if err != nil {
					return err
				}
				if disabled {
					outcome.skip = true
					outcomes[i] = outcome
					return nil
				}

				resp, err := ns.QueryWithOptions(ctx, z.Name.String(), queryType, nil)
				if err != nil || resp.Msg == nil {
					if _, err := buf.Add("NO_RESPONSE", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				records := resp.GetRecordsForName(queryType, z.Name)
				if len(records) == 0 {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}
				soa, ok := records[0].(*dns.SOA)
				if !ok {
					if _, err := buf.Add("NO_RESPONSE_SOA_QUERY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				outcome.mname = strings.ToLower(soa.Ns)
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.skip || outcome.mname == "" {
				continue
			}
			if _, ok := mnames[outcome.mname]; !ok {
				order = append(order, outcome.mname)
			}
			mnames[outcome.mname] = append(mnames[outcome.mname], outcome.key)
		}
	}

	if len(order) == 1 {
		if err := appendLog(ctx, &results, testcase, "ONE_SOA_MNAME", map[string]any{
			"mname": order[0],
		}); err != nil {
			return results, err
		}
	} else if len(order) > 0 {
		if err := appendLog(ctx, &results, testcase, "MULTIPLE_SOA_MNAMES", map[string]any{
			"count": len(order),
		}); err != nil {
			return results, err
		}
		for _, mname := range order {
			args := map[string]any{
				"mname": mname,
			}
			setTypedServersFromNames(args, strings.Join(uniqueSortedValues(mnames[mname]), ";"))
			if err := appendLog(ctx, &results, testcase, "SOA_MNAME", args); err != nil {
				return results, err
			}
		}
	}

	return appendTestCaseEnd(ctx, results, testcase)
}

type timeParams struct {
	refresh int
	retry   int
	expire  int
	minimum int
}

func defaultQueryParentAll(ctx context.Context, z *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
	if z == nil {
		return nil, fmt.Errorf("zone is nil")
	}
	parent, err := z.Parent(ctx)
	if err != nil || parent == nil {
		return nil, err
	}
	return parent.QueryAll(ctx, name, qtype, parentReferralQueryOptions())
}

// defaultParentZoneName returns the memoized parent zone name; it never triggers a lookup.
func defaultParentZoneName(z *zone.Zone) (dnsname.Name, bool) {
	parent, ok := z.CachedParent()
	if !ok || parent == nil {
		return dnsname.Name{}, false
	}
	return parent.Name, true
}

// defaultParentServers returns the memoized parent nameservers; it never triggers a lookup.
func defaultParentServers(z *zone.Zone) []nameserver.Nameserver {
	parent, ok := z.CachedParent()
	if !ok || parent == nil {
		return nil
	}
	servers, _ := parent.CachedNS()
	return servers
}

// siblingParent returns the parent zone name for the sibling checks, which skip undelegated input.
func siblingParent(z *zone.Zone) (dnsname.Name, bool) {
	if z.Recursor().Undelegated(z.Name.String()) {
		return dnsname.Name{}, false
	}
	return parentZoneName(z)
}

// siblingGlue returns the extended glue items owned at or below the parent zone (RFC 9499 section 7).
func siblingGlue(z *zone.Zone, extendedGlue map[string][]string) []string {
	if len(extendedGlue) == 0 {
		return nil
	}
	parent, ok := siblingParent(z)
	if !ok {
		return nil
	}
	var items []string
	for name, glue := range extendedGlue {
		if parent.IsInBailiwick(dnsname.New(name)) {
			items = append(items, glue...)
		}
	}
	slices.Sort(items)
	return items
}

// gluedNames returns the owner names of the glue union items.
func gluedNames(union map[string]dnsname.Name) map[string]bool {
	out := map[string]bool{}
	for _, name := range union {
		out[name.String()] = true
	}
	return out
}

// siblingCycle returns the sibling domain name servers without glue whose address lookup failed on a loop (RFC 9471 section 3.2).
func siblingCycle(z *zone.Zone, names map[string]dnsname.Name, union map[string]dnsname.Name) []map[string]any {
	parent, ok := siblingParent(z)
	if !ok {
		return nil
	}
	glued := gluedNames(union)
	var out []map[string]any
	for _, key := range slices.Sorted(maps.Keys(names)) {
		name := names[key]
		if z.Name.IsInBailiwick(name) || !parent.IsInBailiwick(name) || glued[key] {
			continue
		}
		outcome, ok := z.Recursor().AddressOutcome(key)
		if !ok || outcome.Reason != recursor.OutcomeLoop {
			continue
		}
		item := map[string]any{"ns": key}
		if outcome.LoopName != "" {
			item["loop_name"] = outcome.LoopName
		}
		out = append(out, item)
	}
	return out
}

// siblingDependency returns the sibling zone the zone depends on cyclically and the sibling glue both resolve through (RFC 9471 section 3.2).
func siblingDependency(ctx context.Context, z *zone.Zone, names map[string]dnsname.Name, union map[string]dnsname.Name) (dnsname.Name, []string) {
	none := dnsname.Name{}
	parent, ok := siblingParent(z)
	if !ok {
		return none, nil
	}
	glued := gluedNames(union)
	var siblings []dnsname.Name
	for _, key := range slices.Sorted(maps.Keys(names)) {
		name := names[key]
		switch {
		case z.Name.IsInBailiwick(name):
			if glued[key] {
				return none, nil
			}
		case parent.IsInBailiwick(name):
			siblings = append(siblings, name)
		default:
			return none, nil
		}
	}
	if len(siblings) == 0 {
		return none, nil
	}
	ref, ok := cachedSiblingReferral(ctx, z, parent, siblings)
	if !ok {
		return none, nil
	}
	for _, name := range siblings {
		if !ref.zone.IsInBailiwick(name) {
			return none, nil
		}
	}
	mutual := false
	for _, name := range ref.names {
		switch {
		case z.Name.IsInBailiwick(name):
			mutual = true
		case !ref.zone.IsInBailiwick(name) || ref.glued[name.String()]:
			return none, nil
		}
	}
	if !mutual {
		return none, nil
	}
	var glue []string
	for item, owner := range union {
		if ref.zone.IsInBailiwick(owner) {
			glue = append(glue, item)
		}
	}
	for item, owner := range ref.glue {
		if z.Name.IsInBailiwick(owner) {
			glue = append(glue, item)
		}
	}
	if len(glue) == 0 {
		return none, nil
	}
	slices.Sort(glue)
	return ref.zone, glue
}

// siblingReferral is the parent referral for a sibling zone.
type siblingReferral struct {
	zone  dnsname.Name
	names map[string]dnsname.Name
	glue  map[string]dnsname.Name
	glued map[string]bool
}

// cachedSiblingReferral reads the parent referral for a sibling domain name server from the run's query cache; it sends no query.
func cachedSiblingReferral(ctx context.Context, z *zone.Zone, parent dnsname.Name, siblings []dnsname.Name) (siblingReferral, bool) {
	prof := profile.FromContext(ctx)
	servers := parentServers(z)
	if prof == nil || len(servers) == 0 {
		return siblingReferral{}, false
	}
	cacheOnly := *prof
	cacheOnly.NoNetwork = true
	cctx := logger.WithContext(profile.WithContext(ctx, &cacheOnly), logger.New())
	for _, name := range siblings {
		for _, qtype := range []string{"A", "AAAA"} {
			for _, ns := range servers {
				resp, err := ns.QueryWithClass(cctx, name.String(), qtype, "IN")
				if err != nil {
					continue
				}
				if ref, ok := siblingReferralFrom(z, parent, name, resp); ok {
					return ref, true
				}
			}
		}
	}
	return siblingReferral{}, false
}

// siblingReferralFrom returns the referral in resp when it delegates a zone below parent that contains name and neither contains nor is below z.
func siblingReferralFrom(z *zone.Zone, parent dnsname.Name, name dnsname.Name, resp packet.Packet) (siblingReferral, bool) {
	if resp.Msg == nil || resp.TC() || resp.Type() != "referral" {
		return siblingReferral{}, false
	}
	nsRRs := resp.GetRecords("NS", "authority")
	if len(nsRRs) == 0 {
		return siblingReferral{}, false
	}
	sibling := dnsname.New(strings.ToLower(nsRRs[0].Header().Name))
	if !parent.IsInBailiwick(sibling) || len(sibling.Labels()) <= len(parent.Labels()) ||
		!sibling.IsInBailiwick(name) || z.Name.IsInBailiwick(sibling) || sibling.IsInBailiwick(z.Name) {
		return siblingReferral{}, false
	}
	ref := siblingReferral{zone: sibling, names: map[string]dnsname.Name{}, glue: map[string]dnsname.Name{}, glued: map[string]bool{}}
	for _, rr := range resp.GetRecordsForName("NS", sibling, "authority") {
		if nsRR, ok := rr.(*dns.NS); ok {
			nsName := dnsname.New(strings.ToLower(nsRR.Ns))
			ref.names[nsName.String()] = nsName
		}
	}
	for key, nsName := range ref.names {
		for _, qtype := range []string{"A", "AAAA"} {
			for _, rr := range resp.GetRecordsForName(qtype, nsName, "additional") {
				ref.glue[addrKey(rr)] = nsName
				ref.glued[key] = true
			}
		}
	}
	return ref, true
}

// referralGlue is the glue of one usable referral and the union items it omits.
type referralGlue struct {
	from     string
	size     int
	names    map[string]dnsname.Name
	items    map[string]bool
	inDomain []string
	sibling  []string
}

// referralSize returns the wire length of a referral, else its unpacked length.
func referralSize(resp packet.Packet) int {
	if n := len(packet.Wire(resp.Msg)); n > 0 {
		return n
	}
	return resp.Msg.Len()
}

// glueOmissions returns the referrals, once per address, lacking union glue for names in their own NS set.
func glueOmissions(z *zone.Zone, referrals []referralGlue, union map[string]dnsname.Name) []referralGlue {
	if z.Recursor().Undelegated(z.Name.String()) {
		return nil
	}
	parent, parentKnown := parentZoneName(z)
	seen := map[string]bool{}
	var out []referralGlue
	for _, ref := range referrals {
		if seen[ref.from] {
			continue
		}
		seen[ref.from] = true
		for item, nsName := range union {
			if _, ok := ref.names[nsName.String()]; !ok || ref.items[item] {
				continue
			}
			switch {
			case z.Name.IsInBailiwick(nsName):
				ref.inDomain = append(ref.inDomain, item)
			case parentKnown && parent.IsInBailiwick(nsName):
				ref.sibling = append(ref.sibling, item)
			}
		}
		if len(ref.inDomain) == 0 && len(ref.sibling) == 0 {
			continue
		}
		slices.Sort(ref.inDomain)
		slices.Sort(ref.sibling)
		out = append(out, ref)
	}
	return out
}

// parentReferralQueryOptions advertises a payload size that fits a full
// referral, so glue arrives complete instead of trimmed to 512 bytes. The
// global default is left alone; it feeds the EDNS and nameserver testcases.
func parentReferralQueryOptions() *nameserver.QueryOptions {
	ednsSize := uint16(constants.EDNSUDPPayloadDNSSECDefault)
	return &nameserver.QueryOptions{EDNSSize: &ednsSize}
}

func defaultRecurse(ctx context.Context, z *zone.Zone, name string, qtype string) (packet.Packet, error) {
	if z == nil || z.Recursor() == nil {
		return packet.Packet{}, fmt.Errorf("missing recursor")
	}
	resp, err := z.Recursor().Recurse(ctx, name, qtype, "IN")
	return resp, recursor.IgnoreCNAMEError(err)
}

func nameserversFromStrictGlue(ctx context.Context, z *zone.Zone, strictGlue map[string]bool) []nameserver.Nameserver {
	var client *transport.Client
	if z != nil && z.Recursor() != nil {
		client = z.Recursor().Client()
	}

	var out []nameserver.Nameserver
	seen := map[string]bool{}
	for _, key := range sortedKeys(strictGlue) {
		nsName, address := parseAddrKey(key)
		if nsName == "" || address == "" {
			continue
		}
		ns, err := nameserver.NewWithContext(ctx, nsName, address, client)
		if err != nil {
			continue
		}
		if ns.Address.Is4() && !util.IPVersionOK(ctx, constants.IPVersion4) {
			continue
		}
		if ns.Address.Is6() && !util.IPVersionOK(ctx, constants.IPVersion6) {
			continue
		}
		nsKey := strings.ToLower(ns.String())
		if seen[nsKey] {
			continue
		}
		seen[nsKey] = true
		out = append(out, ns)
	}
	return out
}

func appendChildNSNamesFromServers(ctx context.Context, z *zone.Zone, names []dnsname.Name, servers []nameserver.Nameserver) []dnsname.Name {
	if z == nil || len(servers) == 0 {
		return names
	}

	seen := map[string]dnsname.Name{}
	for _, name := range names {
		seen[strings.ToLower(name.String())] = name
	}

	for _, ns := range servers {
		resp, err := ns.QueryWithOptions(ctx, z.Name.String(), "NS", nil)
		if err != nil || resp.Msg == nil {
			continue
		}
		for _, rr := range resp.GetRecordsForName("NS", z.Name) {
			nsRR, ok := rr.(*dns.NS)
			if !ok {
				continue
			}
			name := dnsname.New(strings.ToLower(nsRR.Ns))
			if !z.Name.IsInBailiwick(name) {
				continue
			}
			seen[strings.ToLower(name.String())] = name
		}
	}

	keys := slices.Sorted(maps.Keys(seen))

	out := make([]dnsname.Name, 0, len(keys))
	for _, key := range keys {
		out = append(out, seen[key])
	}
	return out
}

// referralNSNames returns the delegation NS names of a usable referral for the
// zone. TC-set responses are skipped: RFC 2181 section 9 allows a partial RRset.
func referralNSNames(z *zone.Zone, resp packet.Packet) (map[string]dnsname.Name, bool) {
	if resp.Msg == nil || resp.TC() || resp.Type() != "referral" {
		return nil, false
	}
	names := map[string]dnsname.Name{}
	for _, rr := range resp.GetRecordsForName("NS", z.Name, "authority") {
		nsRR, ok := rr.(*dns.NS)
		if !ok {
			continue
		}
		name := dnsname.New(strings.ToLower(nsRR.Ns))
		names[name.String()] = name
	}
	if len(names) == 0 {
		return nil, false
	}
	return names, true
}

// disagreeingNSNames returns the NS names not served by every parent: the
// union of the observed delegation sets minus their intersection.
func disagreeingNSNames(setKeys []string) []string {
	counts := map[string]int{}
	for _, setKey := range setKeys {
		for _, name := range strings.Split(setKey, ";") {
			if name == "" {
				continue
			}
			counts[name]++
		}
	}

	var out []string
	for name, count := range counts {
		if count < len(setKeys) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// delegationNSSets groups parent servers by the delegation NS name set they
// serve. Glue is not part of the key: it may be trimmed without any signal.
func delegationNSSets(z *zone.Zone, responses []packet.Packet) ([]string, map[string][]string) {
	order := []string{}
	setServers := map[string][]string{}
	for _, resp := range responses {
		nameSet, ok := referralNSNames(z, resp)
		if !ok {
			continue
		}
		setKey := strings.Join(slices.Sorted(maps.Keys(nameSet)), ";")
		if _, ok := setServers[setKey]; !ok {
			order = append(order, setKey)
		}
		setServers[setKey] = append(setServers[setKey], resp.AnswerFrom)
	}
	return order, setServers
}

func getAddrRRs(ctx context.Context, ns nameserver.Nameserver, name dnsname.Name, qtype string, z *zone.Zone, testcase string) (*logger.Entry, []dns.RR, error) {
	recurseOff := false
	opts := &nameserver.QueryOptions{Recurse: &recurseOff}
	resp, err := ns.QueryWithOptions(ctx, name.String(), qtype, opts)
	if err != nil || resp.Msg == nil {
		entry, addErr := util.LoggerFromContext(ctx).Add("NO_RESPONSE", withNameserverArgs(ns, nil), moduleName, testcase)
		if addErr != nil {
			return nil, nil, addErr
		}
		return entry, nil, nil
	}

	if resp.IsRedirect() {
		recResp, recErr := recurse(ctx, z, name.String(), qtype)
		if recErr == nil && recResp.Msg != nil {
			return nil, recResp.GetRecordsForName(qtype, name, "answer"), nil
		}
		return nil, nil, nil
	}

	if resp.AA() && resp.Rcode() == "NOERROR" {
		return nil, resp.GetRecordsForName(qtype, name, "answer"), nil
	}

	if !(resp.AA() && resp.Rcode() == "NXDOMAIN") {
		entry, addErr := util.LoggerFromContext(ctx).Add("CHILD_NS_FAILED", withNameserverArgs(ns, nil), moduleName, testcase)
		if addErr != nil {
			return nil, nil, addErr
		}
		return entry, nil, nil
	}

	return nil, nil, nil
}

func appendTestCaseEnd(ctx context.Context, results []*logger.Entry, testcase string) ([]*logger.Entry, error) {
	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

func appendLog(ctx context.Context, results *[]*logger.Entry, testcase string, tag string, args map[string]any) error {
	entry, err := util.LoggerFromContext(ctx).Add(tag, args, moduleName, testcase)
	if err != nil {
		return err
	}
	*results = append(*results, entry)
	return nil
}

func withNameserverArgs(ns nameserver.Nameserver, args map[string]any) map[string]any {
	if args == nil {
		args = map[string]any{}
	}
	logargs.NormalizeQueryIdentity(args)
	logargs.SetNS(args, ns.NameString(), ns.AddressString())
	return args
}

func setTypedServersFromNames(args map[string]any, namesList string) {
	setTypedServerListAtKey(args, "servers", namesList)
}

func setTypedServerListAtKey(args map[string]any, key string, namesList string) {
	if args == nil || strings.TrimSpace(namesList) == "" {
		return
	}

	parts := strings.Split(namesList, ";")
	raw, ok := logargs.ServersFromValues(parts)["servers"]
	if !ok {
		return
	}
	servers, ok := raw.([]map[string]any)
	if !ok || len(servers) == 0 {
		return
	}
	args[key] = servers
}

func ipDisabledMessageWithLogger(ctx context.Context, buf *testlogger.Buffer, ns nameserver.Nameserver, rrtypes ...string) (bool, error) {
	if ns.Address.Is6() && !profile.FromContext(ctx).Net.IPv6 {
		for _, rrtype := range rrtypes {
			if _, err := buf.Add("IPV6_DISABLED", withNameserverArgs(ns, map[string]any{
				"query_type": rrtype,
			})); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	if ns.Address.Is4() && !profile.FromContext(ctx).Net.IPv4 {
		for _, rrtype := range rrtypes {
			if _, err := buf.Add("IPV4_DISABLED", withNameserverArgs(ns, map[string]any{
				"query_type": rrtype,
			})); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	return false, nil
}

// lookupSettled reports whether a recursive lookup answered or authoritatively denied the name.
func lookupSettled(resp packet.Packet, err error) bool {
	if err != nil || resp.Msg == nil {
		return false
	}
	switch resp.Msg.Rcode {
	case dns.RcodeSuccess:
		return len(resp.Msg.Answer) > 0 || (resp.AA() && resp.Type() != "referral")
	case dns.RcodeNameError:
		return resp.AA()
	}
	return false
}

// glueFamilySettled reports whether the lookup for the glue address family settled.
func glueFamilySettled(glueString string, settledA, settledAAAA bool) bool {
	_, address := parseAddrKey(glueString)
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return true
	}
	if addr.Is4() {
		return settledA
	}
	return settledAAAA
}

func addrKey(rr dns.RR) string {
	owner := strings.ToLower(rr.Header().Name)
	switch r := rr.(type) {
	case *dns.A:
		return owner + "/" + r.Addr.String()
	case *dns.AAAA:
		return owner + "/" + r.Addr.String()
	default:
		return owner + "/" + rr.String()
	}
}

func sortedKeys(m map[string]bool) []string {
	keys := slices.Sorted(maps.Keys(m))
	return keys
}

// addrKeysByName groups "name/address" keys by their canonical name,
// preserving the order of the input within each group.
func addrKeysByName(keys []string) map[string][]string {
	out := map[string][]string{}
	for _, key := range keys {
		nsName, address := parseAddrKey(key)
		if nsName == "" || address == "" {
			continue
		}
		name := dnsname.New(strings.ToLower(nsName)).String()
		out[name] = append(out[name], key)
	}
	return out
}

// addrKeysNotIn returns the keys of a that are absent from b.
func addrKeysNotIn(a []string, b []string) []string {
	if len(a) == 0 {
		return nil
	}
	inB := make(map[string]bool, len(b))
	for _, key := range b {
		inB[key] = true
	}
	var out []string
	for _, key := range a {
		if !inB[key] {
			out = append(out, key)
		}
	}
	return out
}

func addressesFromAddrKeys(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		address := strings.TrimSpace(value)
		sep := strings.LastIndex(address, "/")
		if sep >= 0 && sep < len(address)-1 {
			address = strings.TrimSpace(address[sep+1:])
		}
		if address == "" || seen[address] {
			continue
		}
		seen[address] = true
		out = append(out, address)
	}
	sort.Strings(out)
	return out
}

func uniqueSortedValues(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func parseAddrKey(value string) (string, string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", ""
	}
	sep := strings.LastIndex(value, "/")
	if sep < 1 || sep >= len(value)-1 {
		return "", value
	}
	name := logargs.EndpointName(value[:sep])
	address := strings.TrimSpace(value[sep+1:])
	return name, address
}

func setTypedServersFromAddrKeysAtKey(args map[string]any, key string, values []string) {
	if args == nil || key == "" || len(values) == 0 {
		return
	}
	seen := map[string]bool{}
	servers := make([]logargs.Server, 0, len(values))
	for _, value := range values {
		ns, address := parseAddrKey(value)
		if ns == "" && address == "" {
			continue
		}
		dedupe := ns + "|" + address
		if seen[dedupe] {
			continue
		}
		seen[dedupe] = true
		servers = append(servers, logargs.Server{NS: ns, Address: address})
	}
	if len(servers) == 0 {
		return
	}
	sort.Slice(servers, func(i, j int) bool {
		left := servers[i].NS + "|" + servers[i].Address
		right := servers[j].NS + "|" + servers[j].Address
		return left < right
	})
	if typed, ok := logargs.Servers(servers)["servers"]; ok {
		args[key] = typed
	}
}
