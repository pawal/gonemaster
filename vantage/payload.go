// Package vantage runs one payload of the vantage node protocol and builds its report.
package vantage

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/logger"
)

// ProtocolVersion is the version of the vantage node protocol this package implements.
const ProtocolVersion = 1

// WantDNSSECChain is the Want value that asks for the DNSSEC chain summary.
const WantDNSSECChain = "dnssec_chain"

// maxStoredLevel is the highest level a payload may set in stored_level.
const maxStoredLevel = "INFO"

// maxTimeoutSeconds is the longest timeout a time.Duration can express.
const maxTimeoutSeconds = int64(math.MaxInt64 / time.Second)

// Payload describes one assignment.
type Payload struct {
	Protocol       int             `json:"protocol"`
	Assignment     string          `json:"assignment"`
	Domain         string          `json:"domain"`
	Tests          []string        `json:"tests"`
	Profile        json.RawMessage `json:"profile,omitempty"`
	Nameservers    []Nameserver    `json:"nameservers"`
	DSInfo         []DS            `json:"ds_info"`
	StoredLevel    string          `json:"stored_level"`
	TimeoutSeconds int             `json:"timeout_seconds"`
	Want           []string        `json:"want"`
}

// Nameserver is one undelegated nameserver.
type Nameserver struct {
	NS string `json:"ns"`
	IP string `json:"ip,omitempty"`
}

// DS is one undelegated DS record.
type DS struct {
	KeyTag    int    `json:"keytag"`
	Algorithm int    `json:"algorithm"`
	DigType   int    `json:"digtype"`
	Digest    string `json:"digest"`
}

// ParsePayload decodes and checks a payload, ignoring unknown fields and unknown Want values.
func ParsePayload(text []byte) (Payload, error) {
	var p Payload
	if err := json.Unmarshal(text, &p); err != nil {
		// Another protocol version can have other field types.
		if p.Protocol != 0 {
			err = cmp.Or(p.checkProtocol(), err)
		}
		return Payload{}, fmt.Errorf("payload: %w", err)
	}
	if err := p.validate(); err != nil {
		return Payload{}, fmt.Errorf("payload: %w", err)
	}
	return p, nil
}

func (p Payload) checkProtocol() error {
	if p.Protocol != ProtocolVersion {
		return fmt.Errorf("protocol %d is not supported, expected %d", p.Protocol, ProtocolVersion)
	}
	return nil
}

func (p Payload) validate() error {
	if err := p.checkProtocol(); err != nil {
		return err
	}
	if strings.TrimSpace(p.Assignment) == "" {
		return errors.New("assignment is required")
	}
	if strings.TrimSpace(p.Domain) == "" {
		return errors.New("domain is required")
	}
	levels := logger.Levels()
	level, ok := levels[p.StoredLevel]
	if !ok {
		return fmt.Errorf("stored_level %q is not a level", p.StoredLevel)
	}
	if level > levels[maxStoredLevel] {
		return fmt.Errorf("stored_level %s is above %s", p.StoredLevel, maxStoredLevel)
	}
	if p.TimeoutSeconds <= 0 {
		return errors.New("timeout_seconds must be above zero")
	}
	if int64(p.TimeoutSeconds) > maxTimeoutSeconds {
		return fmt.Errorf("timeout_seconds %d is above %d", p.TimeoutSeconds, maxTimeoutSeconds)
	}
	_, _, err := p.undelegated()
	return err
}

// undelegated returns the checked and normalized engine rows of Nameservers and DSInfo.
func (p Payload) undelegated() ([]engine.UndelegatedNameserver, []engine.UndelegatedDSInfo, error) {
	nameservers := make([]engine.UndelegatedNameserver, 0, len(p.Nameservers))
	for _, row := range p.Nameservers {
		nameservers = append(nameservers, engine.UndelegatedNameserver{Name: row.NS, IP: row.IP})
	}
	ds := make([]engine.UndelegatedDSInfo, 0, len(p.DSInfo))
	for _, row := range p.DSInfo {
		ds = append(ds, engine.UndelegatedDSInfo{
			KeyTag:     row.KeyTag,
			Algorithm:  row.Algorithm,
			DigestType: row.DigType,
			Digest:     row.Digest,
		})
	}
	return engine.NormalizeUndelegatedInputs(nameservers, ds)
}
