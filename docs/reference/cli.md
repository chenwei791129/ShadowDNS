# CLI Reference

All flags are parsed only once, at startup. SIGHUP re-reads `named.conf`, the unified configuration file (`--config`), and the zone files using the paths recorded at startup, but does **not** re-parse flags — changing a flag value requires restarting the process.

## Startup Flags

| Flag | Default | Required | Description |
|------|--------|------|------|
| `--named-conf` | — | Yes | Path to `named.conf`. Its `geoip-directory` option controls where mmdb files are read from. |
| `--config` | — | Yes | Path to the unified ShadowDNS YAML configuration file (`aliases`, `ephemeral_api` and `doh` sections); see [shadowdns.yaml](../configuration/shadowdns-yaml.md). |
| `--listen` | `:53` | No | UDP/TCP listen address. A form including a host (e.g., `127.0.0.1:53`, or the IPv6 bracket literal `[::1]:53`) overrides `listen-on`/`listen-on-v6` in `named.conf` and binds only that single address; the host-less `:PORT` form applies the port to the union of `listen-on` (IPv4) and `listen-on-v6` (IPv6) addresses — when `listen-on` is absent, all IPv4 interface addresses are used, while `listen-on-v6` is opt-in (no IPv6 listener if absent). |
| `--log-file` | (empty; output to stderr) | No | Write output to the specified file (`O_APPEND\|O_CREATE`, mode 0640) instead of stderr. Startup fails if the file cannot be opened. Send SIGUSR1 to make the daemon reopen the file (for logrotate postrotate use). |
| `--metrics-addr` | `:9153` | No | Prometheus `/metrics` HTTP listen address; an empty string disables it. |
| `--pprof-enable` | `false` | No | Expose `/debug/pprof/` endpoints on the metrics HTTP server; requires a non-empty `--metrics-addr`. Read only at startup; SIGHUP does not change its value. **Should only be enabled on a trusted network or a loopback binding**: pprof has no authentication, returns debugger-level runtime state, and the CPU/trace profile endpoints can be used to stall the process for an arbitrary duration. |
| `--ecs-enable` | `false` | No | Enable RFC 7871 EDNS Client Subnet processing. A valid ECS option in a query drives GeoIP view selection (country/ASN rules only; IP/CIDR ACL rules always evaluate the real source IP), and responses echo the ECS option with a scope equal to the source prefix length. Disabled by default: ECS options in queries are ignored and responses never carry one, matching BIND. Read only at startup; SIGHUP does not change its value. |
| `--reload-verify` | `hash` | No | How SIGHUP detects zone file changes: `hash` (default, safe with `rsync -avc --inplace`), `size` (compares only mtime and size without reading contents), `none` (always rebuilds everything). `hash` and `size` also check files included with `$INCLUDE`. |
| `--dry-run` | `false` | No | Load the configuration and zones, print a summary, then exit without opening any listener. |
| `--no-notify` | (unset) | No | Disable NOTIFY sending for the entire process lifetime. When unset, NOTIFY follows `options.notify` in `named.conf` (enabled by default); when set, it overrides the configuration directive and persists across SIGHUP reloads. |
| `--no-color` | `false` | No | Force colorless log output. The [`NO_COLOR`](https://no-color.org) environment variable is also honored; a non-TTY stderr is auto-detected and color is disabled as well. |
| `-v`, `--version` | `false` | No | Print the version and exit. |

### NOTIFY Precedence

Rules when both the flag and the configuration directive are present:

1. `--no-notify` flag explicitly set → NOTIFY is disabled for the process lifetime
2. Otherwise, `options.notify` in `named.conf` takes effect (`yes` or `no`)
3. Otherwise, NOTIFY defaults to enabled

`--no-notify` is deliberately designed as "off-only" — to re-enable NOTIFY, remove the flag and restart, avoiding the double-negative confusion of `--no-notify=false`.

## Subcommands

### shadowdns reload

```bash
shadowdns reload --named-conf /etc/shadowdns/named.conf
```

Locates the running server via the pid-file configured in `named.conf` and sends SIGHUP. Only `--named-conf` is accepted; server startup flags are rejected.

The command exits with a non-zero code if `pid-file` is unset, the file is unreadable or the process does not exist. Exit code 0 confirms only that SIGHUP was sent. Check the log or `shadowdns_reload_total` for the reload result.

### shadowdns prune-backup

```bash
shadowdns prune-backup \
    --named-conf /etc/shadowdns/named.conf \
    --config /etc/shadowdns/shadowdns.yaml \
    [--apply]
```

Compares backup zone files offline against the root zone of their alias and reports redundant records (dry-run by default); with `--apply`, rewrites the files. Opens no sockets and sends no signals to any running server.

Comparison logic:

- A backup zone can override `TXT`, `MX` and `SRV` at any name. It can override `CNAME` at non-wildcard names with a label starting with `_`. `A`, `AAAA` and `CNAME` records at a name are also overrides if they differ from the root zone's there or, if the root zone has none, lead elsewhere than the root zone's answer. See [Zone Lookup](../guides/zone-aliasing.md#zone-lookup).
- For every `(view, backup-zone)` pair declared in `named.conf`, compares against the corresponding root zone in the same view.
- If the view does not declare the root zone, the backup zone is still processed: every record except overridable types, `SOA` and the apex `NS` is flagged, and an INFO line reports `root-less mode`.
- Records that are not overrides are flagged as redundant, except in shared files as described below.
- Overridable types are flagged only when the entire RRSet matches what the root would provide after rewriting names for the backup zone (ignoring TTL and ordering). With root `example.com` and backup `example.net`, `MX 10 mail.example.com.` in both zones is kept, because the root's record is answered as `mail.example.net.`.
- The `SOA` and apex `NS` RRSets are always preserved, ensuring the zone file remains RFC 1035 valid.
- A record that starts with whitespace takes the owner of the record above it. The command stops with an error when there is no such record in the same file, or when it would delete the line that names the owner but keep a record that depends on it. Write the owner out in that record.
- With `--apply`, each rewritten file is replaced atomically, and the pre-rewrite copy is kept at `<path>.bak`. The replacement preserves the original file's owner (uid/gid) and permission bits, so a non-root daemon keeps read access after the rewrite. A backup path that is a symlink is refused with an error rather than being flattened into a regular file.
- `$GENERATE` lines are kept without being compared. If one in the backup or root zone creates records of an overridable type, all overridable records of that type in the backup zone are kept too. For this rule, `A`, `AAAA` and `CNAME` count as one overridable type. If either zone has any `$GENERATE` line, `A`, `AAAA` and `CNAME` records at names that the root zone lacks are kept as well. An INFO line reports each `$GENERATE` line in a backup zone for manual review.
- Records in a file that a root or standalone zone also reads, for example through `$INCLUDE`, are kept. In a file read by several backup zones or views, or more than once by one zone, overridable types, `A`, `AAAA`, `CNAME` and `NS` records are kept. A WARN names each such file that still contains redundant records.
- At non-wildcard names with a label starting with `_`, `CNAME` records that point into the backup zone are kept. All `CNAME` records are kept in a file that any zone reads below an origin with a label that starts with `_`.

Before using `--apply`:

- Run without `--apply` first. The command rewrites one pair at a time. If it fails partway through, restore earlier files from `.bak`.
- Rewriting a file also removes its blank lines and comment-only lines. The dry run does not list them.
- An existing `<path>.bak` is overwritten. Copy it elsewhere if you need the original version.
- Finding redundant records does not change the exit code. Read the output, one `file:start-end owner type rdata` line per record, or `no redundant records found`.

### shadowdns completion

```bash
shadowdns completion bash|zsh|fish
```

Generates the autocompletion script for the specified shell. The `.deb` package installation already ships completions for all three shells.

## Signals

| Signal | Behavior |
|--------|------|
| `SIGHUP` | Hot reload: re-reads `named.conf`, `shadowdns.yaml`, zone files, and — when `geoip-directory` is set — the GeoIP mmdb files. On failure, the previous state is kept. |
| `SIGTERM`, `SIGINT` | Graceful shutdown. The metrics, Ephemeral API and DoH servers each get up to 5 seconds to finish active requests. |
| `SIGUSR1` | Reopens the `--log-file` and query log file descriptors (for logrotate postrotate use). If a file cannot be reopened, ShadowDNS logs an ERROR and keeps writing to the old one. |
