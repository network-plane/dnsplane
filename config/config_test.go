// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFromPathCreatesDefaultConfig(t *testing.T) {
	dir := t.TempDir()
	loaded, err := LoadFromPath(dir)
	if err != nil {
		t.Fatalf("LoadFromPath(%q) error: %v", dir, err)
	}
	if !loaded.Created {
		t.Error("expected Created true when creating default config")
	}
	if loaded.Config.Log.Dir == "" {
		t.Error("default config should have non-empty Log.Dir")
	}
	if loaded.Config.ClientSocketPath == "" {
		t.Error("default config should have non-empty ClientSocketPath")
	}
	if loaded.Config.PrettyJSON {
		t.Error("default config should have pretty_json false")
	}
	if !loaded.Config.LocalRecordsEnabled {
		t.Error("default config should have local_records_enabled true")
	}
	// Config file should exist
	if _, err := os.Stat(loaded.Path); err != nil {
		t.Errorf("config file not created at %q: %v", loaded.Path, err)
	}
	expectedPath := filepath.Join(dir, FileName)
	if loaded.Path != expectedPath {
		t.Errorf("loaded.Path = %q, want %q", loaded.Path, expectedPath)
	}
}

// Legacy configs without cache_warm_* keys must keep documented defaults (warm on, 10s interval).
func TestUnmarshalJSON_CacheWarmLegacyDefaults(t *testing.T) {
	raw := []byte(`{"port":"53","apiport":"8080","file_locations":{"dnsservers":"a.json","cache":"b.json","records_source":{"type":"file","location":"r.json"}},"DNSRecordSettings":{"auto_build_ptr_from_a":true,"forward_ptr_queries":false},"log":{"log_dir":"./l","log_severity":"none","log_rotation":"size","log_rotation_size_mb":100,"log_rotation_time_days":7}}`)
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if !c.CacheWarmEnabled {
		t.Fatal("cache_warm_enabled absent: want default true")
	}
	if c.CacheWarmIntervalSeconds != 10 {
		t.Fatalf("cache_warm_interval_seconds absent: want 10, got %d", c.CacheWarmIntervalSeconds)
	}
}

func TestApplyDefaults_PprofListenWhenEnabled(t *testing.T) {
	c := &Config{PprofEnabled: true, PprofListen: ""}
	c.applyDefaults(t.TempDir())
	if c.PprofListen != "127.0.0.1:6060" {
		t.Fatalf("PprofListen = %q, want 127.0.0.1:6060", c.PprofListen)
	}
}

func TestApplyDefaults_DashboardResolutionLogCap(t *testing.T) {
	c := &Config{}
	c.applyDefaults(t.TempDir())
	if c.DashboardResolutionLogCap != 1000 {
		t.Fatalf("DashboardResolutionLogCap = %d, want 1000", c.DashboardResolutionLogCap)
	}
	c2 := &Config{DashboardResolutionLogCap: 5000}
	c2.applyDefaults(t.TempDir())
	if c2.DashboardResolutionLogCap != 5000 {
		t.Fatalf("DashboardResolutionLogCap = %d, want 5000", c2.DashboardResolutionLogCap)
	}
	c3 := &Config{DashboardResolutionLogCap: 2000000}
	c3.applyDefaults(t.TempDir())
	if c3.DashboardResolutionLogCap != 1000000 {
		t.Fatalf("DashboardResolutionLogCap = %d, want clamp 1000000", c3.DashboardResolutionLogCap)
	}
}

func TestCacheReuseSettings(t *testing.T) {
	for _, tc := range []struct {
		in          string
		reuse, hard int
	}{
		{`{}`, 10, 3600},
		{`{"cache_reuse_seconds":0}`, 0, 3600},
		{`{"cache_reuse_seconds":30,"cache_hard_refresh_seconds":600}`, 30, 600},
	} {
		var c Config
		if err := json.Unmarshal([]byte(tc.in), &c); err != nil {
			t.Fatal(err)
		}
		c.Normalize(t.TempDir())
		out, err := json.Marshal(c) // a saved config must load back unchanged
		if err != nil {
			t.Fatal(err)
		}
		var back Config
		if err := json.Unmarshal(out, &back); err != nil {
			t.Fatal(err)
		}
		for _, got := range []Config{c, back} {
			if got.CacheReuseSeconds != tc.reuse || got.CacheHardRefreshSeconds != tc.hard {
				t.Fatalf("%s: want %d/%d, got %d/%d", tc.in, tc.reuse, tc.hard, got.CacheReuseSeconds, got.CacheHardRefreshSeconds)
			}
		}
	}
}
