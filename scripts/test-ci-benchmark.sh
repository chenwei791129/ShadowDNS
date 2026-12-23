#!/bin/bash
# Test the CI benchmark wrapper with a stand-in Makefile and no DNS load.
set -euo pipefail

# Stand in for the benchmark runner behind the Make targets.
fake_runner() {
  mkdir -p "${OUTPUT}"
  if [[ "$1" == benchmark ]]; then
    echo "${SUITE} ${PROFILE} ${MODE} ${SCENARIO:-} ${WARMUP:-}" \
      "${DURATION:-} ${CHANGE_PERCENT:-}" >>"${CALLS}"
    if [[ "${MODE}" == "${FAIL_MODE:-}" ]]; then exit 1; fi
    echo "${RUN_JSON}" >"${OUTPUT}/result.json"
    return
  fi
  echo "${BASE} ${CANDIDATE} ${PRESET} ${PROFILE:-}" >>"${CALLS}"
  if [[ -n "${COMPARE_JSON}" ]]; then
    echo "${COMPARE_JSON}" >"${OUTPUT}/result.json"
  fi
  if [[ -n "${MESSAGE:-}" ]]; then echo "${MESSAGE}" >&2; fi
  exit "${RUN_STATUS:-0}"
}

if [[ "${1:-}" == benchmark* ]]; then
  fake_runner "$1"
  exit
fi

fail() {
  echo "FAIL: $*" >&2
  cat "${tmp}/log" >&2
  exit 1
}

# Usage: expect pass|fail DESCRIPTION [NAME=VALUE...]
expect() {
  local want="$1" name="$2" got=pass
  shift 2
  rm -rf benchmark-results
  : >"${CALLS}"
  : >"${GITHUB_STEP_SUMMARY}"
  env "$@" "${script}" >"${tmp}/log" 2>&1 || got=fail
  [[ "${got}" == "${want}" ]] || fail "${name}: expected ${want}, got ${got}"
}

calls() {
  local got
  got="$(cat "${CALLS}")"
  [[ "${got}" == "$1" ]] || fail "unexpected calls: ${got}"
}

summary_has() {
  grep -qF -- "$1" "${GITHUB_STEP_SUMMARY}" || fail "summary lacks: $1"
}

# Usage: comparison VERDICT REASON [CANDIDATE_INVALID_REASONS_JSON]
comparison() {
  jq -cn --arg verdict "$1" --arg reason "mixed/alias: $2" \
    --argjson invalid "${3:-[]}" '
    {suite: "compare", status: $verdict, result: {
      reasons: [$reason],
      rounds: [{invalid_reasons: null,
        baseline: {throughput: {invalid_reasons: []}},
        candidate: {throughput: {invalid_reasons: $invalid}}}],
      summaries: [{scenario: "mixed", mode: "alias", verdict: $verdict,
        qps_percent: -7.126, p99_percent: null}]}}'
}

for name in $(compgen -e INPUT_); do unset "${name}"; done
unset PROFILE SCENARIO WARMUP DURATION CHANGE_PERCENT MAKEFLAGS
script_dir="$(cd "${0%/*}" && pwd -P)"
script="${script_dir}/ci-benchmark.sh"
tmp="$(mktemp -d)"
trap 'rm -rf -- "${tmp}"' EXIT
export RUNNER="${script_dir}/${0##*/}" CALLS="${tmp}/calls"
export GITHUB_STEP_SUMMARY="${tmp}/summary"

mkdir "${tmp}/repo"
cd "${tmp}/repo"
# shellcheck disable=SC2016 # Make expands the variable.
printf 'benchmark benchmark-compare:\n\t@"$$RUNNER" $@\n' >Makefile
git init -q
commit() {
  git -c user.name=test -c user.email=test@example.com \
    -c commit.gpgsign=false commit -q --allow-empty -m "$1"
  git rev-parse HEAD
}
old="$(commit old)"
git tag v1
git update-ref refs/remotes/origin/main "${old}"
head="$(commit head)"

RUN_JSON="$(jq -cn '{suite: "throughput", status: "COMPLETE", result: {
  dataset: {profile: "tiny", mode: "alias", seed: 42}, startup_ns: 12345678,
  throughput: {invalid_reasons: [], client: {completed_qps: 1234.567,
    p50_ns: 1000000, p95_ns: 2000000, p99_ns: 3456789, io_errors: 2}}}}')"
export RUN_JSON

# Pull requests have no inputs.
both=$'throughput tiny alias mixed 5s 15s \n'
both+='throughput tiny standalone mixed 5s 15s '
expect pass 'pull request'
calls "${both}"
summary_has '| throughput | 12.35 | 1234.57 | 1 | 2 | 3.46 | 2 |'
expect fail 'first mode fails' FAIL_MODE=alias
calls "${both}"
summary_has 'No result was published'
expect fail 'second mode fails' FAIL_MODE=standalone
expect pass 'manual reload' INPUT_SUITE=reload INPUT_PROFILE=small \
  INPUT_MODE=alias INPUT_SCENARIO=mixed INPUT_CHANGE_PERCENT=100
calls 'reload small alias    100'

export INPUT_SUITE=compare INPUT_PROFILE=tiny COMPARE_JSON
COMPARE_JSON="$(comparison INCONCLUSIVE not_formal_three_round_comparison)"
expect pass 'quick preset'
calls "${old} ${head} quick "
summary_has '| mixed | alias | INCONCLUSIVE | -7.13% | n/a |'
grep -q '^::warning' "${tmp}/log" || fail 'no warning for INCONCLUSIVE'
expect pass 'tag and commit' INPUT_BASELINE=v1 INPUT_CANDIDATE="${old}" \
  INPUT_PRESET=standard
calls "${old} ${old} standard "
expect fail 'unknown ref' INPUT_BASELINE=--help
calls ''
COMPARE_JSON="$(comparison INCONCLUSIVE io_errors)"
expect pass 'I/O errors only'

# These exit successfully with the quick preset, but the evidence is invalid.
COMPARE_JSON="$(comparison INCONCLUSIVE invalid_measurement)"
expect fail 'invalid measurement'
COMPARE_JSON="$(comparison INCONCLUSIVE io_errors '["id_mismatch"]')"
expect fail 'invalid candidate behind I/O errors'
COMPARE_JSON=
expect fail 'no comparison result'

export RUN_STATUS=1 MESSAGE='comparison FAIL: [mixed/alias: reason]'
COMPARE_JSON="$(comparison FAIL qps_drop_above_5_percent)"
expect pass 'performance regression'
summary_has 'compare: FAIL'
expect fail 'interrupted after the verdict' RUN_STATUS=143
expect fail 'error after the verdict' \
  MESSAGE="${MESSAGE}"$'\ncannot render report.html'
expect fail 'aborted comparison' MESSAGE='baseline measurement aborted: []'
COMPARE_JSON="$(comparison FAIL wrong_answer)"
expect fail 'wrong answer'
echo 'CI benchmark wrapper tests passed.'
