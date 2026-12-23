// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

// Kinds of SettingProblem.
const (
	SettingUnknown   = "unknown"    // no such setting
	SettingWrongType = "wrong_type" // the value cannot be read, so the default is used instead
	SettingIgnored   = "ignored"    // a real setting with a valid value, but loading the file does not apply it
)

// SettingProblem is one setting in a config file that does not do what its author expects.
// Values are never included, because they can be secrets.
type SettingProblem struct {
	Key        string
	Kind       string
	Suggestion string // closest real setting, for SettingUnknown
	WantType   string // for SettingWrongType
}

// Old names that are still accepted.
var (
	legacyConfigKeys   = map[string]string{"dns_port": "port", "rest_port": "apiport", "api_enabled": "api", "client_socket_path": "server_socket", "client_tcp_address": "server_tcp"}
	legacyLocationKeys = map[string]string{"dnsserver_file": "dnsservers", "cache_file": "cache", "dnsrecords": "", "dnsrecords_file": ""}
)

// InspectFile reads a config file and reports the settings that would be silently ignored when it is loaded.
func InspectFile(path string) ([]SettingProblem, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path from operator (config file)
	if err != nil {
		return nil, err
	}
	jsonData, err := configJSON(path, data)
	if err != nil {
		return nil, err
	}
	cfg, err := decodeConfigBytes(path, data)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(jsonData, &raw); err != nil {
		return nil, err
	}
	// A setting that is not read but already has its default value makes no difference, so it is not reported.
	// Decoded again instead of copied, because applyDefaults also changes what the config points to.
	withDefaults, err := decodeConfigBytes(path, data)
	if err != nil {
		return nil, err
	}
	withDefaults.applyDefaults(filepath.Dir(path))
	return inspectStruct("", raw, reflect.ValueOf(*cfg), reflect.ValueOf(*withDefaults), legacyConfigKeys), nil
}

func inspectStruct(prefix string, raw map[string]json.RawMessage, loaded, defaulted reflect.Value, legacy map[string]string) []SettingProblem {
	fields := map[string]int{}
	names := make([]string, 0, loaded.NumField())
	for i := 0; i < loaded.NumField(); i++ {
		name, _, _ := strings.Cut(loaded.Type().Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		fields[name] = i
		names = append(names, name)
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var out []SettingProblem
	for _, key := range keys {
		name := key
		if current, ok := legacy[key]; ok {
			if _, both := raw[current]; both || current == "" {
				continue
			}
			name = current
		}
		idx, ok := fields[name]
		if !ok {
			out = append(out, SettingProblem{Key: prefix + key, Kind: SettingUnknown, Suggestion: closestName(key, names)})
			continue
		}
		got, def := loaded.Field(idx), defaulted.Field(idx)
		if got.Kind() == reflect.Pointer && !got.IsNil() {
			got, def = got.Elem(), def.Elem()
		}
		var nested map[string]json.RawMessage
		if got.Kind() == reflect.Struct && json.Unmarshal(raw[key], &nested) == nil {
			var nestedLegacy map[string]string
			if name == "file_locations" {
				nestedLegacy = legacyLocationKeys
			}
			out = append(out, inspectStruct(prefix+key+".", nested, got, def, nestedLegacy)...)
			continue
		}
		want := reflect.New(got.Type())
		if err := json.Unmarshal(raw[key], want.Interface()); err != nil {
			out = append(out, SettingProblem{Key: prefix + key, Kind: SettingWrongType, WantType: typeName(got.Type())})
			continue
		}
		value := want.Elem().Interface()
		if !reflect.DeepEqual(value, got.Interface()) && !reflect.DeepEqual(value, def.Interface()) {
			out = append(out, SettingProblem{Key: prefix + key, Kind: SettingIgnored})
		}
	}
	return out
}

func typeName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.String:
		return "text in quotes"
	case reflect.Bool:
		return "true or false"
	case reflect.Slice:
		return "a list"
	case reflect.Struct, reflect.Pointer:
		return "a group of settings"
	case reflect.Float64:
		return "a number"
	default:
		return "a whole number"
	}
}

// closestName returns the name most similar to key, or "" when none is close.
func closestName(key string, names []string) string {
	best, bestDist := "", 3
	for _, n := range names {
		if d := editDistance(strings.ToLower(key), strings.ToLower(n)); d < bestDist {
			best, bestDist = n, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
