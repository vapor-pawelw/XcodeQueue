#!/bin/sh
# Headless release check for the committed sources. No app launch or installation.
set -eu
cd "$(dirname "$0")/../.."
work=$(mktemp -d "${TMPDIR:-/tmp}/xq-packaging.XXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
export HOME="$work/home" CFFIXED_USER_HOME="$work/home"
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GOPROXY=off GOTOOLCHAIN=local GOWORK=off
export CODESIGN_IDENTITY=- BUNDLE_ID=dev.xcodequeue.gui.packaging
unset XQ_BIN GOFLAGS GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR
mkdir -p "$HOME" "$work/export/source archive"
git archive --output="$work/sources.tar" HEAD
cd "$work/export/source archive"
tar -xf "$work/sources.tar"

app=gui/build/XcodeQueue.app
plist="$app/Contents/Info.plist"
helper="$app/Contents/Helpers/xq"
check_build() {
  gui/scripts/build-app.sh release
  go build -trimpath -o "$work/standalone" ./cmd/xq
  codesign --verify --deep --strict "$app"
  codesign --verify --strict "$helper"
  [ "$(plutil -extract CFBundleIdentifier raw "$plist")" = "$BUNDLE_ID" ]
  [ "$(plutil -extract CFBundleShortVersionString raw "$plist")" = "$1" ]
  [ "$(plutil -extract CFBundleVersion raw "$plist")" = "$2" ]
  [ "$(plutil -extract XQVersion raw "$plist")" = "$3" ]
  [ "$(env -i "$helper" --version)" = "xq $3" ]
  [ "$(env -i "$work/standalone" version)" = "xq $3" ]
  if LC_ALL=C grep -aFq "$(pwd -P)" "$app/Contents/MacOS/XQueueGUI" "$helper" "$plist"; then
    echo "Release contains the checkout path" >&2
    exit 1
  fi
}

check_build 0.0.0 1 dev
grep -q 'dev' "$app/Contents/Resources/Credits.rtf"
cp "$helper" "$work/prebuilt xq"
icon=$(plutil -extract CFBundleIconFile raw "$plist")
iconutil -c iconset -o "$work/test.iconset" "$app/Contents/Resources/$icon"
for size in 16 32 128 256 512; do
  for scale in 1 2; do
    suffix=
    if [ "$scale" = 2 ]; then suffix=@2x; fi
    file="$work/test.iconset/icon_${size}x${size}${suffix}.png"
    dimensions=$(sips -g pixelWidth -g pixelHeight "$file")
    pixels=$((size * scale))
    echo "$dimensions" | grep -q "pixelWidth: $pixels$"
    echo "$dimensions" | grep -q "pixelHeight: $pixels$"
  done
done

# A parent repository's HEAD does not identify an unpacked source archive.
git -C .. init -q
git -C .. -c user.name=fixture -c user.email=fixture@example.invalid commit -q --allow-empty -m unrelated
go build -trimpath -o "$work/nested" ./cmd/xq
[ "$(env -i "$work/nested" --version)" = "xq dev" ]

# Give this same source tree a known UTC date across a timezone boundary.
git init -q
git add .
export GIT_AUTHOR_DATE=2026-03-05T00:01:02+01:00 GIT_COMMITTER_DATE=2026-03-05T00:01:02+01:00
git -c user.name=fixture -c user.email=fixture@example.invalid commit -qm source
git -c user.name=fixture -c user.email=fixture@example.invalid commit -q --allow-empty -m second
revision=$(git rev-parse HEAD | cut -c1-12)
check_build 2026.3.4 2 "2026.3.4 ($revision)"
grep -q "$revision" "$app/Contents/Resources/Credits.rtf"

# A missing override must leave the verified bundle in place. A working
# override keeps its own identity, even when it came from different sources.
if XQ_BIN="$work/missing" gui/scripts/build-app.sh release >"$work/expected-failure.log" 2>&1; then
  echo "Unexpected success with a missing XQ_BIN" >&2
  exit 1
fi
codesign --verify --deep --strict "$app"
[ "$("$helper" version)" = "xq 2026.3.4 ($revision)" ]
# The previous bundle may contain a read-only directory. Publishing still
# succeeds, while cleanup reports the old staging directory separately.
chmod 555 "$app/Contents/Resources"
check_warning=no
if [ ! -w "$app/Contents/Resources" ]; then check_warning=yes; fi
XQ_BIN="$work/prebuilt xq" gui/scripts/build-app.sh release 2>"$work/override.log" || {
  cat "$work/override.log" >&2
  exit 1
}
if [ "$check_warning" = yes ]; then
  chmod 755 gui/build/.XcodeQueue.*/XcodeQueue.app/Contents/Resources
  grep -q 'Warning: could not fully remove the old build' "$work/override.log"
fi
codesign --verify --deep --strict "$app"
[ "$("$helper" --version)" = "xq dev" ]
echo "Verified app and helper signatures, icon sizes, source versions, overrides and failed replacement."
