# Project Build Commands

- `make help` — List all annotated targets with colored output. Descriptions come from the trailing `## ...` comment on each target line, so new targets with a `##` comment appear automatically.
- `make build` — Build the ShadowDNS binary for the host platform at `bin/shadowdns-$(go env GOOS)-$(go env GOARCH)` (e.g., `bin/shadowdns-darwin-arm64`). Intended for local dev + unit tests on macOS/Linux.
- `make build-linux` — Cross-compile a linux/amd64 binary (`bin/shadowdns-linux-amd64`). Required input for `make deb`; on linux/amd64 hosts produces the same artefact as `make build`.
- `make test` — Run unit tests with the race detector enabled (`go test -race -count=1`)
- `make lint` — Run `go tool -modfile=tools/golangci-lint/go.mod golangci-lint run ./...` from the project root.
- `make benchmark-test` / `make benchmark-lint` — Race tests and golangci-lint for the nested `test/benchmark/` module, which `make test` and `make lint` do not cover. Run both when changing that module.
- `make benchmark` — Build the host binary and measure it with a synthetic dataset. `SUITE=startup|throughput|capacity|reload|soak|all` (default `startup`; `all` excludes `soak`), `PROFILE=tiny|small|medium|large|xlarge` (default `small`), `MODE=alias|standalone` (default `alias`). `SUITE=reload` requires `CHANGE_PERCENT=0|1|100`. Other options are in `docs/native-benchmark.md`.
- `make benchmark-dnspyre` — Build the load generator at `bin/dnspyre` through `tools/dnspyre/build.sh`: dnspyre v3.12.0 patched to wait for in-flight queries when the duration ends. `make benchmark` and `make perf-guard` build it themselves unless `DNSPYRE` is set.
- `make benchmark-generate` — Generate a synthetic dataset without running a server (`PROFILE`, `MODE`, `SEED`, `OUTPUT`)
- `make perf-guard` — Compare `BASE` (default `HEAD`) with `CANDIDATE` (default `WORKTREE`, including uncommitted changes) through `scripts/benchmark-compare.sh`. `PRESET=quick|standard|full` (default `standard`). `make benchmark-compare` runs the same comparison. See "Perf-Guard" below for when it is required.
- `make smoke` — Smoke test with `--dry-run`
- `make deb` — Build `.deb` package (implicitly runs `make build-linux` and `make completions`; runs `go tool -modfile=tools/nfpm/go.mod nfpm package --packager deb` from the project root).
- `make completions` — Generate bash/zsh/fish completion files at `bin/shadowdns.{bash,zsh,fish}` via `go run ./cmd/shadowdns completion <shell>`. Single source of truth for supported shells; consumed by `make deb` and `scripts/test-deb.sh`.
- `make test-deb` — End-to-end container test of `.deb` package (requires podman or docker)
- `make container-image` — Build the local linux/amd64 Distroless image as `shadowdns:dev` (override with `CONTAINER_IMAGE=<name>`; `scripts/container-runtime.sh` prefers podman and falls back to docker, skipping any runtime whose daemon/machine is unreachable)
- `make verify-container` — Verify the local image metadata, nonroot identity, entrypoint, default command, exposed ports, absent healthcheck, and dev version through `scripts/verify-container-image.sh` (requires `jq`; values are read from one `image inspect` JSON round-trip so the check behaves identically on podman and docker)
- `make test-container` — End-to-end runtime test of the container image via `scripts/test-container.sh` (starts `shadowdns:dev` with a read-only generated config mount and checks UDP/TCP answers, metrics, stderr logging, SIGHUP reload, SIGTERM graceful stop; requires an image built by `make container-image`, plus `dig` and `curl`)
- `make docs-serve` — Live-reload preview of the MkDocs manual site at http://127.0.0.1:8000 (requires uv; runs mkdocs-material + mkdocs-static-i18n via `uvx`, no global install)
- `make docs-build` — Render the manual site into `site/` (gitignored) with `--strict` (warnings fail the build, same as CI)

# Project Structure

- `packaging/` — Debian packaging assets (systemd service, example configs, install scripts)
- `internal/testdns/` — Test-only bridge to `github.com/miekg/dns`, kept as an independent DNS implementation. Production code must import only `codeberg.org/miekg/dns`; that library does not support RFC 1035 escapes in names, so convert at the wire boundary with `internal/dnsutil` (`UnpackRequest`, `PackMsg`) instead of calling `Msg.Unpack` / `Msg.Pack`.
- `scripts/` — Build and test helper scripts, including the shared local/CI container image contract verifier
- `tools/<tool>/` — One module per external Go CLI (`dnspyre`, `golangci-lint`, `nfpm`), so tool upgrades cannot change server dependencies. Run tools from the project root with `go tool -modfile=tools/<tool>/go.mod <tool>`; do not add `tool` directives to the root `go.mod`. Exception: build dnspyre with `make benchmark-dnspyre`, because `go tool` runs it without the drain patch; a dnspyre version bump must also update that patch. A new module also needs an entry in `.github/dependabot.yml`.
- `test/benchmark/` — Separate module for the black-box benchmark and comparison CLI. It runs server binaries and must not import `internal/` packages from the root module.
- `benchmark-results/` — Default output for benchmark datasets and reports (gitignored)
- `CONTEXT.md` + `docs/adr/` — Domain glossary and bilingual architecture decisions. Read them before changing the benchmark or its terminology.
- `Dockerfile` + `.dockerignore` — linux/amd64 multi-stage container build with a Distroless nonroot runtime and an allowlisted Go-only build context
- `grafana/` — Ready-to-import Grafana dashboards (e.g. `shadowdns-overview.json`); not packaged into the `.deb`, consumed from the repo. See `docs/operations/monitoring.md`.
- `nfpm.yaml` — nfpm configuration for `.deb` packaging
- `mkdocs.yml` + `docs/` — Bilingual MkDocs Material manual site via mkdocs-static-i18n (suffix structure): `page.md` is English (default, served at site root), `page.zh.md` is Traditional Chinese (served under `/zh/`). Every new page needs BOTH language files, an English `nav:` entry in `mkdocs.yml`, and a matching `nav_translations` entry under the i18n plugin's `zh` language. Published to GitHub Pages at https://chenwei791129.github.io/ShadowDNS/ by `.github/workflows/docs.yml` on push to main touching `docs/**` or `mkdocs.yml` (Pages source: GitHub Actions).

# Manual Site Maintenance

**Every change that alters user-observable behavior MUST be reviewed against the MkDocs manual before it is considered complete** — fire this review when a spectra change finishes implementation (alongside the CLAUDE.md review that runs before commit), and for any ad-hoc change touching the surfaces below.

Surfaces that require a manual update when touched:

- New or changed `shadowdns.yaml` fields → `docs/configuration/shadowdns-yaml.md` (field tables + example)
- New or changed CLI flags → `docs/reference/cli.md`
- New user-facing feature or changed query/response behavior → a Feature Guide under `docs/guides/` (new page or update to the relevant existing one)
- Feature availability changes → the comparison table in `docs/index.md` and the README features/planned lists
- Operational behavior (reload, logging, packaging, migration) → the relevant page under Operations
- Benchmark flags, Makefile variables, suites, profiles or report fields → `docs/native-benchmark.md`; comparison presets, thresholds or verdicts → `docs/perf-guard.md`

Rules:

- Internal-only refactors with no observable behavior change need no manual update — but state that conclusion explicitly instead of skipping the review silently.
- Bilingual invariant: never update one language file without the other; new pages need both files plus the two `mkdocs.yml` entries (see the structure note above). In `.zh.md` files, link to the base `.md` path (the i18n plugin localizes it) and use the target page's Chinese heading anchors.
- Verify with `make docs-build` (strict — broken links and nav mismatches fail the build) before committing.
- Docs examples are subject to the same sanitization rules as all committed files: RFC 2606 domains and RFC 5737 IPs only.

# Perf-Guard

Run `make perf-guard` before considering a change complete if it touches any of these:

- **Query path** — `ServeDNS`, `Handle` and what it calls per query: `internal/server` (handler, listeners), `internal/view` (matching, GeoIP), `internal/alias`, `internal/zone` (lookup, CNAME collapsing), `internal/dnsutil`, `internal/cookie`, `internal/ratelimit`, `internal/metrics`, `internal/querylog`, `internal/ephemeral`
- **DNS and lookup libraries** — `codeberg.org/miekg/dns`, the GeoIP reader, or another dependency used per query or while loading zones
- **Go runtime** — the Go version, build flags, or GC and `GOMAXPROCS` settings
- **Loading and reload** — config and zone parsing, `internal/server/build.go`, fingerprinting, or the SIGHUP path

Documentation, tests, CI, packaging and tool-only changes do not need it. If a change is close to these areas but you skip Perf-Guard, say why.

Choosing the run:

- For committed work, set `BASE` to the merge base, e.g. `make perf-guard BASE="$(git merge-base origin/main HEAD)"`. The default compares only uncommitted changes.
- `PRESET=quick` is for iteration and never counts as a pass. The standard preset applies load for 27 minutes, plus setup. Run `PRESET=full` only when asked. Do not run other heavy work at the same time.
- For a Go upgrade, check the Go versions in the report. If the local toolchain is newer than both `go.mod` versions, both sides are built with it.
- Perf-Guard measures startup but not reload. For reload changes, also run the reload suite on both binaries. `make benchmark SUITE=reload CHANGE_PERCENT=1` measures the working tree and builds the tools; then run `bin/benchmark run --suite reload --change-percent 1 --binary PATH --dnspyre bin/dnspyre` for the baseline binary.
- Perf-Guard sends UDP queries with query logging, RRL, CNAME collapsing and pprof off, and without DNS cookies. If a change affects a feature it does not exercise, measure that feature separately.

Reading the verdict:

- `FAIL` blocks the change. Only a maintainer may accept a known regression, and the recorded verdict stays `FAIL`.
- `WARN` means startup time, memory or CPU rose by more than 10%. Explain it in the change description.
- `INCONCLUSIVE` is not a pass. Report the reason; do not rerun until it passes or change the thresholds.
- Performance numbers from GitHub Actions are informational and do not replace a local run.

<!-- SPECTRA:START v1.0.2 -->

# Spectra Instructions

This project uses Spectra for Spec-Driven Development(SDD). Specs live in `openspec/specs/`, change proposals in `openspec/changes/`.

## Use `/spectra-*` skills when:

- A discussion needs structure before coding → `/spectra-discuss`
- User wants to plan, propose, or design a change → `/spectra-propose`
- Tasks are ready to implement → `/spectra-apply`
- There's an in-progress change to continue → `/spectra-ingest`
- User asks about specs or how something works → `/spectra-ask`
- Implementation is done → `/spectra-archive`
- Commit only files related to a specific change → `/spectra-commit`

## Workflow

discuss? → propose → apply ⇄ ingest → archive

- `discuss` is optional — skip if requirements are clear
- Requirements change mid-work? Plan mode → `ingest` → resume `apply`

## Parked Changes

Changes can be parked（暫存）— temporarily moved out of `openspec/changes/`. Parked changes won't appear in `spectra list` but can be found with `spectra list --parked`. To restore: `spectra unpark <name>`. The `/spectra-apply` and `/spectra-ingest` skills handle parked changes automatically.

<!-- SPECTRA:END -->
