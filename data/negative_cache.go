// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package data

import (
	"sync"
	"time"

	"github.com/miekg/dns"

	"dnsplane/safecast"
)

const (
	negativeCacheMaxTTL     = time.Hour
	negativeCacheMaxEntries = 20000
)

// negativeCache remembers NXDOMAIN and "no such record type" answers (RFC 2308), in memory only.
type negativeCache struct {
	mu sync.RWMutex
	m  map[string]negativeEntry
}

type negativeEntry struct {
	rcode  int
	soa    *dns.SOA
	expiry time.Time
}

func (c *negativeCache) clear() {
	c.mu.Lock()
	c.m = nil
	c.mu.Unlock()
}

func (c *negativeCache) remove(qname, recordType string) {
	c.mu.Lock()
	delete(c.m, dnsCacheIdxKey(qname, recordType))
	c.mu.Unlock()
}

// StoreNegativeAnswer caches an NXDOMAIN or empty NOERROR answer for the lifetime given by the SOA in ns.
// Answers without an SOA are not cached.
func (d *DNSResolverData) StoreNegativeAnswer(qname, recordType string, rcode int, ns []dns.RR) {
	if rcode != dns.RcodeSuccess && rcode != dns.RcodeNameError {
		return
	}
	var soa *dns.SOA
	for _, rr := range ns {
		if s, ok := rr.(*dns.SOA); ok {
			soa = dns.Copy(s).(*dns.SOA)
			break
		}
	}
	if soa == nil {
		return
	}
	ttl := min(time.Duration(min(soa.Hdr.Ttl, soa.Minttl))*time.Second, negativeCacheMaxTTL)
	if ttl <= 0 {
		return
	}
	k := dnsCacheIdxKey(qname, recordType)
	c := &d.negCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]negativeEntry)
	}
	if _, exists := c.m[k]; !exists && len(c.m) >= negativeCacheMaxEntries {
		for victim := range c.m { // full: evict an arbitrary entry
			delete(c.m, victim)
			break
		}
	}
	c.m[k] = negativeEntry{rcode: rcode, soa: soa, expiry: time.Now().Add(ttl)}
}

// LookupNegativeAnswer returns the cached rcode and authority section for a name+type known to have no answer.
func (d *DNSResolverData) LookupNegativeAnswer(qname, recordType string) (rcode int, ns []dns.RR, ok bool) {
	k := dnsCacheIdxKey(qname, recordType)
	c := &d.negCache
	c.mu.RLock()
	e, found := c.m[k]
	c.mu.RUnlock()
	if !found {
		return 0, nil, false
	}
	left := time.Until(e.expiry)
	if left <= 0 {
		c.mu.Lock()
		if cur, still := c.m[k]; still && !time.Now().Before(cur.expiry) {
			delete(c.m, k)
		}
		c.mu.Unlock()
		return 0, nil, false
	}
	soa := dns.Copy(e.soa).(*dns.SOA)
	soa.Hdr.Ttl = safecast.IntToUint32Clamp(int(left / time.Second))
	return e.rcode, []dns.RR{soa}, true
}
