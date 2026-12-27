#!/usr/bin/env bash
set -euo pipefail

# The native test step leaves a coverage-instrumented executable on this
# runner. Automatic scenarios can also run after a failed or skipped step.
driver="${RUNNER_TEMP:?}/update.test.exe"
if [[ ! -f "$driver" ]]; then
  go test -c -coverpkg=./internal/update -o "$driver" ./internal/update
fi

# Match go test's working directory so the fixtures can find the repository.
# Each invocation has a fresh process, environment and coverage profile.
cd internal/update
exec "$driver" -test.run "$1" -test.v -test.count=1 -test.timeout "$2" -test.coverprofile="../../$3"
