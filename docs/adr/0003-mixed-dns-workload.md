# Mix resolution scenarios, not query types

The mixed workload sends A queries for names that exercise different resolution paths. dnspyre applies one ECS prefix per process and repeats each selected type for every name. One process per view avoids multiplying local load generators by both view and query type, at the cost of measuring other types separately.

## Consequences

- The reference mix is 30% direct A, 35% single-hop CNAME to A, 15% multi-hop CNAME, 10% NXDOMAIN, 5% NODATA and 5% wildcard. These are synthetic workload weights, not observed traffic.
- Check representative answers before and after the timed interval. During it, use aggregate response codes, I/O errors and view counts rather than per-request logging. This reduces measurement overhead but cannot certify every answer.
- Compute combined latency percentiles from histogram counts with matching bucket boundaries, not from per-process percentiles. Report I/O errors separately from response latency.
- A requested send rate is not a measurement. If a step misses its delivery target and the bottleneck is unknown, report the last verified lower bound, not a server ceiling.
