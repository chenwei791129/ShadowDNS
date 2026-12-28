# How Zone Aliasing Works

Zone aliasing is the core mechanism of ShadowDNS: the root domain is fully loaded into memory, a backup domain is just a pointer to the root, and at query time, in-bailiwick rewriting produces on the fly a response that "looks like a complete backup zone". This page describes the four stages of the query processing pipeline and the rewrite rules.

## Query Processing Pipeline

```text
Client query
     |
     v
[ View Matcher ]
     |   Evaluates match-clients rules (GeoIP country, GeoIP ASN,
     |   IP/CIDR, any) in declaration order. First match wins,
     |   returning the view name.
     |
     v
[ Alias Resolver ]
     |   Checks whether the queried zone is a backup alias. If so,
     |   rewrites the query name from backup.domain to root.domain
     |   before the lookup, and records the original backup name
     |   for use in the response.
     |
     v
[ Zone Lookup ]
     |   Looks up the matching owner entry in the selected view's
     |   in-memory zone tree (map[ownerName][]RR), O(1) per owner name.
     |   On no exact hit, attempts wildcard matching: strips labels
     |   left to right, level by level, until a `*.<parent>` entry
     |   is found, or an existing name blocks it (see below).
     |
     v
[ In-Bailiwick Rewrite ]
     |   Rewrites the owner name back to the backup domain. For RDATA
     |   fields containing DNS names (CNAME, NS, MX, SRV, SOA, HTTPS,
     |   SVCB, DNAME, and more — see the covered-type list below):
     |   if the target points inside the root zone, it is rewritten to
     |   the backup zone; targets pointing elsewhere (e.g., third-party
     |   CDN hostnames) are left unchanged. Name-bearing record types
     |   outside the covered list are withheld from backup answers.
     |
     v
Response sent to client
```

## Stage Details

### View Matcher

Each view's `match-clients` block is compiled at startup into an ordered slice of rules. Rules are evaluated left to right; the first rule matching the client's source IP determines the view, and if no view matches, the response is REFUSED. GeoIP lookups use memory-mapped MaxMind mmdb files. Each SIGHUP reload reopens them, so monthly updates take effect without a restart.

### Alias Resolver

At query time, the resolver performs a **longest-suffix match** against the alias map (built at startup from the `aliases` section of `shadowdns.yaml`). A backup zone entry is a thin pointer — the resolver strips the backup suffix, substitutes the root suffix, and hands the rewritten name to the zone lookup. The original backup name is retained so the rewrite stage can restore it.

### Zone Lookup

Zone data is stored as `map[viewName]map[zoneName]*Zone`, with each `Zone` holding a `map[ownerName][]dns.RR`. All structures are read-only after startup, so the read path requires no locking.

If an exact match returns no records, ShadowDNS removes one DNS label at a time and checks the map for `*.<parent>`. In zones served from their own data it follows RFC 4592: a queried name that exists gets no wildcard answer, and the search stops at the first parent that exists. A name exists if it or any name below it has records of any type.

Backup zones deliberately use a looser rule. A queried name gets no wildcard answer if it has A, AAAA or CNAME records in the root zone or as backup overrides. Only a parent with records of its own in the root zone stops the search. Many hostnames listed only in a backup zone file rely on a root zone wildcard to avoid NXDOMAIN. A secondary that receives the backup zone by AXFR may return NXDOMAIN or NODATA where ShadowDNS gives a wildcard answer.

ShadowDNS supports CNAME wildcard synthesis and rewrites the owner name in the response.

Unless [CNAME chain collapsing](cname-chain-collapsing.md) is on, a CNAME is followed only within the same zone, for at most 8 CNAME records. When the target is in another zone, the answer contains only the CNAME, even if ShadowDNS also serves that zone.

For queries of types other than CNAME, if the last target is in the zone but has no record of the queried type, the reply contains the CNAMEs and the zone's SOA, and its status is NXDOMAIN if the target does not exist. Resolvers can then cache the negative answer (RFC 2308). The reply contains only the CNAMEs if a query for the target could still get an answer: after 8 CNAME records, below a delegation, or for an [ephemeral TXT record](../ephemeral-api.md).

ShadowDNS stores overrides from the backup zone file separately. TXT, MX and SRV overrides replace the root's entire record set for the same name and type, including at wildcard names.

A, AAAA and CNAME records are overrides in three cases:

- The root zone has no such records at the name and the backup's destination differs from the answer without those records, usually a wildcard. ShadowDNS follows CNAMEs on both sides and compares the final addresses or external name. To save memory, it skips records with the same destination unless a wildcard's CNAME chain depends on that name or wildcard. Skipping them preserves the IPv4 and IPv6 addresses, but the reply may omit CNAMEs and queries for other types may get the wildcard's records.
- Both zone files have such records at the same name, including a wildcard name, and they differ. ShadowDNS compares them after rewriting the root's names, and ignores TTLs. The backup's records then replace the root's A, AAAA and CNAME records together: if the backup has only an A record, AAAA queries get NODATA even if the root has an AAAA record.
- A CNAME is at a non-wildcard name with a label starting with `_`, such as `selector._domainkey`, whether or not the root has the name.

A backup CNAME replaces all root records at its name, in both queries and AXFR. A CNAME chain uses all overrides at every name it reaches: if `www` is a CNAME to the apex, it follows the backup's own apex address.

!!! warning "Change both files"
    If you change an A, AAAA or CNAME record in the root zone file but not in the backup zone file, the records differ and the backup zone keeps its old value.

### In-Bailiwick Rewrite

These rules apply to records inherited from the root zone; overrides are answered as written. They are deliberately conservative:

| Target | Rewrite behavior |
|------|----------|
| Owner name | Always rewritten (in-bailiwick by definition) |
| DNS names in RDATA of the covered record types | Rewritten only when pointing inside the root zone — ensuring the rewritten name can also be resolved correctly through the same alias mechanism |
| RDATA names pointing externally (e.g., third-party CDN hostnames) | Left unchanged |
| A / AAAA | Carry IP addresses; never rewritten |
| TXT | RDATA is treated as opaque data; never rewritten — even if the content string happens to equal the root domain name |
| Name-bearing record types outside the covered list | Withheld from backup-zone answers (see below) |

The **covered record types** — those whose RDATA name fields are rewritten — are:
`CNAME` (target), `NS`, `MX`, `PTR`, `SRV` (target), `SOA` (MNAME/RNAME), `HTTPS` (target), `SVCB` (target), `DNAME` (target), `NAPTR` (replacement), `RP` (mbox/txt), `KX` (exchanger), `AFSDB` (hostname), `PX` (map822/mapx400), and `RT` (host).

### Withholding of Uncovered Name-Bearing Types

A record type that carries a domain name in its RDATA but is **not** in the covered list (for example DNSSEC records such as `RRSIG` or `NSEC`, or the legacy mailbox types) is never emitted in a backup-zone answer: emitting it would expose the root domain in the RDATA while the owner name already says backup — leaking the very origin the alias is meant to hide. Instead, the record is **withheld**: the query gets an empty NODATA answer for that name and type (never NXDOMAIN, never SERVFAIL), a warning naming the withheld record type and owner is logged, and all other records in the zone are served normally. Whether a type is name-bearing is derived from the record type's RDATA metadata, so the protection is fail-closed — any future name-bearing type is withheld by default until it is explicitly added to the covered list. The same rule applies to synthesized alias zone transfers (AXFR); note that when a name exists in the root zone only through withheld record types and has no backup override, the transferred zone omits that name entirely, so a secondary answers NXDOMAIN for it while ShadowDNS itself answers NODATA.

## SOA Inheritance and Zone Transfers

- A backup zone's SOA is inherited from the root zone (the serial follows the root), so slaves can detect changes correctly.
- AXFR (full zone transfer over TCP) is supported for both root zones and alias zones; existing BIND slaves require no changes.
- An IXFR request over TCP receives a full AXFR. AXFR and IXFR over UDP are refused. The secondary must be listed in `allow-transfer` and match a view, and it receives that view's copy of the zone.
- After startup and every successful reload, ShadowDNS sends NOTIFY to the name servers in each **root** zone's apex NS records, except the primary named in its SOA, even if the zone is unchanged. Disable it with `--no-notify` or `options { notify no; };`. Backup zones do not send NOTIFY; their secondaries check the serial at the next SOA refresh. After changing only backup overrides, raise the root zone's serial, or secondaries will not see the change.
- NOTIFY target addresses come **only from A and AAAA records in the same zone**. A name server without one is skipped with a DEBUG log. Failed messages are retried after 1, 2 and 4 seconds, up to 10 seconds in total.

!!! warning "Known AXFR limitations"
    - If the backup zone inherits a CNAME from the root zone, TXT, MX and SRV overrides at that name appear in query answers but not in AXFR. A CNAME cannot coexist with other records at the same name. ShadowDNS logs one WARN per omitted name and type.

## Configuration Example

```yaml
# shadowdns.yaml
aliases:
  example.com:                # root: fully loaded into memory
    members:
      - backup.example.com    # backup: a pointer to example.com
      - mirror.example.com
```

An A query for `www.backup.example.com` returns exactly the same response as if "a complete `backup.example.com` zone had been loaded" — but only a single copy of the `example.com` authoritative data exists in memory.

For the complete rules governing aliases (uniqueness, self-alias prohibition, override record type restrictions), see [shadowdns.yaml](../configuration/shadowdns-yaml.md).
