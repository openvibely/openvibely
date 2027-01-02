#!/usr/bin/env bash
# The full run and the focused targets share the same level-to-package mapping.
set -eu
failed=0
suite() {
  local package=$1 pattern=$2 timeout=$3
  shift 3
  # Keep collecting results from later packages and levels after a failure.
  go test "./$package" -run "^TestBrowser${pattern}_" -count=1 -timeout "$timeout" -v "$@" || failed=1
}

handlers() {
  local level=$1 pattern=$2
  local flags=(-coverpkg=./...)
  if [[ -n ${UI_COVERAGE_DIR:-} ]]; then
    flags+=("-coverprofile=$UI_COVERAGE_DIR/coverage.handler-ui.$level.out")
  fi
  suite internal/handler "$pattern" 30m "${flags[@]}"
}

run_level() {
  local level=$1 start=$SECONDS
  echo "Running UI level $level"
  case "$level" in
    logic)
      suite web/templates/pages Logic 10m
      node --test web/tests/page_lifecycle.test.cjs || failed=1 ;;
    components)
      handlers "$level" Component
      suite web/templates/components Component 20m
      suite web/templates/pages Component 20m ;;
    e2e)
      handlers "$level" Functional
      suite web/templates/components Functional 20m
      suite web/templates/pages Functional 60m ;;
    performance)
      handlers "$level" Performance
      suite web/templates/components Performance 120s
      suite web/templates/pages Performance 60m ;;
    *) echo "Unknown UI level $level" >&2; exit 2 ;;
  esac
  echo "UI level $level elapsed $((SECONDS - start))s"
}

if [[ ${1:?expected a UI level} == all ]]; then
  scripts/check-browser-tests.sh
  for level in logic components e2e performance; do
    run_level "$level"
  done
else
  run_level "$1"
fi
exit "$failed"
