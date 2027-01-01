#!/usr/bin/env bash
# CI collects a single coverage profile for every handler browser test. The
# focused commands select the corresponding subset of those same handlers.
set -eu
mode=${1:?expected a UI suite}
shift
failed=0
suite() {
  local package=$1 pattern=$2 timeout=$3
  shift 3
  # Keep collecting results from later levels even if one package fails.
  go test "./$package" -run "^TestBrowser${pattern}_" -count=1 -timeout "$timeout" -v "$@" || failed=1
}
handlers() { suite internal/handler "$1" 30m -coverpkg=./... "${@:2}"; }
logic() { suite web/templates/pages Logic 10m; }
components() {
  suite web/templates/components '(Functional|Component)' 20m
  suite web/templates/pages Component 20m
}
e2e() { suite web/templates/pages Functional 60m; }
performance() {
  suite web/templates/components Performance 120s
  suite web/templates/pages Performance 60m
}
case "$mode" in
  all) scripts/check-browser-tests.sh; handlers '(Functional|Component|Performance)'; logic; components; e2e; performance ;;
  logic) logic ;;
  components) handlers Component; components ;;
  e2e) handlers Functional; e2e ;;
  performance) handlers Performance; performance ;;
  handlers) handlers '(Functional|Component|Performance)' "$@" ;;
  template-components) components ;;
  page-e2e) e2e ;;
  template-performance) performance ;;
  *) echo "Unknown UI suite $mode" >&2; exit 2 ;;
esac
exit "$failed"
