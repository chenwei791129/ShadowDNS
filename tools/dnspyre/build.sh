#!/bin/bash
# Build dnspyre with dnspyre-drain-v1.patch: tools/dnspyre/build.sh OUTPUT
set -euo pipefail

readonly MODULE=github.com/tantalor93/dnspyre/v3
readonly VERSION=v3.12.0
readonly FORK=dnspyre-drain-v1

child=''
cleanup() {
  trap '' HUP INT TERM
  if [[ -n "${child}" ]]; then
    # Go does not stop its compilers on TERM, so signal the whole group.
    kill -TERM -- "-${child}" 2>/dev/null || :
    wait "${child}" || :
  fi
  rm -rf -- "${tmp}"
}

main() {
  if (( $# != 1 )) || [[ -z "$1" ]]; then
    echo "usage: ${0##*/} OUTPUT" >&2
    exit 2
  fi
  local output="$1" tools version src dir file
  [[ "${output}" == /* ]] || output="${PWD}/${output}"
  tools="$(CDPATH='' cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
  export GOWORK=off
  # Resolve the path so that it stays valid after go -C.
  tmp="$(CDPATH='' cd -P -- "${TMPDIR:-/tmp}" && pwd -P)"
  tmp="$(mktemp -d "${tmp}/dnspyre-build.XXXXXXXX")"
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
  # Clean up compiler files too. Go ignores a go.mod directly in TMPDIR.
  mkdir "${tmp}/tmp"
  export TMPDIR="${tmp}/tmp"

  cp "${tools}/go.mod" "${tools}/go.sum" "${tmp}"
  version="$(go -C "${tmp}" list -m -mod=readonly -f '{{.Version}}' \
    "${MODULE}")"
  if [[ "${version}" != "${VERSION}" ]]; then
    echo "${FORK}.patch needs dnspyre ${VERSION}, got ${version}" >&2
    exit 1
  fi
  src="$(go -C "${tmp}" list -m -mod=readonly -f '{{.Dir}}' "${MODULE}")"
  # Dir is empty until the locked module is in the cache.
  if [[ -z "${src}" ]]; then
    go -C "${tmp}" mod download "${MODULE}"
    src="$(go -C "${tmp}" list -m -mod=readonly -f '{{.Dir}}' "${MODULE}")"
  fi

  # Create directories instead of copying the cache's read-only ones.
  mkdir -p "${tmp}/${FORK}/pkg/dnsbench/testdata"
  cp "${src}/LICENSE" "${src}/go.mod" "${src}/main.go" "${tmp}/${FORK}"
  cp "${src}/pkg/dnsbench/testdata/default-domains" \
    "${tmp}/${FORK}/pkg/dnsbench/testdata"
  for dir in cmd pkg/dnsbench pkg/printutils pkg/reporter; do
    mkdir -p "${tmp}/${FORK}/${dir}"
    for file in "${src}/${dir}"/*.go; do
      [[ "${file}" == *_test.go ]] || cp "${file}" "${tmp}/${FORK}/${dir}"
    done
  done
  chmod -R u+w "${tmp}/${FORK}"
  patch -d "${tmp}/${FORK}" -p1 -F0 -s <"${tools}/${FORK}.patch"

  go -C "${tmp}" mod edit -replace="${MODULE}@${VERSION}=./${FORK}"
  # Bash defers traps for foreground commands, so wait for the build instead.
  # Job control gives it its own process group.
  set -m
  go -C "${tmp}" build -mod=readonly -trimpath -buildvcs=false \
    -ldflags="-X ${MODULE}/cmd.Version=${VERSION}+shadowdns.drain1" \
    -o "${output}" "${MODULE}" &
  child=$!
  wait "${child}"
  child=''
}

main "$@"
