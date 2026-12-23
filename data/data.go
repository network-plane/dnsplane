// Package data loads and persists resolver JSON (servers, records, cache) and runs async cache saves.
//
// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only
package data

import (
	"bytes"
	"dnsplane/adblock"
	"dnsplane/config"
	"dnsplane/dnsrecordcache"
	"dnsplane/dnsrecords"
	"dnsplane/dnsservers"
	"dnsplane/internal/atomicfile"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// AdblockSource records a loaded adblock list source (file path or URL) and how many domains were added from it.
type AdblockSource struct {
	Source string
	Count  int
}

// DNSResolverData holds all the data for the DNS resolver
type DNSResolverData struct {
	Settings              DNSResolverSettings
	Stats                 DNSStats
	DNSServers            []dnsservers.DNSServer
	DNSRecords            []dnsrecords.DNSRecord
	CacheRecords          []dnsrecordcache.CacheRecord
	cacheRecordIdx        map[string][]int // normalized name|type -> CacheRecords indices
	dnsRecordIdx          map[string][]int // normalized name|type -> DNSRecords indices (non-PTR)
	BlockList             *adblock.BlockList
	AdblockSources        []AdblockSource // loaded files/URLs and count per source (order preserved)
	mu                    sync.RWMutex
	negCache              negativeCache
	persistCh             chan struct{}
	persistStop           chan struct{} // closed by Close to skip the save delay
	persistWg             sync.WaitGroup
	persistCloseOnce      sync.Once
	upstreamHealth        *UpstreamHealthTracker
	statsCacheHits        atomic.Int64
	statsQueriesAnswered  atomic.Int64
	statsTotalQueries     atomic.Int64
	statsTotalBlocks      atomic.Int64
	statsQueriesForwarded atomic.Int64

	stopRecordsSourceWatch func()

	// Cache compaction schedule (background loop in main updates these for /stats/dashboard).
	cacheCompactScheduleMu  sync.RWMutex
	nextCacheCompactAt      time.Time
	lastCacheCompactAt      time.Time
	lastCacheCompactRemoved int
	cacheCompactBump        chan struct{} // size 1; manual compact wakes loop to reset deadline
}

// clusterSkipNotify: when non-zero, storeRecords skips notifying cluster after a successful save (avoids push loops).
var clusterSkipNotify int32

var (
	clusterRecordsNotifyMu sync.Mutex
	clusterRecordsNotify   func()
)

// SetClusterRecordsNotify registers a callback invoked after local DNS records are persisted successfully.
// Pass nil to clear. Used by the cluster manager to push updates to peers.
func SetClusterRecordsNotify(fn func()) {
	clusterRecordsNotifyMu.Lock()
	defer clusterRecordsNotifyMu.Unlock()
	clusterRecordsNotify = fn
}

func callClusterRecordsNotify() {
	clusterRecordsNotifyMu.Lock()
	fn := clusterRecordsNotify
	clusterRecordsNotifyMu.Unlock()
	if fn != nil {
		fn()
	}
}

// DNSStats holds the data for the DNS statistics
type DNSStats struct {
	TotalQueries          int       `json:"total_queries"`
	TotalCacheHits        int       `json:"total_cache_hits"`
	TotalBlocks           int       `json:"total_blocks"`
	TotalQueriesForwarded int       `json:"total_queries_forwarded"`
	TotalQueriesAnswered  int       `json:"total_queries_answered"`
	ServerStartTime       time.Time `json:"server_start_time"`
}

// DNSResolverSettings is an alias to the configuration structure.
type DNSResolverSettings = config.Config

// DNSRecordSettings is an alias to the record settings persisted in config.
type DNSRecordSettings = config.DNSRecordSettings

// FileLocations is an alias to config-defined file locations.
type FileLocations = config.FileLocations

var (
	instance      *DNSResolverData
	configStateMu sync.RWMutex
	configState   *config.Loaded
)

// SetConfig stores the loaded configuration for subsequent data operations.
func SetConfig(loaded *config.Loaded) {
	if loaded == nil {
		fatalResolver("data: configuration not provided")
	}
	configStateMu.Lock()
	defer configStateMu.Unlock()
	clone := *loaded
	configState = &clone
	SetDashboardResolutionLogCap(clone.Config.DashboardResolutionLogCap)
}

func currentConfig() config.Loaded {
	configStateMu.RLock()
	defer configStateMu.RUnlock()
	if configState == nil {
		fatalResolver("data: configuration not initialised; call data.SetConfig before use")
	}
	return *configState
}

// ConfigPath returns the config file in use.
func ConfigPath() string {
	cfg := currentConfig()
	return cfg.Path
}

func updateStoredConfig(cfgPath string, cfg config.Config) {
	configStateMu.Lock()
	defer configStateMu.Unlock()
	if configState == nil {
		configState = &config.Loaded{}
	}
	configState.Path = cfgPath
	configState.Config = cfg
}

// CacheRecord holds the data for the cache records
type CacheRecord struct {
	DNSRecord dnsrecords.DNSRecord `json:"dns_record"`
	Expiry    time.Time            `json:"expiry,omitempty"`
	Timestamp time.Time            `json:"timestamp,omitempty"`
	LastQuery time.Time            `json:"last_query,omitempty"`
}

// GetInstance returns the singleton instance of DNSResolverData
func GetInstance() *DNSResolverData {
	if instance == nil {
		instance = &DNSResolverData{}
		if err := instance.Initialize(); err != nil {
			fatalResolver("data: failed to initialise resolver data", "error", err)
		}
	}
	return instance
}

// Initialize loads all data from JSON files
func (d *DNSResolverData) Initialize() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	cfg := currentConfig()
	d.Settings = cfg.Config

	servers, err := LoadDNSServers()
	if err != nil {
		return fmt.Errorf("load dns servers from %s: %w", cfg.Config.FileLocations.DNSServerFile, err)
	}
	records, err := LoadDNSRecords()
	if err != nil {
		loc := ""
		if rs := cfg.Config.FileLocations.RecordsSource; rs != nil {
			loc = rs.Location
		}
		return fmt.Errorf("load dns records from %s: %w", loc, err)
	}
	cache, err := LoadCacheRecords()
	if err != nil {
		return fmt.Errorf("load cache records from %s: %w", cfg.Config.FileLocations.CacheFile, err)
	}

	d.DNSServers = servers
	d.DNSRecords = records
	d.CacheRecords = cache
	d.rebuildDNSRecordIndexLocked()
	d.rebuildCacheIndexLocked()
	d.upstreamHealth = NewUpstreamHealthTracker()
	d.BlockList = adblock.NewBlockList()
	d.AdblockSources = nil

	// Load adblock list files from config one by one; merge into single block list and log added each time
	for _, path := range cfg.Config.AdblockListFiles {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		before := d.BlockList.Count()
		if err := adblock.LoadFromFile(d.BlockList, path); err != nil {
			resolverSlog().Warn("adblock: failed to load list file", "path", path, "error", err)
			continue
		}
		after := d.BlockList.Count()
		d.AdblockSources = append(d.AdblockSources, AdblockSource{Source: path, Count: after - before})
		resolverSlog().Info("adblock: loaded list file", "added", after-before, "path", path, "total_domains", after)
	}

	d.Stats = DNSStats{ServerStartTime: time.Now()}

	d.persistCh = make(chan struct{}, 1)
	d.persistStop = make(chan struct{})
	d.cacheCompactBump = make(chan struct{}, 1)
	d.persistWg.Add(1)
	go d.cachePersistWorker()

	// When records are loaded from URL or git, refresh periodically
	if rs := cfg.Config.FileLocations.RecordsSource; rs != nil {
		t := strings.ToLower(strings.TrimSpace(rs.Type))
		if (t == config.RecordsSourceURL || t == config.RecordsSourceGit) && rs.RefreshIntervalSeconds > 0 {
			interval := time.Duration(rs.RefreshIntervalSeconds) * time.Second
			go d.recordsRefreshLoop(interval)
		}
		if t == config.RecordsSourceBindDir && rs.RefreshIntervalSeconds > 0 {
			interval := time.Duration(rs.RefreshIntervalSeconds) * time.Second
			go d.recordsRefreshLoop(interval)
		}
		if t == config.RecordsSourceBindDir && rs.Watch {
			wdir := strings.TrimSpace(rs.Location)
			if wdir != "" {
				d.stopRecordsSourceWatch = startBindDirWatch(d, wdir)
			}
		}
	}

	return nil
}

// recordsRefreshLoop re-loads records from the remote source (url/git) at the given interval.
func (d *DNSResolverData) recordsRefreshLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		records, err := LoadDNSRecords()
		if err != nil {
			resolverSlog().Warn("records refresh failed", "error", err)
			continue
		}
		d.storeRecords(records, false)
		resolverSlog().Info("records refresh completed", "records", len(records))
	}
}

// cachePersistDelay groups cache changes into one disk write instead of rewriting the file per change.
const cachePersistDelay = 30 * time.Second

// cachePersistWorker writes cache snapshots to disk when signaled, at most once per cachePersistDelay.
// Handlers only update memory and signal; disk I/O stays off the query path.
func (d *DNSResolverData) cachePersistWorker() {
	defer d.persistWg.Done()
	for range d.persistCh {
		select {
		case <-time.After(cachePersistDelay):
		case <-d.persistStop:
		}
		// The snapshot below covers any change signaled during the delay.
		select {
		case <-d.persistCh:
		default:
		}
		d.mu.RLock()
		snapshot := copyCacheRecords(d.CacheRecords)
		d.mu.RUnlock()
		if err := SaveCacheRecords(snapshot); err != nil {
			resolverSlog().Error("failed to save cache records", "error", err)
		}
	}
}

// Close stops the async cache persist worker and waits for any pending write to finish.
// Call this on server shutdown so the cache file is flushed.
func (d *DNSResolverData) Close() {
	if d == nil {
		return
	}
	if d.stopRecordsSourceWatch != nil {
		d.stopRecordsSourceWatch()
		d.stopRecordsSourceWatch = nil
	}
	d.persistCloseOnce.Do(func() {
		if d.persistCh != nil {
			close(d.persistStop)
			close(d.persistCh)
			d.persistWg.Wait()
		}
	})
}

// GetResolverSettings returns the current DNS server settings
func (d *DNSResolverData) GetResolverSettings() DNSResolverSettings {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.Settings
}

// UpdateSettings updates the DNS server settings
func (d *DNSResolverData) UpdateSettings(settings DNSResolverSettings) {
	d.mu.Lock()
	d.Settings = settings
	d.mu.Unlock()
	SaveSettings(settings)
}

// UpdateSettingsInMemory replaces the settings without persisting them to disk.
func (d *DNSResolverData) UpdateSettingsInMemory(settings DNSResolverSettings) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Settings = settings
}

// GetStats returns the current DNS statistics
func (d *DNSResolverData) GetStats() DNSStats {
	d.mu.RLock()
	s := d.Stats
	d.mu.RUnlock()
	s.TotalQueries = int(d.statsTotalQueries.Load())
	s.TotalCacheHits = int(d.statsCacheHits.Load())
	s.TotalBlocks = int(d.statsTotalBlocks.Load())
	s.TotalQueriesForwarded = int(d.statsQueriesForwarded.Load())
	s.TotalQueriesAnswered = int(d.statsQueriesAnswered.Load())
	return s
}

// UpdateStats updates the DNS statistics
func (d *DNSResolverData) UpdateStats(stats DNSStats) {
	d.mu.Lock()
	d.Stats = stats
	d.mu.Unlock()
	d.statsTotalQueries.Store(int64(stats.TotalQueries))
	d.statsCacheHits.Store(int64(stats.TotalCacheHits))
	d.statsTotalBlocks.Store(int64(stats.TotalBlocks))
	d.statsQueriesForwarded.Store(int64(stats.TotalQueriesForwarded))
	d.statsQueriesAnswered.Store(int64(stats.TotalQueriesAnswered))
}

// GetServers returns the current DNS servers
func (d *DNSResolverData) GetServers() []dnsservers.DNSServer {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return copyDNSServers(d.DNSServers)
}

// UpdateServers updates the DNS servers
func (d *DNSResolverData) UpdateServers(servers []dnsservers.DNSServer) {
	d.mu.Lock()
	d.DNSServers = servers
	d.mu.Unlock()
	d.negCache.clear() // other upstreams may know names the old ones did not
	if err := SaveDNSServers(servers); err != nil {
		resolverSlog().Error("failed to save DNS servers", "error", err)
	}
}

// GetRecords returns the current DNS records
func (d *DNSResolverData) GetRecords() []dnsrecords.DNSRecord {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return copyDNSRecords(d.DNSRecords)
}

// UpdateRecords updates the DNS records
func (d *DNSResolverData) UpdateRecords(records []dnsrecords.DNSRecord) error {
	d.mu.RLock()
	reject := d.Settings.ClusterRejectLocalWrites
	d.mu.RUnlock()
	if reject {
		return fmt.Errorf("cluster: local record writes are disabled on this node (cluster_reject_local_writes)")
	}
	if RecordsSourceIsReadOnly() {
		return fmt.Errorf("records source is read-only")
	}
	d.storeRecords(records, true)
	return nil
}

// UpdateRecordsInMemory replaces DNS records without writing to disk.
func (d *DNSResolverData) UpdateRecordsInMemory(records []dnsrecords.DNSRecord) error {
	d.mu.RLock()
	reject := d.Settings.ClusterRejectLocalWrites
	d.mu.RUnlock()
	if reject {
		return fmt.Errorf("cluster: local record writes are disabled on this node (cluster_reject_local_writes)")
	}
	if RecordsSourceIsReadOnly() {
		return fmt.Errorf("records source is read-only")
	}
	d.storeRecords(records, false)
	return nil
}

// GetCacheRecords returns the current cache records
func (d *DNSResolverData) GetCacheRecords() []dnsrecordcache.CacheRecord {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return copyCacheRecords(d.CacheRecords)
}

// ReadDNSRecords runs fn with the live DNS record slice held under RLock.
// Do not retain the slice after fn returns.
func (d *DNSResolverData) ReadDNSRecords(fn func([]dnsrecords.DNSRecord)) {
	if fn == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	fn(d.DNSRecords)
}

// ReadCacheRecords runs fn with the live cache slice held under RLock.
// Do not retain the slice after fn returns.
func (d *DNSResolverData) ReadCacheRecords(fn func([]dnsrecordcache.CacheRecord)) {
	if fn == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	fn(d.CacheRecords)
}

// UpdateCacheRecords updates the cache records
func (d *DNSResolverData) UpdateCacheRecords(records []dnsrecordcache.CacheRecord) {
	d.storeCacheRecords(records, true)
}

// ReplaceCacheRecords stores a fresh upstream answer for qname+recordType without copying or re-indexing the
// cache, and retires older rows it supersedes. Empty records means the name or type no longer exists.
func (d *DNSResolverData) ReplaceCacheRecords(qname, recordType string, records []dnsrecordcache.CacheRecord) {
	d.mu.Lock()
	d.replaceCacheRecordsLocked(qname, recordType, records)
	d.mu.Unlock()
	if len(records) > 0 {
		d.negCache.remove(qname, recordType)
	}
	d.signalCachePersist()
}

// ReuseCachedAnswer reports whether a cached answer requested at now may stand without asking the upstreams:
// the previous request or upstream answer is less than cache_reuse_seconds old, and the last upstream answer is
// less than cache_hard_refresh_seconds old. When it may, the request is noted, which extends the reuse window.
func (d *DNSResolverData) ReuseCachedAnswer(qname, recordType string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	reuse := time.Duration(d.Settings.CacheReuseSeconds) * time.Second
	if reuse <= 0 {
		return false
	}
	hard := time.Duration(d.Settings.CacheHardRefreshSeconds) * time.Second
	if hard <= 0 {
		hard = time.Hour
	}
	ok := false
	for _, i := range d.cacheRecordIdx[dnsCacheIdxKey(qname, recordType)] {
		row := &d.CacheRecords[i]
		// Timestamp is the last upstream answer, LastQuery the last request.
		if !now.Before(row.Expiry) || now.Sub(row.Timestamp) >= hard || now.Sub(row.LastQuery) >= reuse {
			continue
		}
		ok = true
		if now.After(row.LastQuery) {
			row.LastQuery = now
		}
	}
	return ok
}

// UpdateCacheRecordsInMemory replaces cache records without writing to disk.
func (d *DNSResolverData) UpdateCacheRecordsInMemory(records []dnsrecordcache.CacheRecord) {
	d.storeCacheRecords(records, false)
}

// IncrementTotalQueries increments the total queries count
func (d *DNSResolverData) IncrementTotalQueries() {
	d.statsTotalQueries.Add(1)
}

// IncrementCacheHits increments the cache hits count
func (d *DNSResolverData) IncrementCacheHits() {
	d.statsCacheHits.Add(1)
}

// IncrementTotalBlocks increments the total blocks count
func (d *DNSResolverData) IncrementTotalBlocks() {
	d.statsTotalBlocks.Add(1)
}

// IncrementQueriesForwarded increments the queries forwarded count
func (d *DNSResolverData) IncrementQueriesForwarded() {
	d.statsQueriesForwarded.Add(1)
}

// IncrementQueriesAnswered increments the queries answered count
func (d *DNSResolverData) IncrementQueriesAnswered() {
	d.statsQueriesAnswered.Add(1)
}

// GetBlockList returns the adblock list
func (d *DNSResolverData) GetBlockList() *adblock.BlockList {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.BlockList
}

// RecordAdblockSource appends a loaded source (file path or URL) and the count of domains added from it.
func (d *DNSResolverData) RecordAdblockSource(source string, count int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.AdblockSources = append(d.AdblockSources, AdblockSource{Source: source, Count: count})
}

// GetAdblockSources returns a copy of the loaded adblock sources (files/URLs and count per source).
func (d *DNSResolverData) GetAdblockSources() []AdblockSource {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.AdblockSources) == 0 {
		return nil
	}
	out := make([]AdblockSource, len(d.AdblockSources))
	copy(out, d.AdblockSources)
	return out
}

// ClearAdblockSources clears the list of loaded adblock sources (e.g. when the block list is cleared).
func (d *DNSResolverData) ClearAdblockSources() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.AdblockSources = nil
}

// LoadFromJSON reads a JSON file and unmarshals it into a struct
func LoadFromJSON[T any](filePath string) (T, error) {
	var result T
	data, err := os.ReadFile(filePath) // #nosec G304 -- path from operator/config
	if err != nil {
		return result, err
	}

	if err := json.Unmarshal(data, &result); err != nil {
		return result, err
	}

	return result, nil
}

// SaveToJSON marshals data and saves it to a JSON file. Indentation follows config pretty_json (default off = compact).
func SaveToJSON[T any](filePath string, data T) error {
	pretty := currentConfig().Config.PrettyJSON
	return writeJSONFile(filePath, data, pretty)
}

// writeJSONFile writes JSON to path. indent=false avoids SetIndent for large machine-written files (e.g. dnscache.json).
func writeJSONFile[T any](filePath string, data T, indent bool) error {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	if indent {
		encoder.SetIndent("", "  ")
	}
	if err := encoder.Encode(data); err != nil {
		return err
	}
	return atomicfile.Write(filePath, buf.Bytes(), 0o600)
}

// LoadDNSServers reads the dnsservers.json file and returns the list of DNS servers
func LoadDNSServers() ([]dnsservers.DNSServer, error) {
	type serversType struct {
		Servers []dnsservers.DNSServer `json:"dnsservers"`
	}

	paths := currentConfig().Config.FileLocations
	servers, err := LoadFromJSON[serversType](paths.DNSServerFile)
	if err != nil {
		return nil, err
	}
	return servers.Servers, nil
}

// SaveDNSServers saves the DNS servers to the dnsservers.json file
func SaveDNSServers(dnsServers []dnsservers.DNSServer) error {
	type serversType struct {
		Servers []dnsservers.DNSServer `json:"dnsservers"`
	}

	data := serversType{Servers: dnsServers}
	paths := currentConfig().Config.FileLocations
	return SaveToJSON(paths.DNSServerFile, data)
}

// ReloadRecordsFromSource reloads records from the configured source into memory without persisting to a JSON file.
func (d *DNSResolverData) ReloadRecordsFromSource() (int, error) {
	records, err := LoadDNSRecords()
	if err != nil {
		return 0, err
	}
	d.storeRecords(records, false)
	return len(records), nil
}

// ReloadDNSRecordsFromSource reloads the singleton resolver's records from the configured source.
func ReloadDNSRecordsFromSource() (int, error) {
	return GetInstance().ReloadRecordsFromSource()
}

// LoadDNSRecords loads DNS records from the configured records_source (file, URL, git, or bind_dir).
// Record names are canonicalized (trailing dot stripped) for consistent display.
func LoadDNSRecords() ([]dnsrecords.DNSRecord, error) {
	paths := currentConfig().Config.FileLocations
	rs := paths.RecordsSource
	if rs == nil {
		return nil, fmt.Errorf("records_source not configured")
	}
	t := strings.ToLower(strings.TrimSpace(rs.Type))
	loc := strings.TrimSpace(rs.Location)
	if loc == "" {
		return nil, fmt.Errorf("records_source location is empty")
	}
	switch t {
	case config.RecordsSourceURL:
		return loadRecordsFromURL(loc)
	case config.RecordsSourceGit:
		return loadRecordsFromGit(loc)
	case config.RecordsSourceBindDir:
		return loadRecordsBindDir(rs)
	case config.RecordsSourceFile:
		fallthrough
	default:
		type recordsType struct {
			Records []dnsrecords.DNSRecord `json:"records"`
		}
		records, err := LoadFromJSON[recordsType](loc)
		if err != nil {
			return nil, err
		}
		for i := range records.Records {
			records.Records[i].Name = dnsrecords.CanonicalizeRecordNameForStorage(records.Records[i].Name)
		}
		return records.Records, nil
	}
}

// SaveDNSRecords saves the DNS records to the records source path.
// No-op when records source is URL or git (read-only).
func SaveDNSRecords(gDNSRecords []dnsrecords.DNSRecord) error {
	if RecordsSourceIsReadOnly() {
		return nil
	}
	paths := currentConfig().Config.FileLocations
	if paths.RecordsSource == nil {
		return fmt.Errorf("records_source not configured")
	}
	type recordsType struct {
		Records []dnsrecords.DNSRecord `json:"records"`
	}
	data := recordsType{Records: gDNSRecords}
	return SaveToJSON(paths.RecordsSource.Location, data)
}

// LoadCacheRecords reads the dnscache.json file and returns the list of cache records
func LoadCacheRecords() ([]dnsrecordcache.CacheRecord, error) {
	type cacheType struct {
		Cache []dnsrecordcache.CacheRecord `json:"cache"`
	}
	paths := currentConfig().Config.FileLocations
	path := paths.CacheFile
	cache, err := LoadFromJSON[cacheType](path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		resolverSlog().Error("cache file unreadable or corrupt; starting with empty cache", "path", path, "error", err)
		_, _ = fmt.Fprintf(os.Stderr, "dnsplane: cache file %s is corrupt (%v); starting with empty cache\n", path, err)
		return nil, nil
	}
	return cache.Cache, nil
}

// SaveCacheRecords saves the cache records to the dnscache.json file
func SaveCacheRecords(cacheRecords []dnsrecordcache.CacheRecord) error {
	type cacheType struct {
		Cache []dnsrecordcache.CacheRecord `json:"cache"`
	}

	data := cacheType{Cache: cacheRecords}
	cfg := currentConfig().Config
	return writeJSONFile(cfg.FileLocations.CacheFile, data, cfg.PrettyJSON)
}

func (d *DNSResolverData) storeRecords(records []dnsrecords.DNSRecord, persist bool) {
	dnsIdx := buildDNSRecordIndex(records)
	d.mu.Lock()
	d.DNSRecords = records
	d.dnsRecordIdx = dnsIdx
	d.mu.Unlock()
	if persist {
		if err := SaveDNSRecords(records); err != nil {
			resolverSlog().Error("failed to save DNS records", "error", err)
		} else if atomic.LoadInt32(&clusterSkipNotify) == 0 {
			callClusterRecordsNotify()
		}
	}
}

// ApplyClusterRecords replaces in-memory and persisted DNS records from a cluster peer.
// Returns an error if the records source is read-only (URL/git).
func (d *DNSResolverData) ApplyClusterRecords(records []dnsrecords.DNSRecord) error {
	if RecordsSourceIsReadOnly() {
		return fmt.Errorf("cluster: records source is read-only")
	}
	rec := copyDNSRecords(records)
	for i := range rec {
		rec[i].Name = dnsrecords.CanonicalizeRecordNameForStorage(rec[i].Name)
	}
	atomic.StoreInt32(&clusterSkipNotify, 1)
	defer atomic.StoreInt32(&clusterSkipNotify, 0)
	d.storeRecords(rec, true)
	return nil
}

func (d *DNSResolverData) storeCacheRecords(records []dnsrecordcache.CacheRecord, persist bool) {
	cacheIdx := buildCacheRecordIndex(records)
	d.mu.Lock()
	d.CacheRecords = records
	d.cacheRecordIdx = cacheIdx
	d.mu.Unlock()
	d.negCache.clear() // whole-cache replacement (clear, load) also drops cached negative answers
	if persist {
		d.signalCachePersist()
	}
}

func (d *DNSResolverData) signalCachePersist() {
	if d.persistCh == nil {
		return
	}
	select {
	case d.persistCh <- struct{}{}:
	default:
		// A write is already pending; skip to avoid blocking the DNS path
	}
}

func copyDNSRecords(src []dnsrecords.DNSRecord) []dnsrecords.DNSRecord {
	if len(src) == 0 {
		return nil
	}
	dst := make([]dnsrecords.DNSRecord, len(src))
	copy(dst, src)
	return dst
}

func copyDNSServers(src []dnsservers.DNSServer) []dnsservers.DNSServer {
	if len(src) == 0 {
		return nil
	}
	dst := make([]dnsservers.DNSServer, len(src))
	copy(dst, src)
	return dst
}

func copyCacheRecords(src []dnsrecordcache.CacheRecord) []dnsrecordcache.CacheRecord {
	if len(src) == 0 {
		return nil
	}
	dst := make([]dnsrecordcache.CacheRecord, len(src))
	copy(dst, src)
	return dst
}

// InitializeJSONFiles creates JSON files if missing. URL/git record sources have no local records file.
func InitializeJSONFiles() {
	paths := currentConfig().Config.FileLocations
	CreateFileIfNotExists(paths.DNSServerFile, `{"dnsservers":[{"address": "1.1.1.1","port": "53","active": false,"local_resolver": false,"adblocker": false }]}`)
	if !RecordsSourceIsReadOnly() && paths.RecordsSource != nil {
		CreateFileIfNotExists(paths.RecordsSource.Location, `{"records": [{"name": "example.com.", "type": "A", "value": "93.184.216.34", "ttl": 3600, "last_query": "0001-01-01T00:00:00Z"}]}`)
	}
	CreateFileIfNotExists(paths.CacheFile, `{"cache": [{"dns_record": {"name": "example.com","type": "A","value": "192.168.1.1","ttl": 3600,"added_on": "2024-05-01T12:00:00Z","updated_on": "2024-05-05T18:30:00Z","mac": "00:1A:2B:3C:4D:5E","last_query": "2024-05-07T15:45:00Z"},"expiry": "2024-05-10T12:00:00Z","timestamp": "2024-05-07T12:30:00Z","last_query": "2024-05-07T14:00:00Z"}]}`)
}

// CreateFileIfNotExists creates a file with the given filename and content if it does not exist
func CreateFileIfNotExists(filename, content string) {
	if _, err := os.Stat(filename); err == nil {
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		fatalResolver("failed to stat data file before create", "path", filename, "error", err)
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0o750); err != nil {
		fatalResolver("failed to create directory for data file", "path", filename, "error", err)
	}
	if err := atomicfile.Write(filename, []byte(content), 0o600); err != nil {
		fatalResolver("failed to create data file", "path", filename, "error", err)
	}
}

// LoadSettings reads the config file and returns its settings, with the command line flags still applied.
func LoadSettings() DNSResolverSettings {
	info := currentConfig()
	cfg, err := config.Read(info.Path)
	if err != nil {
		fatalResolver("failed to read settings", "error", err)
	}
	running := withFlags(*cfg)
	updateStoredConfig(info.Path, running)
	return running
}

// SaveSettings saves the settings to the config file. Values that only came from command line flags are not saved.
func SaveSettings(settings DNSResolverSettings) {
	info := currentConfig()
	if err := config.Save(info.WriteConfigPath(), withoutFlags(settings)); err != nil {
		fatalResolver("failed to save settings", "error", err)
	}
	updateStoredConfig(info.Path, settings)
}
