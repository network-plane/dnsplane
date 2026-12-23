# Usage / examples

dnsplane has two commands: **server** (run the DNS server and TUI/API listeners) and **client** (connect to a running server). **server** also has two subcommands: **server check** (test the config and everything the server needs) and **server status** (show the state of a running server). The `--config` flag applies only to **server** and its subcommands.

**Version:** `/version`, `/ready`, and the TUI banner report the version string baked into the binary you are running.

## start as daemon (server)

```bash
./dnsplane server
```

The daemon keeps the resolver running, exposes a UNIX control socket for the TUI (path depends on OS and user—see **Defaults and non-root** under [config and data file paths](#config-and-data-file-paths)), and listens for remote TUI clients on TCP port `8053` by default.

## test before starting (server check)

```bash
./dnsplane server check
./dnsplane server check --config /etc/dnsplane/dnsplane.yaml
```

Takes the same flags as `server`, and tests what `server` would use with them. It changes nothing: no config or data file is created. Run it as the same user and in the same folder as the server.

It tests the config (unknown settings, wrong values), whether dnsplane is already running, ports, data files, folders, certificates, upstream servers, cluster peers and exposure to the network. Each line is `OK` (green), `WARN` (yellow) or `FAIL` (red). Colours are used only in a terminal; set `NO_COLOR=1` to turn them off. Ports held by a dnsplane that is already running count as `OK`.

| Flag | Purpose |
| --- | --- |
| `--offline` | Skip the tests that contact other machines |
| `--json` | Print the result as JSON |

The exit status is 1 when there is at least one `FAIL`, otherwise 0.

## state of a running server (server status)

```bash
./dnsplane server status
./dnsplane server status 192.168.178.40
./dnsplane server status 192.168.178.40:8053 --json
```

Shows the version, uptime, listeners, upstreams, counters and connected client. It works while a client is connected. Without an address it looks on this machine: the socket and TCP address from the config, then the default sockets. For a server older than this command only the version is shown.

| Exit status | Meaning |
| --- | --- |
| 0 | running |
| 1 | running, with problems (a listener failed, or all upstreams are down) |
| 3 | not running |
| 4 | something is there, but its state could not be read (for example no permission on the socket) |

## start in client mode (connects to the default unix socket unless overridden)

```bash
./dnsplane client
# or specify a custom socket path or address
./dnsplane client /tmp/dnsplane.sock
```

## connect to a remote resolver over TCP (default port 8053)

```bash
./dnsplane client 192.168.178.40
./dnsplane client 192.168.178.40:8053
```

## change the server socket path (server command)

```bash
./dnsplane server --server-socket /tmp/custom.sock
```

## change the TCP TUI listener (server command)

```bash
./dnsplane server --server-tcp 0.0.0.0:9000
```

## config and data file paths

When you do not pass any path flags, dnsplane looks for `dnsplane.yaml` (then `dnsplane.yml`, then legacy `dnsplane.json`) in the executable directory, then `~/.config/dnsplane/`, then `/etc/dnsplane/`. If none is found, it creates YAML config and JSON data files in the **current directory only** (never in `/etc` or elsewhere). Legacy JSON-only configs are copied to YAML on startup; settings saves always write YAML. The paths in the config file are used unless you override them with server flags. Flags apply only to that run: they never change the config file, and `server save` in the TUI does not save them. The config file changes only when you save it (`server save`, or a `cluster` command that changes settings):

```bash
./dnsplane server --config ./myconfig.yaml --dnsrecords ./records.json --cache ./cache.json --dnsservers ./servers.json
```

| Flag | Purpose |
| --- | --- |
| `--config` | Path to config file or directory; if missing, default `dnsplane.yaml` is created there (server only). Passing `dnsplane.json` still works but prefers YAML when both exist. |
| `--dnsservers` | Path to dnsservers.json (overrides config) |
| `--dnsrecords` | Path to dnsrecords.json (overrides config) |
| `--cache` | Path to dnscache.json (overrides config) |

If a data file does not exist, dnsplane creates it with default contents at the configured (or overridden) path. When the records source is URL or Git, no local records file is created (records are read-only from the remote source).

**Log directory (defaults):** If your config directory is **not** under `/etc`, the default log folder is `log` next to that directory (e.g. `./log` or `~/.config/dnsplane/log`). If the config directory **is** under `/etc`, the default log directory is `/var/log/dnsplane`.

**UNIX socket (defaults):** The server and client use the same path unless you set `--server-socket`. **Running as root:** the socket is under the OS temp directory (on Linux this is often `/tmp/dnsplane.socket`). **Not root:** `$XDG_RUNTIME_DIR/dnsplane.socket` if set; otherwise `dnsplane/dnsplane.socket` under the user config directory (Linux: typically `~/.config/dnsplane/`; macOS: `~/Library/Application Support/dnsplane/`). That way each unprivileged user gets their own socket by default.

## TUI (interactive client)

When you run `dnsplane client` (or connect over TCP), you get an interactive TUI. Main areas:

- **record** – Add, remove, update, list DNS records (`record add <name> [type] <value> [ttl]`, etc.).
- **dns** – Manage upstream DNS servers: add, update, remove, list, clear, load, save. Use named params: `dns add 1.1.1.1 53`, `dns add 192.168.5.5 53 active:true adblocker:false whitelist:example.com,example.org`.
- **server** – **config** (show all settings), **set** (e.g. `server set apiport 8080`; in-memory until you run **save**), **save** (write config to disk), **load** (reload config from disk), **start** / **stop** (dns, api, or client listeners), **status**, **version**.
- **adblock** – **load** &lt;file or URL&gt; (merge into block list), **list** (loaded sources and counts), **domains** (list blocked domains), **add** / **remove** / **clear**.
- **tools** – **dig** (e.g. `tools dig example.com`, `tools dig example.com @8.8.8.8`).
- **cache** – `cache list`, **`cache clear`** (empty in-memory cache; **`cache save`** to persist `dnscache.json`), `cache load` / `cache save`, `cache remove …`.
- **stats** – Query counts, cache hits, block list size, runtime stats.
- **statistics** – View aggregated data from the full_stats DB: `statistics requesters [full]`, `statistics domains [full]`, **`statistics clear`** (wipe DB + session counters), **`statistics save`** (flush `stats.db` to disk, like `cache save` after `cache clear`). Requires `full_stats: true` in config.

Use `?` or `help` after a command in the TUI for usage.

## Demo (TUI: records)

https://github.com/user-attachments/assets/f5ca52cb-3874-499c-a594-ba3bf64b3ba9
