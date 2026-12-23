# ShadowDNS

<p align="center">
  <img src="assets/logo.png" alt="ShadowDNS Logo" width="480">
</p>

ShadowDNS is an authoritative DNS server whose core feature is **zone aliasing**: serving a large number of backup domains at an extremely low memory cost, while remaining fully transparent and compatible with clients, BIND slaves, and existing management systems.

## Why ShadowDNS?

When serving a large number of backup domains on BIND, every backup domain requires a full zone copy to be loaded in every view. In a split-horizon deployment, the number of redundant copies grows with both the number of backup domains and the number of views, and these nearly identical copies differ only in the zone name.

ShadowDNS eliminates this waste through zone aliasing:

- Only the root domain is fully loaded into memory.
- A backup domain is just a pointer to the root.
- Queries against a backup zone are rewritten on the fly via **in-bailiwick rewriting**: the response looks exactly the same as if a complete backup zone had been loaded, but the server keeps only a single copy of the authoritative data.

The memory saved depends on how many backup domains and views you serve and how many override records they need. To measure memory use at different scales, run the [native benchmark](native-benchmark.md).

## Design Goal: Transparent Compatibility

- Clients querying backup domains see no difference in responses.
- Existing BIND slaves keep receiving zone transfers via AXFR as usual.
- Management systems that generate `named.conf` and zone files require no changes — ShadowDNS reads the existing configuration files directly.

## Feature Comparison with BIND

| Feature                            | BIND (master) | ShadowDNS  |
|------------------------------------|---------------|------------|
| BIND `named.conf` drop-in          | Native        | Yes        |
| RFC 1035 zone file parsing         | Yes           | Yes        |
| Split-horizon views                | Yes           | Yes        |
| GeoIP country matching             | Yes           | Yes        |
| GeoIP ASN matching                 | Yes           | Yes        |
| IP / CIDR matching                 | Yes           | Yes        |
| AXFR                               | Yes           | Yes        |
| NOTIFY                             | Yes           | Yes        |
| Wildcard records (RFC 4592)        | Yes           | Yes        |
| Zone aliasing (backup domains)     | No            | Yes        |
| Hot reload (SIGHUP)                | Yes           | Yes        |
| Prometheus metrics                 | No            | Yes        |
| Grafana dashboard (built-in)       | No            | Yes        |
| IXFR                               | Yes           | No         |
| Delegation referrals               | Yes           | No         |
| DNSSEC                             | Yes           | No         |
| IPv6 listener                      | Yes           | Yes        |
| DNS Cookies (RFC 7873)             | Yes           | Yes        |
| Response Rate Limiting (RRL)       | Yes           | Yes        |
| EDNS Client Subnet (ECS, RFC 7871) | No            | Yes (opt-in via `--ecs-enable`, default off) |
| Query logging (BIND format)        | Yes           | Yes        |
| DNS-over-HTTPS (DoH, RFC 8484)     | No            | Yes (authoritative, non-recursive; opt-in via the `doh` config section) |
| CNAME Flattening (external targets) | No           | No         |
| In-bailiwick CNAME Flattening      | No            | Planned    |
| CNAME chain collapsing in responses | No           | Yes (opt-in per alias group, default off) |
| Dynamic Update                     | Yes           | No         |
| Recursion                          | Configurable  | Always off |

!!! note "Project status"
    ShadowDNS is currently in the v0.x experimental stage and has not been deployed to production. Before switching production traffic over, the plan is to complete integration testing with a production-scale dataset.

## Next Steps

- [Quick Start](getting-started.md) — the shortest path from build to launch
- [Installation](installation.md) — source builds, `.deb` packages, and the official GHCR container image
- [How Zone Aliasing Works](guides/zone-aliasing.md) — the query processing pipeline and rewrite rules
- [Migrating from BIND](migration.md) — the four-phase cutover procedure and rollback strategy
