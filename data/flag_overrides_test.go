// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package data

import (
	"bytes"
	"os"
	"testing"

	"dnsplane/config"
)

func TestFlagsNeverReachConfigFile(t *testing.T) {
	loaded, err := config.LoadFromPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(loaded.Path)
	if err != nil {
		t.Fatal(err)
	}
	file := loaded.Config
	run := *loaded
	var keys []string
	for k := range flagSettings {
		keys = append(keys, k)
	}
	run.Config.DNSPort, run.Config.RESTPort, run.Config.APIEnabled = "5353", "9999", true
	run.Config.ClientSocketPath, run.Config.ClientTCPAddress = "/x.socket", "127.0.0.1:1"
	run.Config.FileLocations = config.FileLocations{DNSServerFile: "/s.json", CacheFile: "/c.json", RecordsSource: &config.RecordsSourceConfig{Type: "file", Location: "/r.json"}}

	configStateMu.RLock()
	previous := configState
	configStateMu.RUnlock()
	t.Cleanup(func() {
		SetFlagOverrides(config.Config{}, config.Config{}, nil)
		configStateMu.Lock()
		configState = previous
		configStateMu.Unlock()
	})
	SetConfig(&run)
	SetFlagOverrides(file, run.Config, keys)

	SaveSettings(run.Config)
	after, err := os.ReadFile(loaded.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("saving wrote flag values to the config file:\n%s", after)
	}

	got := LoadSettings()
	if got.DNSPort != "5353" || got.FileLocations.CacheFile != "/c.json" || got.FileLocations.RecordsSource.Location != "/r.json" {
		t.Errorf("flags were lost when loading: port %s, files %+v", got.DNSPort, got.FileLocations)
	}

	got.DNSPort = "5400"
	SettingChangedByUser("dns_port")
	SaveSettings(got)
	saved, err := config.Read(loaded.Path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.DNSPort != "5400" {
		t.Errorf("port set by the user was not saved, got %s", saved.DNSPort)
	}
	if saved.RESTPort != file.RESTPort {
		t.Errorf("apiport = %s, want %s from the file", saved.RESTPort, file.RESTPort)
	}
}
