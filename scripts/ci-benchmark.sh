#!/bin/bash
# Run the benchmark selected in .github/workflows/benchmark.yml and write the
# job summary. Empty inputs, as on pull requests, select the quick Tiny check.
#
# Performance changes are advisory here. Wrong answers, invalid measurements,
# interruptions and execution errors still fail the job.
# shellcheck disable=SC2016 # Backticks in single quotes are Markdown.
set -euo pipefail

readonly RESULTS=benchmark-results
readonly SUMMARY="${GITHUB_STEP_SUMMARY:-/dev/stdout}"
readonly SUMMARY_FILTER="${BASH_SOURCE[0]%/*}/benchmark-summary.jq"

# Accept a branch, a tag or a commit and pin it to a commit ID. Remote branches
# come first because CI checks out only the selected branch locally.
resolve_ref() {
  local name
  for name in "refs/remotes/origin/$1" "refs/tags/$1" "$1"; do
    if git rev-parse --verify --quiet --end-of-options "${name}^{commit}"; then
      return
    fi
  done
  echo 'Unknown ref: expected a branch, tag or commit in this repository' >&2
  return 1
}

# Interrupted or failed runs may stop before publishing a result.
summarize() {
  local result="$1/result.json" status
  if [[ ! -f "${result}" ]]; then
    printf '\n**No result was published. See the job log.**\n' >>"${SUMMARY}"
    return
  fi
  jq -r -f "${SUMMARY_FILTER}" "${result}" >>"${SUMMARY}"
  status="$(jq -r .status "${result}")"
  case "${status}" in
    COMPLETE | PASS) ;;
    *) echo "::warning title=Benchmark::${status}: see the job summary" ;;
  esac
}

# Tolerate only reasons that describe performance or measurement noise. The
# runner stops at the first reason per scenario, so check every side as well.
answers_and_runs_valid() {
  jq -e '
    ([.result.rounds[]
      | .invalid_reasons, (.baseline, .candidate | .throughput.invalid_reasons)
      | .[]?] == [])
    and all(.result.reasons[]; test(": (" + ([
        "not_formal_three_round_comparison", "io_errors",
        "[a-z0-9_]+_unavailable", "(qps|p99)_range_above_[0-9]+_pp",
        "qps_drop_above_[0-9]+_percent",
        "[a-z0-9_]+_increase_above_[0-9]+_percent"
      ] | join("|")) + ")$"))
  ' "$1/result.json" >/dev/null
}

# Make reports every recipe failure as 2, so use its message to recognize exit
# status 1. Any other error follows the verdict and must not be hidden by it.
verdict_is_only_error() {
  local tail pattern
  pattern=$'^comparison (FAIL|INCONCLUSIVE): [^\n]*\nmake: [^\n]* Error 1$'
  tail="$(tail -n 2 "$1")"
  [[ "${tail}" =~ ${pattern} ]]
}

run_compare() {
  local status=0 log
  BASE="$(resolve_ref "${INPUT_BASELINE:-main}")"
  if [[ -n "${INPUT_CANDIDATE:-}" ]]; then
    CANDIDATE="$(resolve_ref "${INPUT_CANDIDATE}")"
  else
    CANDIDATE="$(git rev-parse HEAD)"
  fi
  export BASE CANDIDATE PRESET="${INPUT_PRESET:-quick}"
  export OUTPUT="${RESULTS}/compare"
  printf 'Baseline `%s`, candidate `%s`, preset `%s`.\n' \
    "${BASE}" "${CANDIDATE}" "${PRESET}" >>"${SUMMARY}"

  mkdir -p "${RESULTS}"
  log="$(mktemp)"
  make -s benchmark-compare 2>&1 | tee "${log}" || status=$?
  summarize "${OUTPUT}"
  if (( status != 0 )) && ! verdict_is_only_error "${log}"; then
    return "${status}"
  fi
  if ! answers_and_runs_valid "${OUTPUT}"; then
    echo 'The comparison has wrong answers or invalid measurements' >&2
    return 1
  fi
}

run_suite() {
  local failed=0 modes="${INPUT_MODE:-both}"
  export SUITE="$1" PROFILE="${INPUT_PROFILE:-tiny}" MODE OUTPUT
  case "${SUITE}" in
    throughput)
      export SCENARIO="${INPUT_SCENARIO:-mixed}" WARMUP=5s DURATION=15s
      ;;
    reload) export CHANGE_PERCENT="${INPUT_CHANGE_PERCENT:-1}" ;;
  esac
  printf 'Commit `%s`.\n' "$(git rev-parse HEAD)" >>"${SUMMARY}"
  if [[ "${modes}" == both ]]; then
    modes='alias standalone'
  fi
  # Both modes share the host, so never measure them at the same time. Run the
  # second even if the first fails: each result is useful on its own.
  for MODE in ${modes}; do
    OUTPUT="${RESULTS}/${SUITE}-${MODE}"
    make -s benchmark || failed=1
    summarize "${OUTPUT}"
  done
  return "${failed}"
}

main() {
  local suite="${INPUT_SUITE:-throughput}"
  cat >>"${SUMMARY}" <<'EOF'
# Benchmark

Performance on shared runners is for reference only. A passing job does not
mean that the change passed the local Perf-Guard.

EOF
  if [[ "${suite}" == compare ]]; then
    run_compare
  else
    run_suite "${suite}"
  fi
}

main "$@"
