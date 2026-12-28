package tooling_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssetFetchCDNFailure(t *testing.T) {
	// Run the build's download code without starting Tailwind or touching dist.
	script := readFile(t, filepath.Join(repoRoot(t), "scripts", "build-assets.sh"))
	setup, _, ok := strings.Cut(script, "tailwind=$(fetch ")
	if !ok {
		t.Fatal("cannot locate start of asset build")
	}
	cmd := exec.Command("bash", "-c", setup+`
cache=$PWD
if ! command -v shasum >/dev/null; then
  shasum() { shift 2; sha256sum "$@"; }
fi
curl() {
  while [[ $1 != -o ]]; do shift; done
  case "$3" in
    "$DAISYUI_URL") echo 'HTTP 403' >&2; return 22 ;;
    "https://unpkg.com/daisyui@${DAISYUI_VERSION}/dist/full.css")
      printf '%s' "$body" > "$2"
      return "$status" ;;
    *) return 1 ;;
  esac
}
body=stylesheet
pin=$(printf '%s' "$body" | shasum -a 256 | cut -d' ' -f1)
# A failed transfer must be discarded even if it left matching bytes behind.
status=22
if file=$(fetch "$DAISYUI_URL" "$pin"); then exit 1; fi
[[ ! -e "$cache/$pin" && ! -e "$cache/$pin.tmp" ]]
status=0
file=$(fetch "$DAISYUI_URL" "$pin")
[[ $(cat "$file") == "$body" ]]
rm "$file"
body=corrupt
if file=$(fetch "$DAISYUI_URL" "$pin"); then exit 1; fi
[[ ! -e "$cache/$pin" && ! -e "$cache/$pin.tmp" ]]
`)
	cmd.Dir = t.TempDir()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("asset mirror verification failed: %v\n%s", err, output)
	}
}
