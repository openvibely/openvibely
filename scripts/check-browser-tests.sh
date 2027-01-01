#!/usr/bin/env bash
# Check declarations even in files excluded by this host's build tags. Indirect
# calls through helpers are also checked at runtime by TemplateChromePath.
set -eu
awk '
  FNR == 1 || /^func / { name = "" }
  /^func Test/ {
    name = $2
    sub(/\(.*/, "", name)
    valid = name ~ /^TestBrowser(Functional|Performance|Component)_[[:alnum:]]/ ||
      (FILENAME ~ /\/pages\// && name ~ /^TestBrowserLogic_[[:alnum:]]/)
    # Dump parser and process unit tests do not start a browser.
    dumpUnit = FILENAME ~ /handler\/browser_dump_test.go$/ && name ~ /^TestBrowser(DOMDumpCompletion|DOMDumpIgnoresClosingTagInScript|DumpProcessLifecycle)$/
    if (!valid && !dumpUnit && (name ~ /^TestBrowser/ || name ~ /InChrome$/)) report()
  }
  /findChromeForBrowserTest\(t\)|handlerTestChromePath\(t\)|chatNavigationChromePath\(t\)|testChromePath\(t\)|reconnectTestChrome\(t\)|runReconnectChromeFixture\(t,|runIncrementalChatBrowser\(t,|runBrowserLogic\(t,/ {
    if (name && !valid) report()
    if (name && /runBrowserLogic\(t,/ && name !~ /^TestBrowserLogic_/) report()
  }
  function report() {
    print FILENAME ":" FNR ": " name " has no matching browser suite (see docs/ui-tests.md)"
    failed = 1
  }
  END { exit failed }
' internal/handler/*_test.go web/templates/components/*_test.go web/templates/pages/*_test.go
