#!/bin/bash
# Exercise the Make entry points and real Git archives without running a load.
set -euo pipefail

# This script doubles as the Go compiler, the dnspyre builder and the benchmark.
fake_go() {
  if [[ "$1" == env ]]; then
    echo test
    return
  fi
  # Stand in for the plain builds in the benchmark target.
  if [[ "$1" == build ]]; then return; fi
  if [[ "$4" == -o && "$5" == "${PWD}/bin/benchmark" ]]; then
    ln -sf "$0" "$5"
    return
  fi
  local src="$2" output="${*: -2:1}"
  [[ "$1" == -C && "$3" == build && "$4" == -mod=readonly ]]
  cd -P -- "${src}"
  if [[ ! -d "${TMPDIR}" || "${TMPDIR}" != "${0%/*}" ]]; then
    echo "Unexpected TMPDIR after go -C ${src}: ${TMPDIR}" >&2
    exit 1
  fi
  case "${output##*/}" in
    baseline|candidate)
      [[ "$5" == -trimpath && "$6" == -buildvcs=false ]]
      [[ "${!#}" == ./cmd/shadowdns && -f cmd/shadowdns/main.go ]]
      if [[ "${src}" == . ]]; then
        echo WORKTREE
      else
        [[ "${src}" == "${TMPDIR}/"* && ! -e "${src}/.git" ]]
        echo archive
      fi
      [[ -z "${FAIL_BUILD:-}" ]] || exit 17
      ;;
    benchmark) [[ "${src}" == test/benchmark ]] ;;
    *) exit 1 ;;
  esac
  ln -s "$0" "${output}"
}

fake_builder() {
  [[ "$#" == 1 && "$1" == /*/dnspyre && -d "${1%/*}" ]]
  if [[ "${INTERRUPT:-}" == builder ]]; then interrupt; fi
  ln -sf "${TMPDIR}/go" "$1"
}

# Stop the wrapper and record that it stopped this child before exiting.
interrupt() {
  # Send a second signal only once the wrapper is cleaning up.
  trap 'kill -HUP "${PPID}"; touch "${TMPDIR}/stopped"; exit 0' TERM
  kill -TERM "${PPID}"
  read -r -t 2 _ <> "${TMPDIR}/fifo" || exit 1
}

fake_runner() {
  if [[ "$1" == run ]]; then
    printf '<%s>' "$@"
    return
  fi
  local dir="${0%/*}"
  [[ -z "${GOMAXPROCS:-}" && "$1" == compare ]]
  [[ "$2" == --baseline && "$3" == "${dir}/baseline" && -x "$3" ]]
  [[ "$4" == --candidate && "$5" == "${dir}/candidate" && -x "$5" ]]
  [[ "$6" == --dnspyre && "$7" == "${DNSPYRE:-${dir}/dnspyre}" ]]
  [[ -n "${DNSPYRE:-}" || -x "$7" ]]
  shift 7
  printf '<%s>' "$@"
  if [[ "${INTERRUPT:-}" == runner ]]; then interrupt; fi
  exit "${RUN_STATUS:-0}"
}

case "${0##*/}" in
  go) fake_go "$@"; exit ;;
  build.sh) fake_builder "$@"; exit ;;
  benchmark) fake_runner "$@"; exit ;;
esac

unset BASE CANDIDATE SEED PRESET SERVER_GOMAXPROCS GOMAXPROCS DNSPYRE OUTPUT
unset PROFILE WARMUP DURATION ROUNDS RATE CONCURRENCY MAKEFLAGS MAKEOVERRIDES
tmp="$(mktemp -d "$(pwd -P)/compare test.XXXXXXXX")"
trap 'rm -rf -- "${tmp}"' EXIT
export TMPDIR="${tmp}" PATH="${tmp}:${PATH}"
cp "$0" "${tmp}/go"

# Use the real sources and Git data, but replace the dnspyre builder.
mkdir -p "${tmp}/repo/tools/dnspyre"
ln -s "${PWD}"/{.git,Makefile,cmd,scripts,test} "${tmp}/repo/"
ln -s "${tmp}/go" "${tmp}/repo/tools/dnspyre/build.sh"
cd "${tmp}/repo"

result="$(make -s perf-guard)"
expected=$'archive\nWORKTREE\n'
expected+='<--preset><standard><--seed><42><--output><>'
[[ "${result}" == "${expected}" ]]

# Resolving .. before the symlink would put builds in links instead of tmp.
mkdir "${tmp}/links" "${tmp}/child"
ln -s ../child "${tmp}/links/link"
result="$(TMPDIR=../links/link/.. make -s perf-guard)"
[[ "${result}" == "${expected}" ]]

result="$(make -s benchmark-compare \
  BASE="$(git rev-parse HEAD)" CANDIDATE=HEAD \
  PRESET=quick SEED=7 GOMAXPROCS=3 DNSPYRE='my client' OUTPUT='my results' \
  PROFILE=tiny WARMUP=0 DURATION=1s ROUNDS=1 CONCURRENCY=16 RATE=0)"
expected=$'archive\narchive\n'
expected+='<--preset><quick><--seed><7><--output><my results>'
expected+='<--gomaxprocs=3><--profile=tiny><--warmup=0><--duration=1s>'
expected+='<--rounds=1><--concurrency=16><--rate=0>'
[[ "${result}" == "${expected}" ]]

export BASE=WORKTREE
result="$(GOMAXPROCS=2 SERVER_GOMAXPROCS=4 make -s perf-guard)"
[[ "${result}" == *'<--gomaxprocs=4>' ]]
if make -s perf-guard CANDIDATE=--invalid >/dev/null 2>&1; then exit 1; fi
if make -s perf-guard RUN_STATUS=23 >/dev/null 2>&1; then exit 1; fi
status=0
FAIL_BUILD=1 ./scripts/benchmark-compare.sh >/dev/null || status=$?
[[ "${status}" == 17 ]]
RUN_STATUS=23 ./scripts/benchmark-compare.sh >/dev/null || status=$?
[[ "${status}" == 23 ]]
mkfifo "${tmp}/fifo"
for child in builder runner; do
  status=0
  INTERRUPT="${child}" ./scripts/benchmark-compare.sh >/dev/null || status=$?
  [[ "${status}" == 143 && -f "${tmp}/stopped" ]]
  rm "${tmp}/stopped"
done
if compgen -G "${tmp}/shadowdns-compare.*" >/dev/null; then exit 1; fi

result="$(make -s benchmark SUITE=throughput DNSPYRE='my client')"
[[ "${result}" == *'<--dnspyre><my client>'* && ! -e bin/dnspyre ]]
result="$(make -s benchmark SUITE=throughput)"
[[ "${result}" == *"<--dnspyre><${PWD}/bin/dnspyre>"* && -x bin/dnspyre ]]
rm -r bin
make -s benchmark-dnspyre >/dev/null
[[ -x bin/dnspyre ]]
echo 'Benchmark comparison wrapper tests passed.'
