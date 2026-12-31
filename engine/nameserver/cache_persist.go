package nameserver

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"codeberg.org/pawal/gonemaster/engine/packet"
)

// Entry is a portable representation of a single nameserver cache record.
type Entry struct {
	// Address is the nameserver address that owns the entry.
	Address string
	// Key is the normalized packet cache lookup key.
	Key string
	// Message is the wire-format DNS response packet.
	Message []byte
	// AnswerFrom records the responder address captured with the packet.
	AnswerFrom string
	// Protocol is the transport that carried the reply, "udp" or "tcp".
	Protocol string
	// NoMessage marks a cached nil response entry.
	NoMessage bool
	// Malformed is the reason a NoMessage entry's reply could not be used.
	Malformed string
}

// ExportEntries returns a deterministic snapshot of the cache contents.
func (c *CacheStore) ExportEntries() ([]Entry, error) {
	if c == nil {
		return nil, nil
	}

	c.mu.Lock()
	cacheByAddress := make(map[string]*queryCache, len(c.cacheByAddress))
	maps.Copy(cacheByAddress, c.cacheByAddress)
	runCacheByAddr := maps.Clone(c.runCacheByAddr)
	c.mu.Unlock()

	addresses := slices.Sorted(maps.Keys(cacheByAddress))

	entries := make([]Entry, 0)
	for _, address := range addresses {
		cache := cacheByAddress[address]
		if cache == nil {
			continue
		}
		cache.mu.Lock()
		data := map[string]*packet.Packet{}
		maps.Copy(data, cache.data)
		if run := runCacheByAddr[address]; run != nil {
			run.failures.mu.Lock()
			maps.Copy(data, run.failures.data)
			run.failures.mu.Unlock()
		}
		for _, key := range slices.Sorted(maps.Keys(data)) {
			entry := Entry{
				Address: address,
				Key:     key,
			}
			value := data[key]
			if value == nil || value.Msg == nil {
				entry.NoMessage = true
				if value != nil && value.Malformed != "" {
					entry.Protocol, entry.Malformed = value.Protocol, value.Malformed
				}
				entries = append(entries, entry)
				continue
			}
			wire, err := value.Data()
			if err != nil {
				cache.mu.Unlock()
				return nil, fmt.Errorf("pack nameserver cache entry (%s, %s): %w", address, key, err)
			}
			entry.Message = wire
			entry.AnswerFrom = value.AnswerFrom
			entry.Protocol = value.Protocol
			entries = append(entries, entry)
		}
		cache.mu.Unlock()
	}

	return entries, nil
}

// ImportEntries merges the supplied entries into the cache store.
func (c *CacheStore) ImportEntries(entries []Entry) error {
	if c == nil {
		return fmt.Errorf("cache store is nil")
	}

	for idx, entry := range entries {
		address, err := normalizeCacheAddress(entry.Address)
		if err != nil {
			return fmt.Errorf("entry %d: %w", idx, err)
		}
		key := strings.TrimSpace(entry.Key)
		if key == "" {
			return fmt.Errorf("entry %d: key is required", idx)
		}
		cache := c.cacheForAddress(address)
		if cache == nil {
			return fmt.Errorf("entry %d: cache unavailable for address %s", idx, address)
		}

		if entry.NoMessage {
			var marker *packet.Packet
			if entry.Malformed != "" {
				marker = &packet.Packet{Protocol: entry.Protocol, Malformed: entry.Malformed}
				cache.markUnlogged(key)
			}
			cache.set(key, marker)
			continue
		}
		if len(entry.Message) == 0 {
			return fmt.Errorf("entry %d: message is required when no_message is false", idx)
		}
		msg := packet.FromWire(entry.Message)
		if err := msg.Unpack(); err != nil {
			return fmt.Errorf("entry %d: unpack message: %w", idx, err)
		}
		cache.set(key, &packet.Packet{
			Msg:        msg,
			AnswerFrom: strings.TrimSpace(entry.AnswerFrom),
			Protocol:   entry.Protocol,
		})
	}
	return nil
}

func normalizeCacheAddress(value string) (string, error) {
	address := strings.TrimSpace(value)
	if address == "" {
		return "", fmt.Errorf("address is required")
	}
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return "", fmt.Errorf("invalid address %q: %w", value, err)
	}
	return addr.String(), nil
}
