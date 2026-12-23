// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package data

import (
	"sync"

	"dnsplane/config"
)

// Command line flags change what the running server uses, never what is in the config file. The values of both are
// kept here, so saving can put the file's own values back and loading can apply the flags again.
var flagOverrides struct {
	mu       sync.Mutex
	keys     []string
	replaced map[string]bool // overrides the user has since replaced with "server set"
	file     config.Config   // values in the config file
	running  config.Config   // values from the flags
}

// flagSettings copies each setting that has a command line flag, by its name in the config file.
var flagSettings = map[string]func(dst, src *config.Config){
	"port":                      func(dst, src *config.Config) { dst.DNSPort = src.DNSPort },
	"apiport":                   func(dst, src *config.Config) { dst.RESTPort = src.RESTPort },
	"api":                       func(dst, src *config.Config) { dst.APIEnabled = src.APIEnabled },
	"server_socket":             func(dst, src *config.Config) { dst.ClientSocketPath = src.ClientSocketPath },
	"server_tcp":                func(dst, src *config.Config) { dst.ClientTCPAddress = src.ClientTCPAddress },
	"file_locations.dnsservers": func(dst, src *config.Config) { dst.FileLocations.DNSServerFile = src.FileLocations.DNSServerFile },
	"file_locations.cache":      func(dst, src *config.Config) { dst.FileLocations.CacheFile = src.FileLocations.CacheFile },
	"file_locations.dnsrecords": copyRecordsSource,
}

func copyRecordsSource(dst, src *config.Config) {
	dst.FileLocations.RecordsSource = nil
	if rs := src.FileLocations.RecordsSource; rs != nil {
		c := *rs
		dst.FileLocations.RecordsSource = &c
	}
}

// Other names "server set" accepts for these settings.
var flagSettingAliases = map[string]string{
	"dns_port":                "port",
	"api_port":                "apiport",
	"api_enabled":             "api",
	"dnsservers":              "file_locations.dnsservers",
	"dnsservers_file":         "file_locations.dnsservers",
	"cache":                   "file_locations.cache",
	"cache_file":              "file_locations.cache",
	"dnsrecords":              "file_locations.dnsrecords",
	"dnsrecords_file":         "file_locations.dnsrecords",
	"records_source_location": "file_locations.dnsrecords",
	"records_source_type":     "file_locations.dnsrecords",
}

// SetFlagOverrides records which settings (keys of flagSettings) came from flags, with the values from the config
// file and the values the server runs with.
func SetFlagOverrides(file, running config.Config, keys []string) {
	flagOverrides.mu.Lock()
	defer flagOverrides.mu.Unlock()
	flagOverrides.keys = append([]string(nil), keys...)
	flagOverrides.replaced = map[string]bool{}
	flagOverrides.file, flagOverrides.running = config.Config{}, config.Config{}
	for _, k := range keys {
		flagSettings[k](&flagOverrides.file, &file)
		flagSettings[k](&flagOverrides.running, &running)
	}
}

// SettingChangedByUser notes that the user set a value on purpose, so it is saved even if a flag had set it before.
func SettingChangedByUser(setting string) {
	if k, ok := flagSettingAliases[setting]; ok {
		setting = k
	}
	flagOverrides.mu.Lock()
	defer flagOverrides.mu.Unlock()
	if flagOverrides.replaced != nil {
		flagOverrides.replaced[setting] = true
	}
}

// withoutFlags returns cfg with the config file's own values for settings that only a flag has changed.
func withoutFlags(cfg config.Config) config.Config {
	flagOverrides.mu.Lock()
	defer flagOverrides.mu.Unlock()
	for _, k := range flagOverrides.keys {
		if !flagOverrides.replaced[k] {
			flagSettings[k](&cfg, &flagOverrides.file)
		}
	}
	return cfg
}

// withFlags applies the flags to a config that was just read from the file.
func withFlags(cfg config.Config) config.Config {
	flagOverrides.mu.Lock()
	defer flagOverrides.mu.Unlock()
	flagOverrides.replaced = map[string]bool{}
	for _, k := range flagOverrides.keys {
		flagSettings[k](&flagOverrides.file, &cfg)
		flagSettings[k](&cfg, &flagOverrides.running)
	}
	return cfg
}
