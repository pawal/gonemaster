package vantage

import (
	"slices"
	"testing"
	"time"
)

func TestAddressTimings(t *testing.T) {
	const ms = time.Millisecond
	times := map[string][]time.Duration{
		"ns1.example.net/192.0.2.53": {2 * ms, 4 * ms, 4 * ms, 4 * ms},
		"ns2.example.net/192.0.2.53": {5 * ms, 5 * ms, 7 * ms, 9 * ms},
		"ns1.example.net/2001:db8::53": {
			3 * ms,
		},
	}
	timeouts := map[string]int{
		"ns1.example.net/192.0.2.53": 1,
		"ns2.example.net/192.0.2.53": 2,
		"ns3.example.net/192.0.2.54": 4,
	}
	refused := map[string]int{"ns1.example.net/2001:db8::53": 1}

	want := []AddressTiming{
		{Address: "192.0.2.53", Count: 8, MinMS: 2, MaxMS: 9, MedianMS: 4.5, AvgMS: 5, StddevMS: 2, TimeoutCount: 3},
		{Address: "192.0.2.54", TimeoutCount: 4},
		{Address: "2001:db8::53", Count: 1, MinMS: 3, MaxMS: 3, MedianMS: 3, AvgMS: 3, RefusedCount: 1},
	}
	if got := addressTimings(times, timeouts, refused); !slices.Equal(got, want) {
		t.Fatalf("timings = %+v, want %+v", got, want)
	}
}

func TestQueryCounterIgnoresOtherEntries(t *testing.T) {
	var counter queryCounter
	other := externalQuery(t, "192.0.2.53")
	other.Tag = "EXTERNAL_RESPONSE"
	if err := counter.count(other); err != nil {
		t.Fatal(err)
	}
	if err := counter.count(externalQuery(t, "not an address")); err != nil {
		t.Fatal(err)
	}
	if counter != (queryCounter{}) {
		t.Fatalf("counter = %+v, want zero", counter)
	}
}
