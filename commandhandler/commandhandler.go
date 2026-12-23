// Package commandhandler implements the command handling logic for DNSPlane TUI.
// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only
package commandhandler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dnsplane/adblock"
	"dnsplane/cliutil"
	"dnsplane/cluster"
	"dnsplane/config"
	"dnsplane/data"
	"dnsplane/dnsrecordcache"
	"dnsplane/dnsrecords"
	"dnsplane/dnsservers"
	"dnsplane/fullstats"
	"dnsplane/resolver"

	"github.com/miekg/dns"
	tui "github.com/network-plane/planetui"
)

// Function variables for server control
var (
	stopDNSServerFunc       func()
	restartDNSServerFunc    func(string)
	getServerStatusFunc     func() bool
	startGinAPIFunc         func(string)
	stopAPIFunc             func()
	startClientTCPFunc      func()
	stopClientTCPFunc       func()
	isCurrentSessionTCPFunc func() bool
	getServerListenersFunc  func() ServerListenerInfo
	serverVersionStr        string
	clientVersionStr        string
	fullStatsTracker        *fullstats.Tracker
)

// ServerListenerInfo describes runtime listener configuration for status output.
type ServerListenerInfo struct {
	DNSProtocol         string
	DNSListeners        []string
	APIEndpoint         string
	APIEnabled          bool
	APIRunning          bool
	ClientSocket        string
	ClientSocketEnabled bool
	ClientTCPEndpoint   string
	ClientTCPEnabled    bool
	ClientTCPRunning    bool
}

// RegisterServerControlHooks wires runtime control functions for server commands.
func RegisterServerControlHooks(
	stop func(), restart func(string), status func() bool,
	startAPI func(string), stopAPI func(),
	startClientTCP func(), stopClientTCP func(),
	isSessionTCP func() bool,
	listeners func() ServerListenerInfo,
) {
	stopDNSServerFunc = stop
	restartDNSServerFunc = restart
	getServerStatusFunc = status
	startGinAPIFunc = startAPI
	stopAPIFunc = stopAPI
	startClientTCPFunc = startClientTCP
	stopClientTCPFunc = stopClientTCP
	isCurrentSessionTCPFunc = isSessionTCP
	getServerListenersFunc = listeners
}

// SetVersion sets the server and client version strings shown by the server version command.
func SetVersion(server, client string) {
	serverVersionStr = server
	clientVersionStr = client
}

// SetFullStatsTracker sets the full statistics tracker used by statistics subcommands.
func SetFullStatsTracker(t *fullstats.Tracker) {
	fullStatsTracker = t
}

var captureMu sync.Mutex

type factory struct {
	spec tui.CommandSpec
	run  func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult
}

func (f *factory) Spec() tui.CommandSpec { return f.spec }

func (f *factory) New(tui.CommandRuntime) (tui.Command, error) {
	return &command{spec: f.spec, run: f.run}, nil
}

type command struct {
	spec tui.CommandSpec
	run  func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult
}

func (c *command) Spec() tui.CommandSpec { return c.spec }

func (c *command) Execute(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
	return c.run(rt, input)
}

func legacyRunner(legacy func([]string)) func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if legacy == nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Message: "command not available", Severity: tui.SeverityError},
			}
		}
		args := append([]string(nil), input.Raw...)
		output, err := captureLegacyOutput(func() { legacy(args) })
		if err != nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Err: err, Message: "legacy command execution failed", Severity: tui.SeverityError},
			}
		}
		lines := normalizeLines(output)
		messages := make([]tui.OutputMessage, 0, len(lines))
		for _, line := range lines {
			if strings.TrimSpace(line) == "" {
				continue
			}
			messages = append(messages, tui.OutputMessage{Level: tui.SeverityInfo, Content: line})
		}
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: messages}
	}
}

func captureLegacyOutput(fn func()) (string, error) {
	captureMu.Lock()
	defer captureMu.Unlock()
	if fn == nil {
		return "", nil
	}
	stdout := os.Stdout
	stderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	os.Stdout = w
	os.Stderr = w
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(&buf, r)
		_ = r.Close()
		done <- copyErr
	}()
	var runErr error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				runErr = fmt.Errorf("panic: %v", rec)
			}
		}()
		fn()
	}()
	_ = w.Close()
	copyErr := <-done
	os.Stdout = stdout
	os.Stderr = stderr
	if runErr != nil {
		return buf.String(), runErr
	}
	if copyErr != nil {
		return buf.String(), copyErr
	}
	return buf.String(), nil
}

func normalizeLines(out string) []string {
	if out == "" {
		return nil
	}
	out = strings.ReplaceAll(out, "\r\n", "\n")
	out = strings.TrimRight(out, "\n")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func convertRecordMessages(msgs []dnsrecords.Message) []tui.OutputMessage {
	converted := make([]tui.OutputMessage, 0, len(msgs))
	for _, msg := range msgs {
		converted = append(converted, tui.OutputMessage{Level: mapRecordLevel(msg.Level), Content: msg.Text})
	}
	return converted
}

func mapRecordLevel(level dnsrecords.Level) tui.SeverityLevel {
	switch level {
	case dnsrecords.LevelWarn:
		return tui.SeverityWarning
	case dnsrecords.LevelError:
		return tui.SeverityError
	default:
		return tui.SeverityInfo
	}
}

func convertServerMessages(msgs []dnsservers.Message) []tui.OutputMessage {
	converted := make([]tui.OutputMessage, 0, len(msgs))
	for _, msg := range msgs {
		converted = append(converted, tui.OutputMessage{Level: mapServerLevel(msg.Level), Content: msg.Text})
	}
	return converted
}

func mapServerLevel(level dnsservers.Level) tui.SeverityLevel {
	switch level {
	case dnsservers.LevelWarn:
		return tui.SeverityWarning
	case dnsservers.LevelError:
		return tui.SeverityError
	default:
		return tui.SeverityInfo
	}
}

func commandErrorFromRecordErr(err error) *tui.CommandError {
	if err == nil {
		return nil
	}
	severity := tui.SeverityError
	if errors.Is(err, dnsrecords.ErrInvalidArgs) {
		severity = tui.SeverityWarning
	}
	return &tui.CommandError{Err: err, Message: err.Error(), Severity: severity}
}

func commandErrorFromCacheErr(err error) *tui.CommandError {
	if err == nil {
		return nil
	}
	severity := tui.SeverityError
	if errors.Is(err, dnsrecordcache.ErrInvalidArgs) {
		severity = tui.SeverityWarning
	}
	return &tui.CommandError{Err: err, Message: err.Error(), Severity: severity}
}

func commandErrorFromServerErr(err error) *tui.CommandError {
	if err == nil {
		return nil
	}
	severity := tui.SeverityError
	if errors.Is(err, dnsservers.ErrInvalidArgs) {
		severity = tui.SeverityWarning
	}
	return &tui.CommandError{Err: err, Message: err.Error(), Severity: severity}
}

func infoMessages(lines ...string) []tui.OutputMessage {
	msgs := make([]tui.OutputMessage, 0, len(lines))
	for _, line := range lines {
		msgs = append(msgs, tui.OutputMessage{Level: tui.SeverityInfo, Content: line})
	}
	return msgs
}

func warnMessages(lines ...string) []tui.OutputMessage {
	msgs := make([]tui.OutputMessage, 0, len(lines))
	for _, line := range lines {
		msgs = append(msgs, tui.OutputMessage{Level: tui.SeverityWarning, Content: line})
	}
	return msgs
}

func newLegacyFactory(spec tui.CommandSpec, run func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult) tui.CommandFactory {
	if spec.Name == "" {
		panic("command spec must include a name")
	}
	wrapped := run
	if wrapped == nil {
		wrapped = func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
			return tui.CommandResult{Status: tui.StatusSuccess}
		}
	}
	return &factory{spec: spec, run: wrapped}
}

func registerContexts() {
	contexts := []struct {
		name        string
		description string
		tags        []string
	}{
		{name: "record", description: "- Record Management", tags: []string{"dns", "records"}},
		{name: "cache", description: "- Cache Management", tags: []string{"cache"}},
		{name: "dns", description: "- DNS Server Management", tags: []string{"dns", "servers"}},
		{name: "statistics", description: "- Statistics (full_stats)", tags: []string{"stats", "monitoring"}},
		{name: "server", description: "- Server Management", tags: []string{"server"}},
		{name: "tools", description: "- Diagnostic Tools", tags: []string{"tools", "diagnostics"}},
		{name: "adblock", description: "- Adblock Management", tags: []string{"adblock", "blocking"}},
		{name: "cluster", description: "- Cluster (sync, peers, admin)", tags: []string{"cluster", "sync", "ha"}},
	}
	for _, ctx := range contexts {
		var opts []tui.ContextOption
		if len(ctx.tags) > 0 {
			opts = append(opts, tui.WithContextTags(ctx.tags...))
		}
		tui.RegisterContext(ctx.name, ctx.description, opts...)
	}
}

func runRecordList() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		dnsData := data.GetInstance()
		records := dnsData.GetRecords()
		listResult, err := dnsrecords.List(records, input.Raw)
		result := tui.CommandResult{Status: tui.StatusSuccess, Messages: convertRecordMessages(listResult.Messages)}
		if errors.Is(err, dnsrecords.ErrHelpRequested) {
			return result
		}
		if err != nil {
			result.Status = tui.StatusFailed
			result.Error = commandErrorFromRecordErr(err)
			return result
		}
		result.Payload = listResult.Records
		rt.Session().Set("record:last_count", len(listResult.Records))
		renderRecordTable(rt.Output(), listResult.Records)
		if listResult.Detailed {
			renderRecordDetails(rt.Output(), listResult.Records)
		}
		return result
	}
}

func runRecordAdd(allowUpdate bool) func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		dnsData := data.GetInstance()
		if err := dnsData.Initialize(); err != nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError},
			}
		}
		records := dnsData.GetRecords()
		updated, msgs, err := dnsrecords.Add(input.Raw, records, allowUpdate)
		result := tui.CommandResult{Status: tui.StatusSuccess, Messages: convertRecordMessages(msgs)}
		if errors.Is(err, dnsrecords.ErrHelpRequested) {
			return result
		}
		if err != nil {
			result.Status = tui.StatusFailed
			result.Error = commandErrorFromRecordErr(err)
			return result
		}
		if err := dnsData.UpdateRecords(updated); err != nil {
			result.Status = tui.StatusFailed
			result.Error = &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError}
			return result
		}
		result.Payload = updated
		return result
	}
}

func runRecordRemove() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		dnsData := data.GetInstance()
		records := dnsData.GetRecords()
		updated, msgs, err := dnsrecords.Remove(input.Raw, records)
		result := tui.CommandResult{Status: tui.StatusSuccess, Messages: convertRecordMessages(msgs)}
		if errors.Is(err, dnsrecords.ErrHelpRequested) {
			return result
		}
		if err != nil {
			result.Status = tui.StatusFailed
			result.Error = commandErrorFromRecordErr(err)
			return result
		}
		if err := dnsData.UpdateRecords(updated); err != nil {
			result.Status = tui.StatusFailed
			result.Error = &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError}
			return result
		}
		result.Payload = updated
		return result
	}
}

func runRecordClear() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: record clear",
				"Description: Remove all DNS records from memory.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("record clear does not accept arguments."), infoMessages("Usage: record clear")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		if err := dnsData.UpdateRecordsInMemory([]dnsrecords.DNSRecord{}); err != nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError},
			}
		}
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("All DNS records have been cleared.")}
	}
}

func runRecordLoad() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: record load",
				"Description: Reload DNS records from the configured records_source (file, url, git, or bind_dir).",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("record load does not accept arguments."), infoMessages("Usage: record load")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		n, err := data.ReloadDNSRecordsFromSource()
		if err != nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError},
			}
		}
		records := dnsData.GetRecords()
		return tui.CommandResult{Status: tui.StatusSuccess, Payload: records, Messages: infoMessages(fmt.Sprintf("DNS records reloaded from source (%d records).", n))}
	}
}

func runRecordSave() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: record save",
				"Description: Save current DNS records to the default storage file.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("record save does not accept arguments."), infoMessages("Usage: record save")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		records := dnsData.GetRecords()
		if err := data.SaveDNSRecords(records); err != nil {
			return tui.CommandResult{Status: tui.StatusFailed, Error: &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError}}
		}
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("DNS records saved.")}
	}
}

func runCacheList() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: cache list",
				"Description: List all cache entries in memory.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		dnsData := data.GetInstance()
		cache := dnsrecordcache.List(dnsData.GetCacheRecords())
		result := tui.CommandResult{Status: tui.StatusSuccess, Payload: cache}
		rt.Session().Set("cache:last_count", len(cache))
		renderCacheTable(rt.Output(), cache)
		if len(cache) == 0 {
			result.Messages = infoMessages("No cache records found.")
		}
		return result
	}
}

func runCacheRemove() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		dnsData := data.GetInstance()
		cacheRecords := dnsData.GetCacheRecords()
		updated, msgs, err := dnsrecordcache.Remove(input.Raw, cacheRecords)
		result := tui.CommandResult{Status: tui.StatusSuccess, Messages: convertRecordMessages(msgs)}
		if errors.Is(err, dnsrecordcache.ErrHelpRequested) {
			return result
		}
		if err != nil {
			result.Status = tui.StatusFailed
			result.Error = commandErrorFromCacheErr(err)
			return result
		}
		dnsData.UpdateCacheRecordsInMemory(updated)
		result.Payload = updated
		return result
	}
}

func runCacheCompact() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: cache compact",
				"Description: Remove expired cache rows from memory (zero expiry or expiry in the past). Rebuilds the cache index and queues a background persist to dnscache.json when anything is removed. Use cache save to flush immediately.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("cache compact does not accept arguments."), infoMessages("Usage: cache compact")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		now := time.Now()
		removed := dnsData.CompactExpiredCacheRecords(now)
		dnsData.NoteCacheCompactRun(removed)
		dnsData.BumpCacheCompactScheduleAfterManual()
		remaining := dnsData.CacheRecordCount()
		if removed > 0 {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages(
				fmt.Sprintf("Removed %d expired cache row(s); %d row(s) remain.", removed, remaining),
				"A background persist to dnscache.json is queued; run cache save to write immediately.",
			)}
		}
		if remaining == 0 {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("No rows removed; cache is empty.")}
		}
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages(fmt.Sprintf("No expired rows removed; %d row(s) still valid.", remaining))}
	}
}

func runCacheClear() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: cache clear",
				"Description: Remove every cached DNS entry from memory only. Run cache save to persist an empty dnscache.json (otherwise the file on disk is unchanged until the next cache save or background persist).",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("cache clear does not accept arguments."), infoMessages("Usage: cache clear")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		dnsData.UpdateCacheRecordsInMemory([]dnsrecordcache.CacheRecord{})
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages(
			"Cache cleared in memory.",
			"Run cache save to write an empty dnscache.json (optional).",
		)}
	}
}

func runCacheLoad() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: cache load",
				"Description: Load cache records from the default storage file.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("cache load does not accept arguments."), infoMessages("Usage: cache load")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		cache, err := data.LoadCacheRecords()
		if err != nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError},
			}
		}
		dnsData.UpdateCacheRecordsInMemory(cache)
		return tui.CommandResult{Status: tui.StatusSuccess, Payload: cache, Messages: infoMessages("Cache records loaded.")}
	}
}

func runCacheSave() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: cache save",
				"Description: Save cache records to the default storage file.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("cache save does not accept arguments."), infoMessages("Usage: cache save")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		cache := dnsData.GetCacheRecords()
		if err := data.SaveCacheRecords(cache); err != nil {
			return tui.CommandResult{Status: tui.StatusFailed, Error: &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError}}
		}
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("Cache records saved.")}
	}
}

func runDNSList() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: dns list",
				"Description: Show all configured upstream DNS servers.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		dnsData := data.GetInstance()
		servers := dnsData.GetServers()
		listResult := dnsservers.List(servers)
		result := tui.CommandResult{Status: tui.StatusSuccess, Payload: listResult.Servers, Messages: convertServerMessages(listResult.Messages)}
		rt.Session().Set("dns:last_count", len(listResult.Servers))
		renderDNSServerTable(rt.Output(), listResult.Servers)
		return result
	}
}

// noDNSAddArgs means "dns add" with no server args (show usage).
func noDNSAddArgs(raw []string) bool {
	return noDNSSubArgs(raw, "add")
}

// noDNSSubArgs means dns subcommand sub with no further args (show usage).
func noDNSSubArgs(raw []string, sub string) bool {
	if len(raw) == 0 {
		return true
	}
	if len(raw) == 1 {
		first := strings.TrimSpace(raw[0])
		if strings.EqualFold(first, sub) || first == "" {
			return true
		}
	}
	return false
}

func runDNSAdd() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.ContainsHelpToken(input.Raw) || noDNSAddArgs(input.Raw) {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(dnsservers.UsageAdd())}
		}
		dnsData := data.GetInstance()
		servers := dnsData.GetServers()
		updated, msgs, err := dnsservers.Add(input.Raw, servers)
		result := tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(msgs)}
		if errors.Is(err, dnsservers.ErrHelpRequested) {
			return result
		}
		if errors.Is(err, dnsservers.ErrInvalidArgs) {
			// Show usage like record add: success + usage messages, no error banner
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(msgs)}
		}
		if err != nil {
			result.Status = tui.StatusFailed
			result.Error = commandErrorFromServerErr(err)
			return result
		}
		dnsData.UpdateServers(updated)
		result.Payload = updated
		return result
	}
}

func runDNSRemove() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.ContainsHelpToken(input.Raw) || noDNSSubArgs(input.Raw, "remove") {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(dnsservers.UsageRemove())}
		}
		dnsData := data.GetInstance()
		servers := dnsData.GetServers()
		updated, msgs, err := dnsservers.Remove(input.Raw, servers)
		result := tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(msgs)}
		if errors.Is(err, dnsservers.ErrHelpRequested) {
			return result
		}
		if errors.Is(err, dnsservers.ErrInvalidArgs) {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(msgs)}
		}
		if err != nil {
			result.Status = tui.StatusFailed
			result.Error = commandErrorFromServerErr(err)
			return result
		}
		dnsData.UpdateServers(updated)
		result.Payload = updated
		return result
	}
}

func runDNSUpdate() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.ContainsHelpToken(input.Raw) || noDNSSubArgs(input.Raw, "update") {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(dnsservers.UsageUpdate())}
		}
		dnsData := data.GetInstance()
		servers := dnsData.GetServers()
		updated, msgs, err := dnsservers.Update(input.Raw, servers)
		result := tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(msgs)}
		if errors.Is(err, dnsservers.ErrHelpRequested) {
			return result
		}
		if errors.Is(err, dnsservers.ErrInvalidArgs) {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: convertServerMessages(msgs)}
		}
		if err != nil {
			result.Status = tui.StatusFailed
			result.Error = commandErrorFromServerErr(err)
			return result
		}
		dnsData.UpdateServers(updated)
		result.Payload = updated
		return result
	}
}

func runDNSClear() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: dns clear",
				"Description: Remove all configured upstream DNS servers.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("dns clear does not accept arguments."), infoMessages("Usage: dns clear")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		dnsData.UpdateServers([]dnsservers.DNSServer{})
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("All DNS servers have been cleared.")}
	}
}

func runDNSLoad() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: dns load",
				"Description: Load DNS servers from the default storage file.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("dns load does not accept arguments."), infoMessages("Usage: dns load")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		servers, err := data.LoadDNSServers()
		if err != nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError},
			}
		}
		dnsData.UpdateServers(servers)
		return tui.CommandResult{Status: tui.StatusSuccess, Payload: servers, Messages: infoMessages("DNS servers loaded.")}
	}
}

func runDNSSave() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: dns save",
				"Description: Save DNS server definitions to the default storage file.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("dns save does not accept arguments."), infoMessages("Usage: dns save")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}
		dnsData := data.GetInstance()
		servers := dnsData.GetServers()
		if err := data.SaveDNSServers(servers); err != nil {
			return tui.CommandResult{Status: tui.StatusFailed, Error: &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError}}
		}
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("DNS servers saved.")}
	}
}

func renderRecordTable(out tui.OutputChannel, records []dnsrecords.DNSRecord) {
	if len(records) == 0 {
		return
	}
	rows := make([][]string, 0, len(records))
	for _, record := range records {
		rows = append(rows, []string{record.Name, record.Type, record.Value, fmt.Sprintf("%d", record.TTL)})
	}
	out.WriteTable([]string{"Name", "Type", "Value", "TTL"}, rows)
	tui.EnsureLineBreak(out)
}

func renderRecordDetails(out tui.OutputChannel, records []dnsrecords.DNSRecord) {
	for _, record := range records {
		var details []string
		if !record.AddedOn.IsZero() {
			details = append(details, fmt.Sprintf("Added On: %s", record.AddedOn.Format(time.RFC3339)))
		}
		if !record.UpdatedOn.IsZero() {
			details = append(details, fmt.Sprintf("Updated On: %s", record.UpdatedOn.Format(time.RFC3339)))
		}
		if !record.LastQuery.IsZero() {
			details = append(details, fmt.Sprintf("Last Query: %s", record.LastQuery.Format(time.RFC3339)))
		}
		if record.MACAddress != "" {
			details = append(details, fmt.Sprintf("MAC Address: %s", record.MACAddress))
		}
		if record.CacheRecord {
			details = append(details, "Cache Record: true")
		}
		if len(details) == 0 {
			continue
		}
		out.Info(fmt.Sprintf("%s %s %s %d", record.Name, record.Type, record.Value, record.TTL))
		for _, line := range details {
			out.Info("  " + line)
		}
		out.Info("")
	}
}

func renderCacheTable(out tui.OutputChannel, cache []dnsrecordcache.CacheRecord) {
	if len(cache) == 0 {
		return
	}
	rows := make([][]string, 0, len(cache))
	for _, record := range cache {
		expires := ""
		if !record.Expiry.IsZero() {
			expires = record.Expiry.Format(time.RFC3339)
		}
		rows = append(rows, []string{record.DNSRecord.Name, record.DNSRecord.Type, record.DNSRecord.Value, fmt.Sprintf("%d", record.DNSRecord.TTL), expires})
	}
	out.WriteTable([]string{"Name", "Type", "Value", "TTL", "Expires"}, rows)
	tui.EnsureLineBreak(out)
}

func renderDNSServerTable(out tui.OutputChannel, servers []dnsservers.DNSServer) {
	if len(servers) == 0 {
		return
	}
	rows := make([][]string, 0, len(servers))
	for _, server := range servers {
		whitelist := "-"
		if len(server.DomainWhitelist) > 0 {
			whitelist = strings.Join(server.DomainWhitelist, ", ")
		}
		rows = append(rows, []string{
			server.Address,
			server.Port,
			fmt.Sprintf("%t", server.Active),
			fmt.Sprintf("%t", server.LocalResolver),
			fmt.Sprintf("%t", server.AdBlocker),
			whitelist,
		})
	}
	out.WriteTable([]string{"Address", "Port", "Active", "Local", "AdBlocker", "Whitelist"}, rows)
	tui.EnsureLineBreak(out)
}

func runToolsDig() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: tools dig [type] <domain|ip> [type] [@server] [port]",
				"Description: Query all configured DNS servers (or a specific server) for the provided name/IP.",
				"Examples:",
				"  tools dig example.com",
				"  tools dig example.com AAAA",
				"  tools dig AAAA example.com",
				"  tools dig 8.8.8.8",
				"  tools dig PTR 8.8.8.8",
				"  tools dig example.com @8.8.8.8",
				"  tools dig A example.com @8.8.8.8 5353",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}

		if len(input.Raw) == 0 {
			msgs := append(warnMessages("tools dig requires a domain or IP address."), infoMessages("Usage: tools dig [type] <domain|ip> [type] [@server] [port]")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "missing argument", Severity: tui.SeverityWarning}}
		}

		typeToken, queryTarget, serverHost, serverPort, parseErr := parseDigArguments(input.Raw)
		if parseErr != nil {
			return tui.CommandResult{Status: tui.StatusFailed, Messages: warnMessages(parseErr.Error()), Error: &tui.CommandError{Message: parseErr.Error(), Severity: tui.SeverityWarning}}
		}

		if queryTarget == "" {
			msgs := append(warnMessages("tools dig requires a domain or IP address."), infoMessages("Usage: tools dig [type] <domain|ip> [type] [@server] [port]")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "missing argument", Severity: tui.SeverityWarning}}
		}

		queryType, typeErr := resolveRecordType(typeToken, queryTarget)
		if typeErr != nil {
			return tui.CommandResult{Status: tui.StatusFailed, Messages: warnMessages(typeErr.Error()), Error: &tui.CommandError{Message: typeErr.Error(), Severity: tui.SeverityWarning}}
		}

		queryName, nameErr := normalizeQueryName(queryTarget, queryType)
		if nameErr != nil {
			return tui.CommandResult{Status: tui.StatusFailed, Messages: warnMessages(nameErr.Error()), Error: &tui.CommandError{Message: nameErr.Error(), Severity: tui.SeverityWarning}}
		}

		// Determine DNS servers to query (use domain whitelist when no @server specified)
		var servers []dnsservers.UpstreamEndpoint
		if serverHost != "" {
			if serverPort == "" {
				serverPort = "53"
			}
			servers = []dnsservers.UpstreamEndpoint{
				{Addr: net.JoinHostPort(serverHost, serverPort), Transport: "udp"},
			}
		} else {
			dnsData := data.GetInstance()
			servers = dnsservers.GetUpstreamEndpointsForQuery(dnsData.GetServers(), queryName, true)
			if len(servers) > 0 {
				servers = dnsservers.AppendPerServerFallbacks(servers, dnsData.GetServers())
			}
			if len(servers) == 0 {
				settings := dnsData.GetResolverSettings()
				fallbackIP := strings.TrimSpace(settings.FallbackServerIP)
				fallbackPort := strings.TrimSpace(settings.FallbackServerPort)
				if fallbackIP != "" {
					servers = append(servers, dnsservers.FallbackEndpoint(fallbackIP, fallbackPort, settings.FallbackServerTransport))
				}
			}
			if len(servers) == 0 {
				msgs := infoMessages("No DNS servers configured. Add servers using 'dns add' or set a fallback server.")
				return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "no DNS servers configured", Severity: tui.SeverityWarning}}
			}
		}

		// Create DNS client
		client := resolver.NewDNSClient(5 * time.Second)
		question := dns.Question{
			Name:   queryName,
			Qtype:  queryType,
			Qclass: dns.ClassINET,
		}

		// Query all servers in parallel
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		type serverResult struct {
			server   string
			response *dns.Msg
			err      error
			duration time.Duration
		}

		results := make(chan serverResult, len(servers))
		var wg sync.WaitGroup

		for _, server := range servers {
			wg.Add(1)
			go func(ep dnsservers.UpstreamEndpoint) {
				defer wg.Done()
				start := time.Now()
				resp, err := client.Query(ctx, question, ep)
				duration := time.Since(start)
				results <- serverResult{
					server:   ep.String(),
					response: resp,
					err:      err,
					duration: duration,
				}
			}(server)
		}

		go func() {
			wg.Wait()
			close(results)
		}()

		// Collect results
		var allResults []serverResult
		for res := range results {
			allResults = append(allResults, res)
		}

		// Display results
		out := rt.Output()
		out.Info(fmt.Sprintf("Querying %d DNS server(s) for %s %s...\n", len(servers), queryName, dns.TypeToString[queryType]))
		out.Info("")

		rows := make([][]string, 0, len(allResults))
		for _, res := range allResults {
			status := "OK"
			answer := ""
			if res.err != nil {
				status = "ERROR"
				answer = res.err.Error()
			} else if res.response == nil {
				status = "NO RESPONSE"
				answer = "No response received"
			} else if len(res.response.Answer) == 0 {
				status = "NO ANSWER"
				answer = "No answer section"
			} else {
				var answers []string
				for _, rr := range res.response.Answer {
					answers = append(answers, rr.String())
				}
				answer = strings.Join(answers, "; ")
				if res.response.Authoritative {
					status = "AUTH"
				}
			}

			rows = append(rows, []string{
				res.server,
				status,
				fmt.Sprintf("%.2fms", float64(res.duration.Nanoseconds())/1e6),
				answer,
			})
		}

		if len(rows) > 0 {
			writeSimpleTable(out, []string{"Server", "Status", "Time", "Answer"}, rows)
			tui.EnsureLineBreak(out)
		}

		return tui.CommandResult{Status: tui.StatusSuccess, Payload: allResults}
	}
}

func parseDigArguments(args []string) (typeToken, target, serverHost, serverPort string, err error) {
	if len(args) == 0 {
		err = fmt.Errorf("missing arguments")
		return
	}
	idx := 0
	if t, ok := lookupRecordTypeToken(args[idx]); ok {
		typeToken = strings.ToUpper(strings.TrimSpace(args[idx]))
		if t == 0 {
			err = fmt.Errorf("invalid record type: %s", args[idx])
			return
		}
		idx++
	}
	if idx >= len(args) {
		return
	}
	target = strings.TrimSpace(args[idx])
	idx++
	if typeToken == "" && idx < len(args) {
		if _, ok := lookupRecordTypeToken(args[idx]); ok {
			typeToken = strings.ToUpper(strings.TrimSpace(args[idx]))
			idx++
		}
	}

	for idx < len(args) {
		token := strings.TrimSpace(args[idx])
		switch {
		case token == "":
			// skip
		case token == "@":
			idx++
			if idx < len(args) {
				token = strings.TrimSpace(args[idx])
				token = strings.TrimPrefix(token, "@")
				if token != "" && serverHost == "" {
					if host, port, ok := strings.Cut(token, ":"); ok {
						serverHost = host
						serverPort = port
					} else {
						serverHost = token
					}
				}
			}
		case strings.HasPrefix(token, "@"):
			token = strings.TrimPrefix(token, "@")
			if token != "" {
				if host, port, ok := strings.Cut(token, ":"); ok {
					if serverHost == "" {
						serverHost = host
					}
					if serverPort == "" {
						serverPort = port
					}
				} else if serverHost == "" {
					serverHost = token
				}
			}
		case serverHost != "" && serverPort == "" && isAllDigits(token):
			serverPort = token
		default:
			// ignore additional tokens
		}
		idx++
	}

	return
}

func lookupRecordTypeToken(token string) (uint16, bool) {
	upper := strings.ToUpper(strings.TrimSpace(token))
	if upper == "" {
		return 0, false
	}
	t, ok := dns.StringToType[upper]
	return t, ok
}

func resolveRecordType(typeToken, target string) (uint16, error) {
	if typeToken != "" {
		upper := strings.ToUpper(strings.TrimSpace(typeToken))
		if t, ok := dns.StringToType[upper]; ok {
			return t, nil
		}
		return 0, fmt.Errorf("invalid record type: %s", typeToken)
	}
	clean := strings.TrimSuffix(strings.TrimSpace(target), ".")
	if ip := net.ParseIP(clean); ip != nil {
		return dns.TypePTR, nil
	}
	return dns.TypeA, nil
}

func normalizeQueryName(target string, queryType uint16) (string, error) {
	name := strings.TrimSpace(target)
	if name == "" {
		return "", fmt.Errorf("empty query target")
	}

	clean := strings.TrimSuffix(name, ".")
	if queryType == dns.TypePTR {
		if net.ParseIP(clean) != nil {
			reverse, err := dns.ReverseAddr(clean)
			if err != nil {
				return "", fmt.Errorf("unable to construct PTR query for %s: %w", target, err)
			}
			name = reverse
		}
	}

	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	return name, nil
}

func isAllDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func writeSimpleTable(out tui.OutputChannel, headers []string, rows [][]string) {
	if len(headers) == 0 {
		return
	}
	cols := len(headers)
	widths := make([]int, cols)
	for i, header := range headers {
		widths[i] = len(header)
	}
	for _, row := range rows {
		for i := 0; i < cols && i < len(row); i++ {
			if len(row[i]) > widths[i] {
				widths[i] = len(row[i])
			}
		}
	}
	formatParts := make([]string, cols)
	separatorParts := make([]string, cols)
	for i, width := range widths {
		formatParts[i] = fmt.Sprintf("%%-%ds", width)
		sepWidth := width
		if sepWidth > 40 {
			sepWidth = sepWidth / 2
			if sepWidth < len(headers[i]) {
				sepWidth = len(headers[i])
			}
		}
		separatorParts[i] = strings.Repeat("-", sepWidth)
	}
	format := strings.Join(formatParts, "  ")
	separator := strings.Join(separatorParts, "  ")

	out.Info(fmt.Sprintf(format, toInterface(headers, cols)...))
	out.Info(separator)
	for _, row := range rows {
		out.Info(fmt.Sprintf(format, toInterface(row, cols)...))
	}
}

func toInterface(values []string, count int) []interface{} {
	result := make([]interface{}, count)
	for i := 0; i < count; i++ {
		if i < len(values) {
			result[i] = values[i]
		} else {
			result[i] = ""
		}
	}
	return result
}

// RegisterCommands registers all DNS related contexts and commands with the TUI package.
func RegisterCommands() {
	registerContexts()

	commands := []tui.CommandFactory{
		newLegacyFactory(tui.CommandSpec{
			Name:        "stats",
			Summary:     "Display resolver statistics",
			Description: "Shows runtime counters, record totals, and cache statistics for the running resolver.",
			Usage:       "stats",
			Category:    "Monitoring",
			Tags:        []string{"monitoring", "status"},
			Examples: []tui.Example{
				{Description: "Show resolver metrics", Command: "stats"},
			},
		}, legacyRunner(handleStats)),

		newLegacyFactory(tui.CommandSpec{
			Context:     "statistics",
			Name:        "requesters",
			Summary:     "Top incoming requesters (client IPs)",
			Description: "Shows top requesters by request count from the full_stats database. Default: top 10. Use 'full' to list all.",
			Usage:       "statistics requesters [full]",
			Category:    "Statistics",
			Tags:        []string{"statistics", "requesters", "full_stats"},
			Args:        []tui.ArgSpec{{Name: "full", Description: "Show all requesters (optional)", Required: false}},
			Examples: []tui.Example{
				{Description: "Top 10 requesters", Command: "statistics requesters"},
				{Description: "All requesters", Command: "statistics requesters full"},
			},
		}, legacyRunner(handleStatisticsRequesters)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "statistics",
			Name:        "domains",
			Summary:     "Top requested domains",
			Description: "Shows top requested domain:type entries by request count from the full_stats database. Default: top 10. Use 'full' to list all.",
			Usage:       "statistics domains [full]",
			Category:    "Statistics",
			Tags:        []string{"statistics", "domains", "full_stats"},
			Args:        []tui.ArgSpec{{Name: "full", Description: "Show all domains (optional)", Required: false}},
			Examples: []tui.Example{
				{Description: "Top 10 domains", Command: "statistics domains"},
				{Description: "All domains", Command: "statistics domains full"},
			},
		}, legacyRunner(handleStatisticsDomains)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "statistics",
			Name:        "clear",
			Summary:     "Clear full_stats data",
			Description: "Wipes requester and domain:type buckets in the full_stats database and resets session counters (like cache clear). Run statistics save afterward to flush stats.db to disk.",
			Usage:       "statistics clear",
			Category:    "Statistics",
			Tags:        []string{"statistics", "full_stats", "clear"},
			Examples: []tui.Example{
				{Description: "Wipe stats (then run statistics save)", Command: "statistics clear"},
				{Description: "Flush stats.db to disk", Command: "statistics save"},
			},
		}, legacyRunner(handleStatisticsClear)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "statistics",
			Name:        "save",
			Summary:     "Save full_stats database",
			Description: "Flushes the full_stats database file (stats.db) to disk (fsync), same role as cache save after cache clear.",
			Usage:       "statistics save",
			Category:    "Statistics",
			Tags:        []string{"statistics", "full_stats", "save"},
			Examples:    []tui.Example{{Description: "Persist after clear", Command: "statistics save"}},
		}, legacyRunner(handleStatisticsSave)),

		newLegacyFactory(tui.CommandSpec{
			Context:     "record",
			Name:        "add",
			Summary:     "Add a DNS record",
			Description: "Adds a DNS record to the in-memory store. Accepts <name> [type] <value> [ttl] syntax.",
			Usage:       "record add <name> [type] <value> [ttl]",
			Category:    "DNS Records",
			Tags:        []string{"records", "create"},
			Args: []tui.ArgSpec{
				{Name: "params", Description: "Name [Type] Value [TTL]", Repeatable: true},
			},
			Examples: []tui.Example{
				{Description: "Add an A record", Command: "record add example.com A 127.0.0.1 3600"},
				{Description: "Add record inferring type", Command: "record add example.com 127.0.0.1"},
			},
		}, runRecordAdd(false)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "record",
			Name:        "remove",
			Summary:     "Remove a DNS record",
			Description: "Deletes a DNS record matching the provided name, type, and value.",
			Usage:       "record remove <name> [type] <value>",
			Category:    "DNS Records",
			Tags:        []string{"records", "delete"},
			Args: []tui.ArgSpec{
				{Name: "params", Description: "Name [Type] Value", Repeatable: true},
			},
			Examples: []tui.Example{{Description: "Remove an A record", Command: "record remove example.com A 127.0.0.1"}},
		}, runRecordRemove()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "record",
			Name:        "update",
			Summary:     "Update an existing record",
			Description: "Adds or updates a DNS record depending on whether it already exists.",
			Usage:       "record update <name> [type] <value> [ttl]",
			Category:    "DNS Records",
			Tags:        []string{"records", "update"},
			Args: []tui.ArgSpec{
				{Name: "params", Description: "Name [Type] Value [TTL]", Repeatable: true},
			},
			Examples: []tui.Example{{Description: "Update TTL for record", Command: "record update example.com A 127.0.0.1 120"}},
		}, runRecordAdd(true)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "record",
			Name:        "list",
			Summary:     "List DNS records",
			Description: "Displays configured DNS records with optional detail mode and filtering.",
			Usage:       "record list [details|d] [filter]",
			Category:    "DNS Records",
			Tags:        []string{"records", "list"},
			Args: []tui.ArgSpec{
				{Name: "mode", Description: "Use 'details' or 'd' for verbose output"},
				{Name: "filter", Description: "Optional filter by name or type", Required: false},
			},
			Examples: []tui.Example{
				{Description: "List records", Command: "record list"},
				{Description: "Show detailed records", Command: "record list details"},
			},
		}, runRecordList()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "record",
			Name:        "clear",
			Summary:     "Clear all DNS records",
			Description: "Removes every DNS record from the in-memory store.",
			Usage:       "record clear",
			Category:    "DNS Records",
			Tags:        []string{"records", "clear"},
			Examples:    []tui.Example{{Description: "Clear records", Command: "record clear"}},
		}, runRecordClear()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "record",
			Name:        "load",
			Summary:     "Load DNS records from disk",
			Description: "Reloads DNS records from the default storage file.",
			Usage:       "record load",
			Category:    "DNS Records",
			Tags:        []string{"records", "load"},
			Examples:    []tui.Example{{Description: "Load records", Command: "record load"}},
		}, runRecordLoad()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "record",
			Name:        "save",
			Summary:     "Save DNS records to disk",
			Description: "Persists current DNS records to the default storage file.",
			Usage:       "record save",
			Category:    "DNS Records",
			Tags:        []string{"records", "save"},
			Examples:    []tui.Example{{Description: "Save records", Command: "record save"}},
		}, runRecordSave()),

		newLegacyFactory(tui.CommandSpec{
			Context:     "cache",
			Name:        "list",
			Summary:     "List cache entries",
			Description: "Displays cached DNS entries currently held in memory.",
			Usage:       "cache list",
			Category:    "Cache",
			Tags:        []string{"cache", "list"},
			Examples:    []tui.Example{{Description: "List cache", Command: "cache list"}},
		}, runCacheList()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cache",
			Name:        "remove",
			Summary:     "Remove cache entry",
			Description: "Removes a cached DNS record matching the provided criteria.",
			Usage:       "cache remove <name> [type] <value>",
			Category:    "Cache",
			Tags:        []string{"cache", "delete"},
			Args:        []tui.ArgSpec{{Name: "params", Description: "Name [Type] Value", Repeatable: true}},
		}, runCacheRemove()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cache",
			Name:        "compact",
			Summary:     "Compact expired cache rows",
			Description: "Drops expired or zero-expiry rows from the in-memory resolver cache and queues persist; optional cache save flushes dnscache.json immediately.",
			Usage:       "cache compact",
			Category:    "Cache",
			Tags:        []string{"cache", "compact", "expire"},
			Examples:    []tui.Example{{Description: "Remove expired rows now", Command: "cache compact"}},
		}, runCacheCompact()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cache",
			Name:        "clear",
			Summary:     "Clear cache",
			Description: "Empties all cached DNS entries in memory; use cache save to persist an empty dnscache.json.",
			Usage:       "cache clear",
			Category:    "Cache",
			Tags:        []string{"cache", "clear"},
		}, runCacheClear()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cache",
			Name:        "load",
			Summary:     "Load cache from disk",
			Description: "Loads cache entries from the default storage file.",
			Usage:       "cache load",
			Category:    "Cache",
			Tags:        []string{"cache", "load"},
		}, runCacheLoad()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cache",
			Name:        "save",
			Summary:     "Save cache to disk",
			Description: "Persists cache entries to the default storage file.",
			Usage:       "cache save",
			Category:    "Cache",
			Tags:        []string{"cache", "save"},
		}, runCacheSave()),

		newLegacyFactory(tui.CommandSpec{
			Context:     "dns",
			Name:        "add",
			Summary:     "Add upstream DNS server",
			Description: "Adds an upstream DNS server definition. Optional whitelist limits this server to specific domains only.",
			Usage:       "dns add <address> [port] [active:true|false] [localresolver:true|false] [adblocker:true|false] [whitelist:suffix1,suffix2,...]",
			Category:    "Upstream Servers",
			Tags:        []string{"dns", "servers", "add"},
			Args:        []tui.ArgSpec{{Name: "params", Description: "Address [port] and/or named: active:, localresolver:, adblocker:, whitelist:...", Repeatable: true}},
			Examples: []tui.Example{
				{Description: "Add global server", Command: "dns add 1.1.1.1 53"},
				{Description: "Add server with domain whitelist", Command: "dns add 192.168.5.5 53 active:true localresolver:true adblocker:false whitelist:example.com,example.org"},
			},
		}, runDNSAdd()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "dns",
			Name:        "remove",
			Summary:     "Remove upstream DNS server",
			Description: "Removes an upstream DNS server definition.",
			Usage:       "dns remove <address>",
			Category:    "Upstream Servers",
			Tags:        []string{"dns", "servers", "remove"},
			Args:        []tui.ArgSpec{{Name: "params", Description: "Address to remove", Repeatable: true}},
			Examples:    []tui.Example{{Description: "Remove server", Command: "dns remove 127.0.0.1"}},
		}, runDNSRemove()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "dns",
			Name:        "update",
			Summary:     "Update upstream DNS server",
			Description: "Updates an existing upstream DNS server definition. Use whitelist: to set domains; whitelist: with nothing after to clear.",
			Usage:       "dns update <address> [port] [active:true|false] [localresolver:true|false] [adblocker:true|false] [whitelist:suffix1,suffix2,...]",
			Category:    "Upstream Servers",
			Tags:        []string{"dns", "servers", "update"},
			Args:        []tui.ArgSpec{{Name: "params", Description: "Address [port] and/or named: active:, localresolver:, adblocker:, whitelist:...", Repeatable: true}},
			Examples: []tui.Example{
				{Description: "Update server flags", Command: "dns update 1.1.1.1 53 active:false localresolver:true adblocker:true"},
				{Description: "Set domain whitelist", Command: "dns update 192.168.5.5 adblocker:true whitelist:example.com,example.org"},
			},
		}, runDNSUpdate()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "dns",
			Name:        "list",
			Summary:     "List upstream DNS servers",
			Description: "Displays configured upstream DNS servers.",
			Usage:       "dns list",
			Category:    "Upstream Servers",
			Tags:        []string{"dns", "servers", "list"},
		}, runDNSList()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "dns",
			Name:        "clear",
			Summary:     "Clear upstream DNS servers",
			Description: "Removes every upstream DNS server definition.",
			Usage:       "dns clear",
			Category:    "Upstream Servers",
			Tags:        []string{"dns", "servers", "clear"},
		}, runDNSClear()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "dns",
			Name:        "load",
			Summary:     "Load upstream DNS servers",
			Description: "Loads upstream DNS server definitions from disk.",
			Usage:       "dns load",
			Category:    "Upstream Servers",
			Tags:        []string{"dns", "servers", "load"},
		}, runDNSLoad()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "dns",
			Name:        "save",
			Summary:     "Save upstream DNS servers",
			Description: "Persists upstream DNS server definitions to disk.",
			Usage:       "dns save",
			Category:    "Upstream Servers",
			Tags:        []string{"dns", "servers", "save"},
		}, runDNSSave()),

		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "start",
			Summary:     "Start server component",
			Description: "Starts DNS or API server components.",
			Usage:       "server start <dns|api|client>",
			Category:    "Server",
			Tags:        []string{"server", "start"},
			Args:        []tui.ArgSpec{{Name: "component", Description: "Component to start", Required: false}},
		}, legacyRunner(handleServerStart)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "stop",
			Summary:     "Stop server component",
			Description: "Stops DNS or API server components.",
			Usage:       "server stop <dns|api|client>",
			Category:    "Server",
			Tags:        []string{"server", "stop"},
			Args:        []tui.ArgSpec{{Name: "component", Description: "Component to stop", Required: false}},
		}, legacyRunner(handleServerStop)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "status",
			Summary:     "Show server status",
			Description: "Displays listener details for DNS, API, and CLI clients.",
			Usage:       "server status [dns|api|client]",
			Category:    "Server",
			Tags:        []string{"server", "status"},
			Args:        []tui.ArgSpec{{Name: "component", Description: "Component to inspect", Required: false}},
		}, legacyRunner(handleServerStatus)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "config",
			Summary:     "Show server settings",
			Description: "Displays current server settings. Use 'server set <setting> <value>' to change a setting.",
			Usage:       "server config",
			Category:    "Server",
			Tags:        []string{"server", "config", "settings"},
		}, legacyRunner(handleServerConfig)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "set",
			Summary:     "Set a config setting (in memory)",
			Description: "Sets a config setting to the given value. Changes are in memory only; run 'server save' to write to the config file.",
			Usage:       "server set <setting> <value>",
			Category:    "Server",
			Tags:        []string{"server", "set", "config"},
			Args:        []tui.ArgSpec{{Name: "params", Description: "Setting and value (e.g. apiport 8080)", Repeatable: true}},
			Examples: []tui.Example{
				{Description: "Set API port", Command: "server set apiport 8080"},
				{Description: "Set fallback server", Command: "server set fallback_ip 1.1.1.1"},
			},
		}, legacyRunner(handleServerSet)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "load",
			Summary:     "Load server settings",
			Description: "Loads resolver settings from disk.",
			Usage:       "server load",
			Category:    "Server",
			Tags:        []string{"server", "load"},
		}, legacyRunner(handleServerLoad)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "save",
			Summary:     "Save server settings",
			Description: "Persists resolver settings to disk.",
			Usage:       "server save",
			Category:    "Server",
			Tags:        []string{"server", "save"},
		}, legacyRunner(handleServerSave)),
		newLegacyFactory(tui.CommandSpec{
			Context:     "server",
			Name:        "version",
			Summary:     "Print server and client version",
			Description: "Displays server and client version strings.",
			Usage:       "server version",
			Category:    "Server",
			Tags:        []string{"server", "version"},
		}, legacyRunner(handleServerVersion)),

		newLegacyFactory(tui.CommandSpec{
			Context:     "tools",
			Name:        "dig",
			Summary:     "Query DNS servers",
			Description: "Queries all configured DNS servers for a domain or IP address and displays responses from each server.",
			Usage:       "tools dig [type] <domain|ip> [type] [@server] [port]",
			Category:    "Tools",
			Tags:        []string{"tools", "dig", "query", "diagnostics"},
			Args: []tui.ArgSpec{
				{Name: "args", Description: "Query arguments (domain/IP, type, @server, port)", Repeatable: true},
			},
			Examples: []tui.Example{
				{Description: "Query A record", Command: "tools dig example.com"},
				{Description: "Query AAAA record", Command: "tools dig example.com AAAA"},
				{Description: "Query PTR record", Command: "tools dig 8.8.8.8 PTR"},
				{Description: "Query specific server", Command: "tools dig example.com @8.8.8.8"},
				{Description: "Query with custom port", Command: "tools dig example.com @8.8.8.8 5353"},
			},
		}, runToolsDig()),

		newLegacyFactory(tui.CommandSpec{
			Context:     "adblock",
			Name:        "load",
			Summary:     "Load adblock list from file or URL",
			Description: "Loads blocked domains from a file path or URL (http/https) and merges into the single block list. Format: 0.0.0.0 domain1.com domain2.com ...",
			Usage:       "adblock load <filepath|url>",
			Category:    "Adblock",
			Tags:        []string{"adblock", "load"},
			Args:        []tui.ArgSpec{{Name: "filepath_or_url", Description: "Path to list file or URL (http/https)", Repeatable: true}},
			Examples:    []tui.Example{{Description: "Load from file", Command: "adblock load /path/to/hosts.txt"}, {Description: "Load from URL", Command: "adblock load https://example.com/blocklist.txt"}},
		}, runAdblockLoad()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "adblock",
			Name:        "list",
			Summary:     "List loaded sources (files/URLs)",
			Description: "Displays loaded adblock list sources with count per source and total domains in block list.",
			Usage:       "adblock list",
			Category:    "Adblock",
			Tags:        []string{"adblock", "list"},
			Examples:    []tui.Example{{Description: "List loaded sources", Command: "adblock list"}},
		}, runAdblockList()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "adblock",
			Name:        "domains",
			Summary:     "List blocked domains",
			Description: "Displays all currently blocked domains.",
			Usage:       "adblock domains",
			Category:    "Adblock",
			Tags:        []string{"adblock", "domains"},
			Examples:    []tui.Example{{Description: "List blocked domains", Command: "adblock domains"}},
		}, runAdblockDomains()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "adblock",
			Name:        "add",
			Summary:     "Add domain to block list",
			Description: "Adds a domain to the block list.",
			Usage:       "adblock add <domain>",
			Category:    "Adblock",
			Tags:        []string{"adblock", "add"},
			Args:        []tui.ArgSpec{{Name: "domain", Description: "Domain to block", Required: true}},
			Examples:    []tui.Example{{Description: "Block a domain", Command: "adblock add ads.example.com"}},
		}, runAdblockAdd()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "adblock",
			Name:        "remove",
			Summary:     "Remove domain from block list",
			Description: "Removes a domain from the block list.",
			Usage:       "adblock remove <domain>",
			Category:    "Adblock",
			Tags:        []string{"adblock", "remove"},
			Args:        []tui.ArgSpec{{Name: "domain", Description: "Domain to unblock", Required: true}},
			Examples:    []tui.Example{{Description: "Unblock a domain", Command: "adblock remove ads.example.com"}},
		}, runAdblockRemove()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "adblock",
			Name:        "clear",
			Summary:     "Clear all blocked domains",
			Description: "Removes all domains from the block list.",
			Usage:       "adblock clear",
			Category:    "Adblock",
			Tags:        []string{"adblock", "clear"},
			Examples:    []tui.Example{{Description: "Clear block list", Command: "adblock clear"}},
		}, runAdblockClear()),

		// Cluster: context "cluster" (enter with `cluster`, then status | pull | join | peer | push).
		newLegacyFactory(tui.CommandSpec{
			Context:     "cluster",
			Name:        "status",
			Summary:     "Cluster runtime status (JSON)",
			Description: "Shows JSON cluster runtime status (peers, probe RTT, errors).",
			Usage:       "cluster status",
			Category:    "Cluster",
			Tags:        []string{"cluster", "status", "sync"},
			Examples:    []tui.Example{{Description: "Show status", Command: "cluster status"}},
		}, runClusterStatus()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cluster",
			Name:        "pull",
			Summary:     "Force pull snapshots from peers",
			Description: "Triggers an immediate pull of snapshots from all configured peers.",
			Usage:       "cluster pull",
			Category:    "Cluster",
			Tags:        []string{"cluster", "pull", "sync"},
			Examples:    []tui.Example{{Description: "Force pull", Command: "cluster pull"}},
		}, clusterPullRunner),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cluster",
			Name:        "sync",
			Summary:     "Alias for cluster pull",
			Description: "Same as cluster pull.",
			Usage:       "cluster sync",
			Category:    "Cluster",
			Tags:        []string{"cluster", "sync"},
			Hidden:      true,
		}, clusterPullRunner),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cluster",
			Name:        "join",
			Summary:     "Show join identity (dial address, token fingerprint)",
			Description: "Prints node_id, listen/dial address, and SHA-256 hex of cluster_auth_token for verification.",
			Usage:       "cluster join",
			Category:    "Cluster",
			Tags:        []string{"cluster", "join"},
			Examples:    []tui.Example{{Description: "Show dial address and token fingerprint", Command: "cluster join"}},
		}, clusterJoinRunner),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cluster",
			Name:        "info",
			Summary:     "Alias for cluster join",
			Description: "Same as cluster join.",
			Usage:       "cluster info",
			Category:    "Cluster",
			Tags:        []string{"cluster", "join"},
			Hidden:      true,
		}, clusterJoinRunner),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cluster",
			Name:        "peer",
			Summary:     "Add/remove peers or set remote replica role",
			Description: "Manage cluster_peers locally; optional remote admin for role.",
			Usage:       "cluster peer add|remove|set-role ...",
			Category:    "Cluster",
			Tags:        []string{"cluster", "peer", "admin"},
			Args:        []tui.ArgSpec{{Name: "subcommand", Description: "add, remove, set-role", Repeatable: true}},
			Examples: []tui.Example{
				{Description: "Add peer and mark readonly on remote", Command: "cluster peer add 192.168.1.5:7946 readonly"},
				{Description: "Remove peer", Command: "cluster peer remove 192.168.1.5:7946"},
			},
		}, runClusterPeer()),
		newLegacyFactory(tui.CommandSpec{
			Context:     "cluster",
			Name:        "push",
			Summary:     "Push records snapshot or cluster config to a peer",
			Description: "push records sends a full snapshot; push config sends auth token and peers (bootstrap).",
			Usage:       "cluster push records|config <host:port>",
			Category:    "Cluster",
			Tags:        []string{"cluster", "push", "admin"},
			Args:        []tui.ArgSpec{{Name: "kind_and_target", Description: "records|config and host:port", Repeatable: true}},
			Examples: []tui.Example{
				{Description: "Push records to peer", Command: "cluster push records 192.168.1.5:7946"},
				{Description: "Push config to peer", Command: "cluster push config 192.168.1.5:7946"},
			},
		}, runClusterPush()),
	}

	for _, cmd := range commands {
		tui.RegisterCommand(cmd)
	}
}

func handleServerLoad(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerLoadUsage()
		return
	}
	if len(args) > 0 {
		fmt.Println("server load does not accept arguments.")
		printServerLoadUsage()
		return
	}
	dnsData := data.GetInstance()
	settings := data.LoadSettings()
	dnsData.UpdateSettingsInMemory(settings)
	fmt.Println("Server settings loaded.")
}

func handleServerSave(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerSaveUsage()
		return
	}
	if len(args) > 0 {
		fmt.Println("server save does not accept arguments.")
		printServerSaveUsage()
		return
	}
	dnsData := data.GetInstance()
	data.SaveSettings(dnsData.Settings)
	fmt.Println("Server settings saved.")
}

func handleServerVersion(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerVersionUsage()
		return
	}
	if len(args) > 0 {
		fmt.Println("server version does not accept arguments.")
		printServerVersionUsage()
		return
	}
	fmt.Println("Server version:", serverVersionStr)
	fmt.Println("Client version:", clientVersionStr)
}

func handleServerStart(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerStartUsage()
		printServerComponentHint()
		return
	}
	if len(args) == 0 {
		printServerStartUsage()
		printServerComponentHint()
		return
	}
	dnsData := data.GetInstance()
	settings := dnsData.Settings
	startCommands := map[string]func(){
		"dns": func() {
			if restartDNSServerFunc != nil {
				restartDNSServerFunc(settings.DNSPort)
			}
			fmt.Println("DNS server started.")
		},
		"api": func() {
			if startGinAPIFunc != nil {
				startGinAPIFunc(settings.RESTPort)
			}
			fmt.Println("API server started.")
		},
		"client": func() {
			if startClientTCPFunc != nil {
				startClientTCPFunc()
			} else {
				fmt.Println("Client TCP start not available.")
			}
		},
	}
	component := strings.ToLower(args[0])
	if cmd, ok := startCommands[component]; ok {
		cmd()
	} else {
		fmt.Printf("Unknown component to start: %s\n", args[0])
		printServerStartUsage()
		printServerComponentHint()
	}
}

func handleServerStop(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerStopUsage()
		printServerComponentHint()
		return
	}
	if len(args) == 0 {
		printServerStopUsage()
		printServerComponentHint()
		return
	}
	component := strings.ToLower(args[0])
	if component == "client" && isCurrentSessionTCPFunc != nil && isCurrentSessionTCPFunc() {
		if len(args) < 2 || strings.ToLower(strings.TrimSpace(args[1])) != "confirm" {
			fmt.Println("Warning: You are currently connected over TCP. Stopping the client service will disconnect your session.")
			fmt.Println("Run 'server stop client confirm' to proceed.")
			return
		}
	}
	stopCommands := map[string]func(){
		"dns": func() {
			if stopDNSServerFunc != nil {
				stopDNSServerFunc()
			}
			fmt.Println("DNS server stopped.")
		},
		"api": func() {
			if stopAPIFunc != nil {
				stopAPIFunc()
				fmt.Println("API server stopped.")
			} else {
				fmt.Println("API server stop not available.")
			}
		},
		"client": func() {
			if stopClientTCPFunc != nil {
				stopClientTCPFunc()
			} else {
				fmt.Println("Client TCP stop not available.")
			}
		},
	}
	if cmd, ok := stopCommands[component]; ok {
		cmd()
	} else {
		fmt.Printf("Unknown component to stop: %s\n", args[0])
		printServerStopUsage()
		printServerComponentHint()
	}
}

func handleServerStatus(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerStatusUsage()
		return
	}
	if len(args) > 1 {
		fmt.Println("server status accepts at most one argument.")
		printServerStatusUsage()
		return
	}
	component := "all"
	var original string
	if len(args) == 1 {
		original = strings.TrimSpace(args[0])
		if original != "" {
			component = strings.ToLower(original)
		}
	}

	info := ServerListenerInfo{DNSProtocol: "udp"}
	if getServerListenersFunc != nil {
		info = getServerListenersFunc()
		if info.DNSProtocol == "" {
			info.DNSProtocol = "udp"
		}
	}

	settings := data.GetInstance().GetResolverSettings()
	if len(info.DNSListeners) == 0 {
		info.DNSListeners = []string{fmt.Sprintf("0.0.0.0:%s", settings.DNSPort)}
	}
	if info.APIEndpoint == "" {
		info.APIEndpoint = fmt.Sprintf("0.0.0.0:%s", settings.RESTPort)
	}
	info.APIEnabled = info.APIEnabled || info.APIRunning

	dnsStatus := "stopped"
	if getServerStatusFunc != nil && getServerStatusFunc() {
		dnsStatus = "running"
	}

	formatEndpoint := func(endpoint string, enabled bool) string {
		value := strings.TrimSpace(endpoint)
		if value == "" {
			value = "not configured"
		}
		if !enabled {
			if value == "not configured" {
				return "disabled"
			}
			return fmt.Sprintf("%s (disabled)", value)
		}
		return value
	}

	printDNS := func() {
		fmt.Println("DNS Listener:")
		fmt.Printf("  Protocol: %s\n", strings.ToUpper(info.DNSProtocol))
		fmt.Printf("  Address:  %s\n", strings.Join(info.DNSListeners, ", "))
		fmt.Printf("  Status:   %s\n", dnsStatus)
	}

	printAPI := func() {
		fmt.Println("API Listener:")
		fmt.Printf("  Endpoint: %s\n", formatEndpoint(info.APIEndpoint, info.APIEnabled || info.APIRunning))
		state := "disabled"
		if info.APIEnabled || info.APIRunning {
			if info.APIRunning {
				state = "running"
			} else {
				state = "stopped"
			}
		}
		fmt.Printf("  Status:   %s\n", state)
	}

	printClients := func() {
		fmt.Println("Client Access:")
		fmt.Printf("  UNIX Socket: %s\n", formatEndpoint(info.ClientSocket, info.ClientSocketEnabled))
		tcpStatus := "disabled"
		if info.ClientTCPEnabled || info.ClientTCPRunning {
			tcpStatus = info.ClientTCPEndpoint
			if info.ClientTCPRunning {
				tcpStatus += " (running)"
			} else {
				tcpStatus += " (stopped)"
			}
		}
		fmt.Printf("  TCP:         %s\n", tcpStatus)
	}

	switch component {
	case "", "all", "dns":
		printDNS()
		if component == "dns" {
			return
		}
		fmt.Println()
		printAPI()
		fmt.Println()
		printClients()
	case "api":
		printAPI()
	case "client", "clients":
		printClients()
	default:
		display := original
		if display == "" {
			display = component
		}
		fmt.Printf("Unknown component: %s\n", display)
		printServerStatusUsage()
	}
}

func printAllServerConfig(settings config.Config) {
	fmt.Println("Current Server Configuration:")
	fmt.Println("  DNS:")
	fmt.Printf("    port: %s\n", settings.DNSPort)
	fmt.Println("  Fallback:")
	fmt.Printf("    fallback_server_ip:   %s\n", settings.FallbackServerIP)
	fmt.Printf("    fallback_server_port: %s\n", settings.FallbackServerPort)
	fmt.Printf("    timeout:              %d\n", settings.Timeout)
	fmt.Println("  API:")
	fmt.Printf("    apiport:   %s\n", settings.RESTPort)
	fmt.Printf("    api:       %v\n", settings.APIEnabled)
	if strings.TrimSpace(settings.APIAuthToken) != "" {
		fmt.Println("    api_auth_token: (set)")
	} else {
		fmt.Println("    api_auth_token: (empty — no bearer required)")
	}
	fmt.Println("  Client access:")
	fmt.Printf("    server_socket: %s\n", settings.ClientSocketPath)
	fmt.Printf("    server_tcp:    %s\n", settings.ClientTCPAddress)
	fmt.Println("  Behaviour:")
	fmt.Printf("    cache_records:        %v\n", settings.CacheRecords)
	fmt.Printf("    local_records_enabled: %v\n", settings.LocalRecordsEnabled)
	fmt.Printf("    cache_reuse_seconds:        %d\n", settings.CacheReuseSeconds)
	fmt.Printf("    cache_hard_refresh_seconds: %d\n", settings.CacheHardRefreshSeconds)
	fmt.Printf("    cache_warm_enabled:          %v\n", settings.CacheWarmEnabled)
	fmt.Printf("    cache_warm_interval_seconds: %d\n", settings.CacheWarmIntervalSeconds)
	fmt.Printf("    cache_compact_enabled:          %v\n", settings.CacheCompactEnabled)
	fmt.Printf("    cache_compact_interval_seconds: %d\n", settings.CacheCompactIntervalSeconds)
	fmt.Printf("    pprof_enabled:               %v\n", settings.PprofEnabled)
	fmt.Printf("    pprof_listen:                %s\n", settings.PprofListen)
	fmt.Printf("    pretty_json:                 %v\n", settings.PrettyJSON)
	fmt.Printf("    stats_dashboard_enabled:  %v\n", settings.StatsDashboardEnabled)
	fmt.Printf("    full_stats:     %v\n", settings.FullStats)
	fmt.Printf("    full_stats_dir: %s\n", settings.FullStatsDir)
	fmt.Println("  Cluster:")
	fmt.Printf("    cluster_enabled: %v\n", settings.ClusterEnabled)
	fmt.Printf("    cluster_listen_addr: %s\n", settings.ClusterListenAddr)
	fmt.Printf("    cluster_advertise_addr: %s\n", settings.ClusterAdvertiseAddr)
	fmt.Printf("    cluster_replica_only: %v\n", settings.ClusterReplicaOnly)
	fmt.Printf("    cluster_reject_local_writes: %v\n", settings.ClusterRejectLocalWrites)
	fmt.Printf("    cluster_admin: %v\n", settings.ClusterAdmin)
	fmt.Printf("    cluster_peers: %d entries\n", len(settings.ClusterPeers))
	fmt.Printf("    cluster_sync_policy: %s\n", settings.ClusterSyncPolicy)
	fmt.Printf("    cluster_allowed_writer_node_ids: %d entries\n", len(settings.ClusterAllowedWriterNodeIDs))
	fmt.Printf("    cluster_discovery_srv: %s\n", settings.ClusterDiscoverySRV)
	fmt.Printf("    cluster_discovery_interval_seconds: %d\n", settings.ClusterDiscoveryIntervalSeconds)
	fmt.Println("  File locations:")
	fmt.Printf("    dnsservers:  %s\n", settings.FileLocations.DNSServerFile)
	fmt.Printf("    cache:       %s\n", settings.FileLocations.CacheFile)
	if settings.FileLocations.RecordsSource != nil {
		rs := settings.FileLocations.RecordsSource
		fmt.Printf("    records_source: type=%s location=%s", rs.Type, rs.Location)
		if rs.Type == "url" || rs.Type == "git" {
			fmt.Printf(" refresh_interval_seconds=%d", rs.RefreshIntervalSeconds)
		}
		fmt.Println()
	}
	fmt.Println("  Record settings:")
	fmt.Printf("    auto_build_ptr_from_a: %v\n", settings.DNSRecordSettings.AutoBuildPTRFromA)
	fmt.Printf("    forward_ptr_queries:   %v\n", settings.DNSRecordSettings.ForwardPTRQueries)
	fmt.Printf("    add_updates_records:   %v\n", settings.DNSRecordSettings.AddUpdatesRecords)
	fmt.Println("  DNSSEC:")
	fmt.Printf("    dnssec_validate:        %v\n", settings.DNSSECValidate)
	fmt.Printf("    dnssec_validate_strict: %v\n", settings.DNSSECValidateStrict)
	fmt.Printf("    dnssec_trust_anchor_file: %s\n", settings.DNSSECTrustAnchorFile)
	fmt.Printf("    dnssec_sign_enabled: %v\n", settings.DNSSECSignEnabled)
	fmt.Printf("    dnssec_sign_zone:    %s\n", settings.DNSSECSignZone)
	fmt.Printf("    dnssec_sign_key_file: %s\n", settings.DNSSECSignKeyFile)
	fmt.Printf("    dnssec_sign_private_key_file: %s\n", settings.DNSSECSignPrivateKeyFile)
	fmt.Println("  Log:")
	fmt.Printf("    log_dir:                 %s\n", settings.Log.Dir)
	fmt.Printf("    log_severity:            %s\n", settings.Log.Severity)
	fmt.Printf("    log_rotation:            %s\n", settings.Log.Rotation)
	fmt.Printf("    log_rotation_size_mb:    %d\n", settings.Log.RotationSizeMB)
	fmt.Printf("    log_rotation_time_days:  %d\n", settings.Log.RotationDays)
	if len(settings.AdblockListFiles) > 0 {
		fmt.Println("  Adblock list files (loaded in order at startup):")
		for _, p := range settings.AdblockListFiles {
			fmt.Printf("    %s\n", p)
		}
	} else {
		fmt.Println("  Adblock list files: (none)")
	}
}

func handleServerConfig(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerConfigUsage()
		return
	}
	dnsData := data.GetInstance()
	printAllServerConfig(dnsData.Settings)
}

// applyConfigSetting updates the named setting on cfg and returns a success message or an error.
func applyConfigSetting(cfg *config.Config, setting, value string) (successMsg string, err error) {
	switch setting {
	case "dns_port", "port":
		cfg.DNSPort = value
		return fmt.Sprintf("DNS port set to %s", value), nil
	case "api_port", "apiport":
		cfg.RESTPort = value
		return fmt.Sprintf("API port set to %s", value), nil
	case "fallback_ip", "fallback_server_ip":
		cfg.FallbackServerIP = value
		return fmt.Sprintf("Fallback server IP set to %s", value), nil
	case "fallback_port", "fallback_server_port":
		cfg.FallbackServerPort = value
		return fmt.Sprintf("Fallback server port set to %s", value), nil
	case "timeout":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid timeout: %s (must be a non-negative integer)", value)
		}
		cfg.Timeout = n
		return fmt.Sprintf("Timeout set to %d", n), nil
	case "api", "api_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for api: %s (use true/false)", value)
		}
		cfg.APIEnabled = b
		return fmt.Sprintf("API enabled set to %v", b), nil
	case "api_auth_token":
		cfg.APIAuthToken = value
		return "api_auth_token updated (use empty value to disable API auth)", nil
	case "dns_bind":
		cfg.DNSBind = value
		return fmt.Sprintf("dns_bind set to %q (empty = all interfaces)", value), nil
	case "api_bind":
		cfg.APIBind = value
		return fmt.Sprintf("api_bind set to %q (empty = all interfaces)", value), nil
	case "api_tls_cert":
		cfg.APITLSCertFile = value
		return fmt.Sprintf("api_tls_cert set to %s", value), nil
	case "api_tls_key":
		cfg.APITLSKeyFile = value
		return fmt.Sprintf("api_tls_key set to %s", value), nil
	case "api_rate_limit_rps":
		f, e := strconv.ParseFloat(value, 64)
		if e != nil || f < 0 {
			return "", fmt.Errorf("invalid api_rate_limit_rps: %s (non-negative number)", value)
		}
		cfg.APIRateLimitPerIP = f
		return fmt.Sprintf("API rate limit set to %g req/s per IP (0=disabled)", f), nil
	case "api_rate_limit_burst":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid api_rate_limit_burst: %s", value)
		}
		cfg.APIRateLimitBurst = n
		return fmt.Sprintf("API rate limit burst set to %d", n), nil
	case "dns_rate_limit_rps":
		f, e := strconv.ParseFloat(value, 64)
		if e != nil || f < 0 {
			return "", fmt.Errorf("invalid dns_rate_limit_rps: %s (non-negative number)", value)
		}
		cfg.DNSRateLimitPerIP = f
		return fmt.Sprintf("DNS rate limit set to %g q/s per IP (0=disabled)", f), nil
	case "dns_rate_limit_burst":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid dns_rate_limit_burst: %s", value)
		}
		cfg.DNSRateLimitBurst = n
		return fmt.Sprintf("DNS rate limit burst set to %d", n), nil
	case "dns_amplification_max_ratio":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid dns_amplification_max_ratio: %s (non-negative integer)", value)
		}
		cfg.DNSAmplificationMaxRatio = n
		return fmt.Sprintf("DNS amplification max ratio set to %d (0=disabled)", n), nil
	case "dot_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid dot_enabled: %s (use true/false)", value)
		}
		cfg.DOTEnabled = b
		return fmt.Sprintf("DoT server enabled set to %v", b), nil
	case "dot_bind":
		cfg.DOTBind = value
		return fmt.Sprintf("dot_bind set to %q", value), nil
	case "dot_port":
		cfg.DOTPort = value
		return fmt.Sprintf("DoT port set to %s", value), nil
	case "dot_cert_file":
		cfg.DOTCertFile = value
		return fmt.Sprintf("dot_cert_file set to %s", value), nil
	case "dot_key_file":
		cfg.DOTKeyFile = value
		return fmt.Sprintf("dot_key_file set to %s", value), nil
	case "doh_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid doh_enabled: %s (use true/false)", value)
		}
		cfg.DOHEnabled = b
		return fmt.Sprintf("DoH server enabled set to %v", b), nil
	case "doh_bind":
		cfg.DOHBind = value
		return fmt.Sprintf("doh_bind set to %q", value), nil
	case "doh_port":
		cfg.DOHPort = value
		return fmt.Sprintf("DoH port set to %s", value), nil
	case "doh_path":
		cfg.DOHPath = value
		return fmt.Sprintf("DoH path set to %s", value), nil
	case "doh_cert_file":
		cfg.DOHCertFile = value
		return fmt.Sprintf("doh_cert_file set to %s", value), nil
	case "doh_key_file":
		cfg.DOHKeyFile = value
		return fmt.Sprintf("doh_key_file set to %s", value), nil
	case "dns_response_limit_mode":
		t := strings.ToLower(strings.TrimSpace(value))
		if t != "sliding_window" && t != "rrl" {
			return "", fmt.Errorf("dns_response_limit_mode must be sliding_window or rrl")
		}
		cfg.DNSResponseLimitMode = t
		return fmt.Sprintf("dns_response_limit_mode set to %s", t), nil
	case "dns_sliding_window_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 1 {
			return "", fmt.Errorf("invalid dns_sliding_window_seconds: %s", value)
		}
		cfg.DNSSlidingWindowSeconds = n
		return fmt.Sprintf("dns_sliding_window_seconds set to %d", n), nil
	case "dns_max_responses_per_ip_window":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid dns_max_responses_per_ip_window: %s", value)
		}
		cfg.DNSMaxResponsesPerIPWindow = n
		return fmt.Sprintf("dns_max_responses_per_ip_window set to %d (0=disabled)", n), nil
	case "dns_rrl_max_per_bucket":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid dns_rrl_max_per_bucket: %s", value)
		}
		cfg.DNSRRLMaxPerBucket = n
		return fmt.Sprintf("dns_rrl_max_per_bucket set to %d", n), nil
	case "dns_rrl_window_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid dns_rrl_window_seconds: %s", value)
		}
		cfg.DNSRRLWindowSeconds = n
		return fmt.Sprintf("dns_rrl_window_seconds set to %d", n), nil
	case "dns_rrl_slip":
		f, e := strconv.ParseFloat(value, 64)
		if e != nil || f < 0 || f > 1 {
			return "", fmt.Errorf("invalid dns_rrl_slip: %s (0-1)", value)
		}
		cfg.DNSRRLSlip = f
		return fmt.Sprintf("dns_rrl_slip set to %g", f), nil
	case "dnssec_validate":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid dnssec_validate: %s (use true/false)", value)
		}
		cfg.DNSSECValidate = b
		return fmt.Sprintf("dnssec_validate set to %v", b), nil
	case "dnssec_validate_strict":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid dnssec_validate_strict: %s (use true/false)", value)
		}
		cfg.DNSSECValidateStrict = b
		return fmt.Sprintf("dnssec_validate_strict set to %v", b), nil
	case "dnssec_trust_anchor_file":
		cfg.DNSSECTrustAnchorFile = value
		return fmt.Sprintf("dnssec_trust_anchor_file set to %s", value), nil
	case "dnssec_sign_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid dnssec_sign_enabled: %s (use true/false)", value)
		}
		cfg.DNSSECSignEnabled = b
		return fmt.Sprintf("dnssec_sign_enabled set to %v (restart DNS process to apply signing)", b), nil
	case "dnssec_sign_zone":
		cfg.DNSSECSignZone = value
		return fmt.Sprintf("dnssec_sign_zone set to %s (restart DNS process to apply)", value), nil
	case "dnssec_sign_key_file":
		cfg.DNSSECSignKeyFile = value
		return fmt.Sprintf("dnssec_sign_key_file set to %s (restart DNS process to apply)", value), nil
	case "dnssec_sign_private_key_file":
		cfg.DNSSECSignPrivateKeyFile = value
		return fmt.Sprintf("dnssec_sign_private_key_file set to %s (restart DNS process to apply)", value), nil
	case "dns_refuse_any":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid dns_refuse_any: %s (use true/false)", value)
		}
		cfg.DNSRefuseANY = b
		return fmt.Sprintf("dns_refuse_any set to %v", b), nil
	case "dns_max_edns_udp_payload":
		u, e := strconv.ParseUint(value, 10, 16)
		if e != nil {
			return "", fmt.Errorf("invalid dns_max_edns_udp_payload: %s (use 0-65535)", value)
		}
		cfg.DNSMaxEDNSUDPPayload = uint16(u)
		return fmt.Sprintf("dns_max_edns_udp_payload set to %d (0=no cap)", u), nil
	case "fallback_server_transport":
		cfg.FallbackServerTransport = strings.ToLower(strings.TrimSpace(value))
		return fmt.Sprintf("fallback_server_transport set to %s", cfg.FallbackServerTransport), nil
	case "cache_records":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for cache_records: %s (use true/false)", value)
		}
		cfg.CacheRecords = b
		return fmt.Sprintf("Cache records set to %v", b), nil
	case "local_records_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for local_records_enabled: %s (use true/false)", value)
		}
		cfg.LocalRecordsEnabled = b
		return fmt.Sprintf("local_records_enabled set to %v (dnsrecords ignored for DNS answers when false)", b), nil
	case "cache_reuse_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid cache_reuse_seconds: %s (must be integer >= 0)", value)
		}
		cfg.CacheReuseSeconds = n
		return fmt.Sprintf("Cache reuse set to %d seconds (0 = always ask upstreams)", n), nil
	case "cache_hard_refresh_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 1 {
			return "", fmt.Errorf("invalid cache_hard_refresh_seconds: %s (must be integer >= 1)", value)
		}
		cfg.CacheHardRefreshSeconds = n
		return fmt.Sprintf("Cache hard refresh set to %d seconds", n), nil
	case "cache_warm_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for cache_warm_enabled: %s (use true/false)", value)
		}
		cfg.CacheWarmEnabled = b
		return fmt.Sprintf("Cache warm (keep-alive self-query) enabled set to %v", b), nil
	case "cache_warm_interval_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 1 {
			return "", fmt.Errorf("invalid cache_warm_interval_seconds: %s (must be integer >= 1)", value)
		}
		cfg.CacheWarmIntervalSeconds = n
		return fmt.Sprintf("Cache warm interval set to %d seconds", n), nil
	case "cache_compact_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for cache_compact_enabled: %s (use true/false)", value)
		}
		cfg.CacheCompactEnabled = b
		return fmt.Sprintf("Cache compact (expired-row cleanup) enabled set to %v", b), nil
	case "cache_compact_interval_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 60 {
			return "", fmt.Errorf("invalid cache_compact_interval_seconds: %s (must be integer >= 60)", value)
		}
		cfg.CacheCompactIntervalSeconds = n
		return fmt.Sprintf("Cache compact interval set to %d seconds", n), nil
	case "stats_dashboard_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for stats_dashboard_enabled: %s (use true/false)", value)
		}
		cfg.StatsDashboardEnabled = b
		return fmt.Sprintf("Stats dashboard (/stats/dashboard) enabled set to %v", b), nil
	case "pretty_json":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid pretty_json: %s (use true/false)", value)
		}
		cfg.PrettyJSON = b
		return fmt.Sprintf("pretty_json set to %v (affects JSON writes for dnsservers, dnsrecords, dnscache)", b), nil
	case "pprof_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid pprof_enabled: %s (use true/false)", value)
		}
		cfg.PprofEnabled = b
		return fmt.Sprintf("pprof_enabled set to %v (restart DNS process to apply)", b), nil
	case "pprof_listen":
		cfg.PprofListen = strings.TrimSpace(value)
		return fmt.Sprintf("pprof_listen set to %q (restart DNS process to apply)", cfg.PprofListen), nil
	case "full_stats":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for full_stats: %s (use true/false)", value)
		}
		cfg.FullStats = b
		return fmt.Sprintf("Full stats set to %v", b), nil
	case "full_stats_dir":
		cfg.FullStatsDir = value
		return fmt.Sprintf("Full stats dir set to %s", value), nil
	case "server_socket":
		cfg.ClientSocketPath = value
		return fmt.Sprintf("Server socket set to %s", value), nil
	case "server_tcp":
		cfg.ClientTCPAddress = value
		return fmt.Sprintf("Server TCP address set to %s", value), nil
	case "dnsservers_file", "dnsservers":
		cfg.FileLocations.DNSServerFile = value
		return fmt.Sprintf("DNS servers file set to %s", value), nil
	case "dnsrecords_file", "dnsrecords", "records_source_location":
		if cfg.FileLocations.RecordsSource == nil {
			cfg.FileLocations.RecordsSource = &config.RecordsSourceConfig{Type: config.RecordsSourceFile, Location: value}
		} else {
			cfg.FileLocations.RecordsSource.Location = value
			cfg.FileLocations.RecordsSource.Type = config.RecordsSourceFile
		}
		return fmt.Sprintf("Records source location set to %s (type=file)", value), nil
	case "records_source_type":
		t := strings.ToLower(strings.TrimSpace(value))
		if t != config.RecordsSourceFile && t != config.RecordsSourceURL && t != config.RecordsSourceGit {
			return "", fmt.Errorf("records_source_type must be file, url, or git (got %q)", value)
		}
		if cfg.FileLocations.RecordsSource == nil {
			cfg.FileLocations.RecordsSource = &config.RecordsSourceConfig{Type: t, Location: ""}
		} else {
			cfg.FileLocations.RecordsSource.Type = t
		}
		return fmt.Sprintf("Records source type set to %s", t), nil
	case "cache_file", "cache":
		cfg.FileLocations.CacheFile = value
		return fmt.Sprintf("Cache file set to %s", value), nil
	case "auto_build_ptr_from_a":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for auto_build_ptr_from_a: %s (use true/false)", value)
		}
		cfg.DNSRecordSettings.AutoBuildPTRFromA = b
		return fmt.Sprintf("Auto build PTR from A set to %v", b), nil
	case "forward_ptr_queries":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for forward_ptr_queries: %s (use true/false)", value)
		}
		cfg.DNSRecordSettings.ForwardPTRQueries = b
		return fmt.Sprintf("Forward PTR queries set to %v", b), nil
	case "add_updates_records":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for add_updates_records: %s (use true/false)", value)
		}
		cfg.DNSRecordSettings.AddUpdatesRecords = b
		return fmt.Sprintf("Add updates records set to %v", b), nil
	case "log_dir":
		cfg.Log.Dir = value
		return fmt.Sprintf("Log dir set to %s", value), nil
	case "log_severity":
		cfg.Log.Severity = value
		return fmt.Sprintf("Log severity set to %s", value), nil
	case "log_rotation":
		cfg.Log.Rotation = config.LogRotationMode(strings.ToLower(value))
		return fmt.Sprintf("Log rotation set to %s", value), nil
	case "log_rotation_size_mb":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid log_rotation_size_mb: %s (must be a non-negative integer)", value)
		}
		cfg.Log.RotationSizeMB = n
		return fmt.Sprintf("Log rotation size MB set to %d", n), nil
	case "log_rotation_time_days":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid log_rotation_time_days: %s (must be a non-negative integer)", value)
		}
		cfg.Log.RotationDays = n
		return fmt.Sprintf("Log rotation time days set to %d", n), nil
	case "cluster_enabled":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for cluster_enabled: %s (use true/false)", value)
		}
		cfg.ClusterEnabled = b
		return fmt.Sprintf("cluster_enabled set to %v", b), nil
	case "cluster_listen_addr":
		cfg.ClusterListenAddr = value
		return fmt.Sprintf("cluster_listen_addr set to %s", value), nil
	case "cluster_peers":
		peers, err := parseClusterPeersList(value)
		if err != nil {
			return "", err
		}
		cfg.ClusterPeers = peers
		return fmt.Sprintf("cluster_peers set (%d peers)", len(peers)), nil
	case "cluster_auth_token":
		cfg.ClusterAuthToken = value
		return "cluster_auth_token updated", nil
	case "cluster_node_id":
		cfg.ClusterNodeID = value
		return fmt.Sprintf("cluster_node_id set to %s", value), nil
	case "cluster_sync_interval_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid cluster_sync_interval_seconds: %s", value)
		}
		cfg.ClusterSyncIntervalSeconds = n
		return fmt.Sprintf("cluster_sync_interval_seconds set to %d", n), nil
	case "cluster_advertise_addr":
		cfg.ClusterAdvertiseAddr = value
		return fmt.Sprintf("cluster_advertise_addr set to %s", value), nil
	case "cluster_replica_only":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for cluster_replica_only: %s (use true/false)", value)
		}
		cfg.ClusterReplicaOnly = b
		return fmt.Sprintf("cluster_replica_only set to %v", b), nil
	case "cluster_reject_local_writes":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for cluster_reject_local_writes: %s (use true/false)", value)
		}
		cfg.ClusterRejectLocalWrites = b
		return fmt.Sprintf("cluster_reject_local_writes set to %v", b), nil
	case "cluster_admin":
		b, e := strconv.ParseBool(value)
		if e != nil {
			return "", fmt.Errorf("invalid value for cluster_admin: %s (use true/false)", value)
		}
		cfg.ClusterAdmin = b
		return fmt.Sprintf("cluster_admin set to %v", b), nil
	case "cluster_admin_token":
		cfg.ClusterAdminToken = value
		return "cluster_admin_token updated", nil
	case "cluster_sync_policy":
		cfg.ClusterSyncPolicy = strings.TrimSpace(value)
		return fmt.Sprintf("cluster_sync_policy set to %s", cfg.ClusterSyncPolicy), nil
	case "cluster_allowed_writer_node_ids":
		ids, err := parseClusterPeersList(value)
		if err != nil {
			return "", fmt.Errorf("cluster_allowed_writer_node_ids: %w", err)
		}
		cfg.ClusterAllowedWriterNodeIDs = ids
		return fmt.Sprintf("cluster_allowed_writer_node_ids set (%d ids)", len(ids)), nil
	case "cluster_discovery_srv":
		cfg.ClusterDiscoverySRV = strings.TrimSpace(value)
		return fmt.Sprintf("cluster_discovery_srv set to %s", cfg.ClusterDiscoverySRV), nil
	case "cluster_discovery_interval_seconds":
		n, e := strconv.Atoi(value)
		if e != nil || n < 0 {
			return "", fmt.Errorf("invalid cluster_discovery_interval_seconds: %s", value)
		}
		cfg.ClusterDiscoveryIntervalSeconds = n
		return fmt.Sprintf("cluster_discovery_interval_seconds set to %d", n), nil
	default:
		return "", fmt.Errorf("unknown setting: %s", setting)
	}
}

func parseClusterPeersList(value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if value[0] == '[' {
		var peers []string
		if err := json.Unmarshal([]byte(value), &peers); err != nil {
			return nil, fmt.Errorf("cluster_peers: invalid JSON array: %w", err)
		}
		return peers, nil
	}
	var peers []string
	for _, p := range strings.Split(value, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			peers = append(peers, p)
		}
	}
	return peers, nil
}

func handleServerSet(args []string) {
	if cliutil.IsHelpRequest(args) {
		printServerSetUsage()
		return
	}
	if len(args) != 2 {
		fmt.Println("server set requires exactly two arguments: <setting> <value>")
		printServerSetUsage()
		return
	}
	dnsData := data.GetInstance()
	settings := dnsData.Settings
	setting := strings.ToLower(strings.TrimSpace(args[0]))
	value := strings.TrimSpace(args[1])
	msg, err := applyConfigSetting(&settings, setting, value)
	if err != nil {
		fmt.Println(err.Error())
		printServerSetUsage()
		return
	}
	dnsData.UpdateSettingsInMemory(settings)
	data.SettingChangedByUser(setting)
	cluster.GlobalRefreshPeerList()
	fmt.Println(msg)
	fmt.Println("Run 'server save' to persist the config to the config file.")
}

// Stats command
func handleStats(args []string) {
	if cliutil.IsHelpRequest(args) {
		printStatsUsage()
		return
	}
	if len(args) > 0 {
		fmt.Println("stats does not accept arguments.")
		printStatsUsage()
		return
	}
	dnsData := data.GetInstance()
	fmt.Println("Server start time:", dnsData.Stats.ServerStartTime)
	fmt.Println("Server Up Time:", serverUpTimeFormat(dnsData.Stats.ServerStartTime))
	fmt.Println()
	fmt.Println("Total Records:", len(dnsData.GetRecords()))
	fmt.Println("Total DNS Servers:", len(dnsData.GetServers()))
	fmt.Println("Total Cache Records:", len(dnsData.GetCacheRecords()))
	blockList := dnsData.GetBlockList()
	adblockCount := 0
	if blockList != nil {
		adblockCount = blockList.Count()
	}
	fmt.Println("Adblock list:", adblockCount, "domains")
	fmt.Println()
	st := dnsData.GetStats()
	fmt.Println("Total queries received:", st.TotalQueries)
	fmt.Println("Total queries answered:", st.TotalQueriesAnswered)
	fmt.Println("Total cache hits:", st.TotalCacheHits)
	fmt.Println("Total queries forwarded:", st.TotalQueriesForwarded)
	fmt.Println()
	printRuntimeStats()
	fmt.Println("--- Build ---")
	fmt.Println("Version:", serverVersionStr)
	fmt.Println("Go version:", runtime.Version())
	fmt.Println("OS:", runtime.GOOS)
	fmt.Println("Arch:", runtime.GOARCH)
	fmt.Println()
}

// Goroutine state metric names (Go 1.26+, not yet in 1.25.x). If absent, breakdown is skipped.
var goroutineStateMetrics = []string{
	"/sched/goroutines/running:goroutines",
	"/sched/goroutines/runnable:goroutines",
	"/sched/goroutines/waiting:goroutines",
	"/sched/goroutines/not-in-go:goroutines",
}

// printRuntimeStats prints current process runtime stats (goroutines, memory, threads).
// Values are read at call time and are not stored.
func printRuntimeStats() {
	fmt.Println("--- Runtime (live, not stored) ---")
	total := runtime.NumGoroutine()
	fmt.Println("Goroutines:", total)
	printGoroutineStateBreakdown()
	fmt.Println("OS threads (GOMAXPROCS):", runtime.GOMAXPROCS(0))
	fmt.Println("NumCPU:", runtime.NumCPU())

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Println("Heap alloc (MB):", m.Alloc/1024/1024)
	fmt.Println("Heap sys (MB):", m.HeapSys/1024/1024)
	fmt.Println("Stack in use (MB):", m.StackInuse/1024/1024)
	fmt.Println("Sys (MB):", m.Sys/1024/1024)
	fmt.Println("GC cycles:", m.NumGC)

	printRuntimeMetrics()
}

// printGoroutineStateBreakdown prints running/runnable/waiting/not-in-go when available (Go 1.26+).
func printGoroutineStateBreakdown() {
	samples := make([]metrics.Sample, len(goroutineStateMetrics))
	for i := range goroutineStateMetrics {
		samples[i].Name = goroutineStateMetrics[i]
	}
	metrics.Read(samples)
	var running, runnable, waiting, notInGo *uint64
	for i := range samples {
		if samples[i].Value.Kind() != metrics.KindUint64 {
			continue
		}
		v := samples[i].Value.Uint64()
		switch samples[i].Name {
		case "/sched/goroutines/running:goroutines":
			running = &v
		case "/sched/goroutines/runnable:goroutines":
			runnable = &v
		case "/sched/goroutines/waiting:goroutines":
			waiting = &v
		case "/sched/goroutines/not-in-go:goroutines":
			notInGo = &v
		}
	}
	if running == nil && runnable == nil && waiting == nil && notInGo == nil {
		fmt.Println("  (running / runnable / waiting breakdown: available from Go 1.26+)")
		return
	}
	fmt.Print("  ")
	var parts []string
	if running != nil {
		parts = append(parts, fmt.Sprintf("running: %d", *running))
	}
	if runnable != nil {
		parts = append(parts, fmt.Sprintf("runnable: %d", *runnable))
	}
	if waiting != nil {
		parts = append(parts, fmt.Sprintf("waiting: %d", *waiting))
	}
	if notInGo != nil {
		parts = append(parts, fmt.Sprintf("not-in-go: %d", *notInGo))
	}
	fmt.Println(strings.Join(parts, ", "))
}

func printRuntimeMetrics() {
	descs := metrics.All()
	var schedNames []string
	seen := make(map[string]bool)
	for _, n := range goroutineStateMetrics {
		seen[n] = true
	}
	for _, d := range descs {
		if strings.HasPrefix(d.Name, "/sched/") && !seen[d.Name] {
			schedNames = append(schedNames, d.Name)
		}
	}
	if len(schedNames) == 0 {
		return
	}
	samples := make([]metrics.Sample, len(schedNames))
	for i := range schedNames {
		samples[i].Name = schedNames[i]
	}
	metrics.Read(samples)
	for _, s := range samples {
		var v uint64
		switch s.Value.Kind() {
		case metrics.KindUint64:
			v = s.Value.Uint64()
		case metrics.KindFloat64:
			fmt.Println("  ", strings.TrimPrefix(s.Name, "/sched/")+":", s.Value.Float64())
			continue
		default:
			continue
		}
		label := strings.TrimPrefix(s.Name, "/sched/")
		fmt.Println("  ", label+":", v)
	}
}

// Helper for formatting uptime
func serverUpTimeFormat(startTime time.Time) string {
	duration := time.Since(startTime)
	days := duration / (24 * time.Hour)
	duration -= days * 24 * time.Hour
	hours := duration / time.Hour
	duration -= hours * time.Hour
	minutes := duration / time.Minute
	duration -= minutes * time.Minute
	seconds := duration / time.Second
	if days > 0 {
		return fmt.Sprintf("%d days, %d hours, %d minutes, %d seconds", days, hours, minutes, seconds)
	}
	if hours > 0 {
		return fmt.Sprintf("%d hours, %d minutes, %d seconds", hours, minutes, seconds)
	}
	if minutes > 0 {
		return fmt.Sprintf("%d minutes, %d seconds", minutes, seconds)
	}
	return fmt.Sprintf("%d seconds", seconds)
}

func printServerStartUsage() {
	fmt.Println("Usage: server start <dns|api|client>")
	fmt.Println("Description: Start the specified server component.")
	printHelpAliasesHint()
}

func printServerStopUsage() {
	fmt.Println("Usage: server stop <dns|api|client>")
	fmt.Println("Description: Stop the specified server component.")
	printHelpAliasesHint()
}

func printServerStatusUsage() {
	fmt.Println("Usage: server status [dns|api|client]")
	fmt.Println("Description: Show listener details for DNS, API, and CLI clients. Defaults to all when omitted.")
	printHelpAliasesHint()
}

func printServerComponentHint() {
	fmt.Println("Available components: dns, api, client")
}

func printServerConfigUsage() {
	fmt.Println("Usage: server config")
	fmt.Println("Description: Show server settings. Use 'server set <setting> <value>' to change a setting.")
	printHelpAliasesHint()
}

func printServerSetUsage() {
	fmt.Println("Usage: server set <setting> <value>")
	fmt.Println("Description: Set a config setting in memory. Run 'server save' to write to the config file.")
	fmt.Println("Example: server set apiport 8080")
	fmt.Println("Settings: dns_port, api_port, fallback_ip, fallback_port, timeout, api, cache_records, local_records_enabled, cache_reuse_seconds, cache_hard_refresh_seconds, cache_warm_enabled, cache_warm_interval_seconds, cache_compact_enabled, cache_compact_interval_seconds, stats_dashboard_enabled, full_stats, full_stats_dir, pprof_enabled, pprof_listen, pretty_json, server_socket, server_tcp, dnsservers_file, cache_file, records_source_location (or dnsrecords), records_source_type (file|url|git), auto_build_ptr_from_a, forward_ptr_queries, add_updates_records, log_dir, log_severity, log_rotation, log_rotation_size_mb, log_rotation_time_days, cluster_enabled, cluster_listen_addr, cluster_peers, cluster_auth_token, cluster_node_id, cluster_sync_interval_seconds, cluster_advertise_addr, cluster_replica_only, cluster_reject_local_writes, cluster_admin, cluster_admin_token, cluster_sync_policy, cluster_allowed_writer_node_ids, cluster_discovery_srv, cluster_discovery_interval_seconds; see README and docs/dnsplane.example.json for the full list.")
	printHelpAliasesHint()
}

func printServerLoadUsage() {
	fmt.Println("Usage: server load")
	fmt.Println("Description: Load server settings from the default storage file.")
	printHelpAliasesHint()
}

func printServerSaveUsage() {
	fmt.Println("Usage: server save")
	fmt.Println("Description: Save current server settings to the default storage file.")
	printHelpAliasesHint()
}

func printServerVersionUsage() {
	fmt.Println("Usage: server version")
	fmt.Println("Description: Print server and client version.")
	printHelpAliasesHint()
}

func printStatsUsage() {
	fmt.Println("Usage: stats")
	fmt.Println("Description: Display runtime statistics for the resolver.")
	printHelpAliasesHint()
}

const statisticsDefaultLimit = 10

func handleStatisticsRequesters(args []string) {
	if cliutil.IsHelpRequest(args) {
		fmt.Println("Usage: statistics requesters [full]")
		fmt.Println("Description: Show top incoming requesters (client IPs) by request count. Default: top 10. Use 'full' to show all.")
		printHelpAliasesHint()
		return
	}
	if fullStatsTracker == nil {
		fmt.Println("Full statistics are disabled. Enable full_stats in server config (e.g. server set full_stats true) and restart.")
		return
	}
	all, err := fullStatsTracker.GetAllRequesters()
	if err != nil {
		fmt.Printf("Error loading requester stats: %v\n", err)
		return
	}
	if len(all) == 0 {
		fmt.Println("No requester statistics recorded yet.")
		return
	}
	type row struct {
		ip    string
		total uint64
		first time.Time
		types map[string]uint64
	}
	var rows []row
	for ip, st := range all {
		var total uint64
		for _, c := range st.TypeCount {
			total += c
		}
		rows = append(rows, row{ip: ip, total: total, first: st.FirstSeen, types: st.TypeCount})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].total > rows[j].total })
	showFull := len(args) > 0 && strings.TrimSpace(strings.ToLower(args[0])) == "full"
	limit := len(rows)
	if !showFull && limit > statisticsDefaultLimit {
		limit = statisticsDefaultLimit
	}
	rows = rows[:limit]
	wIP := len("IP")
	wTotal := len("Total")
	for _, r := range rows {
		if len(r.ip) > wIP {
			wIP = len(r.ip)
		}
		if n := len(fmt.Sprint(r.total)); n > wTotal {
			wTotal = n
		}
	}
	tsLen := len("2006-01-02T15:04:05Z07:00")
	if tsLen < len("First seen") {
		tsLen = len("First seen")
	}
	fmt.Printf("Top %d requesters (by total requests)\n", len(rows))
	fmt.Printf("%-*s  %*s  %s\n", wIP, "IP", wTotal, "Total", "First seen")
	fmt.Printf("%s  %s  %s\n", strings.Repeat("-", wIP), strings.Repeat("-", wTotal), strings.Repeat("-", tsLen))
	for _, r := range rows {
		fmt.Printf("%-*s  %*d  %s\n", wIP, r.ip, wTotal, r.total, r.first.Format(time.RFC3339))
	}
	if !showFull && len(all) > statisticsDefaultLimit {
		fmt.Printf("... and %d more. Use 'statistics requesters full' to show all.\n", len(all)-statisticsDefaultLimit)
	}
}

func handleStatisticsDomains(args []string) {
	if cliutil.IsHelpRequest(args) {
		fmt.Println("Usage: statistics domains [full]")
		fmt.Println("Description: Show top requested domains (domain:type) by request count. Default: top 10. Use 'full' to show all.")
		printHelpAliasesHint()
		return
	}
	if fullStatsTracker == nil {
		fmt.Println("Full statistics are disabled. Enable full_stats in server config (e.g. server set full_stats true) and restart.")
		return
	}
	all, err := fullStatsTracker.GetAllRequests()
	if err != nil {
		fmt.Printf("Error loading request stats: %v\n", err)
		return
	}
	if len(all) == 0 {
		fmt.Println("No domain statistics recorded yet.")
		return
	}
	type row struct {
		key   string
		count uint64
		first time.Time
		last  time.Time
	}
	var rows []row
	for key, st := range all {
		rows = append(rows, row{key: key, count: st.Count, first: st.FirstSeen, last: st.LastSeen})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].count > rows[j].count })
	showFull := len(args) > 0 && strings.TrimSpace(strings.ToLower(args[0])) == "full"
	limit := len(rows)
	if !showFull && limit > statisticsDefaultLimit {
		limit = statisticsDefaultLimit
	}
	rows = rows[:limit]
	headerDomain := "Domain (name:type)"
	headerCount := "Count"
	headerFirst := "First seen"
	headerLast := "Last seen"
	wDomain := len(headerDomain)
	wCount := len(headerCount)
	for _, r := range rows {
		if len(r.key) > wDomain {
			wDomain = len(r.key)
		}
		if n := len(fmt.Sprint(r.count)); n > wCount {
			wCount = n
		}
	}
	tsLen := len("2006-01-02T15:04:05Z07:00")
	if tsLen < len(headerFirst) {
		tsLen = len(headerFirst)
	}
	if tsLen < len(headerLast) {
		tsLen = len(headerLast)
	}
	fmt.Printf("Top %d requested domains (domain:type)\n", len(rows))
	fmt.Printf("%-*s  %*s  %-*s  %s\n", wDomain, headerDomain, wCount, headerCount, tsLen, headerFirst, headerLast)
	fmt.Printf("%s  %s  %s  %s\n", strings.Repeat("-", wDomain), strings.Repeat("-", wCount), strings.Repeat("-", tsLen), strings.Repeat("-", tsLen))
	for _, r := range rows {
		fmt.Printf("%-*s  %*d  %-*s  %s\n", wDomain, r.key, wCount, r.count, tsLen, r.first.Format(time.RFC3339), r.last.Format(time.RFC3339))
	}
	if !showFull && len(all) > statisticsDefaultLimit {
		fmt.Printf("... and %d more. Use 'statistics domains full' to show all.\n", len(all)-statisticsDefaultLimit)
	}
}

func handleStatisticsClear(args []string) {
	if cliutil.IsHelpRequest(args) {
		fmt.Println("Usage: statistics clear")
		fmt.Println("Description: Delete all full_stats data in memory and in the open database (stats.db). Resets session counters since process start.")
		fmt.Println("Run statistics save afterward to flush stats.db to disk (same pattern as cache clear + cache save).")
		printHelpAliasesHint()
		return
	}
	if len(args) > 0 {
		fmt.Println("statistics clear does not accept arguments.")
		printHelpAliasesHint()
		return
	}
	if fullStatsTracker == nil {
		fmt.Println("Full statistics are disabled. Enable full_stats in server config (e.g. server set full_stats true) and restart.")
		return
	}
	if err := fullStatsTracker.Clear(); err != nil {
		fmt.Printf("Error clearing statistics: %v\n", err)
		return
	}
	fmt.Println("Statistics cleared. Run statistics save to flush stats.db to disk.")
}

func handleStatisticsSave(args []string) {
	if cliutil.IsHelpRequest(args) {
		fmt.Println("Usage: statistics save")
		fmt.Println("Description: Flush the full_stats database file (stats.db) to stable storage.")
		printHelpAliasesHint()
		return
	}
	if len(args) > 0 {
		fmt.Println("statistics save does not accept arguments.")
		printHelpAliasesHint()
		return
	}
	if fullStatsTracker == nil {
		fmt.Println("Full statistics are disabled. Enable full_stats in server config (e.g. server set full_stats true) and restart.")
		return
	}
	if err := fullStatsTracker.Sync(); err != nil {
		fmt.Printf("Error saving statistics database: %v\n", err)
		return
	}
	fmt.Println("Full statistics database saved (stats.db flushed to disk).")
}

func printHelpAliasesHint() {
	fmt.Println("Hint: append '?', 'help', or 'h' after the command to view this usage.")
}

// Adblock command handlers
func runAdblockLoad() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: adblock load <filepath|url>",
				"Description: Load blocked domains from a file path or URL (http/https) and merge into the single block list.",
				"Format: 0.0.0.0 domain1.com domain2.com ... (one line per entry)",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) == 0 {
			msgs := append(warnMessages("adblock load requires a file path or URL."), infoMessages("Usage: adblock load <filepath|url>")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "missing file path or URL", Severity: tui.SeverityWarning}}
		}
		if len(input.Raw) > 1 {
			msgs := append(warnMessages("adblock load accepts exactly one argument (file path or URL)."), infoMessages("Usage: adblock load <filepath|url>")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "too many arguments", Severity: tui.SeverityWarning}}
		}

		source := input.Raw[0]
		dnsData := data.GetInstance()
		blockList := dnsData.GetBlockList()
		if blockList == nil {
			blockList = adblock.NewBlockList()
		}

		before := blockList.Count()
		isURL := strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://")
		var err error
		if isURL {
			err = adblock.LoadFromURL(blockList, source)
		} else {
			err = adblock.LoadFromFile(blockList, source)
		}
		if err != nil {
			return tui.CommandResult{
				Status: tui.StatusFailed,
				Error:  &tui.CommandError{Err: err, Message: err.Error(), Severity: tui.SeverityError},
			}
		}
		after := blockList.Count()
		added := after - before
		dnsData.RecordAdblockSource(source, added)
		msg := fmt.Sprintf("Added %d domain(s) from %s. Total in block list: %d", added, source, after)
		return tui.CommandResult{
			Status:   tui.StatusSuccess,
			Payload:  after,
			Messages: infoMessages(msg),
		}
	}
}

func runAdblockList() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: adblock list",
				"Description: List loaded adblock sources (files/URLs) with count per source and total domains.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("adblock list does not accept arguments."), infoMessages("Usage: adblock list")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}

		dnsData := data.GetInstance()
		sources := dnsData.GetAdblockSources()
		blockList := dnsData.GetBlockList()
		total := 0
		if blockList != nil {
			total = blockList.Count()
		}

		if len(sources) == 0 {
			return tui.CommandResult{
				Status:   tui.StatusSuccess,
				Messages: infoMessages("No adblock sources loaded.", fmt.Sprintf("Total domains in block list: %d", total)),
			}
		}

		rows := make([][]string, 0, len(sources))
		for _, s := range sources {
			rows = append(rows, []string{s.Source, fmt.Sprintf("%d", s.Count)})
		}
		rt.Output().WriteTable([]string{"Source", "Count"}, rows)
		tui.EnsureLineBreak(rt.Output())
		return tui.CommandResult{
			Status:   tui.StatusSuccess,
			Payload:  sources,
			Messages: infoMessages(fmt.Sprintf("Total domains in block list: %d", total)),
		}
	}
}

func runAdblockDomains() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: adblock domains",
				"Description: List all currently blocked domains.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("adblock domains does not accept arguments."), infoMessages("Usage: adblock domains")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}

		dnsData := data.GetInstance()
		blockList := dnsData.GetBlockList()
		if blockList == nil {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("No blocked domains.")}
		}

		domains := blockList.GetAll()
		if len(domains) == 0 {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("No blocked domains.")}
		}

		rows := make([][]string, 0, len(domains))
		for _, domain := range domains {
			rows = append(rows, []string{domain})
		}
		rt.Output().WriteTable([]string{"Domain"}, rows)
		tui.EnsureLineBreak(rt.Output())
		return tui.CommandResult{
			Status:   tui.StatusSuccess,
			Payload:  domains,
			Messages: infoMessages(fmt.Sprintf("Found %d blocked domain(s)", len(domains))),
		}
	}
}

func runAdblockAdd() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: adblock add <domain>",
				"Description: Add a domain to the block list.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) == 0 {
			msgs := append(warnMessages("adblock add requires a domain."), infoMessages("Usage: adblock add <domain>")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "missing domain", Severity: tui.SeverityWarning}}
		}
		if len(input.Raw) > 1 {
			msgs := append(warnMessages("adblock add accepts exactly one argument."), infoMessages("Usage: adblock add <domain>")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "too many arguments", Severity: tui.SeverityWarning}}
		}

		domain := input.Raw[0]
		dnsData := data.GetInstance()
		blockList := dnsData.GetBlockList()
		if blockList == nil {
			blockList = adblock.NewBlockList()
		}

		blockList.AddDomain(domain)
		return tui.CommandResult{
			Status:   tui.StatusSuccess,
			Messages: infoMessages(fmt.Sprintf("Added domain to block list: %s", domain)),
		}
	}
}

func runAdblockRemove() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: adblock remove <domain>",
				"Description: Remove a domain from the block list.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) == 0 {
			msgs := append(warnMessages("adblock remove requires a domain."), infoMessages("Usage: adblock remove <domain>")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "missing domain", Severity: tui.SeverityWarning}}
		}
		if len(input.Raw) > 1 {
			msgs := append(warnMessages("adblock remove accepts exactly one argument."), infoMessages("Usage: adblock remove <domain>")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "too many arguments", Severity: tui.SeverityWarning}}
		}

		domain := input.Raw[0]
		dnsData := data.GetInstance()
		blockList := dnsData.GetBlockList()
		if blockList == nil {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("Block list is empty.")}
		}

		blockList.RemoveDomain(domain)
		return tui.CommandResult{
			Status:   tui.StatusSuccess,
			Messages: infoMessages(fmt.Sprintf("Removed domain from block list: %s", domain)),
		}
	}
}

func runAdblockClear() func(tui.CommandRuntime, tui.CommandInput) tui.CommandResult {
	return func(rt tui.CommandRuntime, input tui.CommandInput) tui.CommandResult {
		if cliutil.IsHelpRequest(input.Raw) {
			msgs := infoMessages(
				"Usage: adblock clear",
				"Description: Remove all domains from the block list.",
				"Hint: append '?', 'help', or 'h' after the command to view this usage.",
			)
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: msgs}
		}
		if len(input.Raw) > 0 {
			msgs := append(warnMessages("adblock clear does not accept arguments."), infoMessages("Usage: adblock clear")...)
			return tui.CommandResult{Status: tui.StatusFailed, Messages: msgs, Error: &tui.CommandError{Message: "unexpected arguments", Severity: tui.SeverityWarning}}
		}

		dnsData := data.GetInstance()
		blockList := dnsData.GetBlockList()
		if blockList == nil {
			return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("Block list is already empty.")}
		}

		blockList.Clear()
		dnsData.ClearAdblockSources()
		return tui.CommandResult{Status: tui.StatusSuccess, Messages: infoMessages("Block list and loaded sources cleared.")}
	}
}
