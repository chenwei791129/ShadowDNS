# named.conf Compatibility

ShadowDNS reads your existing BIND `named.conf` directly — no format conversion needed. This page covers the supported directive scope, view matching semantics, RRL and query logging configuration, the tiered tolerance contract, and the directives that are rejected.

## Tiered tolerance contract

ShadowDNS is a **drop-in** reader of a BIND `named.conf`: it loads any syntactically valid configuration and reacts to each construct at one of four tiers, so the behavior is predictable rather than discovered by trial. The governing principle is **fail-closed** — when ShadowDNS cannot evaluate an access rule, it treats the rule in the restrictive direction, with [one exception](#fail-closed-doctrine).

| Tier | What ShadowDNS does | Representative constructs |
|------|---------------------|---------------------------|
| **Silent** (DEBUG / no log) | Consumes and ignores the construct without operator-visible noise | Unrecognized non-access-control, non-control-plane directives at top level or view scope (`masters`, `dnssec-enable`, …); access-control directives inside a `zone` block (skipped, still not enforced); query logging disabled via a built-in channel (`default_syslog`, `null`, …) |
| **INFO** | Skips and logs once at INFO — informational, usually no action required | Recursion-family directives (`recursion`, `forwarders`, `dnssec-validation`); a zone whose `type` is not `master`, including the synonym `primary` (dropped, `file` never opened; change `primary` to `master` to serve the zone) |
| **WARN** | Skips/drops and logs at WARN — review recommended | Access-control directives at **top level or view scope** (`allow-query`, `allow-recursion`, `allow-transfer`, `allow-update`, `allow-notify`, `blackhole`) with a "does not enforce" message; control-plane / security directives ShadowDNS does not implement (`controls`, `key`, `server`, `statistics-channels`, `trusted-keys`, `managed-keys`, `trust-anchors`) with a "has no effect" message; an unknown `match-clients` token (dropped, fail-closed); an undefined or cyclic `acl` reference (fail-closed); an `acl` defined with a reserved built-in name (`any`/`none`/`localhost`/`localnets`, ignored — references resolve to the built-in); a directive that is a one-edit misspelling of a structural keyword (`view`, `zone`, `options`, …), skipped with a suggested correction; a duplicate `acl` / `options` / top-level-zone name (last wins); an unsupported `listen-on` token; `qps-scale` and a view-scope `rate-limit`; a non-last `any` view |
| **fail-closed (fatal)** | Aborts startup with an error, citing the file and line when known | Genuine syntax errors (unbalanced brace, missing `;`, unterminated block); a malformed `geoip asnum` value (no leading `AS<number>`); a `geoip country` code that is not a 2-letter ISO 3166-1 code; `geoip-directory` unset while a view uses `geoip` rules; mixing `view` blocks with top-level zones; anything other than an IP or CIDR in options-scope `allow-transfer` or `exempt-clients`; an `include` cycle; a root zone without an SOA record |

In `options`, ShadowDNS logs unrecognized directives at WARN (`unknown option in options block`) and skips them. These include `forwarders`, `dnssec-validation`, `dnssec-enable` and `allow-query`. The Silent and INFO tiers above apply at top level or view scope. If there are multiple `options` blocks, the last replaces all earlier blocks without merging them.

### Fail-closed doctrine

The fail-closed doctrine governs the WARN tier specifically: when an access-control element of a `match-clients` list (or an `acl` body) cannot be evaluated — an unknown token, a reference to an undefined named ACL, or a reference cycle — a **positive** element is dropped and treated as **never-matching**, never as **match-all**. A **negated** unevaluable element (e.g. `!undefined-acl`) is instead replaced by a marker that rejects every client reaching that position: dropping it outright would let a following `any` match everyone. Elements before it still apply. The same replacement applies to a **negated reference whose acl resolves to an empty list** — whether that acl was declared empty or emptied because its own members were dropped fail-closed — since a silently discarded exclusion would likewise widen the list. A view built entirely from unevaluable elements therefore serves nothing rather than matching everyone.

!!! warning "Broken rules inside an exclusion can widen access"
    The rejecting marker protects only the list it is in. A broken rule inside a negated ACL or nested group can shrink that exclusion. If `acl "blocked"` contains one valid address and one misspelled name, `! blocked; any;` still excludes the valid address, but admits the clients the misspelled name was meant to exclude. Resolve every WARN about an `acl` reference before relying on an exclusion.

The one access-control directive ShadowDNS **does** enforce is **options-scope `allow-transfer`**, which is the AXFR ACL (see [Migrating from BIND](../migration.md#access-control-model-differences) for the scope distinction). View- or zone-scope `allow-*` directives fall into the WARN tier above and are not enforced.

## Supported options directives

The `options` block supports: `directory`, `geoip-directory`, `listen-on`, `listen-on-v6`, `allow-transfer`, `recursion`, `minimal-responses`, `version`, `hostname`, `transfer-format`, `notify`, `pid-file`, `rate-limit`.

`recursion`, `minimal-responses`, `version`, `hostname` and `transfer-format` are accepted but have no effect. Recursion is always off, responses are always minimal, and every CHAOS-class query, including `version.bind` and `hostname.bind`, is answered with REFUSED.

`geoip-directory` is required **only when geo rules are used**: if any view's `match-clients` contains `geoip country` / `geoip asnum` rules, it must be set, and a config violating this fails at startup with an error naming the first offending view. When set (even without geo rules), the mmdb files are loaded and validated as usual; an absent `geoip-directory` and an empty one (`geoip-directory "";`) are equivalent and count as unset. See [GeoIP Databases](geoip.md) for details.

### allow-transfer

Only IP addresses and CIDR prefixes are accepted. `any`, `none`, `localhost`, named ACLs, `!` and `key` stop startup with an error such as `allow-transfer: invalid IP or CIDR "none"`. To deny all zone transfers, omit the directive or leave the list empty.

### pid-file

`pid-file "<path>";` tells ShadowDNS where to write its process ID. Without it, ShadowDNS writes no file and `shadowdns reload` cannot find the server. ShadowDNS writes the file after binding the listeners and removes it on normal exit. If the write fails, the server logs a WARN and keeps running.

### listen-on (IPv4)

- Supports `listen-on { any; };` and explicit IPv4 address lists, binding each address individually. `any` excludes link-local addresses (`169.254.0.0/16`); list them explicitly if needed.
- If an individual address fails to bind (e.g. a `127.0.0.x` alias occupied by `systemd-resolved`), it is logged as WARN and skipped; as long as at least one listener binds successfully, the server can start.
- The precedence rules between the `--listen` flag and `listen-on` are detailed in [Migrating from BIND](../migration.md).

### listen-on-v6 (IPv6)

- Same per-address binding model as IPv4.
- Supported tokens: `any` (enumerates local IPv6 interface addresses, excluding link-local `fe80::/10` which requires a zone index, but including loopback `::1`), `none`, and explicit IPv6 address literals (e.g. `2001:db8::1`).
- IPv6 is **opt-in**: without a `listen-on-v6` block no IPv6 listener is opened, so IPv4-only deployments are unaffected.
- ShadowDNS logs unsupported tokens inside the braces (IPv4 literals, `!addr` exclusions, ACL names) at WARN and skips them without aborting startup.
- In both directives, `port N` before the braces and a space after `!` (`! 192.0.2.1`) are syntax errors that stop startup.

## Views and match-clients

```text
view "<name>" {
    match-clients { ... };
    ...
};
```

- Uses **first-match** semantics (same as BIND): the address-match-list is evaluated in declaration order, and the **first element that matches** the client decides the outcome — a positive element selects the view, while a negated element (`!`) that matches **rejects** the view (evaluation falls through to the next view). If no element matches, the view is not selected.
- When no view matches, the response is **REFUSED**.
- Supported element forms:

| Element | Example | Matches |
|----------|------|------|
| GeoIP country | `geoip country TW` | the geo lookup address's country |
| GeoIP ASN | `geoip asnum "AS64500 Example ISP"` | the geo lookup address's AS number |
| Single IPv4 address | `192.0.2.10` | the source IP |
| IPv4 CIDR | `198.51.100.0/24` | the source IP |
| Named acl reference | `internal` | whatever the referenced `acl` matches |
| Nested group | `{ 192.0.2.0/24; 198.51.100.0/24; }` | the group's own ordered list |
| Negation | `! 192.0.2.0/24` | inverts: a matching client is **rejected** |
| `any` | `any` | every client (catch-all) |
| `none` | `none` | no client |
| `localhost` | `localhost` | the server's own addresses |
| `localnets` | `localnets` | the networks attached to the server's interfaces |

GeoIP country/ASN elements are evaluated against the geo lookup address (the [ECS](../guides/ecs.md)-derived address when present, otherwise the source IP); every address element is evaluated against the transport source IP, so a forged ECS address can never satisfy an IP or CIDR rule. A named acl follows the elements it contains: do not put `geoip` rules in an acl used for access control.

!!! warning "The `any` view must be declared last"
    A view whose `match-clients` contains `any;` matches **all** clients. If it precedes more specific views (such as GeoIP views), those will never be evaluated. ShadowDNS logs a WARN at startup when `any` is used by a view that is not the last one, but does not block startup.

!!! warning "ASN description string format"
    The `geoip asnum` string must match the `"AS<number> <description>"` format (the parsing rule is `^AS(\d+)\s`); the description text is ignored. A string not starting with `AS` + digits + whitespace (e.g. `"64500"` missing the `AS` prefix) causes startup failure.

!!! warning "Country code format"
    The `geoip country` code must be a 2-letter ISO 3166-1 alpha-2 code (e.g. `TW`, `US`); it is matched case-insensitively. A code that is not exactly two letters (e.g. `usa`, a digit, a CIDR) causes startup failure rather than degrading to a rule that silently never matches.

### Named ACLs

Define a reusable client group with a top-level `acl` block, then reference it by name from any view's `match-clients` (or from another `acl`):

```text
acl "internal" {
    10.0.0.0/8;
    192.0.2.0/24;
};

view "internal" {
    match-clients { internal; };
    // ...
};

view "external" {
    match-clients { ! internal; any; };   // everyone except internal
    // ...
};
```

- An `acl` body uses the **same element grammar** as `match-clients` — including `geoip` rules, `!` negation, nested groups, the built-in ACLs, and references to other named ACLs.
- A reference resolves to the named acl's list and is evaluated recursively; a leading `!` negates the whole reference.
- **Undefined references are fail-closed:** a positive reference to a name with no `acl` definition is dropped with a WARN and never matches — the enclosing view serves nothing rather than matching everyone. A *negated* undefined reference (`!name`) is replaced by a rejecting marker instead of being dropped, so the exclusion it expressed cannot silently widen access. A negated reference whose acl resolves to an **empty** list (declared empty, or emptied because its members were themselves dropped) is replaced the same way, for the same reason.
- A reference **cycle** (`a` → `b` → `a`) is broken with a WARN.
- A **duplicate** `acl` name keeps the **last** definition and logs a WARN.

!!! note "`localhost` / `localnets` are resolved at load time"
    The `localhost` (the server's own addresses) and `localnets` (the directly attached networks) built-ins are expanded from the host's network interfaces when the configuration is loaded, and re-enumerated on each reload.

## Viewless configurations (implicit `_default` view)

ShadowDNS does not require any `view` block. You can declare zones at the top level — outside every `view` block — directly in `named.conf` or any of its `include` files.

On Debian/Ubuntu the configuration is conventionally split across the `named.conf` / `named.conf.options` / `named.conf.local` include layout. The top-level `named.conf` just pulls in the other two:

```text
// named.conf
include "named.conf.options";
include "named.conf.local";
```

```text
// named.conf.options
options {
    directory   "/etc/bind";
    listen-on   { any; };
    recursion   no;
};
```

```text
// named.conf.local
zone "example.com" {
    type master;
    file "db.example.com";
};

zone "example.net" {
    type master;
    file "db.example.net";
};
```

The `directory "/etc/bind"` here is Debian-idiomatic (authoritative zone files alongside the config).

A top-level zone body follows the **exact same rules** as a zone inside a view: only `type master` is supported, and a relative `file` path keeps the same resolution semantics used during parsing.

ShadowDNS resolves relative zone `file` paths against `options.directory` after loading all files, so declaration order does not matter. Relative paths in `logging{}` use `options.directory` only if `options` comes first.

### How the `_default` view is synthesized

When the whole configuration (including every `include`) contains **no `view` block** but has **at least one top-level zone**, ShadowDNS synthesizes a view named `_default`:

- Its `match-clients` is equivalent to `{ any; }` — it matches every source IP.
- It contains all top-level zones, in declaration order.

This mirrors BIND's behavior when no views are configured.

### No GeoIP required

The synthesized `_default` view holds only an `any` rule and **no geo rules**, so a viewless configuration never needs `geoip-directory` and never needs any mmdb file. This is the conditional-requirement behavior described in [GeoIP Databases](geoip.md#running-without-geoip).

### Mixing views and top-level zones is a startup error

If the configuration contains **any `view` block** *and* **any top-level zone** — regardless of declaration order, and regardless of which files they are spread across — ShadowDNS fails to start with a fatal error. The message names the first top-level zone (its name, source file path, and line number). This mirrors BIND's rule that once views are used, every zone must live inside a view.

### Duplicate top-level zone names

Duplicate top-level zone names are **not fatal** — every entry is retained. During synthesis, ShadowDNS emits one Warn per duplicated name, listing the location of every declaration of that name and noting that the **last declaration wins** at serving time.

!!! warning "Two surface differences when migrating from a viewless BIND"
    - **Query log:** each line carries a `view _default:` clause, whereas a viewless BIND query log has no view clause. Downstream log parsers must account for this extra field.
    - **Prometheus metrics:** the view label takes the value `_default`.

## Response Rate Limiting (RRL)

RRL is configured through the BIND-compatible `rate-limit { ... }` block, and is **only supported inside the global `options`** — placing it inside a `view` block is warned about and ignored (v1 does not support per-view rate limiting).

RRL applies only to **UDP responses**; TCP responses are never rate-limited.

ShadowDNS tracks each limit by account. An account combines the client prefix, response category and name: the query name for ordinary answers, the wildcard owner for wildcard answers, or the zone origin for NXDOMAIN and NODATA. Errors share one account per prefix. Each account starts with `window` × rate responses. It replenishes at the configured rate each second, so short bursts can exceed the per-second limit.

| Sub-option | Default | Description |
|--------|------|------|
| `responses-per-second` | `0` (unlimited) | Limit for ordinary answers |
| `referrals-per-second` | `responses-per-second` | Parsed only for BIND compatibility; never triggers, because ShadowDNS issues no referrals |
| `nodata-per-second` | `responses-per-second` | Limit for NODATA responses |
| `nxdomains-per-second` | `responses-per-second` | Limit for NXDOMAIN responses |
| `errors-per-second` | `responses-per-second` | Limit for error responses (SERVFAIL, REFUSED, etc.) |
| `all-per-second` | `0` (unlimited) | Combined limit per client prefix across all categories |
| `window` | `15` | Tracking window in seconds (1–3600) |
| `slip` | `2` | How often to truncate excess responses (TC=1) instead of dropping them so resolvers can retry over TCP (0–10): `0` never, `1` always, `n` one in every `n` starting with the first |
| `ipv4-prefix-length` | `24` | IPv4 prefix length for client grouping |
| `ipv6-prefix-length` | `56` | IPv6 prefix length for client grouping |
| `exempt-clients` | empty | IP addresses and CIDR prefixes exempt from rate limiting; other tokens stop startup |
| `log-only` | `no` | Trial mode: responses are sent normally, and limited responses are counted only in [metrics](../operations/monitoring.md#rate-limiting-metrics), not in the log |
| `max-table-size` | `20000` | Approximate limit on tracked accounts |
| `min-table-size` | `500` | Space reserved at start, in accounts; startup fails if it exceeds `max-table-size` |

A successful reload resets all accounts.

`qps-scale` is **not supported**; it is warned about and ignored.

## Query logging (BIND format)

ShadowDNS parses the standard `logging{}` block (`channel` settings `file`, `severity` and `print-*`, plus `category queries`). It writes one line per view-matched query in BIND's queries-category format, so existing log parsers keep working.

- Rotation is delegated to logrotate + SIGUSR1; BIND's built-in `versions`/`size` parameters are warned about and ignored.
- SIGUSR1 reopens the query log file along with `--log-file`.
- A SIGHUP reload re-applies `logging{}` changes: modifications to the path and `print-*` options take effect without a restart.
- Only `logging{}` in the root `named.conf` takes effect. In an included file, the block must still be valid, but it is not applied, and a WARN says so if it would have enabled query logging.

### When query logging is active

`category queries` must name a channel with a `file` destination. If it names several channels, the first declared one decides: a file channel is used and the rest are ignored; any other kind turns query logging off. Query logging stays off, and the server still starts, when:

- there is no `category queries`, or the deciding channel is `null` or another built-in channel;
- that channel writes to `syslog` or `stderr` (WARN); or
- its `severity` is `notice`, `warning`, `error` or `critical` (WARN).

`print-time` defaults to `yes` and also accepts `no`, `local`, `iso8601` and `iso8601-utc`. `print-category` and `print-severity` default to `no`. The `query_log` field of the `--dry-run` summary shows whether logging is on, or why it is off.

ShadowDNS creates the file with mode `0640`. If it cannot open the file, startup fails or, on reload, ShadowDNS keeps the previous state and reports failure.

!!! warning "`--dry-run` also creates the query log file"
    Run it as the service user. A file created by root can stop the service from opening its own log.

### Line format

With every `print-*` option on:

```text
<time> queries: info: client @0x<hex> <ip>#<port> (<qname>): view <view>: query: <qname> <class> <type> <flags> (<local-ip>)
```

- The flags are `+` or `-` (recursion desired), then `E(<version>)` (EDNS), `T` (TCP), `D` (DNSSEC OK), `C` (checking disabled) and `K` (cookie). BIND's `S` and `V` are never written. DoH queries also show `T`.
- `@0x<hex>` is a sequence number, not a BIND client object address.
- ShadowDNS logs a query when it matches a view, even if no zone matches and the response is REFUSED. It does not log queries that match no view, CHAOS queries, malformed queries or transfers denied by `allow-transfer`.

## Directive handling summary

Every BIND directive ShadowDNS encounters resolves to one of the four tiers in the [Tiered tolerance contract](#tiered-tolerance-contract). The table below summarizes the cases operators ask about most:

| Directive | Tier | Behavior |
|------|------|------|
| `type primary`, `type slave`, `type forward` zones | INFO | Skips the zone without opening its `file` and continues loading. Use `type master` instead of `type primary` |
| `allow-update`, `allow-notify`, `blackhole` | WARN | Skipped and logged as not enforced |
| `allow-query` / `allow-recursion` / `allow-transfer` at **view scope** | WARN | Skipped and logged as not enforced; the same directives inside a `zone` block are skipped silently — neither scope is enforced (see [access-control model](../migration.md#access-control-model-differences)) |
| `controls`, `key`, `server`, `statistics-channels`, `trusted-keys` | WARN | Skipped and logged as having no effect (ShadowDNS does not implement these control-plane / security features) |
| `dnssec-enable` at top level or view scope | Silent | Skipped without warning |
| `recursion`, `forwarders`, `dnssec-validation` at top level or view scope | INFO | Skipped; ShadowDNS is authoritative-only |
| `rate-limit` inside a view | WARN | Skipped; RRL is supported only at `options` scope |
| `qps-scale` | WARN | Skipped; load-adaptive scaling is not implemented |
| Unbalanced brace / missing `;` / unterminated block | fail-closed | Startup aborts citing the file and line |
| `geoip asnum` without a leading `AS<number>` | fail-closed | Startup aborts |
| `geoip country` code that is not a 2-letter ISO 3166-1 code | fail-closed | Startup aborts |
| `view` blocks mixed with top-level zones | fail-closed | Startup aborts naming the first top-level zone |

Recursion is always off (`recursion no` is always in effect); ShadowDNS is a purely authoritative server. **Options-scope `allow-transfer` is the one access-control directive ShadowDNS does enforce** — it is the AXFR ACL (see [Migrating from BIND](../migration.md#access-control-model-differences)).

## Example

On Debian/Ubuntu the configuration is split across the include layout. The top-level `named.conf` only wires the pieces together:

```text
// named.conf
include "named.conf.options";
include "named.conf.local";
```

`named.conf.options` holds the global `options` block. Keep `logging` in `named.conf` itself, because it is ignored in included files:

```text
// named.conf.options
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

`named.conf.local` holds the `view` blocks and their zones. Split-horizon zones that share a name across views use the `db.<zone>-<view>` hyphen naming convention so each view's copy lives in its own file:

```text
// named.conf.local
view "th" {
    match-clients { geoip country TH; };
    zone "example.com" {
        type master;
        file "db.example.com-th";
    };
};

view "other" {
    match-clients { any; };
    zone "example.com" {
        type master;
        file "db.example.com-other";
    };
};
```

The `directory "/etc/bind"` here is Debian-idiomatic (authoritative zone files alongside the config). A zone that exists in only one view needs no view suffix — use plain `db.<zone>`, e.g. `db.include-test.example`.

## Zone file format

Zone files use the RFC 1035 master file format (`$TTL`, `$ORIGIN`, `@`, multi-line `(...)`, `;` comments) and support the `$INCLUDE` / `$include` directive (both bare paths and BIND-style double-quoted paths; directive names are case-insensitive), also inside included fragments. Limitation: the path itself **must not contain whitespace**; quoting does not work around this. Write names in these cases differently, or the zone fails to load:

- An origin given to `$ORIGIN` or `$INCLUDE` that is also a class or record type name, such as `$ORIGIN in`: use the absolute name, `$ORIGIN in.example.com.`.
- A name with a label that ends with an escaped dot, such as `foo\.`: not supported.
- A label with so many `\DDD` escapes that its text exceeds 63 characters: use plain characters, or shorter escapes such as `\ ` for a space.

Other loading rules:

- A root zone needs an SOA record, which belongs at its apex. Without any SOA record, startup fails, or a reload fails and the previous state is kept.
- Records outside the zone are skipped with the warning `ignoring out-of-zone data`; the rest of the zone is served.
- The TTL of a negative answer (NXDOMAIN or NODATA) is the lower of the SOA record's TTL and its minimum field.
