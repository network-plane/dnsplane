// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package resolver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"dnsplane/adblock"
	"dnsplane/config"
	"dnsplane/data"
	"dnsplane/dnsrecordcache"
	"dnsplane/dnsrecords"
	"dnsplane/dnsservers"
)

func cacheRow(name, value string) dnsrecordcache.CacheRecord {
	return dnsrecordcache.CacheRecord{
		DNSRecord: dnsrecords.DNSRecord{Name: name, Type: "A", Value: value, TTL: 3600},
		Expiry:    time.Now().Add(time.Hour),
	}
}

// newCacheTestStore returns a store with one local record, one cached A record and rows filler cache entries.
func newCacheTestStore(rows int) *data.DNSResolverData {
	cache := make([]dnsrecordcache.CacheRecord, 0, rows+1)
	for i := 0; i < rows; i++ {
		cache = append(cache, cacheRow(fmt.Sprintf("host%d.filler.example.", i), "10.1.2.3"))
	}
	cache = append(cache, cacheRow("cached.example.", "10.0.0.1"))
	store := &data.DNSResolverData{
		Settings:     config.Config{CacheRecords: true, LocalRecordsEnabled: true, MinCacheTTLSeconds: 60},
		DNSServers:   []dnsservers.DNSServer{{Address: "192.0.2.1", Port: "53", Active: true}},
		DNSRecords:   []dnsrecords.DNSRecord{{Name: "local.example", Type: "A", Value: "10.0.0.9", TTL: 300}},
		CacheRecords: cache,
		BlockList:    adblock.NewBlockList(),
	}
	store.WarmIndexes()
	return store
}

func askA(r *Resolver, name string) *dns.Msg {
	q := dns.Question{Name: name, Qtype: dns.TypeA, Qclass: dns.ClassINET}
	msg := &dns.Msg{}
	msg.SetQuestion(q.Name, q.Qtype)
	r.HandleQuestion(context.Background(), q, msg)
	return msg
}

// BenchmarkResolve measures dnsplane's own overhead per query (the upstream stub answers instantly).
func BenchmarkResolve(b *testing.B) {
	for _, rows := range []int{0, 1000, 10000, 100000} {
		for _, kind := range []string{"local", "cached", "first"} {
			b.Run(fmt.Sprintf("%s/rows=%d", kind, rows), func(b *testing.B) {
				r := New(Config{Store: newCacheTestStore(rows), Upstream: &recordingUpstream{}})
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					name := kind + ".example."
					if kind == "first" {
						name = fmt.Sprintf("new%d.example.", i)
					}
					if len(askA(r, name).Answer) == 0 {
						b.Fatalf("no answer for %s", name)
					}
				}
			})
		}
	}
}

func TestLocalAnswerIsNotCached(t *testing.T) {
	store := newCacheTestStore(0)
	r := New(Config{Store: store, Upstream: &recordingUpstream{}})
	if got := len(askA(r, "local.example.").Answer); got != 1 {
		t.Fatalf("want 1 local answer, got %d", got)
	}
	if got := store.CacheRecordCount(); got != 1 {
		t.Fatalf("local answer must not be cached: want 1 cache row, got %d", got)
	}
}

// scriptedUpstream answers with the current IP, or "no such record" when ip is empty, and can be held or failed.
type scriptedUpstream struct {
	mu    sync.Mutex
	ip    string
	rcode int
	err   error
	calls int
	hold  chan struct{} // when non-nil, queries wait here
}

func (u *scriptedUpstream) set(f func()) { u.mu.Lock(); f(); u.mu.Unlock() }

func (u *scriptedUpstream) count() (n int) { u.set(func() { n = u.calls }); return }

func (u *scriptedUpstream) Query(_ context.Context, q dns.Question, _ dnsservers.UpstreamEndpoint) (*dns.Msg, error) {
	u.mu.Lock()
	u.calls++
	ip, rcode, err, hold := u.ip, u.rcode, u.err, u.hold
	u.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if err != nil {
		return nil, err
	}
	msg := &dns.Msg{}
	msg.Rcode = rcode
	if ip == "" {
		msg.Ns = []dns.RR{&dns.SOA{
			Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 900},
			Ns:  "ns.example.", Mbox: "admin.example.", Minttl: 300,
		}}
		return msg, nil
	}
	msg.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300}, A: net.ParseIP(ip),
	}}
	return msg, nil
}

func answerIP(msg *dns.Msg) string {
	if len(msg.Answer) == 0 {
		return ""
	}
	return msg.Answer[0].(*dns.A).A.String()
}

// waitIdle waits until no background refresh is running.
func waitIdle(t *testing.T, r *Resolver) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		busy := false
		r.refreshing.Range(func(_, _ any) bool { busy = true; return false })
		if !busy {
			return
		}
	}
	t.Fatal("background refresh did not finish")
}

// Every request asks the upstreams: the cached reply goes out first and the next request sees the new answer.
func TestCachedReplyStillRefreshesFromUpstream(t *testing.T) {
	store := newCacheTestStore(10)
	up := &scriptedUpstream{ip: "1.1.1.1"}
	r := New(Config{Store: store, Upstream: up})
	steps := []struct{ upstreamNow, wantReply string }{
		{"1.1.1.1", "1.1.1.1"}, // miss: first upstream reply
		{"2.2.2.2", "1.1.1.1"}, // cached reply, refreshed behind it
		{"2.2.2.2", "2.2.2.2"}, // refreshed answer
		{"", "2.2.2.2"},        // record removed upstream
		{"", ""},               // removal visible on the next request
		{"3.3.3.3", ""},        // record is back
		{"3.3.3.3", "3.3.3.3"},
	}
	for i, st := range steps {
		up.set(func() { up.ip = st.upstreamNow })
		if got := answerIP(askA(r, "moving.example.")); got != st.wantReply {
			t.Fatalf("request %d: want %q, got %q", i+1, st.wantReply, got)
		}
		waitIdle(t, r)
		if got := up.count(); got != i+1 {
			t.Fatalf("request %d: want %d upstream queries, got %d", i+1, i+1, got)
		}
	}
	if got := store.CacheRecordCount(); got != 12 {
		t.Fatalf("changed answers must reuse their cache row: want 12 rows, got %d", got)
	}
}

func TestCachedReplyDoesNotWaitForUpstream(t *testing.T) {
	up := &scriptedUpstream{ip: "1.1.1.1", hold: make(chan struct{})}
	r := New(Config{Store: newCacheTestStore(0), Upstream: up})
	for i := 0; i < 5; i++ { // returns although the upstream is still held
		if got := answerIP(askA(r, "cached.example.")); got != "10.0.0.1" {
			t.Fatalf("want cached 10.0.0.1, got %q", got)
		}
	}
	close(up.hold)
	waitIdle(t, r)
	if got := up.count(); got != 1 {
		t.Fatalf("simultaneous requests must share one refresh, got %d", got)
	}
}

func TestFailedRefreshKeepsCachedAnswer(t *testing.T) {
	up := &scriptedUpstream{err: errors.New("down")}
	r := New(Config{Store: newCacheTestStore(0), Upstream: up})
	for i := 0; i < 3; i++ {
		if got := answerIP(askA(r, "cached.example.")); got != "10.0.0.1" {
			t.Fatalf("want cached 10.0.0.1, got %q", got)
		}
		waitIdle(t, r)
	}
}

func TestNegativeAnswerIsCachedAndKeepsRcode(t *testing.T) {
	for _, rcode := range []int{dns.RcodeSuccess, dns.RcodeNameError} {
		var outcome string
		observe := func(_, _, o, _, _ string, _ time.Duration, _ string) { outcome = o }
		store := newCacheTestStore(0)
		r := New(Config{Store: store, Upstream: &scriptedUpstream{rcode: rcode}, QueryObserver: observe})
		ask := func(want string) {
			t.Helper()
			msg := askA(r, "missing.example.")
			if msg.Rcode != rcode || len(msg.Answer) != 0 || len(msg.Ns) != 1 || outcome != want {
				t.Fatalf("want rcode %d from %q with SOA only, got %q %v", rcode, want, outcome, msg)
			}
			waitIdle(t, r)
		}
		ask("none")
		ask("cache")
		store.UpdateCacheRecordsInMemory(nil) // cache clear
		ask("none")
	}
}

// hangingUpstream never answers; it returns only when the query context ends.
type hangingUpstream struct{}

func (hangingUpstream) Query(ctx context.Context, _ dns.Question, _ dnsservers.UpstreamEndpoint) (*dns.Msg, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestUpstreamTimeoutAlwaysReturns(t *testing.T) {
	r := New(Config{Store: newCacheTestStore(0), Upstream: hangingUpstream{}, UpstreamTimeout: 5 * time.Millisecond})
	for i := 0; i < 30; i++ {
		done := make(chan struct{})
		go func() {
			askA(r, "dead.example.")
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("query %d never returned after the upstream timeout", i)
		}
	}
}

// ageCache moves every cache row's request and upstream-answer times into the past.
func ageCache(store *data.DNSResolverData, sinceRequest, sinceAnswer time.Duration) {
	rows := store.GetCacheRecords()
	for i := range rows {
		rows[i].LastQuery = time.Now().Add(-sinceRequest)
		rows[i].Timestamp = time.Now().Add(-sinceAnswer)
	}
	store.UpdateCacheRecordsInMemory(rows)
}

func TestCacheReuseAndHardRefresh(t *testing.T) {
	store := newCacheTestStore(0)
	store.Settings.CacheReuseSeconds = 10
	store.Settings.CacheHardRefreshSeconds = 3600
	store.Settings.MinCacheTTLSeconds = 86400 // keep expiry out of the way
	up := &scriptedUpstream{ip: "1.1.1.1"}
	r := New(Config{Store: store, Upstream: up})
	want := 0
	ask := func(what string, asksUpstream bool) {
		t.Helper()
		if asksUpstream {
			want++
		}
		if got := answerIP(askA(r, "busy.example.")); got != "1.1.1.1" {
			t.Fatalf("%s: got %q", what, got)
		}
		waitIdle(t, r)
		if got := up.count(); got != want {
			t.Fatalf("%s: want %d upstream queries, got %d", what, want, got)
		}
	}
	ask("first request", true)
	ask("immediate repeat", false)
	ageCache(store, 11*time.Second, 11*time.Second)
	ask("after 11s of silence", true)
	for since := 8 * time.Second; since < time.Hour; since += 8 * time.Second {
		ageCache(store, 8*time.Second, since)
		ask(fmt.Sprintf("every 8s, %s after the last answer", since), false)
	}
	ageCache(store, 8*time.Second, time.Hour)
	ask("every 8s, hard refresh due", true)
	ask("after hard refresh", false)
	store.Settings.CacheReuseSeconds = 0
	ask("reuse off", true)
}

func TestNegativeAnswerIsNeverReused(t *testing.T) {
	store := newCacheTestStore(0)
	store.Settings.CacheReuseSeconds = 10
	up := &scriptedUpstream{rcode: dns.RcodeNameError}
	r := New(Config{Store: store, Upstream: up})
	for i := 1; i <= 3; i++ {
		askA(r, "missing.example.")
		waitIdle(t, r)
		if got := up.count(); got != i {
			t.Fatalf("request %d: want %d upstream queries, got %d", i, i, got)
		}
	}
}
