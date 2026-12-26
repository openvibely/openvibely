#!/usr/bin/env bash
set -euo pipefail

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

handler=$(go list ./internal/handler)
packages=$(go list ./...)
others=()
while IFS= read -r package; do
  if [[ "$package" != "$handler" ]]; then
    others+=("$package")
  fi
done <<< "$packages"

# The handler package takes longer than all the other packages in parallel.
# Use complementary filters so new tests, fuzz seeds and examples are included.
# Reserve two of the four hosted cores for the remaining packages.
flags=(-count=1 -timeout 30m -coverpkg=./... -covermode=set)
split='^Test[A-L]'
go test "${flags[@]}" -coverprofile="$tmp/first" -run "$split" "$handler" &
first=$!
go test "${flags[@]}" -coverprofile="$tmp/second" -skip "$split" "$handler" &
second=$!
status=0
go test "${flags[@]}" -coverprofile="$tmp/others" -p 2 "${others[@]}" || status=1
wait "$first" || status=1
wait "$second" || status=1
if ((status)); then
  exit 1
fi

# Go itself emits repeated blocks for shared dependencies under -coverpkg.
# Keep that format with a single header. go tool cover unions set-mode hits.
{
  echo "mode: set"
  awk 'FNR > 1' "$tmp/first" "$tmp/second" "$tmp/others"
} > coverage.txt
