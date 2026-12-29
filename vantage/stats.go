package vantage

import (
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"codeberg.org/pawal/gonemaster/engine/logargs"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
)

// queryCounter counts the queries of a run per address family.
type queryCounter struct {
	ipv4, ipv6 int
}

// count is a log callback; the logger does not call it concurrently.
func (c *queryCounter) count(entry *logger.Entry) error {
	if entry.Tag != "EXTERNAL_QUERY" {
		return nil
	}
	text, _ := entry.Args[logargs.KeyAddress].(string)
	addr, err := netip.ParseAddr(text)
	switch {
	case err != nil:
	case addr.Is4():
		c.ipv4++
	default:
		c.ipv6++
	}
	return nil
}

// addressTimings merges counters keyed "name/address" into one summary per address, sorted by address.
func addressTimings(times map[string][]time.Duration, timeouts, refused map[string]int) []AddressTiming {
	byAddress := map[string]*AddressTiming{}
	timing := func(key string) *AddressTiming {
		address := key[strings.LastIndex(key, "/")+1:]
		if byAddress[address] == nil {
			byAddress[address] = &AddressTiming{Address: address}
		}
		return byAddress[address]
	}
	samples := map[*AddressTiming][]time.Duration{}
	for key, durations := range times {
		t := timing(key)
		samples[t] = append(samples[t], durations...)
	}
	for t, durations := range samples {
		stats := nameserver.ComputeTimingStats(durations)
		t.Count, t.MinMS, t.MaxMS = stats.Count, stats.Min, stats.Max
		t.MedianMS, t.AvgMS, t.StddevMS = stats.Median, stats.Avg, stats.Stddev
	}
	for key, count := range timeouts {
		timing(key).TimeoutCount += count
	}
	for key, count := range refused {
		timing(key).RefusedCount += count
	}
	timings := make([]AddressTiming, 0, len(byAddress))
	for _, address := range slices.Sorted(maps.Keys(byAddress)) {
		timings = append(timings, *byAddress[address])
	}
	return timings
}
