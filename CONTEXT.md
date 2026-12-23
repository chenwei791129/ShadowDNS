# ShadowDNS

ShadowDNS serves authoritative DNS answers that can vary by view. Its performance benchmarks compare versions against the same DNS workload.

## Language

### View selection

**View**:
A set of zones and answers selected for a query by client matching rules. The same zone name can have different records in different views.

**Default view**:
The implicit view that holds every zone when the configuration declares no views.
_Avoid_: Default view for a declared catch-all view

**Geo rule**:
A client matching rule based on country or network operator (ASN). It steers clients to suitable answers and does not protect a view.

**Access rule**:
A client matching rule based on the client's real source address. It can restrict who reaches a view.
_Avoid_: Geo rule when describing access control

### Zone aliasing

**Root zone**:
A zone that supplies its own records and may supply records to backup zones. In ShadowDNS, a root zone need not be the DNS root (`.`).
_Avoid_: Primary zone when describing an alias relationship

**Backup zone**:
An alternate zone name whose answers derive from a root zone, subject to backup-specific overrides.
_Avoid_: Secondary zone, replica

**Alias group**:
One root zone and its associated backup zones.

**Backup override**:
A record supplied by a backup zone in place of the corresponding data from its root zone.

**Withheld record**:
A root zone record omitted from backup answers because it cannot be safely renamed and would expose the root zone.
_Avoid_: Missing record

### Answers

**Ephemeral record**:
A short-lived TXT record written through the API rather than supplied by a zone file.
_Avoid_: Dynamic update

**CNAME chain collapsing**:
Omitting intermediate names in an in-zone CNAME chain so clients see only the queried name and the final result.
_Avoid_: CNAME flattening

### Performance comparisons

**Logical record**:
A record in the intended DNS data for a particular zone and view, whether supplied directly or through aliasing.
_Avoid_: Loaded record

**Source record**:
A record explicitly present in the input for a zone and view after expanding includes. A record shared across views contributes to each view's input.

**Dataset profile**:
A reproducible description of the scale and distribution of synthetic DNS data. Its record count refers to logical records across all zones and views, not the number of records read from the source.
_Avoid_: Query mix

**Resolution scenario**:
The DNS behavior exercised by a query, such as following a CNAME chain or returning NODATA. Queries of the same type can exercise different scenarios.
_Avoid_: Query type when referring to a resolution path

**Query mix**:
The relative frequencies of query scenarios in a workload. Record counts alone do not determine these frequencies.

**Mixed workload**:
A mix of resolution scenarios exercised by A queries across views. An expected negative answer is a valid outcome, not a missing response.

**Target QPS**:
The requested query rate across all clients. The rate actually sent can be lower.

**Sustainable QPS**:
The highest measured successful response rate at a load step that meets the delivery, latency and error criteria throughout the measurement interval. It is a demonstrated lower bound, not necessarily the server limit.
_Avoid_: Peak QPS, offered QPS

**A/A calibration**:
A comparison of the same ShadowDNS build against itself under the same workload. It measures how much variation a performance gate can see without a code change.

**Paired change**:
The relative change in one metric from baseline to candidate within the same round and query scenario.
_Avoid_: Change between independent medians

**Inconclusive comparison**:
A comparison that cannot establish whether performance regressed. It is neither a passing result nor evidence of a regression.

**Perf-Guard**:
The local comparison of a candidate against a baseline used to decide whether a change meets ShadowDNS performance requirements.
_Avoid_: CI benchmark
