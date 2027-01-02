#!/usr/bin/env bash
# Runs every Go fuzz target for the given time each (default 10m), or one
# target when its package and name are given. fuzz.yml gives each target in
# the list its own job.
# Usage: scripts/fuzz.sh [duration]
#        scripts/fuzz.sh <duration> <package> <target>
#        scripts/fuzz.sh --list   (a "<package> <target>" line per target)
set -euo pipefail
cd "$(dirname "$0")/.."

list() {
  grep -roE --include='*_test.go' '^func Fuzz[A-Za-z0-9_]+' cmd internal compat |
    sed -E 's|^(.*)/[^/]+:func (.*)$|./\1 \2|' | sort
}

fuzz() {
  echo "== $2 $3 ($1)"
  # Go minimises every input that finds new coverage, for up to 60s by
  # default and in time that grows with the square of the input's size.
  # On binary formats (Parquet) that left the fuzzer running almost no
  # inputs, so cap minimisation at 2,000 tries.
  go test -run '^$' -fuzz "^${3}\$" -fuzztime "$1" -fuzzminimizetime 2000x "$2"
}

if [ "${1:-}" = "--list" ]; then
  list
  exit 0
fi
duration="${1:-10m}"
if [ "$#" -eq 3 ]; then
  fuzz "$duration" "$2" "$3"
  exit 0
fi
found=0
# The list is read on file descriptor 3, so nothing that go test runs can
# consume it from standard input.
while read -r pkg target <&3; do
  found=$((found + 1))
  fuzz "$duration" "$pkg" "$target"
done 3< <(list)
echo "Ran $found fuzz targets."
