// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInspectFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	content := `
port: 5353
serverr_tcp: "127.0.0.1:1"
api_enabled: true
cache_records: true
file_locations:
  dnsserver_file: a.json
  cachee: b.json
  records_source: {type: file, location: r.json, watch: "yes"}
log: {log_severity: info}
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := InspectFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]SettingProblem{
		"port":                                {Kind: SettingWrongType, WantType: "text in quotes"},
		"serverr_tcp":                         {Kind: SettingUnknown, Suggestion: "server_tcp"},
		"file_locations.cachee":               {Kind: SettingUnknown, Suggestion: "cache"},
		"file_locations.records_source.watch": {Kind: SettingWrongType, WantType: "true or false"},
	}
	for _, p := range got {
		w, ok := want[p.Key]
		if !ok {
			t.Errorf("unexpected problem: %+v", p)
			continue
		}
		w.Key = p.Key
		if p != w {
			t.Errorf("got %+v, want %+v", p, w)
		}
		delete(want, p.Key)
	}
	for k := range want {
		t.Errorf("problem with %s not reported", k)
	}
}

// The config the server writes for itself must inspect clean.
func TestInspectFileDefaultConfig(t *testing.T) {
	loaded, err := LoadFromPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := InspectFile(loaded.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("default config has problems: %+v", got)
	}
}

func TestLoadReadOnlyWritesNothing(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "new")
	loaded, err := LoadReadOnly(missing + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Created || loaded.Path != filepath.Join(missing, FileName) {
		t.Errorf("missing config: got %+v", loaded)
	}

	legacy := filepath.Join(dir, FileNameJSON)
	if err := os.WriteFile(legacy, []byte(`{"port":"5353"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err = LoadReadOnly(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Path != legacy || loaded.Config.DNSPort != "5353" {
		t.Errorf("legacy config: got path %s port %s", loaded.Path, loaded.Config.DNSPort)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("read-only load changed the folder: %v", entries)
	}
}
