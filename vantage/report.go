package vantage

import (
	"time"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/dnssecchain"
)

// Status values of a Report.
const (
	StatusDone   = "done"
	StatusFailed = "failed"
)

// Code values of a ReportError.
const (
	ErrorEnginePanic = "engine_panic"
	ErrorEngine      = "engine_error"
)

// Report is the result of one assignment.
type Report struct {
	Protocol          int                  `json:"protocol"`
	Assignment        string               `json:"assignment"`
	Status            string               `json:"status"`
	Error             *ReportError         `json:"error,omitempty"`
	EngineVersion     string               `json:"engine_version"`
	OutputRevision    int                  `json:"output_revision"`
	StartedAt         time.Time            `json:"started_at"`
	DurationMS        int64                `json:"duration_ms"`
	Entries           []engine.LogEntry    `json:"entries"`
	QueryStats        QueryStats           `json:"query_stats"`
	NameserverTimings []AddressTiming      `json:"nameserver_timings"`
	Sources           Sources              `json:"sources"`
	BadkeysDataset    string               `json:"badkeys_dataset"`
	DNSSECChain       *dnssecchain.Summary `json:"dnssec_chain,omitempty"`
}

// ReportError is the reason of a failed report.
type ReportError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// QueryStats counts the queries and cache lookups of a run.
type QueryStats struct {
	QueriesIPv4 int `json:"queries_ipv4"`
	QueriesIPv6 int `json:"queries_ipv6"`
	CacheHits   int `json:"cache_hits"`
	CacheMisses int `json:"cache_misses"`
}

// AddressTiming summarises the query times of one nameserver address.
type AddressTiming struct {
	Address      string  `json:"address"`
	Count        int     `json:"count"`
	MinMS        float64 `json:"min_ms"`
	MaxMS        float64 `json:"max_ms"`
	MedianMS     float64 `json:"median_ms"`
	AvgMS        float64 `json:"avg_ms"`
	StddevMS     float64 `json:"stddev_ms"`
	TimeoutCount int     `json:"timeout_count"`
	RefusedCount int     `json:"refused_count"`
}

// Sources are the source addresses of a run, empty for a family it did not use.
type Sources struct {
	IPv4 string `json:"ipv4,omitempty"`
	IPv6 string `json:"ipv6,omitempty"`
}
