<p align="center">
  <img src="assets/logo.png" alt="ShadowDNS Logo" width="480">
</p>

# ShadowDNS

[![CI](https://github.com/chenwei791129/ShadowDNS/actions/workflows/ci.yml/badge.svg)](https://github.com/chenwei791129/ShadowDNS/actions/workflows/ci.yml)

An authoritative DNS server with first-class zone aliasing for memory-efficient backup-domain serving.

📖 **Manual**: [English](https://chenwei791129.github.io/ShadowDNS/) · [正體中文](https://chenwei791129.github.io/ShadowDNS/zh/)

## Why ShadowDNS?

Hosting many backup domains on BIND requires loading one complete zone copy per backup per view. In a split-horizon deployment, the number of redundant copies grows with both the number of backup domains and the number of views — each backup a near-identical replica of its root domain, differing only in the zone name.

ShadowDNS eliminates this waste through zone aliasing. Only root domains are fully loaded into memory. Backup domains are represented by a pointer to their root, and all queries against a backup zone are served on the fly via in-bailiwick rewriting: the answer looks exactly as if a complete backup zone had been loaded, but the server retains only one authoritative copy of the underlying data. The memory saved depends on how many backup domains and views you serve and how many override records they need.

The design goal is transparent compatibility: clients querying backup domains see no difference in responses; existing BIND slaves continue to receive AXFR as before; and the management system that generates `named.conf` and zone files requires no changes. ShadowDNS reads your existing configuration files directly.

## How it works

```text
Client query
     |
     v
[ View Matcher ]
     |   Evaluates match-clients rules in declaration order (GeoIP country,
     |   GeoIP ASN, IP/CIDR, any). First match wins. Returns a view name.
     |
     v
[ Alias Resolver ]
     |   Checks whether the queried zone is a backup alias. If so, rewrites
     |   the query name from backup.domain to root.domain before lookup,
     |   and records the original backup name for the response.
     |
     v
[ Zone Lookup ]
     |   Finds the matching owner entry in the selected view's in-memory
     |   zone tree (a map[ownerName][]RR). O(1) lookup per owner name.
     |   If no exact match is found, wildcard matching is attempted:
     |   labels are stripped left-to-right until a `*.<parent>` entry is
     |   found or an existing name blocks the search.
     |
     v
[ In-Bailiwick Rewrite ]
     |   Rewrites owner names back to the backup domain. For RDATA fields
     |   that contain a DNS name (CNAME target, NS, MX, SRV, SOA MNAME/
     |   RNAME): if the target points into the root zone, it is rewritten to
     |   the backup zone. Targets pointing elsewhere (e.g., a third-party
     |   CDN hostname) are preserved unchanged.
     |
     v
Response sent to client
```

**View Matcher**: Each view's `match-clients` block is compiled into an ordered rule slice at startup. Rules are evaluated left to right; the first rule that matches the client's source IP determines the view. If no view matches, the server returns REFUSED. GeoIP lookups use memory-mapped MaxMind mmdb files. Each SIGHUP reload reopens them, so monthly updates take effect without a restart.

**Alias Resolver**: At query time, the resolver performs a longest-suffix match against the alias map (built from the `aliases` section of `shadowdns.yaml` at startup). A backup zone entry is a thin pointer — the resolver strips the backup suffix, replaces it with the root suffix, and hands the rewritten name to the zone lookup. The original backup name is retained so the rewrite stage can restore it.

**Zone Lookup**: Zone data is stored as `map[viewName]map[zoneName]*Zone`. Each `Zone` holds a `map[ownerName][]dns.RR`. All structures are read-only after startup; no locking is required on the read path. When an exact match returns no records, the server falls back to wildcard matching: it strips one DNS label at a time from the query name and probes for a `*.<parent>` entry in the map, stopping at the first parent name that exists (RFC 4592; backup zones use [looser rules](docs/guides/zone-aliasing.md)). ShadowDNS stores backup overrides separately. TXT, MX and SRV overrides replace the root's record set for the same name and type. A backup zone's A, AAAA and CNAME records replace the root's at the same name if they differ after rewriting, or the root zone's answer if only the backup zone has the name and it leads elsewhere. A CNAME at a non-wildcard name with a label starting with `_` always overrides the root.

**In-Bailiwick Rewrite**: The rewrite rule is intentionally conservative. Owner names are always rewritten (they are always in-bailiwick by definition). RDATA names are rewritten only when they point into the root zone — ensuring that the rewritten name will also resolve correctly through the same alias mechanism. A/AAAA records carry IP addresses and are never rewritten. TXT RDATA is opaque and is never rewritten, even if it contains a string that matches the root domain name.

## Compatibility with BIND

### Supported

- **BIND `named.conf` drop-in** — point `--named-conf` at an existing `/etc/bind/named.conf` (Debian-idiomatic `include` split and all) and ShadowDNS loads it directly. Constructs ShadowDNS does not act on are handled under a tiered tolerance contract (silent / INFO / WARN / fail-closed): unsupported zone types and recursion/DNSSEC directives are skipped and logged, not fatal, so a real BIND config still starts. Client matching is strict, as in BIND — a view that uses an undefined or cyclic `acl` stops startup. See [docs/migration.md](docs/migration.md) and [docs/configuration/named-conf.md](docs/configuration/named-conf.md)
- `named.conf` options block (`directory`, `geoip-directory`, `listen-on`, `listen-on-v6`, `allow-transfer`, `recursion`, `minimal-responses`, `version`, `hostname`, `transfer-format`, `notify`, `pid-file`, `rate-limit`); `recursion`, `minimal-responses`, `version`, `hostname` and `transfer-format` are accepted but have no effect
- `listen-on { any; }` and explicit IPv4 address lists from `named.conf` are honored via per-address binding. Individual bind failures (e.g. a `127.0.0.x` alias occupied by `systemd-resolved`) log a warning and are skipped; the server starts as long as at least one listener binds. See [docs/migration.md](docs/migration.md) for the precedence rules between `--listen` and `listen-on`
- `listen-on-v6` binds each IPv6 address individually, like `listen-on` for IPv4. It accepts `none`, explicit IPv6 addresses (e.g. `2001:db8::1`) and `any` (all local IPv6 interface addresses, including `::1` but excluding link-local `fe80::/10` addresses that require a zone index). IPv6 is opt-in: omitting `listen-on-v6` leaves IPv4-only deployments unchanged. ShadowDNS logs unsupported tokens (IPv4 literals, `!addr`, ACL names) at WARN and skips them without stopping startup. `--listen` accepts bracketed IPv6 addresses (e.g. `[::1]:5353`); `:PORT` uses the combined addresses from `listen-on` and `listen-on-v6`, IPv4 first
- `view "<name>" { match-clients { ... }; ... }` with first-match semantics
- `match-clients` rule types: `geoip country <ISO-2>`, `geoip asnum "AS<N> <description>"`, bare IPv4 address, IPv4 CIDR prefix, `any`
- Wildcard record matching per RFC 4592 (with [looser rules for backup zones](docs/guides/zone-aliasing.md)), CNAME wildcard synthesis, and correct owner name rewriting in responses
- Zone files in RFC 1035 master file format (`$TTL`, `$ORIGIN`, `@`, multi-line `(...)`, `;` comments)
- `$INCLUDE` / `$include` directive with both bare path (`$include /path/to/file`) and BIND-style double-quoted path (`$include "/path/to/file"`); the directive name is case-insensitive. Both forms also work inside included fragments. Limitation: the path itself MUST NOT contain whitespace, even when quoted
- `type master;` zones
- AXFR (full zone transfer over TCP) for both root zones and alias zones
- NOTIFY outbound to slave nameservers on startup and after reload (can be disabled via `--no-notify` CLI flag or `options { notify no; };`)
- `allow-transfer` ACL enforcement
- Split-horizon responses (different answers per view for the same query)
- SOA inheritance for backup zones (serial tracks the root zone; slaves detect changes correctly)
- BIND9-compatible query logging — parses the standard `logging{}` block (`channel` with `file`/`severity`/`print-*` plus `category queries`) and writes one line per view-matched query in BIND's queries-category format, so existing log parsers keep working. Use logrotate and SIGUSR1 for rotation; ShadowDNS ignores BIND's `versions`/`size` parameters with a warning. SIGHUP applies path and `print-*` changes without a restart. SIGUSR1 still reopens both the query log and `--log-file`
- EDNS0 OPT echo (RFC 6891) — responses to EDNS queries carry an OPT record (version 0, 1232-byte UDP payload size per DNS Flag Day 2020); unsupported EDNS versions receive BADVERS
- DNS Cookies (RFC 7873, answer-only) — queries carrying a COOKIE option receive a full cookie in the response (client cookie echo + server cookie in the RFC 9018 interoperable format, SipHash-2-4). The 128-bit secret is generated at startup, held in memory only, and survives SIGHUP reloads. Cookies are never required: there is no enforcement mode and BADCOOKIE is never returned; malformed COOKIE options get FORMERR per RFC 7873 §5.2.2. Matches BIND 9.11+ default behavior
- EDNS Client Subnet (ECS, RFC 7871) — opt-in via `--ecs-enable` (default off). When enabled, a valid ECS option drives GeoIP view selection (country/ASN rules) instead of the resolver's source IP, improving geo accuracy for queries arriving via public resolvers; IP/CIDR ACL rules always evaluate the real source IP, so a forged ECS option can never select an ACL-protected view. Responses echo the ECS option with a scope equal to the source prefix length, and client opt-out (source prefix length 0) is honored. When disabled, ECS options in queries are ignored and responses never carry one — matching BIND, which does not support ECS
- CNAME chain collapsing — opt-in per alias group (`collapse_cname_chain`, default off). When enabled, responses consume in-zone CNAME chains instead of emitting them, hiding intermediate names (internal load balancers, pools) from clients: a chain ending at records of the queried type returns only those final records (owner = query name, TTL = chain minimum); a chain leaving the zone returns a single synthesized CNAME pointing at the first external target; a chain ending without the queried type returns NODATA. Backup members inherit the root's setting; AXFR always carries the raw chain. With the flag off, chain emission is byte-identical to BIND
- DNS-over-HTTPS (DoH, RFC 8484) — opt-in via the `doh` section in shadowdns.yaml. Serves `/dns-query` (GET base64url + POST `application/dns-message`) over HTTPS by reusing the authoritative query path, so DoH answers are identical to UDP/TCP. Authoritative and non-recursive: only ShadowDNS-hosted zones are answered, out-of-zone queries get REFUSED. The TLS certificate is issued for the configured IP via ACME HTTP-01 using the Let's Encrypt short-lived profile and auto-renewed/hot-swapped without restart. DoH queries are labeled `proto="doh"` in metrics. See [docs/guides/doh.md](docs/guides/doh.md)
- Prometheus metrics and a built-in Grafana dashboard — the `--metrics-addr` endpoint (default `:9153`) exposes `shadowdns_*` DNS metrics (requests, responses, latency histogram, ECS classification, view selection, RRL, reloads, zones, panics) plus the standard `go_*` and `process_*` runtime families. The repository ships `grafana/shadowdns-overview.json`, a ready-to-import dashboard covering traffic, latency, ECS/views, rate limiting, config/zones, runtime, and panics. See [docs/operations/monitoring.md](docs/operations/monitoring.md)

### Planned

- In-bailiwick CNAME Flattening — resolve an apex CNAME whose target points into a zone ShadowDNS already serves, returning A/AAAA directly so a CNAME can coexist with SOA/NS at the zone apex. Resolution is an in-memory lookup in the client's matched view — no outbound resolver, mirroring the in-zone-glue model used for NOTIFY. Targets resolving outside any ShadowDNS-served zone are refused

### Not supported

- DNSSEC — not planned; signing conflicts with zone aliasing (RRSIG owner names cannot survive on-the-fly rewriting) and ephemeral records (TTL-0 records injected at runtime cannot be pre-signed)
- IXFR (incremental zone transfer) — not planned; slaves receive a full AXFR on each NOTIFY, which is the protocol-defined fallback per RFC 1995
- Dynamic Update (RFC 2136) — not planned; all record changes go through zone file edits and reload
- CNAME Flattening with out-of-bailiwick (external) targets — not planned; resolving an arbitrary external target (e.g. a third-party CDN hostname) at query time requires an outbound recursive path, which conflicts with the authoritative-only, `recursion no` design and degrades GeoIP accuracy (the target is resolved from the server's location, not the client's). Only the in-bailiwick subset is planned (see above); for external apex targets, RFC 9460 HTTPS/SVCB records are the standards-track alternative
- Recursion — ShadowDNS is authoritative-only; `recursion no` is always in effect
- `type slave` or `type forward` zones — not served; tolerated on load (the zone is dropped and logged at INFO rather than failing startup, so a mixed BIND config still loads)
- `allow-update`, `dnssec-enable` directives — not acted on; tolerated on load (skipped and logged rather than rejected). Note: `allow-update` is logged at WARN under the access-control tier, `dnssec-enable` is skipped silently

### Feature comparison

| Feature                            | BIND (master) | ShadowDNS  |
|------------------------------------|---------------|------------|
| BIND `named.conf` drop-in          | Native        | Yes        |
| RFC 1035 zone file parsing         | Yes           | Yes        |
| Split-horizon views                | Yes           | Yes        |
| GeoIP country match                | Yes           | Yes        |
| GeoIP ASN match                    | Yes           | Yes        |
| IP / CIDR match                    | Yes           | Yes        |
| AXFR                               | Yes           | Yes        |
| NOTIFY                             | Yes           | Yes        |
| Wildcard records (RFC 4592)        | Yes           | Yes        |
| Zone aliasing (backup domain)      | No            | Yes        |
| Hot reload (SIGHUP)                | Yes           | Yes        |
| Prometheus metrics                 | No            | Yes        |
| Grafana dashboard (built-in)       | No            | Yes        |
| IXFR                               | Yes           | No         |
| DNSSEC                             | Yes           | No         |
| IPv6 listener                      | Yes           | Yes        |
| DNS Cookies (RFC 7873)             | Yes           | Yes        |
| Response Rate Limiting (RRL)       | Yes           | Yes        |
| EDNS Client Subnet (ECS, RFC 7871) | No            | Yes (opt-in via `--ecs-enable`, default off) |
| Query logging (BIND format)        | Yes           | Yes        |
| DNS-over-HTTPS (DoH, RFC 8484)     | No            | Yes (authoritative, non-recursive; opt-in via the `doh` config section) |
| CNAME Flattening (external target) | No            | No         |
| In-bailiwick CNAME Flattening      | No            | Planned    |
| Dynamic Update                     | Yes           | No         |
| Recursion                          | Configurable  | Always off |

#### Response Rate Limiting (RRL) — v1 scope

RRL is configured via a BIND-compatible `rate-limit { ... }` block inside the global `options` scope only. A `rate-limit` block placed inside a `view` block is warned and ignored (per-view rate limiting is not supported in v1).

RRL applies to **UDP responses only**; TCP responses are never rate-limited.

Supported sub-options (defaults align with BIND):

| Sub-option            | Notes                                                                                         |
|-----------------------|-----------------------------------------------------------------------------------------------|
| `responses-per-second`  | Max rate of ordinary answers per client prefix and name                                     |
| `referrals-per-second`  | Parsed for BIND compatibility; never triggers (ShadowDNS is authoritative-only and emits no referral responses) |
| `nodata-per-second`     | Max NODATA response rate                                                                    |
| `nxdomains-per-second`  | Max NXDOMAIN response rate                                                                  |
| `errors-per-second`     | Max error response rate (SERVFAIL, REFUSED, etc.)                                           |
| `all-per-second`        | Combined cap per client prefix, all categories                                                |
| `window`                | Tracking window in seconds                                                                  |
| `slip`                  | Fraction of rate-limited responses answered with a truncated reply instead of dropped       |
| `ipv4-prefix-length`    | IPv4 prefix length for client grouping                                                      |
| `ipv6-prefix-length`    | IPv6 prefix length for client grouping                                                      |
| `exempt-clients`        | ACL of clients exempt from rate limiting                                                    |
| `log-only`              | Count limited responses in metrics without dropping or truncating them                      |
| `max-table-size`        | Approximate limit on tracked accounts                                                       |
| `min-table-size`        | Minimum table allocation size                                                               |

`qps-scale` is **not supported** — it is warned and ignored.

## Quick start

**1. Install Go 1.27+ and clone the repository.**

```bash
git clone https://github.com/example/shadowdns.git
cd shadowdns
```

**2. Build the binary.**

```bash
make build
```

The binary is written to `bin/shadowdns-<GOOS>-<GOARCH>` (e.g., `bin/shadowdns-linux-amd64` on Linux/amd64, `bin/shadowdns-darwin-arm64` on Apple Silicon).

**3. Place GeoIP databases in your GeoIP directory (only if views use `geoip` rules).**

ShadowDNS reads the directory from `geoip-directory` in `named.conf` (e.g., `/usr/local/share/GeoIP/`). When `geoip-directory` is set, the following files must be present:

```text
/usr/local/share/GeoIP/GeoLite2-Country.mmdb
/usr/local/share/GeoIP/GeoLite2-ASN.mmdb
```

Download these from [MaxMind](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data). ShadowDNS refuses to start if either database is missing. Commercial `GeoIP2-*` files take precedence. If no view uses `geoip country` or `geoip asnum` rules, leave `geoip-directory` unset to start without mmdb files.

**4. Run ShadowDNS.**

Use the host-specific binary path from step 2; the example below assumes `linux/amd64`.

```bash
./bin/shadowdns-linux-amd64 \
    --named-conf /etc/bind/named.conf \
    --config     /etc/bind/shadowdns.yaml
```

ShadowDNS listens on `:53` (UDP and TCP) by default. Use `--listen` to override.

### Container image

Release builds are also published as a nonroot, Distroless linux/amd64 image on GHCR. The container listens on `0.0.0.0:5353` over UDP and TCP by default, with metrics on port 9153; mount a complete configuration tree at `/etc/shadowdns` and map host port 53 to container port 5353.

```bash
docker run --rm \
  -p 53:5353/udp \
  -p 53:5353/tcp \
  -p 9153:9153/tcp \
  --mount type=bind,src=/srv/shadowdns/config,dst=/etc/shadowdns,readonly \
  ghcr.io/OWNER/shadowdns:vX.Y.Z
```

Use an exact version tag or digest in production. See the [Installation guide](docs/installation.md#container-image) for nonroot volume ownership, ACME state, logging, probes, signals, and the one-time public-package setup.

## Configuration

### Command-line flags

| Flag              | Default | Required | Description                                              |
|-------------------|---------|----------|----------------------------------------------------------|
| `--named-conf`    | —       | Yes      | Path to `named.conf`. The `geoip-directory` option inside this file controls where mmdb files are read from. |
| `--config`        | —       | Yes      | Path to the unified ShadowDNS YAML config (`aliases`, `ephemeral_api` and `doh` sections). See schema below. |
| `--listen`        | `:53`   | No       | UDP/TCP listen address. Accepts any `host:port` form.    |
| `--metrics-addr`  | `:9153` | No       | Prometheus `/metrics` HTTP listen address. Empty string disables. |
| `--pprof-enable`  | `false` | No       | Expose Go pprof profiling endpoints under `/debug/pprof/` on the metrics HTTP server. Requires `--metrics-addr` to be non-empty. Read only at startup — SIGHUP reload does not change its value; restart the process to toggle. **Only enable on a trusted network or with a loopback/localhost bind**: pprof has no authentication, returns debugger-grade runtime state, and the CPU/trace profile endpoints can be used to stall the process for the requested duration. |
| `--dry-run`       | `false` | No       | Load configuration and zones, log a summary, then exit without starting listeners. |
| `--no-notify`     | absent  | No       | Disable NOTIFY dispatch for the entire process lifetime. When omitted, NOTIFY follows `options.notify` in `named.conf` (default: enabled). When passed, overrides the config directive; sticky across SIGHUP reloads. |
| `--no-color`      | `false` | No       | Force uncolored log output regardless of terminal detection. Honors the `NO_COLOR` environment variable (https://no-color.org); non-TTY stderr is also detected automatically and disables color. |
| `-v`, `--version` | `false` | No       | Print version and exit.                                  |

### Subcommands

| Subcommand                                                                             | Description                                           |
|----------------------------------------------------------------------------------------|-------------------------------------------------------|
| `shadowdns reload --named-conf <path>`                                                 | Send SIGHUP to the server identified by the pid-file configured in `named.conf`. Accepts only `--named-conf`; server-startup flags are rejected. |
| `shadowdns prune-backup --named-conf <path> --config <path> [--apply]`                 | Offline diff of backup zone files against their aliased root zones; reports redundant records (dry-run by default) and rewrites them when `--apply` is supplied. Does not open sockets and does not signal the running server. |

`prune-backup` compares each `(view, backup-zone)` pair declared in
`named.conf` against its root counterpart from the same view. Records that
ShadowDNS does not use as overrides are flagged; for `TXT`, `MX`, `SRV`
and `CNAME` at non-wildcard names with a label starting with `_`, an entire
RRSet is flagged only when the root would give the
same answer for the backup zone (ignoring TTL and order). `SOA` and the apex `NS` RRSet are
always retained so the zone file stays RFC 1035 valid. Files shared with other zones
are [handled more carefully](docs/reference/cli.md#shadowdns-prune-backup). On `--apply`, each
rewritten file is atomically replaced and the pre-change copy is kept at
`<path>.bak`. Example dry-run:

```bash
shadowdns prune-backup \
    --named-conf /etc/shadowdns/named.conf \
    --config /etc/shadowdns/shadowdns.yaml
```

### shadowdns.yaml schema

`shadowdns.yaml` is a single YAML document with three optional top-level sections:
`aliases` (backup → root map), `ephemeral_api` (HTTP API for short-lived TXT
records) and `doh` ([DNS-over-HTTPS](docs/guides/doh.md)). Any other top-level key is rejected at startup (strict decoding).

```yaml
# shadowdns.yaml

aliases:
  example.com:
    members:
      - backup.example.net
      - mirror.example.net
  example.org:
    members:
      - backup.example.org

ephemeral_api:
  listen: "127.0.0.1:8053"
  allow:
    - "127.0.0.1"
    - "10.0.0.0/8"
  # token: "optional-bearer-token"
```

`aliases` rules:
- Each key is a root domain; the value is an object whose `members` list names its backup domains.
- A backup domain may appear at most once across all roots (after normalization).
- A backup domain cannot equal its root (self-alias is rejected).
- Domains not listed here are treated as independent root zones and are loaded in full.
- Backup zones can supply TXT, MX or SRV overrides in their own zone files, A, AAAA and CNAME records that differ from the root's at the same name or lead elsewhere than the root zone, and CNAMEs at non-wildcard names with a label starting with `_`. It also keeps the names that a wildcard's CNAME chain passes through. ShadowDNS discards all other records in these files and answers from the root zone. One INFO line per zone summarizes the discarded records.

`ephemeral_api` fields:
- `listen` (required) — `host:port` the API server binds to.
- `allow` (required, non-empty) — list of source IPs or CIDR ranges permitted to reach the API. Empty list is rejected.
- `token` (optional) — pre-shared bearer token. When set, every request must include `Authorization: Bearer <token>`. When omitted, token validation is skipped (IP ACL still applies).

When the `ephemeral_api` section is absent, no HTTP API server is started. See [docs/ephemeral-api.md](docs/ephemeral-api.md) for endpoint details, request/response schemas, and `curl` examples.

SIGHUP reload re-reads `shadowdns.yaml` and swaps the in-memory alias map
atomically — if any section fails validation the running server keeps its
previous state and ephemeral records are preserved. On successful reload the
ephemeral record store is cleared. Every reload attempt is observable via
Prometheus: `shadowdns_reload_total{result="success"|"failure"}` counts
outcomes, and `shadowdns_config_last_reload_success_timestamp_seconds` carries
the Unix time of the most recent successful configuration load (initialised at
startup), enabling `time() - <gauge>` staleness alerts.

> **Breaking change since v0.x:** the previous `--aliases` CLI flag and
> `aliases.yaml` file have been removed. Move the entries under
> the `aliases:` section of the new `shadowdns.yaml` and put each list of backup
> domains under `members:`. The old list form is rejected.

### GeoIP databases

`geoip-directory` in `named.conf` tells ShadowDNS where to find mmdb files. If it is absent or empty, ShadowDNS loads no mmdb files. Startup then fails only if a view uses `geoip country` or `geoip asnum` in `match-clients`; the error identifies the first such view, its source file and line. When `geoip-directory` is set, both databases are required:

| File                       | Used for                    |
|----------------------------|-----------------------------|
| `GeoIP2-Country.mmdb` or `GeoLite2-Country.mmdb` | `geoip country` rules       |
| `GeoIP2-ASN.mmdb` or `GeoLite2-ASN.mmdb` | `geoip asnum` rules         |

ShadowDNS uses the same data source as BIND's `geoip` module, so GeoIP view assignment will be consistent when running both systems in parallel during migration. The databases are re-opened on every SIGHUP reload — rename MaxMind's monthly update into place (never overwrite a file in use) and send SIGHUP; the `shadowdns_geoip_db_info` gauge reflects the new `build_time` after a successful reload.

### named.conf example

ShadowDNS reads the Debian/Ubuntu BIND include split. The top-level
`named.conf` only pulls in the options and local files; `named.conf.options`
holds the global `options {}` block, and `named.conf.local` holds the
`view {}` blocks. `/etc/bind` is the Debian-idiomatic location for the
configuration and the authoritative zone files that sit alongside it.

`named.conf`:

```text
include "named.conf.options";
include "named.conf.local";
```

`named.conf.options`:

```text
options {
    directory           "/etc/bind";
    geoip-directory     "/usr/local/share/GeoIP/";
    listen-on           { any; };
    listen-on-v6        { none; };
    recursion           no;
    minimal-responses   yes;
    version             none;
    hostname            none;
    allow-transfer      { 192.0.2.10; 192.0.2.11; };
};
```

`named.conf.local`:

```text
view "view-th" {
    match-clients { geoip country TH; };
    zone "example.com" {
        type master;
        file "db.example.com-th";
    };
};

view "view-other" {
    match-clients { any; };
    zone "example.com" {
        type master;
        file "db.example.com-other";
    };
};
```

## Project status

ShadowDNS v1 is a foundation implementation. The config loader, zone parser, view matcher, alias resolver, DNS server, zone transfer, and integration test suite are complete.

ShadowDNS has not yet been deployed to production. We plan to run integration tests on a production-scale dataset before cutover. See the [architecture decisions](docs/adr/) and the [four-phase migration plan](docs/migration.md#four-phase-cutover-steps).

Design decisions:

- IXFR is intentionally not supported; slaves perform a full AXFR on each NOTIFY (RFC 1995 fallback).

## Pre-deployment Checklist

**Ops must verify each item** before switching production traffic to ShadowDNS.

### 1. `view-other` must be the last view in match-clients order

ShadowDNS uses first-match semantics (identical to BIND). Any view whose `match-clients` block contains `any;` will match **every** client. If such a view appears before a more-specific view (e.g., `view-th` with GeoIP rules), the GeoIP view will never be reached — all traffic will fall into the `any` view.

**Required action**: confirm that the view whose `match-clients` is `any;` is declared **last** in `named.conf.local`. ShadowDNS will log a warning at startup if a non-last view uses `any`, but this does not prevent startup.

### 2. ASN description string format must match the parser expectation

`match-clients` rules of the form `geoip asnum "AS64500 Test ASN"` are parsed by extracting the leading numeric component (the regex `^AS(\d+)\s`). The description text after the space is ignored. This means:

- `"AS64500 Test ASN"` and `"AS64500 Any Description"` both match ASN 64500.
- If a rule string does **not** start with `AS` followed by digits and a space (e.g., `"64500"` without the `AS` prefix), the parser will fail at startup with an error.

**Required action**: verify that all `geoip asnum` entries in your `named.conf.local` follow the `"AS<number> <description>"` format before deploying. Cross-check with the actual strings in your `named.conf.local` generated by the management system.

### 3. Run `--dry-run` against production config before cutover

```bash
make build

./bin/shadowdns-linux-amd64 \
    --named-conf /etc/bind/named.conf \
    --config     /etc/bind/shadowdns.yaml \
    --dry-run
```

A successful exit (code 0) confirms that every loaded zone file parses without error and the GeoIP databases are readable. Zones of a type other than `master`, including `primary`, are skipped, so compare the `zones` count in the summary with the number you expect. See [docs/benchmark.md](docs/benchmark.md) for memory profiling guidance.

### 4. NOTIFY outbound targets

ShadowDNS sends NOTIFY to the servers in each root zone's apex NS records, except the primary named in its SOA. Backup zones do not send NOTIFY; their secondaries check the serial at the next SOA refresh.

**Glue-only target resolution.** The destination IP for every NOTIFY is taken **exclusively from in-zone glue records** — the A and AAAA records for the NS target name that live inside the same zone file. ShadowDNS does not consult `/etc/resolv.conf`, does not perform recursive lookups, and does not cross-reference other loaded zones when resolving NS target names. This matches BIND9's NOTIFY behaviour and prevents the system resolver from being invoked on hosts that have no outbound DNS path.

Implications:

- NS targets with multiple in-zone glue addresses (A + AAAA, or several A records) receive one NOTIFY per IP. Each `(zone, NS-hostname, IP)` tuple is dispatched independently and deduplicated across views.
- NS targets **without** in-zone glue — typically out-of-bailiwick NS records pointing to a hostname owned by a different zone — are **skipped**. No NOTIFY is built, no goroutine is spawned, and no fallback resolution is attempted. A single DEBUG log line is emitted per skipped target: `NOTIFY skipped: no in-zone glue` with field `source="skipped-no-glue"`.
- Glue-driven NOTIFY logs (per-attempt warnings and final failures) carry field `source="glue"`, letting operators distinguish glue-driven sends from skipped targets in a single grep.

If your deployment requires reaching slaves whose addresses cannot be expressed as in-zone glue (e.g. out-of-bailiwick secondaries), an explicit `also-notify` directive is the right tool — that capability is on the future-work list and is intentionally not implemented via system-resolver fallback, since that path was the root cause of the noisy startup timeouts this change addresses.

**Disabling NOTIFY.** Single-server deployments without secondaries, or test environments where startup noise is unwanted, can disable NOTIFY via either:

- CLI flag: `shadowdns --no-notify ...` — applies for the process lifetime and persists across SIGHUP reloads even if `named.conf` later enables NOTIFY
- Config directive: `options { notify no; };` — applies at load time; changes take effect on SIGHUP reload

When NOTIFY is disabled, ShadowDNS builds no NOTIFY messages, spawns no goroutines, and performs no retries. A single INFO log line records the resolved state and its source at startup and after each reload: `notify state resolved enabled=<bool> source=<flag|config|default>`.

**Precedence.** When both the flag and the config directive are set, the rules are:

1. Explicit `--no-notify` flag → NOTIFY disabled for the process lifetime
2. Otherwise, `options.notify` from `named.conf` wins (`yes` or `no`)
3. Otherwise, NOTIFY defaults to enabled (preserving pre-existing behaviour)

The flag is intentionally "set-only" — `--no-notify` can only disable NOTIFY. To enable NOTIFY when previously disabled, restart the process without the flag. This avoids the confusion of a double-negative "--no-notify=false" appearing to force-enable NOTIFY.

## Development

```bash
make build                          # host binary in bin/
make test lint                      # main module
make benchmark-test benchmark-lint  # benchmark module
```

Go CLI tools are pinned in separate modules under `tools/`, and the black-box benchmark has its own module in `test/benchmark/`. Neither affects the server's dependencies. Root-module tests and lint do not cover the benchmark module, so run both sets of checks when you change it.

Performance tests run natively on Linux and macOS with generated data:

| Command | Purpose |
|---------|---------|
| `make smoke` | Load a small fixture with `--dry-run`. See [Startup Performance Benchmark](docs/benchmark.md). |
| `make benchmark` | Measure one build. Runs the startup suite by default; set `SUITE` to choose another. See [Native Benchmark](docs/native-benchmark.md). |
| `make perf-guard` | Compare the working tree with `HEAD`, or with the Git ref in `BASE`. See [Perf-Guard](docs/perf-guard.md). |

Run Perf-Guard before submitting changes to the query path, DNS libraries, Go version, or zone loading and reload. The standard run applies load for 27 minutes, plus setup time. If your changes are already committed, set `BASE` to the commit you branched from; otherwise `HEAD` already contains them. Performance numbers from CI are informational only.

## License

[MIT](LICENSE) © 2026 Chen-Wei Sun
