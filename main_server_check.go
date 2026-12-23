// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"dnsplane/adblock"
	"dnsplane/cluster"
	"dnsplane/config"
	"dnsplane/daemon"
	"dnsplane/data"
	"dnsplane/dnsrecordcache"
	"dnsplane/dnssecsign"
	"dnsplane/dnsservers"
	"dnsplane/resolver"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/miekg/dns"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	checkOK   = "OK"
	checkWarn = "WARN"
	checkFail = "FAIL"

	checkNetTimeout    = 3 * time.Second
	certExpiryWarning  = 14 * 24 * time.Hour
	defaultHealthQuery = "google.com."
)

var serverCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Test the config and everything the server needs, without changing anything",
	Long: `Test the config and everything the server needs, without changing anything.

It takes the same flags as "dnsplane server" and tests what that command would use. Run it as the same user and in
the same folder as the server. Ports held by a dnsplane that is already running count as OK.

Exit status:
  0  no failures (there can be warnings)
  1  at least one FAIL`,
	Example: `  dnsplane server check
  dnsplane server check --config /etc/dnsplane/dnsplane.yaml
  dnsplane server check --offline --json`,
	Args: cobra.NoArgs,
	RunE: runServerCheck,
}

func initServerCheckCmd() {
	addServerFlags(serverCheckCmd)
	serverCheckCmd.Flags().Bool("offline", false, "Skip the tests that contact other machines")
	serverCheckCmd.Flags().Bool("json", false, "Print the result as JSON")
	serverCmd.AddCommand(serverCheckCmd)
}

type checkResult struct {
	Area    string `json:"area"`
	Status  string `json:"status"`
	Item    string `json:"item"`
	Message string `json:"message"`
}

type checker struct {
	cfg     *config.Config
	offline bool
	running *serverStatus // a dnsplane that is already running here, or nil
	results []checkResult
}

func (c *checker) add(area, status, item, format string, args ...any) {
	c.results = append(c.results, checkResult{Area: area, Status: status, Item: item, Message: fmt.Sprintf(format, args...)})
}

func (c *checker) count(status string) int {
	n := 0
	for _, r := range c.results {
		if r.Status == status {
			n++
		}
	}
	return n
}

func runServerCheck(cmd *cobra.Command, _ []string) error {
	offline, _ := cmd.Flags().GetBool("offline")
	asJSON, _ := cmd.Flags().GetBool("json")
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	c := &checker{offline: offline}
	if c.checkConfig(cmd, cwd) {
		c.checkRunning()
		c.checkPorts()
		c.checkSocket()
		c.checkFiles()
		c.checkFolders()
		c.checkCertificates()
		c.checkUpstreams()
		c.checkCluster()
		c.checkSecurity()
	}

	out := cmd.OutOrStdout()
	fails, warns := c.count(checkFail), c.count(checkWarn)
	if asJSON {
		if err := printJSON(out, map[string]any{"passed": fails == 0, "failures": fails, "warnings": warns, "checks": c.results}); err != nil {
			return err
		}
	} else {
		c.print(out, useColour(out))
	}
	if fails > 0 {
		return exitCode(exitProblems)
	}
	return nil
}

// All codes have the same length, so coloured columns stay aligned.
var statusColours = map[string]string{checkOK: "\x1b[32m", checkWarn: "\x1b[33m", checkFail: "\x1b[31m"}

func colourStatus(status, text string, colour bool) string {
	if !colour {
		return text
	}
	return statusColours[status] + text + "\x1b[0m"
}

// useColour reports whether out is a terminal that shows colours. Setting NO_COLOR turns them off.
func useColour(out io.Writer) bool {
	f, ok := out.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	if runtime.GOOS == "windows" && os.Getenv("WT_SESSION") == "" && os.Getenv("TERM") == "" {
		return false // the old Windows console prints the codes as text
	}
	return term.IsTerminal(int(f.Fd())) // #nosec G115 -- file descriptors are small
}

func (c *checker) print(out io.Writer, colour bool) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	area := ""
	for _, r := range c.results {
		if r.Area != area {
			if area != "" {
				_, _ = fmt.Fprintln(w)
			}
			area = r.Area
			_, _ = fmt.Fprintln(w, strings.ToUpper(area))
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", colourStatus(r.Status, r.Status, colour), r.Item, r.Message)
	}
	_ = w.Flush()

	_, _ = fmt.Fprintln(out)
	for i, status := range []string{checkOK, checkWarn, checkFail} {
		if i > 0 {
			_, _ = fmt.Fprint(out, ", ")
		}
		n := c.count(status)
		_, _ = fmt.Fprint(out, colourStatus(status, fmt.Sprintf("%d %s", n, status), colour && n > 0))
	}
	_, _ = fmt.Fprintln(out)
}

// checkConfig loads the config the way the server would. It returns false when the server could not start with it.
func (c *checker) checkConfig(cmd *cobra.Command, cwd string) bool {
	const area = "Config"
	path, _ := cmd.Flags().GetString("config")
	loaded, err := config.LoadReadOnly(path)
	if err != nil {
		c.add(area, checkFail, "File", "%v", err)
		return false
	}
	applyFlags(cmd, &loaded.Config, cwd)
	loaded.Config.ClientTCPAddress = normalizeTCPAddress(loaded.Config.ClientTCPAddress)
	loaded.Config.ClientSocketPath = strings.TrimSpace(loaded.Config.ClientSocketPath)
	c.cfg = &loaded.Config
	data.SetConfig(loaded)

	if loaded.Created {
		c.add(area, checkOK, "File", "%s does not exist, the server will create it with default settings", loaded.Path)
	} else {
		c.add(area, checkOK, "File", "%s", loaded.Path)
	}
	if err := writableFile(loaded.WritePath); err != nil {
		if loaded.Created {
			c.add(area, checkFail, "Writable", "cannot create %s: %v", loaded.WritePath, err)
		} else if loaded.Path != loaded.WritePath && filepath.Ext(loaded.Path) == ".json" {
			c.add(area, checkFail, "Writable", "cannot convert the config to %s: %v", loaded.WritePath, err)
		} else {
			c.add(area, checkWarn, "Writable", "settings cannot be saved to %s: %v", loaded.WritePath, err)
		}
	}

	if !loaded.Created {
		if filepath.Ext(loaded.Path) != ".json" {
			old := filepath.Join(filepath.Dir(loaded.Path), config.FileNameJSON)
			if _, err := os.Stat(old); err == nil {
				c.add(area, checkWarn, "Leftover", "%s is ignored, %s is used", old, loaded.Path)
			}
		} else if loaded.Path != loaded.WritePath {
			c.add(area, checkOK, "Format", "the server will copy this file to %s and use that from then on", loaded.WritePath)
		}
		problems, err := config.InspectFile(loaded.Path)
		if err != nil {
			c.add(area, checkFail, "Settings", "%v", err)
			return false
		}
		for _, p := range problems {
			switch p.Kind {
			case config.SettingUnknown:
				hint := ""
				if p.Suggestion != "" {
					hint = fmt.Sprintf(", did you mean %s?", p.Suggestion)
				}
				c.add(area, checkWarn, p.Key, "unknown setting, it is ignored%s", hint)
			case config.SettingWrongType:
				c.add(area, checkFail, p.Key, "must be %s, the value in the file is ignored", p.WantType)
			case config.SettingIgnored:
				c.add(area, checkWarn, p.Key, "is set, but this version of dnsplane does not read it from the config file")
			}
		}
		if len(problems) == 0 {
			c.add(area, checkOK, "Settings", "all settings are known and valid")
		}
	}
	c.checkValues()
	return true
}

func (c *checker) checkValues() {
	const area = "Config"
	oneOf := func(key, value string, allowed ...string) {
		v := strings.ToLower(strings.TrimSpace(value))
		if v == "" {
			return
		}
		for _, a := range allowed {
			if v == a {
				return
			}
		}
		c.add(area, checkFail, key, "%q is not valid, use one of: %s", value, strings.Join(allowed, ", "))
	}
	cfg := c.cfg
	oneOf("log.log_severity", cfg.Log.Severity, "none", "debug", "info", "warn", "warning", "error")
	oneOf("log.log_rotation", string(cfg.Log.Rotation), "none", "size", "time")
	oneOf("fallback_server_transport", cfg.FallbackServerTransport, "udp", "tcp", "dot")
	oneOf("dns_response_limit_mode", cfg.DNSResponseLimitMode, "sliding_window", "rrl")
	oneOf("cluster_sync_policy", cfg.ClusterSyncPolicy, cluster.SyncPolicyLWWPerNode, cluster.SyncPolicyPrimaryWriter, cluster.SyncPolicyGlobalLWW)
	if rs := cfg.FileLocations.RecordsSource; rs != nil {
		oneOf("file_locations.records_source.type", rs.Type, config.RecordsSourceFile, config.RecordsSourceURL, config.RecordsSourceGit, config.RecordsSourceBindDir)
	}
	if net.ParseIP(strings.TrimSpace(cfg.FallbackServerIP)) == nil {
		c.add(area, checkFail, "fallback_server_ip", "%q is not an IP address", cfg.FallbackServerIP)
	}
	if cfg.Timeout < 0 {
		c.add(area, checkFail, "timeout", "cannot be negative")
	}
	if cfg.AXFREnabled && len(cfg.AXFRAllowedNetworks) == 0 {
		c.add(area, checkWarn, "axfr_allowed_networks", "zone transfers are enabled, but every request is refused until a network is listed")
	}
	for _, n := range cfg.AXFRAllowedNetworks {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(n)); err != nil {
			c.add(area, checkFail, "axfr_allowed_networks", "%q is not a network such as 192.168.1.0/24", n)
		}
	}
}

func (c *checker) checkRunning() {
	const area = "Already running"
	st, err := findServer(localTargets(c.cfg, ""))
	switch {
	case err == nil:
		c.running = st
		version := st.Version
		if version == "" {
			version = "unknown version"
		}
		c.add(area, checkOK, "dnsplane", "yes, %s at %s. A second server cannot use the same ports", version, st.Target)
	case errors.Is(err, errServerNotRunning):
		c.add(area, checkOK, "dnsplane", "no")
	case errors.Is(err, fs.ErrPermission):
		c.add(area, checkWarn, "dnsplane", "cannot tell, no access to %v", err)
	default:
		c.add(area, checkWarn, "dnsplane", "cannot tell, %v", err)
	}
}

type portUse struct {
	name, setting, network, addr string
}

// portUses lists every port the server would open.
func portUses(cfg *config.Config) []portUse {
	dnsAddr := listenAddrOrDefault(cfg.DNSBind, cfg.DNSPort, "53")
	uses := []portUse{
		{daemon.ListenerDNSUDP, "port", "udp", dnsAddr},
		{daemon.ListenerDNSTCP, "port", "tcp", dnsAddr},
	}
	if cfg.ClientTCPAddress != "" {
		uses = append(uses, portUse{daemon.ListenerClientTCP, "server_tcp", "tcp", cfg.ClientTCPAddress})
	}
	if cfg.APIEnabled {
		uses = append(uses, portUse{daemon.ListenerAPI, "apiport", "tcp", listenAddrOrDefault(cfg.APIBind, cfg.RESTPort, "8080")})
	}
	if cfg.DOTEnabled {
		uses = append(uses, portUse{daemon.ListenerDoT, "dot_port", "tcp", dotListenAddr(*cfg)})
	}
	if cfg.DOHEnabled {
		uses = append(uses, portUse{daemon.ListenerDoH, "doh_port", "tcp", dohListenAddr(*cfg)})
	}
	if cfg.PprofEnabled && strings.TrimSpace(cfg.PprofListen) != "" {
		uses = append(uses, portUse{daemon.ListenerPprof, "pprof_listen", "tcp", strings.TrimSpace(cfg.PprofListen)})
	}
	if cfg.ClusterEnabled {
		uses = append(uses, portUse{daemon.ListenerCluster, "cluster_listen_addr", "tcp", clusterListenAddr(*cfg)})
	}
	return uses
}

func (c *checker) checkPorts() {
	const area = "Ports"
	uses := portUses(c.cfg)
	for i, u := range uses {
		label := normalizeTCPAddress(u.addr)
		host, port, err := splitListenAddr(u.network, u.addr)
		if err != nil {
			c.add(area, checkFail, u.name, "%s (%s): %v", label, u.setting, err)
			continue
		}
		clash := ""
		for _, other := range uses[:i] {
			oHost, oPort, oErr := splitListenAddr(other.network, other.addr)
			if oErr == nil && other.network == u.network && oPort == port && hostsOverlap(host, oHost) {
				clash = other.name
				break
			}
		}
		if clash != "" {
			c.add(area, checkFail, u.name, "%s is also used by %s, change %s", label, clash, u.setting)
			continue
		}
		err = tryListen(u.network, u.addr)
		switch {
		case err == nil:
			c.add(area, checkOK, u.name, "%s is free", label)
		case isAddrInUse(err) && c.heldByRunning(u, port):
			c.add(area, checkOK, u.name, "%s is used by the running dnsplane", label)
		case isAddrInUse(err) && c.running != nil && c.running.Limited:
			c.add(area, checkWarn, u.name, "%s is in use, probably by the running dnsplane, which is too old to confirm it", label)
		case isAddrInUse(err):
			hint := ""
			if runtime.GOOS == "linux" {
				hint = fmt.Sprintf(". To see what uses it: sudo ss -lnp 'sport = :%d'", port)
			}
			c.add(area, checkFail, u.name, "%s is used by another program%s", label, hint)
		case errors.Is(err, fs.ErrPermission):
			c.add(area, checkFail, u.name, "%s: no permission, ports below 1024 usually need root", label)
		default:
			c.add(area, checkFail, u.name, "%s: %v", label, err)
		}
	}
}

func splitListenAddr(network, addr string) (host string, port int, err error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err = net.LookupPort(network, portText)
	if err != nil {
		return "", 0, err
	}
	if port == 0 {
		return "", 0, errors.New("port 0 is not valid")
	}
	return host, port, nil
}

func hostsOverlap(a, b string) bool {
	wildcard := func(h string) bool {
		ip := net.ParseIP(h)
		return h == "" || (ip != nil && ip.IsUnspecified())
	}
	return wildcard(a) || wildcard(b) || a == b
}

// tryListen opens the port the way the server would and closes it again.
func tryListen(network, addr string) error {
	if network == "udp" {
		pc, err := net.ListenPacket(network, addr)
		if err != nil {
			return err
		}
		return pc.Close()
	}
	ln, err := net.Listen(network, addr)
	if err != nil {
		return err
	}
	return ln.Close()
}

func isAddrInUse(err error) bool {
	const wsaAddrInUse = syscall.Errno(10048) // Windows
	return errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, wsaAddrInUse)
}

// heldByRunning reports whether the running dnsplane says it has this port open.
func (c *checker) heldByRunning(u portUse, port int) bool {
	if c.running == nil {
		return false
	}
	for _, l := range c.running.Listeners {
		if l.State != daemon.ListenerUp || l.Name == daemon.ListenerClientSocket {
			continue
		}
		network := "tcp"
		if l.Name == daemon.ListenerDNSUDP {
			network = "udp"
		}
		if _, p, err := splitListenAddr(network, l.Address); err == nil && network == u.network && p == port {
			return true
		}
	}
	return false
}

func (c *checker) checkSocket() {
	const area, item = "Ports", "Client socket"
	path := c.cfg.ClientSocketPath
	if path == "" {
		return
	}
	maxUnixSocketPath := 103 // macOS and BSD
	if runtime.GOOS == "linux" {
		maxUnixSocketPath = 107
	}
	if len(path) > maxUnixSocketPath {
		c.add(area, checkFail, item, "%s is %d characters long, the limit is %d", path, len(path), maxUnixSocketPath)
		return
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&fs.ModeSocket == 0 && runtime.GOOS != "windows":
		c.add(area, checkFail, item, "%s exists and is not a socket, the server would delete it", path)
		return
	case err == nil && c.running != nil && c.running.Target == path:
		c.add(area, checkOK, item, "%s is used by the running dnsplane", path)
		return
	}
	if err := writableDir(filepath.Dir(path)); err != nil {
		c.add(area, checkFail, item, "cannot create %s: %v", path, err)
		return
	}
	c.add(area, checkOK, item, "%s can be created", path)
}

// writableDir reports whether files can be created in dir, or dir itself can be created, without changing anything.
func writableDir(dir string) error {
	for {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s is not a folder", dir)
			}
			if err := canWrite(dir); err != nil {
				return fmt.Errorf("folder %s: %w", dir, err)
			}
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return err
		}
		dir = parent
	}
}

// writableFile reports whether the server can save path. It saves by replacing the file, so the folder decides.
func writableFile(path string) error {
	return writableDir(filepath.Dir(path))
}

func (c *checker) checkFiles() {
	const area = "Files"
	loc := c.cfg.FileLocations

	servers, err := data.LoadDNSServers()
	if c.dataFile("DNS servers", loc.DNSServerFile, err, checkFail) {
		active := 0
		for _, s := range servers {
			if s.Active {
				active++
			}
		}
		c.add(area, checkOK, "DNS servers", "%s, %d servers, %d active", loc.DNSServerFile, len(servers), active)
		for _, s := range servers {
			c.checkServerRow(s)
		}
	}

	c.checkRecords()

	type cacheFile struct {
		Cache []dnsrecordcache.CacheRecord `json:"cache"`
	}
	cache, err := data.LoadFromJSON[cacheFile](loc.CacheFile)
	if c.dataFile("Cache", loc.CacheFile, err, checkWarn) {
		c.add(area, checkOK, "Cache", "%s, %d entries", loc.CacheFile, len(cache.Cache))
	}

	for _, p := range c.cfg.AdblockListFiles {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		list := adblock.NewBlockList()
		if err := adblock.LoadFromFile(list, p); err != nil {
			c.add(area, checkWarn, "Adblock list", "%s: %v, the server would skip it", p, err)
		} else if list.Count() == 0 {
			c.add(area, checkWarn, "Adblock list", "%s has no domains", p)
		} else {
			c.add(area, checkOK, "Adblock list", "%s, %d domains", p, list.Count())
		}
	}
}

// dataFile reports problems with one of the server's own data files, and returns true when it was loaded.
func (c *checker) dataFile(item, path string, loadErr error, corrupt string) bool {
	const area = "Files"
	writeErr := writableFile(path)
	switch {
	case errors.Is(loadErr, fs.ErrNotExist) && writeErr != nil:
		c.add(area, checkFail, item, "%s does not exist and cannot be created: %v", path, writeErr)
		return false
	case errors.Is(loadErr, fs.ErrNotExist):
		c.add(area, checkOK, item, "%s does not exist, the server will create it", path)
		return false
	case loadErr != nil:
		c.add(area, corrupt, item, "%s cannot be read: %v", path, loadErr)
		return false
	case writeErr != nil:
		c.add(area, checkWarn, item, "changes cannot be saved to %s: %v", path, writeErr)
	}
	return true
}

func (c *checker) checkServerRow(s dnsservers.DNSServer) {
	const area = "Files"
	name := strings.TrimSpace(s.Address)
	switch strings.ToLower(strings.TrimSpace(s.Transport)) {
	case "", "udp", "tcp", "dot":
		if name == "" || strings.ContainsAny(name, "/ ") {
			c.add(area, checkFail, "DNS servers", "%q is not a valid address", s.Address)
		}
	case "doh":
		u, err := url.Parse(dnsservers.ServerToEndpoint(s).Addr)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			c.add(area, checkFail, "DNS servers", "%q needs a doh_url that starts with https://", name)
		}
	default:
		c.add(area, checkFail, "DNS servers", "%s has an unknown transport %q, use udp, tcp, dot or doh", name, s.Transport)
	}
	if p := strings.TrimSpace(s.Port); p != "" {
		if _, err := net.LookupPort("udp", p); err != nil {
			c.add(area, checkFail, "DNS servers", "%s has an invalid port %q", name, s.Port)
		}
	}
}

func (c *checker) checkRecords() {
	const area, item = "Files", "Records"
	rs := c.cfg.FileLocations.RecordsSource
	if rs == nil {
		c.add(area, checkFail, item, "records_source is not set")
		return
	}
	switch strings.ToLower(strings.TrimSpace(rs.Type)) {
	case config.RecordsSourceURL, config.RecordsSourceGit:
		if c.offline {
			return
		}
		if strings.EqualFold(strings.TrimSpace(rs.Type), config.RecordsSourceGit) {
			// The server clones the repository. Listing its branches proves access without writing a copy.
			remote := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{Name: "origin", URLs: []string{rs.Location}})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := remote.ListContext(ctx, &git.ListOptions{}); err != nil {
				c.add(area, checkFail, item, "git repository %s: %v", redactURL(rs.Location), err)
				return
			}
			c.add(area, checkOK, item, "git repository %s can be reached, its dnsrecords.json was not tested", redactURL(rs.Location))
			return
		}
		recs, err := data.LoadDNSRecords()
		if err != nil {
			c.add(area, checkFail, item, "%s: %s", redactURL(rs.Location), strings.ReplaceAll(err.Error(), rs.Location, redactURL(rs.Location)))
			return
		}
		c.add(area, checkOK, item, "%s, %d records", redactURL(rs.Location), len(recs))
	case config.RecordsSourceBindDir:
		recs, err := data.LoadDNSRecords()
		if err != nil {
			c.add(area, checkFail, item, "%v", err)
			return
		}
		c.add(area, checkOK, item, "zone files in %s, %d records", rs.Location, len(recs))
	default:
		recs, err := data.LoadDNSRecords()
		if c.dataFile(item, rs.Location, err, checkFail) {
			c.add(area, checkOK, item, "%s, %d records", rs.Location, len(recs))
		}
	}
}

// redactURL hides a password or query (which can hold a token) in a URL.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return s
	}
	if u.RawQuery != "" {
		u.RawQuery = "..."
	}
	return u.Redacted()
}

func (c *checker) checkFolders() {
	const area = "Folders"
	folder := func(item, dir string) {
		if err := writableDir(dir); err != nil {
			c.add(area, checkWarn, item, "cannot write to %s: %v", dir, err)
			return
		}
		c.add(area, checkOK, item, "%s", dir)
	}
	if strings.EqualFold(strings.TrimSpace(c.cfg.Log.Severity), "none") {
		c.add(area, checkOK, "Logs", "logging is off")
	} else {
		folder("Logs", c.cfg.Log.Dir)
	}
	if c.cfg.FullStats {
		folder("Statistics", c.cfg.FullStatsDir)
	}
}

func (c *checker) checkCertificates() {
	const area = "Certificates"
	pair := func(item, cert, key string, required bool) {
		cert, key = strings.TrimSpace(cert), strings.TrimSpace(key)
		switch {
		case cert == "" && key == "" && !required:
			return
		case cert == "" || key == "":
			if required {
				c.add(area, checkFail, item, "needs both a certificate and a key file, it will not start")
			} else {
				c.add(area, checkFail, item, "only one of certificate and key is set, it would run without encryption")
			}
			return
		}
		status, msg := checkCertPair(cert, key, time.Now())
		c.add(area, status, item, "%s", msg)
	}
	if c.cfg.APIEnabled {
		pair("API", c.cfg.APITLSCertFile, c.cfg.APITLSKeyFile, false)
	}
	if c.cfg.DOTEnabled {
		pair("DoT", c.cfg.DOTCertFile, c.cfg.DOTKeyFile, true)
	}
	if c.cfg.DOHEnabled {
		pair("DoH", c.cfg.DOHCertFile, c.cfg.DOHKeyFile, true)
	}
	if c.cfg.DNSSECSignEnabled {
		zone, key, priv := strings.TrimSpace(c.cfg.DNSSECSignZone), strings.TrimSpace(c.cfg.DNSSECSignKeyFile), strings.TrimSpace(c.cfg.DNSSECSignPrivateKeyFile)
		if zone == "" || key == "" || priv == "" {
			c.add(area, checkFail, "DNSSEC", "signing needs a zone, a key file and a private key file, answers will not be signed")
		} else if _, err := dnssecsign.LoadSigner(zone, key, priv); err != nil {
			c.add(area, checkFail, "DNSSEC", "%v, answers will not be signed", err)
		} else {
			c.add(area, checkOK, "DNSSEC", "signing keys for %s", zone)
		}
	}
}

func checkCertPair(certFile, keyFile string, now time.Time) (status, message string) {
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return checkFail, err.Error()
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return checkFail, err.Error()
	}
	expiry := leaf.NotAfter.Local().Format(displayTime)
	switch {
	case now.After(leaf.NotAfter):
		return checkFail, fmt.Sprintf("%s expired on %s", certFile, expiry)
	case now.Before(leaf.NotBefore):
		return checkFail, fmt.Sprintf("%s is not valid until %s", certFile, leaf.NotBefore.Local().Format(displayTime))
	case leaf.NotAfter.Sub(now) < certExpiryWarning:
		return checkWarn, fmt.Sprintf("%s expires soon, on %s", certFile, expiry)
	}
	return checkOK, fmt.Sprintf("%s is valid until %s", certFile, expiry)
}

func (c *checker) checkUpstreams() {
	const area = "Upstreams"
	servers, err := data.LoadDNSServers()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return // already reported under Files
	}
	type probe struct {
		label, query string
		ep           dnsservers.UpstreamEndpoint
		took         time.Duration
		err          error
	}
	qname := strings.TrimSpace(c.cfg.UpstreamHealthCheckQueryName)
	if qname == "" {
		qname = defaultHealthQuery
	}
	var probes []*probe
	for _, s := range servers {
		if !s.Active {
			continue
		}
		q := qname
		if len(s.DomainWhitelist) > 0 {
			q = s.DomainWhitelist[0]
		}
		ep := dnsservers.ServerToEndpoint(s)
		probes = append(probes, &probe{label: ep.String(), query: q, ep: ep})
		if fb, ok := dnsservers.ServerFallbackEndpoint(s); ok {
			probes = append(probes, &probe{label: fb.String() + " (fallback of " + s.Address + ")", query: q, ep: fb})
		}
	}
	if len(probes) == 0 {
		c.add(area, checkWarn, "Active servers", "none, every query goes to the fallback server")
	}
	fb := dnsservers.FallbackEndpoint(c.cfg.FallbackServerIP, c.cfg.FallbackServerPort, c.cfg.FallbackServerTransport)
	probes = append(probes, &probe{label: fb.String() + " (fallback)", query: qname, ep: fb})
	if c.offline {
		return
	}

	client := resolver.NewDNSClient(checkNetTimeout)
	var wg sync.WaitGroup
	for _, p := range probes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), checkNetTimeout)
			defer cancel()
			start := time.Now()
			msg, err := client.Query(ctx, dns.Question{Name: dns.Fqdn(p.query), Qtype: dns.TypeA, Qclass: dns.ClassINET}, p.ep)
			p.took = time.Since(start)
			switch {
			case err != nil:
				p.err = err
			case msg == nil:
				p.err = errors.New("no answer")
			case msg.Rcode != dns.RcodeSuccess && msg.Rcode != dns.RcodeNameError:
				p.err = fmt.Errorf("answered %s", dns.RcodeToString[msg.Rcode])
			}
		}()
	}
	wg.Wait()
	failed := 0
	for _, p := range probes {
		if p.err != nil {
			failed++
			c.add(area, checkWarn, p.label, "%v", p.err)
			continue
		}
		c.add(area, checkOK, p.label, "answered in %d ms", p.took.Milliseconds())
	}
	if failed == len(probes) {
		c.add(area, checkFail, "All servers", "none of them answered, names outside the local records cannot be resolved")
	}
}

func (c *checker) checkCluster() {
	const area = "Cluster"
	if !c.cfg.ClusterEnabled {
		return
	}
	if strings.TrimSpace(c.cfg.ClusterAuthToken) == "" {
		c.add(area, checkFail, "cluster_auth_token", "is not set, so every connection between peers is refused")
	}
	if cluster.NormalizeSyncPolicy(c.cfg.ClusterSyncPolicy) == cluster.SyncPolicyPrimaryWriter && len(c.cfg.ClusterAllowedWriterNodeIDs) == 0 {
		c.add(area, checkWarn, "cluster_allowed_writer_node_ids", "is empty, so records from every peer are rejected")
	}
	peers := c.cfg.ClusterPeers
	if srv := strings.TrimSpace(c.cfg.ClusterDiscoverySRV); srv != "" {
		if _, _, _, ok := cluster.ParseSRVQuery(srv); !ok {
			c.add(area, checkFail, "cluster_discovery_srv", "%q is not an SRV name such as _dnsplane._tcp.example.com", srv)
		} else if !c.offline {
			found, err := cluster.LookupSRVTargets(nil, srv)
			if err != nil {
				c.add(area, checkWarn, "cluster_discovery_srv", "%v", err)
			}
			peers = cluster.MergePeerAddrs(peers, found)
		}
	}
	if len(peers) == 0 {
		c.add(area, checkWarn, "Peers", "none are configured or were found")
	}
	if c.offline {
		return
	}
	errs := make([]error, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", strings.TrimSpace(p), checkNetTimeout)
			if err != nil {
				errs[i] = err
				return
			}
			_ = conn.Close()
		}()
	}
	wg.Wait()
	for i, p := range peers {
		if errs[i] != nil {
			c.add(area, checkWarn, p, "cannot be reached: %v", errs[i])
		} else {
			c.add(area, checkOK, p, "can be reached")
		}
	}
}

func (c *checker) checkSecurity() {
	const area = "Security"
	before := len(c.results)
	if c.cfg.APIEnabled && strings.TrimSpace(c.cfg.APIAuthToken) == "" && !loopbackOnly(listenAddrOrDefault(c.cfg.APIBind, c.cfg.RESTPort, "8080")) {
		c.add(area, checkWarn, "API", "is open to the network without a token, set api_auth_token")
	}
	if a := c.cfg.ClientTCPAddress; a != "" && !loopbackOnly(a) {
		c.add(area, checkWarn, "Client TCP", "%s is open to the network and has no password, use 127.0.0.1 if remote clients are not needed", a)
	}
	if c.cfg.PprofEnabled && !loopbackOnly(strings.TrimSpace(c.cfg.PprofListen)) {
		c.add(area, checkWarn, "Pprof", "%s is open to the network", c.cfg.PprofListen)
	}
	hasSecret := c.cfg.APIAuthToken != "" || c.cfg.ClusterAuthToken != "" || c.cfg.ClusterAdminToken != ""
	if path := data.ConfigPath(); hasSecret && runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o004 != 0 {
			c.add(area, checkWarn, "Config file", "%s holds tokens and every user can read it, run: chmod 600 %s", path, path)
		}
	}
	if len(c.results) == before {
		c.add(area, checkOK, "Exposure", "nothing is open to the network without protection")
	}
}

func loopbackOnly(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}
