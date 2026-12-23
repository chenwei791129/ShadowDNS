# Perf-Guard: Compare Two Versions

Perf-Guard measures a baseline and a candidate ShadowDNS build on your own machine, then
decides whether the candidate slowed down UDP query serving. Both builds serve the same
synthetic DNS data, and the load generator uses the same query list for each. The number of queries sent
and the order in which they arrive can differ.

To measure a single build, or to test capacity, reloads or long runs, see
[Native Benchmark](native-benchmark.md). The reasoning behind the design is in
[ADR 0001](adr/0001-benchmark-comparability.md).

## Quick start

Run this from the repository root on Linux or macOS (amd64 or arm64). You need Go, Git, Bash
and Make. Building the patched load generator also requires `patch`. The first run may download Go modules.

```bash
make perf-guard
```

This compares the last commit (`HEAD`) with your working tree, including uncommitted changes,
using the `standard` preset. At the end it prints the verdict and the report directory:

```text
Comparison: PASS
Benchmark results: benchmark-results/compare-1234567890
```

Open `report.html` in that directory with any browser. It works offline.

!!! warning "On a branch with commits, set BASE"
    The default baseline is `HEAD`, not `main`, so the default run measures only uncommitted
    changes. Anything you have already committed is on both sides, and with a clean working tree
    the two sides are the same version. To measure the whole branch, use its starting point as the baseline:

    ```bash
    make perf-guard BASE="$(git merge-base origin/main HEAD)"
    ```

## When to run it

Run the `standard` preset before you ask for review of a change to any of these:

| Change | Examples |
|---|---|
| Hot query path | View matching, zone lookup, alias rewriting, CNAME chains, ECS, response building, per-query metrics |
| DNS and hot-path libraries | `codeberg.org/miekg/dns`, GeoIP lookup or hashing libraries |
| Go runtime | The Go version, garbage collection settings, `GOMAXPROCS` handling |
| Loading and reload | Zone parsing, configuration loading, in-memory data layout, state swap |

Changes limited to documentation, packaging or tests do not need it.

Perf-Guard does not cover everything in that table:

- It measures startup time, but never sends a reload signal. For reload changes, also run the
  Reload suite in [Native Benchmark](native-benchmark.md) for both versions.
- It sends UDP queries only. It does not measure TCP or DNS-over-HTTPS.
- The synthetic configuration leaves rate limiting, query logging, CNAME chain collapsing and the Ephemeral API off. Queries do not include DNS cookies. Test changes specific to these features separately.

## Choose the versions

`BASE` and `CANDIDATE` each accept a Git commit, branch or tag, or the word `WORKTREE`.

| Goal | Command |
|---|---|
| Uncommitted changes against the last commit | `make perf-guard` |
| Working tree against the branch point | `make perf-guard BASE="$(git merge-base origin/main HEAD)"` |
| Two commits, branches or tags | `make perf-guard BASE=main CANDIDATE=my-branch` |
| The same version twice (A/A calibration) | `make perf-guard BASE=HEAD CANDIDATE=HEAD` |

Git versions are exported to a temporary directory and built there. Your checkout is not switched
or reset. `WORKTREE` is built in place, so do not edit source files until the builds finish.

Both sides use the benchmark program and load generator from your current checkout. Very old
versions may lack a flag or metric that the benchmark needs, in which case the run fails.

The report records the SHA-256 of each executable, but not the Git version it came from. Write down
the two commit IDs when you share a result.

### Compare Go versions

Each side is built with the Go version that Go's normal toolchain selection picks from its own
`go.mod`. If your installed Go is newer than both `go.mod` files, both sides may be built with
your installed version and the comparison shows no runtime change. Check the Go column under
**Tools & builds** in the report. If it is not what you intended, build the two executables yourself
and [compare them directly](#compare-two-executables).

### Compare two executables

To compare your own builds, [build the benchmark tools](native-benchmark.md#use-the-cli-directly),
then run `benchmark compare` directly:

```bash
./bin/benchmark compare \
    --baseline ./shadowdns-old \
    --candidate ./shadowdns-new \
    --dnspyre ./bin/dnspyre
```

Build both sides with the same flags. Otherwise you also measure the difference in flags.

## Presets and cost

| Preset | Data | Scenarios | Warmup + measurement | Rounds | Load time |
|---|---|---|---|---|---|
| `quick` | Small, alias | Mixed | 10s + 30s | 1 | 1m 20s |
| `standard` (default) | Medium, alias | Direct A, CNAME, Mixed | 30s + 60s | 3 | 27m |
| `full` | Large, alias and standalone | All 12 | 30s + 180s | 3 | 8h 24m |

Load time counts only warmup and measurement. Building, generating data, starting the server,
waiting for the last replies and checking answers add to it. Every measurement generates its data again and starts a new server, so
`standard` does this 18 times and `full` 144 times. Only one measurement runs at a time.

- Use `quick` while you work. One round is not enough for a formal result, so the verdict is
  `INCONCLUSIVE`, or `FAIL` if a wrong answer is confirmed.
- Use `standard` for the decision.
- Use `full` only when you have a specific reason, such as a large change to data layout. Medium holds
  5 million logical records and Large holds 42 million. Check that you have enough memory and disk space first.

```bash
make perf-guard PRESET=quick
```

### Before a formal run

- Close other heavy programs, and do not run builds, tests or a second benchmark at the same time.
- On a laptop, connect power and prevent sleep.
- Do not compare numbers from different machines. Only the two sides of one run are comparable.

### Options

Pass these as Make variables. The matching `benchmark compare` flag is in the second column.

| Variable | Flag | Default | Notes |
|---|---|---|---|
| `BASE` | – | `HEAD` | Baseline version. The CLI takes `--baseline PATH` instead |
| `CANDIDATE` | – | `WORKTREE` | Candidate version. The CLI takes `--candidate PATH` instead |
| `PRESET` | `--preset` | `standard` | `quick`, `standard` or `full` |
| `SEED` | `--seed` | `42` | Seed for the synthetic data |
| `OUTPUT` | `--output` | New directory under `benchmark-results/` | Must not already contain `result.json` or `report.html` |
| `SERVER_GOMAXPROCS` | `--gomaxprocs` | Half the available CPUs, at least 1 | Applies to the servers only. Make also accepts `GOMAXPROCS` |
| `DNSPYRE` | `--dnspyre` | Built from `tools/dnspyre` with the [end-of-run fix](native-benchmark.md#how-a-load-ends) | Path to another dnspyre file, used for both sides. The CLI requires a path |
| `PROFILE` | `--profile` | From the preset | `tiny`, `small`, `medium`, `large` or `xlarge` |
| `WARMUP` | `--warmup` | From the preset | `0` disables warmup |
| `DURATION` | `--duration` | From the preset | Measurement time, such as `30s` |
| `ROUNDS` | `--rounds` | From the preset | Paired rounds per scenario |
| `CONCURRENCY` | `--concurrency` | `16` | Total load generator workers |
| `RATE` | `--rate` | `0` (unlimited) | With a limit, the verdict is `INCONCLUSIVE`, or `FAIL` for a wrong answer |

Changing any of the last six from the preset's values makes the run informal, and an informal run
cannot pass. Changing `SEED` or the server's `GOMAXPROCS` keeps it formal.

Make also picks up these names from your shell environment. Unset any you do not intend to use.

## How versions are paired

Machine speed drifts during a run, for example as the CPU heats up. To limit the effect,
Perf-Guard measures the two versions one after the other and swaps the order each round
(A is the baseline, B the candidate):

```text
Round 1:  A  B
Round 2:  B  A
Round 3:  A  B
```

It calculates the change from baseline to candidate **within each round**, then takes the median of
those changes. It does not compare the median of all baseline results with the median of all
candidate results. An example with made-up numbers:

| Round | Baseline QPS | Candidate QPS | Change |
|---|---|---|---|
| 1 | 1,000 | 980 | −2% |
| 2 | 900 | 846 | −6% |
| 3 | 1,000 | 970 | −3% |

The result is −3%, the middle change. The range is 4 percentage points, from −6% to −2%.

## Verdicts

Each scenario and data mode forms a group with its own verdict. The overall verdict is the most serious
one, in this order: `FAIL`, `INCONCLUSIVE`, `WARN`, `PASS`.

| Verdict | Condition | What to do |
|---|---|---|
| `FAIL` | Median QPS drops by more than 5%, median P99 latency rises by more than 15%, or a wrong answer is confirmed | Fix the change. A maintainer may accept a known slowdown, but the recorded verdict stays `FAIL` |
| `INCONCLUSIVE` | The measurements cannot support a decision | Do not treat it as a pass. Read the reasons below |
| `WARN` | Median idle memory, memory under load, CPU use or startup time rises by more than 10% | Explain the increase in the pull request |
| `PASS` | None of the above | Continue |

A change exactly at a limit does not cross it. Within a group, a confirmed wrong answer is always `FAIL`, even
if other measurements are missing. The QPS and latency limits apply only when the group is reliable, so a
large slowdown with unstable measurements is `INCONCLUSIVE`, not `FAIL`.

How the metrics are measured:

- **QPS** is completed responses divided by the run time of the load generator processes, including
  their startup, the wait for the last replies and report writing.
- **P99** is measured by the client, from the combined latency histogram.
- **Memory** is the server's resident memory (RSS): the last idle sample, and the highest sample under load.
- **Startup** is the time until the server gives its first correct answer.

### Why a result is INCONCLUSIVE

| Reason in the report | Meaning |
|---|---|
| `io_errors` | At least one query in the group ended in an I/O error, such as a timeout |
| `qps_range_above_10_pp` | The QPS changes differ by more than 10 percentage points between rounds |
| `p99_range_above_30_pp` | The P99 changes differ by more than 30 percentage points between rounds |
| `not_formal_three_round_comparison` | The run used `quick` or changed a preset value |
| `limited_or_unverified_load` | The run used `RATE` |
| `incomplete_rounds`, `invalid_pair`, `missing_measurement` | The run stopped early or a measurement failed |
| `invalid_measurement` | A consistency check failed, for example because client and server counts do not agree |
| A name ending in `_unavailable` | A required metric could not be read |

!!! warning "One I/O error is enough"
    There is no tolerance for I/O errors. The load generator sends as fast as it can and shares
    the machine with the server, so a reply can be lost even when nothing is wrong with the code.
    As a result, a comparison can be `INCONCLUSIVE` on some machines even when both sides are the
    same version. That is not evidence of a slowdown, and it is not a pass either.

Queries still waiting for a reply when the measurement time ends are not errors in themselves. The load
generator [waits for them](native-benchmark.md#how-a-load-ends), and only those that then time out or fail count.
The original dnspyre v3.12.0 counts them as I/O errors, so passing it through `DNSPYRE` can make a run
`INCONCLUSIVE` for that reason alone. Do not compare reports made with different dnspyre versions; run both
ShadowDNS versions again instead.

If you get `INCONCLUSIVE`:

1. Read the reasons under **Group verdicts** in the report.
2. Reduce other activity on the machine and check whether it is short of memory or CPU.
3. Run an A/A calibration with `BASE=HEAD CANDIDATE=HEAD`. If that is also `INCONCLUSIVE`, the
   machine cannot give a reliable answer under these settings.
4. If you run the comparison again, keep the earlier report and mention every run. Do not repeat it until one passes
   and report only that one.

Perf-Guard never repeats a run or changes a limit on its own.

## Exit codes

| Result | `benchmark compare` |
|---|---|
| `PASS` or `WARN` | 0 |
| `INCONCLUSIVE`, formal run | 1 |
| `INCONCLUSIVE`, informal run with every measurement completed | 0 |
| `FAIL`, any run, including a wrong answer found after every measurement completed | 1 |
| A measurement failed or was interrupted, any run | 1 |
| Invalid options, or the report could not be written | 1 |

!!! note "Exit code 0 is not always a pass"
    A `quick` or rate-limited run that completes without a wrong answer exits with 0, although its
    verdict is `INCONCLUSIVE`. `WARN` also exits with 0. Scripts should read `status` in `result.json`.

`scripts/benchmark-compare.sh` returns the same code. It returns the build's code if a build fails, and 129, 130 or 143
after SIGHUP, SIGINT or SIGTERM. Make replaces any nonzero code with its own, usually 2.

## Read the report

Each run writes two files to a new directory:

- `result.json` holds every recorded value and has a versioned format.
- `report.html` shows the same data with tables and charts. It needs no network or web server.

Start with these sections:

1. **Group verdicts** shows the verdict, ranges and reasons for each group.
2. **Median paired changes** shows the candidate's change for each metric. A positive QPS change is an
   improvement. For every other metric, a positive change is an increase in cost.
3. **Round issues** appears only when something went wrong. It lists the failed side and the settings needed to
   reproduce the problem.
4. **Paired rounds** lists the raw values for both sides.
5. **Tools & builds** lists versions and SHA-256 values.

A dash (`—`) means the value was not recorded. It does not mean zero. If a group's measurements are not comparable, for example
because of `io_errors`, its median changes show a dash and the raw values stay under **Paired rounds**.

Reports do not contain host names, account names or local paths. They do contain the operating system,
CPU architecture and count, Go versions, settings and time of the run.

Git ignores `benchmark-results/`. Nothing deletes old results, so remove them yourself when you no longer need them.

## Interruptions and failures

To stop a run, press Ctrl+C or send SIGTERM or SIGHUP to `scripts/benchmark-compare.sh`. The script
stops the benchmark, waits while completed measurements are written, and removes its temporary files.
The unfinished measurement is dropped. If you stop it during the build, there is no report.

These reasons appear under **Round issues**. All of them end the run early with a nonzero exit code:

| Reason | Meaning |
|---|---|
| `interrupted` | A signal stopped the run |
| `measurement_failed` | The server or load generator could not complete the measurement |
| `shutdown_failed` | The measurement completed and is kept, but the server did not stop cleanly or its temporary data could not be removed |
| `wrong_answer` | An answer was wrong. The verdict is `FAIL` |

If a signal arrives while the server is shutting down and removing the temporary data also fails,
the report may show only `shutdown_failed`, without `interrupted`. The exit code is still nonzero and the completed measurement is kept.

### Temporary files

Source exports, builds, copies of the executables and the synthetic data go in `TMPDIR`, or `/tmp`
if it is not set. The directory must:

- already exist, with a reasonably short path;
- allow programs to run, so a file system mounted with `noexec` does not work; and
- have room for one full set of synthetic data as well as the builds.

On some Linux systems `/tmp` is held in memory, so large data there competes with the server for memory.
Choose a directory on disk instead:

```bash
mkdir -p "$HOME/bench-tmp"
TMPDIR="$HOME/bench-tmp" make perf-guard
```

SIGKILL cannot be handled. If you use it on the script, the benchmark or server may keep running and
temporary files remain. Stop those processes first, then remove leftover
`shadowdns-compare*`, `shadowdns-benchmark-*` and `shadowdns-load-*` directories from `TMPDIR`.

## How `compare` differs from `run`

`benchmark run`, used by `make benchmark`, measures one version and makes no performance decision.
The two commands also handle problems differently:

| Situation | `run` | `compare` |
|---|---|---|
| Successful status | `COMPLETE`, which is not a verdict | `PASS`, `WARN`, `INCONCLUSIVE` or `FAIL` |
| Executables | Used in place. Do not rebuild or replace them during a run | Copied before the first measurement, so later rebuilds have no effect |
| Existing report in the output directory | Rejected after measuring | Rejected before measuring |
| Measurement fails or is interrupted | No report | Report with the completed measurements |
| Valid measurement, but shutdown or cleanup fails | No report | Measurement kept, marked `shutdown_failed` |
| Wrong answer | Report marked `INVALID`, exit code 1 | Verdict `FAIL`, exit code 1 |
| `INCONCLUSIVE` | Exit code 0 | Exit code 1 for a formal run |
| Server log | Shown in the terminal | Hidden |

If `compare` reports `measurement_failed`, use `run` with the same executable, data and scenario to see the server's log.

## Performance checks in CI

The Benchmark workflow in GitHub Actions runs the same benchmark for reference. It does not replace a
local `standard` run, because shared runners vary in speed and a change in resources can look like a slowdown.

!!! warning "A green check is not a Perf-Guard pass"
    CI does not block a merge because of slower or unstable performance numbers. A comparison can be `FAIL` or
    `INCONCLUSIVE` in the report while the check is green. Read the verdict in the report, and use a
    local `standard` run for the decision.

### Pull requests

Each pull request to `main` gets a short throughput run with Tiny data, Mixed queries and UDP. It runs
alias mode, then standalone mode, each with 5s of warmup, 15s of measurement and 1 round. Standalone mode runs
even if alias mode fails. This checks that the benchmark works and the answers are correct. It does not
compare two versions.

A separate `checks` job, which runs only for pull requests, tests the benchmark tooling:

- `make benchmark-test`
- `make benchmark-lint`
- `scripts/test-benchmark-compare.sh`
- `scripts/test-ci-benchmark.sh`
- A regression test that the load generator waits for queries in flight and still reports real timeouts

There is no scheduled run, and nothing is posted as a pull request comment.

### Manual runs

CI uses the Go toolchain installed for the selected workflow ref. If either version requires a newer toolchain, the build can fail. To compare different Go runtimes, build each executable with the intended Go version and compare them locally.

Start the Benchmark workflow from the Actions page and fill in the fields that apply to your suite:

| Field | Applies to | Values |
|---|---|---|
| `suite` | – | `throughput` (default), `startup`, `capacity`, `reload`, `soak`, `all` (without soak) or `compare` |
| `profile` | All except `compare` | `tiny` (default), `small` or `medium` |
| `mode` | All except `compare` | `both` (default), `alias` or `standalone` |
| `scenario` | `throughput` only | `mixed` (default) or any other scenario the CLI accepts |
| `change_percent` | `reload` only | `1` (default), `0` or `100` |
| `preset` | `compare` only | `quick` (default) or `standard` |
| `baseline` | `compare` only | A branch, tag or commit SHA in this repository. Default: `main` |
| `candidate` | `compare` only | Same as `baseline`. Leave empty to use the commit selected when you start the workflow |

The `throughput` suite always uses 5s of warmup and 15s of measurement. The `soak` suite measures for 1 hour
per mode, so `both` takes at least 2 hours.

`baseline` and `candidate` are resolved to fixed commits when the run starts, so later pushes do not change
what is compared. Two defaults differ from `make perf-guard`: the preset is `quick`, and the baseline is `main`.

The `full` preset is available only on your own machine. Its 8h 24m of load time does not fit in a single
job on a hosted runner. Run Large and XLarge data locally as well.

### Results

For an `INCONCLUSIVE` capacity result, check `steps[].reasons` in the capacity data in `result.json`. The summary shows the verified lower bound, not the reason for each step.

Each run provides a summary in English on the workflow run page (the GitHub Job Summary), and an artifact named
`benchmark-results-<run attempt>` with the JSON and HTML report of each result. If the job fails, the
files produced so far are still uploaded.

| Outcome | CI check |
|---|---|
| Single-version result is `COMPLETE`, even with I/O errors | Passes |
| Single-version result is `INCONCLUSIVE` and `benchmark run` exits with 0 | Passes, with a warning |
| Comparison is `FAIL` or `WARN` only because of performance limits | Passes, with a warning |
| Comparison is `INCONCLUSIVE` only because of unstable results, `io_errors`, a missing metric (`_unavailable`) or an informal run | Passes, with a warning |
| Comparison has a measurement that failed a consistency check: the reason is `invalid_measurement`, or either side lists invalid reasons | Fails, even if `benchmark compare` exits with 0 |
| Wrong answer, or a single-version result is `INVALID` | Fails |
| Build failure, benchmark error, interrupted or aborted run | Fails |
| Missing report | Fails |

The warning appears on the workflow run page and gives the recorded status. CI never rewrites the verdict in the report.
