#!/usr/bin/env bash
# Builds the front-end assets embedded in the OpenVibely binary (web/static/dist) from
# pinned downloads. No Node: CSS is built with Tailwind's standalone binary.
#
#   scripts/build-assets.sh                 # download pinned inputs, rebuild dist/
#   scripts/build-assets.sh --check         # rebuild, then fail if dist/ changed (CI)
#   scripts/build-assets.sh --check-latest  # show the newest published version of each pin
#
# Updating a library: change its version and URL below, set its sha256 to the new file's
# (`curl -sL <url> | shasum -a 256`), run this script, and commit the script and dist/.
#
# Rebuild whenever templates change: the stylesheets only contain classes that appear
# written out in full in web/templates or internal Go files.
#
# Output keeps the cascade the old CDN setup had:
#   app.css            DaisyUI (unused components removed), loaded where the DaisyUI CDN
#                      stylesheet was
#   app-utilities.css  Tailwind's reset and utility classes, loaded last in <head> where
#                      the Tailwind CDN script injected them
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
assets="$root/web/assets"
cache="$assets/.cache"
dist="$root/web/static/dist"
mode=${1:-}

TAILWIND_VERSION=3.4.17
DAISYUI_VERSION=4.12.14

# dist path | source URL | sha256
FILES=(
  "vendor/htmx.min.js|https://cdn.jsdelivr.net/npm/htmx.org@2.0.11/dist/htmx.min.js|d6fdc75f204e6bdefa99b69bf1e6d4ac69b8a364f77929f45c13476b4000f717"
  "vendor/idiomorph-ext.min.js|https://cdn.jsdelivr.net/npm/idiomorph@0.3.0/dist/idiomorph-ext.min.js|763ad5ebd0963ea9436cb480f303fc4b7e543c37c649925f032c568b4dbab7e6"
  "vendor/mermaid.min.js|https://cdn.jsdelivr.net/npm/mermaid@11.17.0/dist/mermaid.min.js|8d8e0eec56d3a83b4b3c87f42050845546dee93ebe1875d2117c12e6947c0cb3"
  "vendor/mermaid.LICENSE|https://cdn.jsdelivr.net/npm/mermaid@11.17.0/LICENSE|ec9fb67dcb25eccc416ed56e1aab819222c805a2a4bfe4cb19e7556bf2ffde80"
  "vendor/marked.min.js|https://cdn.jsdelivr.net/npm/marked@15.0.4/marked.min.js|74c9f2e02c180c3e6caa09881a0b24032c86473af90acb1c87b6dc7255d491dd"
  "vendor/highlight.min.js|https://cdn.jsdelivr.net/npm/@highlightjs/cdn-assets@11.11.1/highlight.min.js|c4a399dd6f488bc97a3546e3476747b3e714c99c57b9473154c6fb8d259b9381"
  "vendor/highlight-github-dark.min.css|https://cdn.jsdelivr.net/npm/@highlightjs/cdn-assets@11.11.1/styles/github-dark.min.css|9f208d022102b1d0c7aebfecd8e42ca7997d5de636649d2b31ea63093d809019"
  "vendor/chart.umd.min.js|https://cdn.jsdelivr.net/npm/chart.js@4.4.1/dist/chart.umd.js|74401d738dd3e03ee5dfb3b6841210fe2c4ead8a960c4011ca4ba0b78a9fd8f3"
)
DAISYUI_URL="https://cdn.jsdelivr.net/npm/daisyui@${DAISYUI_VERSION}/dist/full.css"
DAISYUI_SHA256=23631336a8036404206b974e543c2e7842d250ff10b522fb0d8d0df6f7bbadb3

if [[ "$mode" == "--check-latest" ]]; then
  latest() { curl -fsSL "https://registry.npmjs.org/$1/latest" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p'; }
  printf '%-26s %-10s %s\n' package pinned latest
  printf '%-26s %-10s %s\n' tailwindcss "$TAILWIND_VERSION" "$(latest tailwindcss)"
  printf '%-26s %-10s %s\n' daisyui "$DAISYUI_VERSION" "$(latest daisyui)"
  seen=" "
  for entry in "${FILES[@]}"; do
    url=${entry#*|}; url=${url%%|*}
    path=${url#https://cdn.jsdelivr.net/npm/}
    if [[ "$path" == @* ]]; then spec=$(cut -d/ -f1-2 <<<"$path"); else spec=${path%%/*}; fi
    name=${spec%@*}; version=${spec##*@}
    [[ "$seen" == *" $name "* ]] && continue
    seen+="$name "
    printf '%-26s %-10s %s\n' "$name" "$version" "$(latest "$name")"
  done
  exit 0
fi

case "$(uname -s)-$(uname -m)" in
  Darwin-arm64)              tw_platform=macos-arm64; tw_sha=a1d0c7985759accca0bf12e51ac1dcbf0f6cf2fffb62e6e0f62d091c477a10a3 ;;
  Darwin-x86_64)             tw_platform=macos-x64;   tw_sha=6cbdad74be776c087ffa5e9a057512c54898f9fe8828d3362212dfe32fc933a3 ;;
  Linux-x86_64)              tw_platform=linux-x64;   tw_sha=7d24f7fa191d2193b78cd5f5a42a6093e14409521908529f42d80b11fde1f1d4 ;;
  Linux-aarch64|Linux-arm64) tw_platform=linux-arm64; tw_sha=69b1378b8133192d7d2feb12a116fa12d035594f58db3eff215879e4ad8cf39b ;;
  *) echo "unsupported platform $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac
TAILWIND_URL="https://github.com/tailwindlabs/tailwindcss/releases/download/v${TAILWIND_VERSION}/tailwindcss-${tw_platform}"

# fetch downloads url into the cache (keyed by checksum), verifies it, and prints its path.
fetch() {
  local url=$1 sha=$2 path="$cache/$2"
  if [[ ! -f "$path" ]] || [[ "$(shasum -a 256 "$path" | cut -d' ' -f1)" != "$sha" ]]; then
    mkdir -p "$cache"
    curl -fsSL --retry 3 -o "$path.tmp" "$url"
    local got
    got=$(shasum -a 256 "$path.tmp" | cut -d' ' -f1)
    if [[ "$got" != "$sha" ]]; then
      rm -f "$path.tmp"
      echo "checksum mismatch for $url: got $got, pinned $sha" >&2
      exit 1
    fi
    mv "$path.tmp" "$path"
  fi
  echo "$path"
}

tailwind=$(fetch "$TAILWIND_URL" "$tw_sha")
chmod +x "$tailwind"
daisyui=$(fetch "$DAISYUI_URL" "$DAISYUI_SHA256")

# Build in isolation so a failed download or CSS compilation preserves the
# previous embedded bundle.
output_dist="$dist"
dist=$(mktemp -d "$root/web/static/.dist-build.XXXXXX")
trap 'rm -rf "$dist"' EXIT
mkdir -p "$dist/vendor"
cp "$assets/retry.js" "$dist/retry.js"
cp "$assets/panel-scroll.js" "$dist/panel-scroll.js"
cp "$assets/permission-errors.js" "$dist/permission-errors.js"
cp "$assets/plugin-nav-overflow.js" "$dist/plugin-nav-overflow.js"
cp "$assets/page-chat.js" "$dist/page-chat.js"
cp "$assets/model-provider-icons.js" "$dist/model-provider-icons.js"
cp "$assets/chat-input-requests.js" "$dist/chat-input-requests.js"
cp "$assets/thread-empty-stage.js" "$dist/thread-empty-stage.js"
cp "$assets/ov-avatar.png" "$dist/ov-avatar.png"
cp "$assets/ov-avatar-light.png" "$dist/ov-avatar-light.png"
# Desktop viewer code is embedded, never served as executable JS from an agent's computer.
NOVNC_VERSION=1.6.0
novnc=$(fetch "https://codeload.github.com/novnc/noVNC/tar.gz/refs/tags/v${NOVNC_VERSION}" "5066103959ef4e9b10f37e5a148627360dd8414e4cf8a7db92bdbd022e728aaa")
mkdir -p "$cache/novnc" "$dist/vendor/novnc"
tar -xzf "$novnc" -C "$cache/novnc" --strip-components=1 "noVNC-${NOVNC_VERSION}/core" "noVNC-${NOVNC_VERSION}/vendor" "noVNC-${NOVNC_VERSION}/LICENSE.txt" "noVNC-${NOVNC_VERSION}/docs/LICENSE.MPL-2.0" "noVNC-${NOVNC_VERSION}/docs/LICENSE.BSD-3-Clause"
cp -R "$cache/novnc/core" "$cache/novnc/vendor" "$dist/vendor/novnc/"
# Reduce slow-trackpad batching; retain VNC wheel input for all desktop apps.
# Fail on upstream changes rather than silently dropping this adjustment.
rfb="$dist/vendor/novnc/core/rfb.js"
grep -q '^const WHEEL_STEP = 50; // Pixels needed for one step$' "$rfb"
sed 's/^const WHEEL_STEP = 50; \/\/ Pixels needed for one step$/const WHEEL_STEP = 35; \/\/ OV: lower threshold for slow trackpad scrolling/' "$rfb" > "$rfb.tmp"
mv "$rfb.tmp" "$rfb"
cp "$cache/novnc/LICENSE.txt" "$cache/novnc/docs/LICENSE.MPL-2.0" "$cache/novnc/docs/LICENSE.BSD-3-Clause" "$dist/vendor/novnc/"

cp "$assets/kanban.js" "$dist/kanban.js"
cp "$assets/page-navigation.js" "$dist/page-navigation.js"
cp "$assets/task-mentions.js" "$dist/task-mentions.js"
cp "$assets/task-checklist.js" "$dist/task-checklist.js"
cp "$assets/thread-navigation.js" "$dist/thread-navigation.js"
cp "$assets/prompt-history.js" "$dist/prompt-history.js"
cp "$assets/prompt-navigation.js" "$dist/prompt-navigation.js"
cp "$assets/prompt-navigation.css" "$dist/prompt-navigation.css"
cp "$assets/task-workspaces.js" "$dist/task-workspaces.js"
cp "$assets/workspace-tabs.js" "$dist/workspace-tabs.js"
cp "$assets/task-pane-host.js" "$dist/task-pane-host.js"
cp "$assets/workspace-tab-controller.js" "$dist/workspace-tab-controller.js"
cp "$assets/thread-output-window.js" "$dist/thread-output-window.js"
cp "$assets/live-transport.js" "$dist/live-transport.js"
cp "$assets/thread-snapshots.js" "$dist/thread-snapshots.js"
cp "$assets/code-copy.js" "$dist/code-copy.js"
cp "$assets/conversation-renderer.js" "$dist/conversation-renderer.js"
cp "$assets/chat-composer.js" "$dist/chat-composer.js"
cp "$assets/chat-rendering.js" "$dist/chat-rendering.js"
{
  cat "$root/web/templates/http_client.js"
  echo '(function () {'
  cat "$root/web/templates/model_name_sort.js"
  echo
  cat "$root/web/templates/components/conversation_model_picker.js"
  echo
  echo '})();'
} >"$dist/chat-model-picker.js"
cp "$assets/chat-virtual-list.js" "$dist/chat-virtual-list.js"
for entry in "${FILES[@]}"; do
  IFS='|' read -r dest url sha <<<"$entry"
  cp "$(fetch "$url" "$sha")" "$dist/$dest"
done

# Pinned document/media libraries ported with their licenses from digital-agency.
(cd "$assets/file-vendor" && shasum -a 256 -c SHA256SUMS >/dev/null)
cp -R "$assets/file-vendor/." "$dist/vendor/"
rm "$dist/vendor/SHA256SUMS"
cp -R "$assets/files/." "$dist/"

# The layout versions file-sheets.js via static.URL. Version its nested
# dependencies from the inside out using the same 12-character digest.
xlsx_hash=$(shasum -a 256 "$dist/vendor/xlsx.full.min.js" | cut -c1-12)
sed "s|'/static/vendor/xlsx[.]full[.]min[.]js'|'/static/vendor/xlsx.full.min.js?v=$xlsx_hash'|" \
  "$assets/files/file-spreadsheet-worker.js" > "$dist/file-spreadsheet-worker.js"
worker_hash=$(shasum -a 256 "$dist/file-spreadsheet-worker.js" | cut -c1-12)
sed "s|'/static/file-spreadsheet-worker[.]js'|'/static/file-spreadsheet-worker.js?v=$worker_hash'|" \
  "$assets/files/file-sheets.js" > "$dist/file-sheets.js"

# Tailwind drops rules in @layer components whose classes never appear in the content
# files, which removes the DaisyUI components the app does not use.
{
  echo '@tailwind components;'
  echo '@layer components {'
  cat "$daisyui"
  echo '}'
} >"$cache/app.input.css"
printf '@tailwind base;\n@tailwind utilities;\n' >"$cache/app-utilities.input.css"

cd "$assets"
# pipefail preserves compilation failures while labeling parallel build output.
build_css() {
  local name=$1
  "$tailwind" -c tailwind.config.js -i "$cache/$name.input.css" -o "$dist/$name.css" --minify 2>&1 |
    while IFS= read -r line || [[ -n "$line" ]]; do
      [[ -z "$line" ]] || printf '[%s.css] %s\n' "$name" "$line" >&2
    done
}
build_css app &
app_pid=$!
build_css app-utilities &
utilities_pid=$!
app_status=0
utilities_status=0
wait "$app_pid" || app_status=$?
wait "$utilities_pid" || utilities_status=$?
if [[ "$app_status" -ne 0 || "$utilities_status" -ne 0 ]]; then
  echo "Tailwind asset build failed (app.css: $app_status, app-utilities.css: $utilities_status)." >&2
  exit 1
fi

for stylesheet in app.css app-utilities.css; do
  if [[ ! -s "$dist/$stylesheet" ]]; then
    echo "Asset build did not produce $stylesheet." >&2
    exit 1
  fi
done
rm -rf "$output_dist"
mv "$dist" "$output_dist"

if [[ "$mode" == "--check" ]]; then
  if [[ -n "$(git -C "$root" status --porcelain -- web/static/dist)" ]]; then
    echo "web/static/dist is out of date; run scripts/build-assets.sh and commit the result." >&2
    git -C "$root" status --short -- web/static/dist >&2
    exit 1
  fi
fi
echo "built $(du -sh "$output_dist" | cut -f1) of assets in web/static/dist"
