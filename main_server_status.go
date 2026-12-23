// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"dnsplane/config"
	"dnsplane/daemon"
	"dnsplane/data"
	"dnsplane/dnsrecordcache"
	"dnsplane/dnsservers"

	"github.com/spf13/cobra"
)

const (
	// statusRequestCmd is sent by a client as its first line; the reply is one line: the same word, then JSON.
	statusRequestCmd = "dnsplane-status"
	displayTime      = "2006-01-02 15:04"
	statusTimeout    = 5 * time.Second

	exitProblems   = 1
	exitNotRunning = 3
	exitUnknown    = 4
)

var processStart = time.Now()

var serverStatusCmd = &cobra.Command{
	Use:   "status [socket-or-address]",
	Short: "Show the state of a running dnsplane server",
	Long: `Show the state of a running dnsplane server.

Without an address it looks for a server on this machine: the socket and TCP address from the config, then the
default sockets. It does not take the client session, so it works while a client is connected.

Exit status:
  0  running
  1  running, with problems
  3  not running
  4  something is there, but its state could not be read`,
	Example: `  dnsplane server status
  dnsplane server status 192.168.178.22
  dnsplane server status 192.168.178.22:8053 --json`,
	Args: cobra.MaximumNArgs(1),
	RunE: runServerStatus,
}

func initServerStatusCmd() {
	serverStatusCmd.Flags().String("config", "", "Path to config file (default: standard search order)")
	serverStatusCmd.Flags().String("server-socket", "", "Path to the server's UNIX socket")
	serverStatusCmd.Flags().Bool("json", false, "Print the result as JSON")
	serverCmd.AddCommand(serverStatusCmd)
}

type statusUpstream struct {
	Address    string `json:"address"`
	Health     string `json:"health"` // up, down, unknown, or not checked
	LastAnswer string `json:"last_answer,omitempty"`
	Error      string `json:"error,omitempty"`
}

type statusClient struct {
	Address string `json:"address"`
	Since   string `json:"since,omitempty"`
}

type serverStatus struct {
	Running       bool                   `json:"running"`
	Target        string                 `json:"target,omitempty"`
	Version       string                 `json:"version,omitempty"`
	Limited       bool                   `json:"limited,omitempty"` // server too old to report more than its version
	PID           int                    `json:"pid,omitempty"`
	StartedAt     string                 `json:"started_at,omitempty"`
	UptimeSeconds int64                  `json:"uptime_seconds,omitempty"`
	ConfigPath    string                 `json:"config_path,omitempty"`
	Listeners     []daemon.ListenerState `json:"listeners,omitempty"`
	Upstreams     []statusUpstream       `json:"upstreams,omitempty"`
	Queries       int                    `json:"queries"`
	CacheHits     int                    `json:"cache_hits"`
	Blocked       int                    `json:"blocked"`
	CacheEntries  int                    `json:"cache_entries"`
	Records       int                    `json:"records"`
	Client        *statusClient          `json:"client,omitempty"`
	Problems      []string               `json:"problems,omitempty"`
}

// writeStatusReply answers a status request on conn.
func writeStatusReply(conn net.Conn, log *slog.Logger) {
	payload, err := json.Marshal(buildServerStatus(appState, data.GetInstance()))
	if err != nil {
		if log != nil {
			log.Error("status reply failed", "error", err)
		}
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(statusTimeout))
	_, _ = fmt.Fprintf(conn, "%s %s\n", statusRequestCmd, payload)
}

func buildServerStatus(state *daemon.State, d *data.DNSResolverData) serverStatus {
	cfg := d.GetResolverSettings()
	stats := d.GetStats()
	st := serverStatus{
		Running:       true,
		Version:       appVersion,
		PID:           os.Getpid(),
		StartedAt:     processStart.Format(displayTime),
		UptimeSeconds: int64(time.Since(processStart).Seconds()),
		ConfigPath:    data.ConfigPath(),
		Listeners:     listenerRows(state.ListenerStates()),
		Queries:       stats.TotalQueries,
		CacheHits:     stats.TotalCacheHits,
		Blocked:       stats.TotalBlocks,
		Records:       len(d.GetRecords()),
	}
	d.ReadCacheRecords(func(recs []dnsrecordcache.CacheRecord) { st.CacheEntries = len(recs) })
	if addr, since := state.GetTUIClientInfo(); addr != "" {
		st.Client = &statusClient{Address: addr, Since: since.Format(displayTime)}
	}

	for _, l := range st.Listeners {
		switch {
		case l.State == daemon.ListenerFailed:
			st.Problems = append(st.Problems, fmt.Sprintf("%s failed: %s", l.Name, l.Error))
		case l.State == daemon.ListenerStopped && (l.Name == daemon.ListenerDNSUDP || l.Name == daemon.ListenerDNSTCP):
			st.Problems = append(st.Problems, l.Name+" is stopped")
		}
	}

	health, checked := d.UpstreamHealthStatuses()
	down := 0
	for _, h := range health {
		u := statusUpstream{Address: h.AddressPort, Error: h.LastProbeError}
		if t, err := time.Parse(time.RFC3339Nano, h.LastSuccessAt); err == nil {
			u.LastAnswer = t.Local().Format(displayTime)
		}
		switch {
		case !checked:
			u.Health = "not checked"
		case h.Unhealthy:
			u.Health = "down"
			down++
		case h.LastSuccessAt != "":
			u.Health = "up"
		default:
			u.Health = "unknown"
		}
		st.Upstreams = append(st.Upstreams, u)
	}
	if len(health) > 0 && down == len(health) {
		st.Problems = append(st.Problems, "all upstreams are down")
	}
	if len(health) == 0 {
		fb := dnsservers.FallbackEndpoint(cfg.FallbackServerIP, cfg.FallbackServerPort, cfg.FallbackServerTransport)
		st.Upstreams = append(st.Upstreams, statusUpstream{Address: fb.Addr + " (fallback)", Health: "not checked"})
	}
	return st
}

// listenerRows lists every listener in a fixed order, with "off" for those that were never started.
func listenerRows(tracked []daemon.ListenerState) []daemon.ListenerState {
	names := []string{
		daemon.ListenerDNSUDP, daemon.ListenerDNSTCP, daemon.ListenerDoT, daemon.ListenerDoH, daemon.ListenerAPI,
		daemon.ListenerClientSocket, daemon.ListenerClientTCP, daemon.ListenerCluster, daemon.ListenerPprof,
	}
	byName := make(map[string]daemon.ListenerState, len(tracked))
	for _, l := range tracked {
		byName[l.Name] = l
	}
	rows := make([]daemon.ListenerState, 0, len(names))
	for _, n := range names {
		l, ok := byName[n]
		if !ok {
			l = daemon.ListenerState{Name: n, State: "off"}
		} else if n != daemon.ListenerClientSocket {
			l.Address = normalizeTCPAddress(l.Address)
		}
		rows = append(rows, l)
	}
	return rows
}

var errNotDnsplane = errors.New("something is listening, but it is not a dnsplane server")

// fetchServerStatus asks the server at target (see resolveInteractiveTarget) for its status.
func fetchServerStatus(target string) (*serverStatus, error) {
	network, address := resolveInteractiveTarget(target)
	conn, err := net.DialTimeout(network, address, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(statusTimeout))
	if _, err := fmt.Fprintf(conn, "%s\n", statusRequestCmd); err != nil {
		return nil, fmt.Errorf("%w (%v)", errNotDnsplane, err)
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 1<<20)).ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("%w (%v)", errNotDnsplane, err)
	}
	line = strings.TrimSpace(line)
	word, rest, _ := strings.Cut(line, " ")
	switch word {
	case statusRequestCmd:
		var st serverStatus
		if err := json.Unmarshal([]byte(rest), &st); err != nil {
			return nil, fmt.Errorf("read status reply: %w", err)
		}
		st.Target = address
		return &st, nil
	case tuiBannerPrefix: // server from before the status request
		return &serverStatus{Running: true, Limited: true, Target: address, Version: rest}, nil
	case tuiBannerBusy:
		addr, _, _ := strings.Cut(rest, " ")
		return &serverStatus{Running: true, Limited: true, Target: address, Client: &statusClient{Address: addr}}, nil
	}
	return nil, errNotDnsplane
}

// localTargets lists where a server on this machine could be listening, most likely first.
func localTargets(cfg *config.Config, socketFlag string) []string {
	if socketFlag = strings.TrimSpace(socketFlag); socketFlag != "" {
		return []string{socketFlag}
	}
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		if t = strings.TrimSpace(t); t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if cfg != nil {
		add(cfg.ClientSocketPath)
	}
	add("/run/dnsplane/dnsplane.socket") // systemd units
	add(defaultSocketPath)
	if cfg != nil {
		add(localDialAddress(cfg.ClientTCPAddress))
	}
	return out
}

// localDialAddress turns a listen address into one that can be dialled from this machine.
func localDialAddress(listen string) string {
	host, port, err := net.SplitHostPort(normalizeTCPAddress(listen))
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// findServer returns the status of the first target that answers. When none does, the error is errServerNotRunning,
// or the reason a target that exists could not be read.
func findServer(targets []string) (*serverStatus, error) {
	var unclear error
	for _, t := range targets {
		st, err := fetchServerStatus(t)
		if err == nil {
			return st, nil
		}
		if unclear == nil && !nothingListening(err) {
			unclear = fmt.Errorf("%s: %w", t, err)
		}
	}
	if unclear != nil {
		return nil, unclear
	}
	return nil, errServerNotRunning
}

// nothingListening reports whether a dial error means that no server is there at all.
func nothingListening(err error) bool {
	const wsaConnRefused = syscall.Errno(10061) // Windows
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, wsaConnRefused)
}

var errServerNotRunning = errors.New("not running")

func runServerStatus(cmd *cobra.Command, args []string) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	var targets []string
	if len(args) > 0 {
		targets = []string{args[0]}
	} else {
		configPath, _ := cmd.Flags().GetString("config")
		socket, _ := cmd.Flags().GetString("server-socket")
		var cfg *config.Config
		loaded, err := config.LoadReadOnly(configPath)
		switch {
		case err == nil:
			cfg = &loaded.Config
		case configPath != "":
			return err
		}
		targets = localTargets(cfg, socket)
	}

	st, err := findServer(targets)
	out := cmd.OutOrStdout()
	if err != nil {
		notRunning := errors.Is(err, errServerNotRunning)
		switch {
		case asJSON:
			state := "unknown"
			if notRunning {
				state = "not running"
			}
			if jErr := printJSON(out, map[string]any{"running": false, "state": state, "error": err.Error(), "tried": targets}); jErr != nil {
				return jErr
			}
		case notRunning:
			_, _ = fmt.Fprintf(out, "Status:  not running\nTried:   %s\n", strings.Join(targets, "\n         "))
		default:
			_, _ = fmt.Fprintf(out, "Status:  unknown\nReason:  %v\n", err)
			if errors.Is(err, fs.ErrPermission) {
				_, _ = fmt.Fprintln(out, "         Run this as the user the server runs as, or with sudo.")
			}
		}
		if notRunning {
			return exitCode(exitNotRunning)
		}
		return exitCode(exitUnknown)
	}

	if asJSON {
		if err := printJSON(out, st); err != nil {
			return err
		}
	} else {
		printServerStatus(out, st)
	}
	if len(st.Problems) > 0 {
		return exitCode(exitProblems)
	}
	return nil
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printServerStatus(out io.Writer, st *serverStatus) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer func() { _ = w.Flush() }()
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }

	state := "running"
	if len(st.Problems) > 0 {
		state = "running, with problems"
	}
	p("Status:\t%s", state)
	p("Address:\t%s", st.Target)
	version := st.Version
	if version == "" {
		version = "unknown"
	}
	p("Version:\t%s", version)
	if st.Limited {
		if st.Client != nil {
			p("Client:\t%s", st.Client.Address)
		}
		p("Note:\tthis server is too old to report more")
		return
	}
	p("Started:\t%s (up %s)", st.StartedAt, humanDuration(st.UptimeSeconds))
	p("Process:\t%d", st.PID)
	p("Config:\t%s", st.ConfigPath)
	client := "none"
	if st.Client != nil {
		client = fmt.Sprintf("%s, since %s", st.Client.Address, st.Client.Since)
	}
	p("Client:\t%s", client)

	p("\nLISTENER\tADDRESS\tSTATE")
	for _, l := range st.Listeners {
		p("%s\t%s\t%s", l.Name, orDash(l.Address), l.State)
	}
	p("\nUPSTREAM\tHEALTH\tLAST ANSWER")
	for _, u := range st.Upstreams {
		p("%s\t%s\t%s", u.Address, u.Health, orDash(u.LastAnswer))
	}

	hits := "-"
	if st.Queries > 0 {
		hits = fmt.Sprintf("%d%%", 100*st.CacheHits/st.Queries)
	}
	p("\nQUERIES\tCACHE HITS\tBLOCKED\tCACHE ENTRIES\tRECORDS")
	p("%d\t%s\t%d\t%d\t%d", st.Queries, hits, st.Blocked, st.CacheEntries, st.Records)

	if len(st.Problems) > 0 {
		p("\nPROBLEMS")
		for _, pr := range st.Problems {
			p("%s", pr)
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func humanDuration(seconds int64) string {
	d, h, m := seconds/86400, seconds%86400/3600, seconds%3600/60
	switch {
	case d > 0:
		return fmt.Sprintf("%dd %dh", d, h)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%ds", seconds)
}
