# Compare ShadowDNS versions locally on synthetic workloads

Perf-Guard compares two native ShadowDNS binaries on the same host, one at a time, with the same versioned synthetic dataset and query workload. This gives contributors a repeatable comparison without private infrastructure or production data, at the cost of measuring a model rather than live traffic. GitHub Actions reports performance for reference only: a change in runner resources can look like a regression.

## Interpreting paired results

For each scenario, take the median of the candidate's relative changes against the baseline within each round. This keeps adjacent measurements paired instead of comparing medians from potentially different rounds. The standard run limits server Go parallelism to half the available CPUs by default and records the effective setting; this does not isolate CPU cores.

Retain inconclusive results without automatic retries. A maintainer may explicitly accept a known regression for delivery, but that decision does not change the recorded failure.

## Consequences

- Standalone and alias configurations represent the same logical records. The generator supplies only necessary backup data in alias mode, so the comparison measures serving equivalent answers rather than cleaning up a migration.
- The load generator shares the host with ShadowDNS. A client bottleneck cannot establish server capacity, and a local result is not a production capacity guarantee.
- A performance delta alone does not fail CI. Invalid answers and failed measurements are distinct from performance deltas.
