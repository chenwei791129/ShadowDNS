#!/bin/bash
# Build both servers in isolation and compare them with the current runner.
set -euo pipefail

child=''
cleanup() {
  trap '' HUP INT TERM
  if [[ -n "${child}" ]]; then
    kill -TERM "${child}" 2>/dev/null || :
    wait "${child}" || :
  fi
  rm -rf -- "${tmp}"
}

# Bash defers traps for foreground commands. Interrupt wait instead so a
# signal sent only to the wrapper also stops the runner before cleanup.
run_child() {
  local status=0
  "$@" &
  child=$!
  wait "${child}" || status=$?
  child=''
  return "${status}"
}

build_server() {
  local side="$1" ref="$2" source=. commit
  if [[ "${ref}" != WORKTREE ]]; then
    commit="$(git rev-parse --verify --end-of-options "${ref}^{commit}")"
    source="${tmp}/${side}-src"
    mkdir "${source}"
    git archive --format=tar "${commit}" | tar -xf - -C "${source}"
  fi
  run_child go -C "${source}" build -mod=readonly -trimpath -buildvcs=false \
    -o "${tmp}/${side}" ./cmd/shadowdns
}

main() {
  local procs="${SERVER_GOMAXPROCS:-${GOMAXPROCS:-}}"
  local dnspyre="${DNSPYRE:-}"
  # Limit the servers only, not the load generator or the benchmark runner.
  unset GOMAXPROCS
  export GOWORK=off
  # Resolve symlinks before .. and keep TMPDIR valid after go -C.
  TMPDIR="$(CDPATH='' cd -P -- "${TMPDIR:-/tmp}" && pwd -P)"
  export TMPDIR
  tmp="$(mktemp -d "${TMPDIR}/shadowdns-compare.XXXXXXXX")"
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM

  build_server baseline "${BASE:-HEAD}"
  build_server candidate "${CANDIDATE:-WORKTREE}"
  if [[ -z "${dnspyre}" ]]; then
    dnspyre="${tmp}/dnspyre"
    run_child ./tools/dnspyre/build.sh "${dnspyre}"
  fi
  run_child go -C test/benchmark build -mod=readonly -o "${tmp}/benchmark" .
  run_child "${tmp}/benchmark" compare \
    --baseline "${tmp}/baseline" --candidate "${tmp}/candidate" \
    --dnspyre "${dnspyre}" --preset "${PRESET:-standard}" --seed "${SEED:-42}" \
    --output "${OUTPUT:-}" ${procs:+--gomaxprocs="${procs}"} \
    ${PROFILE:+--profile="${PROFILE}"} ${WARMUP:+--warmup="${WARMUP}"} \
    ${DURATION:+--duration="${DURATION}"} ${ROUNDS:+--rounds="${ROUNDS}"} \
    ${CONCURRENCY:+--concurrency="${CONCURRENCY}"} ${RATE:+--rate="${RATE}"}
}

main "$@"
