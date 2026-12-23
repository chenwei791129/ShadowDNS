# Native Benchmark

The native benchmark starts a ShadowDNS binary on your own machine, sends it synthetic DNS queries, and writes a report. Use it to answer questions such as "how fast does this build start?", "how many queries per second can it demonstrably answer here?" and "what happens to traffic during a reload?".

It needs no private data, no container and no root access. Everything runs on the loopback interface with data generated from a fixed seed.

| You want to | Use |
|---|---|
| Check that a configuration loads, without serving traffic | [Startup Performance Benchmark](benchmark.md) (`--dry-run`) |
| Measure one build | This page |
| Decide whether a change made ShadowDNS slower | [Perf-Guard](perf-guard.md) |

!!! warning "Results describe this machine and this synthetic workload"
    The load generator shares the CPU and memory with ShadowDNS, and no network is involved. Do not read a result as a production capacity figure.

## Before you start

- Use Linux or macOS on amd64 or arm64.
- Install the Go version required by `go.mod` and `make`. Building the patched load generator also requires Bash and `patch`.
- Run commands from the repository root. The first run downloads Go modules, so it needs network access.
- Close other heavy programs, and run one benchmark at a time.

## Quick start

Measure startup with the default Small dataset:

```bash
make benchmark
```

Then try a short load test:

```bash
make benchmark SUITE=throughput PROFILE=tiny
```

`make benchmark` builds ShadowDNS, the benchmark runner and, for load tests, the load generator: dnspyre v3.12.0 with a small [end-of-run fix](#how-a-load-ends). When it finishes, it prints the result directory:

```text
Benchmark results: benchmark-results/throughput-1234567890
```

Open `report.html` in that directory with a browser. It is a single file and works offline.

## Choose a suite

Set the suite with `SUITE=` (Make) or `--suite` (CLI).

| Suite | Question it answers | Default load |
|---|---|---|
| `startup` (default) | How long until the first correct answer, and how much memory does startup use? | None |
| `throughput` | How many queries are answered, and how quickly? | `direct`, unlimited rate, 10s |
| `capacity` | What is the highest rate shown to meet the limits? | `mixed`, starts at 1,000 QPS, 30s per step |
| `reload` | What happens to traffic during a SIGHUP reload? | `mixed`, 1,000 QPS, 10s |
| `soak` | How do memory, GC and goroutines change over a long run? | `mixed`, 100 QPS, 1h |
| `all` | All of the above except `soak` | Each suite's own default |

All load suites default to UDP, 16 workers and a separate 1s warmup. The warmup is checked for wrong answers but is not part of the measurement.

`all` runs `startup`, `throughput`, `capacity`, then `reload` with 0%, 1% and 100% of the files changed. Three details matter:

- It generates a new dataset and starts a new server for every measurement, including every capacity step.
- An option such as `DURATION` or `RATE` applies to every load suite. `SCENARIO=direct` is rejected for profiles with more than one view, because `reload` then requires `mixed`.
- It stops at the first invalid measurement and keeps the completed ones in the report. Any other failure, such as a server that does not start, leaves no report at all.

## Choose a dataset

### Profile

The profile sets the size. Record counts cover all zones and views together.

| Profile | Zones | Views | Logical records | Source records, `alias` mode |
|---|---:|---:|---:|---:|
| `tiny` | 10 | 1 | 10,000 | 3,607 |
| `small` (default) | 100 | 3 | 300,000 | 40,011 |
| `medium` | 1,000 | 5 | 5,000,000 | 666,850 |
| `large` | 5,000 | 7 | 42,000,000 | 5,595,450 |
| `xlarge` | 10,000 | 7 | 84,000,000 | 11,190,900 |

- **Logical records** are the records the server can answer for, including those a backup zone derives from its root zone.
- **Source records** are the records actually written to the zone files.

Neither number tells you the memory use. Read the measured RSS instead. The benchmark does not check free memory or disk first and never switches to a smaller profile, so work up from `small`.

### Mode

| Mode | Zone files |
|---|---|
| `alias` (default) | Backup zones contain only their own TXT record and take the rest from the root zone. See [How Zone Aliasing Works](guides/zone-aliasing.md). |
| `standalone` | Every zone contains all of its records. Source records equal logical records. |

Both modes give the same answers to the same queries. In `standalone` mode the manifest counts every zone as a root.

### Seed

`SEED` defaults to 42. With the same generator version, the same profile, mode and seed produce the same files and the same `content_sha256`.

## Generate a dataset to inspect

You do not need this step to run a benchmark. `run` always generates its own temporary dataset and cannot take an existing one. Generate a dataset when you want to look at the input or load it yourself:

```bash
make benchmark-generate PROFILE=tiny
```

The default output directory is `benchmark-results/<profile>-<mode>-<seed>`; override it with `OUTPUT=`. The directory must be new or empty.

| Path | Content |
|---|---|
| `named.conf`, `shadowdns.yaml` | Server configuration |
| `zones/` | One file per zone and view |
| `geoip/` | Synthetic country and ASN databases |
| `queries/` | One name list per scenario |
| `manifest.json` | Profile, mode, seed, views, record counts and content hash |

Names use `example.test` and addresses come from documentation ranges. The configuration uses relative paths, so start ShadowDNS from inside the directory:

```bash
make build
cd benchmark-results/tiny-alias-42
"../../bin/shadowdns-$(go env GOOS)-$(go env GOARCH)" \
    --named-conf named.conf --config shadowdns.yaml --dry-run
```

As a guide to disk use, one macOS host needed about 3 MB for Small `alias`, 12 MB for Small `standalone` and 49 MB for Medium `alias`. Large and XLarge were not measured.

An interrupted or failed `generate` can leave a partial directory. Delete it before you try again.

## Choose the queries

### Scenario

| `SCENARIO` | Query | Expected answer |
|---|---|---|
| `direct` | A | An A record |
| `cname` | A | One CNAME, then an A record |
| `multi` | A | Two or three CNAMEs, then an A record |
| `nxdomain` | A | NXDOMAIN |
| `nodata` | A | NOERROR with no answer |
| `wildcard` | A | An A record from a wildcard |
| `aaaa`, `txt`, `mx`, `ns`, `soa` | The named type | A record of that type |
| `mixed` | A | The mix below |

`mixed` combines six scenarios in fixed proportions:

| Direct A | One CNAME | Several CNAMEs | NXDOMAIN | NODATA | Wildcard |
|---:|---:|---:|---:|---:|---:|
| 30% | 35% | 15% | 10% | 5% | 5% |

NXDOMAIN and NODATA are correct answers here, not errors. The weights are a synthetic model, not observed traffic; [ADR 0003](adr/0003-mixed-dns-workload.md) explains the choice.

Every scenario sends 30% of its queries to root zones and 70% to backup zones. The lists repeat in fixed blocks, so a very short run can stop partway through a block and deviate slightly.

### Distribution

| `DISTRIBUTION` | Traffic |
|---|---|
| `hotspot` (default for `mixed`) | 80% of queries go to about 20% of the names |
| `uniform` (default for the rest) | The selected names are queried equally often |

The 20% is rounded separately for root and backup names, so small lists only approximate it.

### ECS and views

`mixed` tests every view. It starts one dnspyre process per view, and each process sends the [ECS](guides/ecs.md) prefix that selects its view. `CONCURRENCY` and `RATE` are totals shared by these processes, so each must be at least the number of views (`RATE=0`, unlimited, is also allowed).

All other scenarios send no ECS and use one process. Their queries reach only the last view, which accepts any client.

The load suites set ECS for you. The CLI flag `--ecs` is useful only for `startup`, where it checks the answers of every view. It has no Make variable.

### Transport

UDP is the default. Set `TRANSPORT=tcp` for TCP; the checks before and after the load then use TCP too. DNS-over-HTTPS is not covered.

## Run the load suites

### How a load ends

When the duration ends, the load generator stops sending queries and waits for those in flight. Each query's 5-second timeout starts with the request, not when the load ends.

- A reply that arrives in time counts as a normal response, and its full waiting time is included in the latency.
- A query that times out or hits another network error is still an I/O error. A wrong answer is still a wrong answer.
- The wait is part of the elapsed time used for the rates. One lost reply near the end can therefore lengthen a run by up to about 5 seconds and lower its QPS.
- Ctrl-C and other interruptions stop the load at once, without this wait.

The original dnspyre v3.12.0 instead cuts off queries in flight when the time is up and counts them as I/O errors, up to one per worker. The fix removes only those artificial errors. It does not prevent packet loss or change any limit.

### Throughput

```bash
# As fast as 16 workers can go
make benchmark SUITE=throughput

# Every view, at a fixed total of 5,000 QPS for one minute
make benchmark SUITE=throughput SCENARIO=mixed RATE=5000 DURATION=60s
```

With a fixed rate, the report shows whether the target was delivered:

| `delivery` | Meaning |
|---|---|
| `unlimited` | No target was set |
| `target_reached` | The server received at least the target rate |
| `below_target` | The server received less than the target rate |
| `unverified` | The counters are missing or disagree |

All rates are divided by the time from launching the clients to the last client exiting, including client startup, the wait for the last replies and report writing. A short run therefore reports a lower rate than the server saw at its busiest, and `below_target` is common. Use a longer `DURATION` to reduce the effect.

### Capacity

```bash
make benchmark SUITE=capacity RATE=1000 MAX_RATE=50000
```

The search starts at `RATE` and doubles it until a step does not pass or it reaches `MAX_RATE` (default 100,000). It then narrows the range in at most five more steps. With the defaults, that is at most 13 steps, or about 7 minutes of load plus setup. Set `RATE` equal to `MAX_RATE` to test a single rate.

A step passes when all of these hold:

- the server received at least 98% of the target rate;
- client P99 latency is at most 20 ms;
- at most 0.1% of the attempts had I/O errors (with fewer than 1,000 attempts, a single error fails the step);
- no wrong or unexpected answers were found.

`lower_bound_qps` is the highest rate of successful responses among the passing steps. It is a demonstrated lower bound, **not the server's limit**.

| Step status | Meaning |
|---|---|
| `PASS` | Met every limit |
| `FAIL` | The load was delivered, but latency or I/O errors were too high |
| `INCONCLUSIVE` | The load was not delivered or could not be verified |
| `INVALID` | Wrong answers or contradictory counters; the search stops |

The whole search is `INCONCLUSIVE` if any step was, or if no step passed. That often means the load generator ran out of CPU before the server did. The report still shows any lower bound found.

A lost reply near the end can also extend the elapsed time enough to push delivery below 98%. The step is then `INCONCLUSIVE` even if I/O errors are within 0.1%. A longer `DURATION` reduces the impact of this wait.

### Reload

```bash
make benchmark SUITE=reload CHANGE_PERCENT=1
```

`CHANGE_PERCENT` is required and must be 0, 1 or 100. The runner adds a TXT record to that share of the zone files, sends SIGHUP under load, and later queries the server to confirm which files changed. The number of files is rounded up: 1% of Tiny's 10 files is one file, or 10%. The report shows both the requested and the actual percentage.

The runner watches the server counters in short windows:

| Report value | What it covers |
|---|---|
| Baseline | A window of about 100 ms under steady load, before the signal |
| Signal to observation | From sending SIGHUP until a metrics check first shows the reload finished. This includes the delay between checks (about 20 ms plus the check itself), so it is not the exact reload time. |
| Post-signal, pre-success traffic | Traffic between two checks, both after the signal and before success was seen |
| Overlapping windows | Windows of at least 100 ms from the first check after the signal until success is seen |
| After | The first full window after success |
| Max QPS drop | The largest drop in an overlapping window compared with the baseline. At low rates, a few queries more or less change it noticeably. |

`continuous` has only two values:

- `true`: requests and responses were both seen while the reload was still in progress, and no client I/O errors occurred. It does not prove that every single query was unaffected.
- `null` (shown as —): there was not enough evidence. This does **not** mean that service was interrupted.

A small reload often finishes before two checks fit in. The reason is then `insufficient_traffic_evidence_before_reload_success` and the report is `INCONCLUSIVE`. Because `all` includes these small reloads, it is often `INCONCLUSIVE` too.

Use at least `RATE=100` and `DURATION=1s`, and more for larger profiles. If the load ends before the last window, the measurement is `INVALID` with `load_ended_before_reload_coverage`. Client I/O errors also make a reload `INVALID`.

With `mixed`, every file in every view is checked afterwards. Scenarios without ECS are allowed only for Tiny, which has one view.

For what a reload updates in general, see [Reloading ShadowDNS](operations/reloading.md).

### Soak

```bash
# Try a short run first
make benchmark SUITE=soak DURATION=10m

# The default is one hour
make benchmark SUITE=soak RATE=500
```

Soak always uses `mixed` and needs a positive rate. It samples the server at the start, every 5 seconds, and at the end.

- The report keeps the first and last samples plus at most 4,096 periodic ones. Runs of up to about 5 hours 41 minutes keep every sample. Longer runs keep every Nth one, shown as `retain_every_n_ticks`; `sample_count` still counts them all.
- `endpoint_change` is the last sample minus the first. Growing RSS alone does not prove a leak. Look at the whole curve, and compare it with the heap and goroutine counts.
- The load peak RSS uses only the retained samples taken entirely during the load. A run shorter than 5 seconds has none, so the value is `null`.

## What every run checks

Each run follows the same order:

1. Generate a temporary dataset and start ShadowDNS on free loopback ports of 1024 or above.
2. Send DNS queries until the first correct answer. This is the startup time. The limit is 5 minutes.
3. Check sample answers (preflight), then stay idle for one second.
4. Run the warmup and the load, if the suite has one.
5. Check the same sample answers again (postflight).
6. Stop the server and delete the temporary files.

The sample checks cover 11 kinds of query on one root zone and one backup zone, for the last view and, with ECS, for every view. They compare the full answers.

During the load, the runner compares only totals: response codes, errors, and queries per view. This keeps the measurement cheap, but it **cannot prove that every individual answer was correct**.

The server runs with `GOMAXPROCS` set to half the available CPUs, at least 1. This limits Go's parallelism but does not reserve CPU cores. The `run` command has no option to change it; the report records the value. Metrics are on. Query logging, rate limiting, CNAME collapsing and `pprof` are off, and the clients send no DNS cookies. A change to one of those features needs its own test.

## Read the report

### Status and exit code

| Status | Meaning | CLI exit code |
|---|---|---|
| `COMPLETE` | The run finished. This is not a verdict on performance. | 0 |
| `INCONCLUSIVE` | The run finished, but the evidence is not strong enough for a conclusion | 0 |
| `INVALID` | Wrong answers, contradictory counters or missing coverage. Do not use the numbers. | 1 |

A script that needs a conclusion must read `status`, not only the exit code. Other failures also exit with 1 and normally leave no report. Make reports any failure with its own non-zero code.

A few I/O errors do not make a `throughput` or `soak` run `INVALID`. Check their count before you use the result.

If a wrong answer appears before the measurement is complete, the report contains `failed_suite`, the reason and the inputs needed to reproduce it, but no measurements for that step.

### Rates and latency

Reports give times in nanoseconds (1 ms = 1,000,000 ns) and memory in bytes.

| Value | Meaning |
|---|---|
| Target QPS | The rate you asked for |
| Attempted QPS | Queries dnspyre recorded, including those that ended in an I/O error |
| Server received QPS | Requests counted by the server |
| Completed QPS | Matching responses received by the client, including expected negative answers |
| Sent QPS (capacity) | Always unavailable: dnspyre cannot confirm how many packets left the machine |
| Client P50, P95, P99 | Time the client waited for a response. I/O errors are not included. |
| Server latency (JSON) | Processing time inside ShadowDNS. It is not comparable with client latency. |

When several clients run, their latency counts are added together before the percentiles are calculated. Percentiles are never averaged.

### Memory, CPU and GC

| Value | How it is measured |
|---|---|
| Startup, checks and load peak RSS | The highest **sample** in that phase. The sampler aims for one every 10 ms, or 5 s during soak. |
| Idle last RSS | The last sample in the idle second |
| CPU cores | CPU time divided by elapsed time; 1.5 means one and a half cores on average |
| GC count, GC pause | **Totals since the server started**, not per phase |
| Client peak RSS (JSON) | The operating system's own peak for each dnspyre process |

Keep these points in mind:

- **A sampled peak can miss a short spike.** Linux reads `/proc`. macOS starts `ps` for each sample, so its real interval is longer. Do not compare small differences between the two systems.
- **Subtract GC counts yourself.** To get the collections in one phase, subtract the previous phase's value. For a soak run, `endpoint_change` has already done this.
- **"Checks peak" is not the load peak.** It covers only the sample answer checks.
- **Do not add up client peaks.** The processes may reach them at different times.

### Unavailable values

An unavailable value is `null` in `result.json` and `—` in the HTML report. It never means zero. Common causes are a platform that does not provide the metric, a phase too short to sample, or a step that did not finish.

### Memory used by the load generator

dnspyre keeps a timing record in memory for every response until it exits, even though the report uses only the totals. Its memory use therefore grows with **rate × duration**.

On a 64-bit system each record takes 32 bytes, and dnspyre copies the records once when it writes its report. That gives a minimum of about 64 bytes per response, before other overhead:

| Load | Responses | Minimum for timing records |
|---|---:|---:|
| 100 QPS for 1h | 360,000 | 23 MB |
| 100,000 QPS for 60s | 6,000,000 | 384 MB |
| 10,000 QPS for 1h | 36,000,000 | 2.3 GB |

Allow for this before a long or fast run. Growth in client memory is not evidence of a server leak, but it can slow the whole machine.

The raw dnspyre reports are deleted after each measurement. The result directory keeps only the summary and, for soak, the retained samples.

### Which build was measured

The report identifies each program by several values. Use the SHA-256 when it matters:

| Value | Source and limits |
|---|---|
| SHA-256 | The file you passed. If that is a wrapper script, the hash describes the script. |
| Server version | Reported by the running server. Local builds say `dev`, so different builds can look the same. |
| Go version | Reported by the running server, or read from the file if that is not available |
| Revision | The Git commit embedded in the file. It does **not** show whether there were uncommitted changes. |
| dnspyre version | The build version the report recognizes from the file's module information: `v3.12.0+shadowdns.drain1` for the build with the end-of-run fix, `v3.12.0` for the original |

A version is `null` when it is missing, has an unrecognized format or changed during the run.

Do not compare results from the two dnspyre versions directly. They count the end of a run differently, which affects I/O errors, QPS and latency. Measure the older ShadowDNS build again with the same dnspyre file instead; matching SHA-256 values confirm that it is the same.

!!! warning "Do not replace the programs during a run"
    `run` calculates the hashes at the start and then uses the files in place. If you rebuild the server or change a symlink while it runs, the hash may no longer match what was measured.

## Results and temporary files

### Result directory

Without `OUTPUT`, each run creates a new directory, `benchmark-results/<suite>-<random>`, below the current directory. Old results are never deleted, and Git ignores `benchmark-results/` at the repository root.

| File | Purpose |
|---|---|
| `result.json` | All recorded values, for scripts and archiving |
| `report.html` | The same data as tables and charts, with everything embedded |

Both files are readable only by you. The reports leave out hostnames, user names and local paths, but they include the OS, CPU count, hashes and time. The server log goes to your terminal, not into the report, and may contain local paths. Check it before you share it.

!!! warning "Use a new output directory each time"
    Existing results are never overwritten. `run` checks this only **after** the measurement, so reusing a directory that already has `result.json` or `report.html` loses the whole run.

### Hard links

Each file is written under a temporary name and then hard-linked to its final name, so an incomplete file never looks finished. The output directory must be on a file system that supports hard links. FAT, exFAT and some network shares do not; there the run ends with `cannot publish result.json`. Test a new location with a Tiny startup run first.

If only the HTML report fails, `result.json` is kept.

### TMPDIR

Temporary datasets and client reports go to `TMPDIR`, or `/tmp` if it is not set. On some Linux systems `/tmp` is held in memory, so a large dataset there also uses RAM. To use another disk, create a directory and pass its absolute path:

```bash
mkdir -p /var/tmp/shadowdns-benchmark
TMPDIR=/var/tmp/shadowdns-benchmark make benchmark PROFILE=medium
```

Ctrl-C, SIGTERM and SIGHUP stop the server and the clients and remove the temporary files. The interrupted run normally leaves no report, unless a wrong answer had already been confirmed.

SIGKILL or a power failure prevents the cleanup. Once no benchmark is running, you can delete leftover `shadowdns-benchmark-*` and `shadowdns-load-*` directories in `TMPDIR`, and `.result.json-*` or `.report.html-*` files in the output directory.

### Very long paths

Keep output paths short. Symlinks are resolved first, so a short link can point to a path close to the operating system's length limit. `generate` can then fail with `file name too long` after writing some files. Delete the partial directory and choose a shorter real path.

## Use the CLI directly

Use the CLI to measure a binary you already have, or to use `--ecs`.

!!! danger "Do not pass your own binary as `BINARY=` to `make benchmark`"
    `make benchmark` always builds first and writes the new build to `BINARY`. It would **overwrite your file**. Use `--binary` as shown here.

Build the tools once:

```bash
mkdir -p bin
go -C test/benchmark build -o "$PWD/bin/benchmark" .
make benchmark-dnspyre
```

`make benchmark-dnspyre` writes the load generator with the end-of-run fix to `bin/dnspyre`.

Then run a measurement:

```bash
# Startup, checking every view
bin/benchmark run --binary ./shadowdns-candidate --ecs

# Mixed load over TCP
bin/benchmark run --binary ./shadowdns-candidate --dnspyre bin/dnspyre \
    --suite throughput --scenario mixed --transport tcp --duration 30s
```

Options for `run`:

| Make variable | CLI flag | Default | Notes |
|---|---|---|---|
| — | `--binary` | Required | ShadowDNS binary |
| `SUITE` | `--suite` | `startup` | |
| `PROFILE` | `--profile` | `small` | |
| `MODE` | `--mode` | `alias` | |
| `SEED` | `--seed` | `42` | |
| `OUTPUT` | `--output` | New directory | |
| — | `--ecs` | Off | For `startup` |
| `DNSPYRE` | `--dnspyre` | Built by Make | Path to a dnspyre file, used as is. Required by the CLI for load suites. The original v3.12.0 also works, but [ends a load differently](#how-a-load-ends). |
| `SCENARIO` | `--scenario` | Per suite | |
| `DISTRIBUTION` | `--distribution` | Per scenario | |
| `TRANSPORT` | `--transport` | `udp` | |
| `CONCURRENCY` | `--concurrency` | `16` | Total workers |
| `RATE` | `--rate` | Per suite | Total QPS; 0 is unlimited where allowed |
| `DURATION` | `--duration` | Per suite | For example `30s`, `10m` or `1h` |
| `WARMUP` | `--warmup` | `1s` | 0 disables it |
| `MAX_RATE` | `--max-rate` | `100000` | `capacity` and `all` only |
| `CHANGE_PERCENT` | `--change-percent` | None | Required for `reload`; not allowed for `all` |

With `SUITE=startup`, Make ignores the load variables, while the CLI rejects the flags. `bin/benchmark generate` accepts only `--profile`, `--mode`, `--seed` and the required `--output`. Use `bin/benchmark run --help` for the built-in list, and see [Perf-Guard](perf-guard.md) for `compare`.

## Troubleshooting

| Message or result | What to do |
|---|---|
| `output directory is not empty` | Choose a new directory for `generate`, or delete the old one |
| `result.json: file already exists` | Choose a new `OUTPUT` directory and run again |
| `cannot publish result.json` | Check free space and hard-link support in the output directory |
| `--change-percent must be 0, 1 or 100` | Add `CHANGE_PERCENT=` to the `reload` command |
| `--concurrency and nonzero --rate must each be at least N` | Raise `CONCURRENCY` or `RATE` to at least the number of views |
| `multi-view reload requires --scenario mixed` | Remove `SCENARIO`, or use the Tiny profile |
| `waiting for first correct DNS answer` | Read the server log above the message; try a smaller profile |
| Delivery is `below_target` | Use a longer `DURATION`, a lower `RATE` or more workers |
| Capacity is `INCONCLUSIVE` | Look at each step's reason, close other programs, and use the lower bound only as a lower bound |
| Reload continuity is — | Use a higher `RATE` or a larger profile; a fast reload may still finish too soon to observe |

## Background

- [ADR 0001: how benchmark results can be compared](adr/0001-benchmark-comparability.md)
- [ADR 0003: why the mixed workload combines resolution scenarios](adr/0003-mixed-dns-workload.md)
- [Monitoring](operations/monitoring.md), for the server metrics used by the runner
