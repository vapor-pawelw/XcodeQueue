#!/bin/sh
# Build a double-clickable XcodeQueue.app into gui/build/, with the Go `xq`
# binary packaged inside at Contents/Helpers/xq and signed with the app.
#
# Usage: scripts/build-app.sh [debug|release]
#   XQ_BIN=/path/to/xq        package this binary instead of building cmd/xq
#   CODESIGN_IDENTITY=ID      signing identity (default "-", ad hoc). A real
#                             identity also enables the hardened runtime.
#   BUNDLE_ID=ID              bundle identifier (default dev.xcodequeue.gui). Tests
#                             use a throwaway one so preferences stay separate.
set -eu
cd "$(dirname "$0")/.."
config=${1:-release}
identity=${CODESIGN_IDENTITY:--}
bundle_id=${BUNDLE_ID:-dev.xcodequeue.gui}

# Use the UTC commit date for the numeric marketing version, with the exact
# source identity alongside it. An archive may itself be inside another repo.
short_version=0.0.0
build_number=1
about="Development build (dev)"
version=dev
source_stamp=
if [ -e ../.git ] && source_stamp=$(git -C .. -c log.showSignature=false log -1 --format=%H@%cI 2>/dev/null); then
  commit=${source_stamp%@*}
  revision=$(printf '%.12s' "$commit")
  timestamp=$(git -C .. -c log.showSignature=false show -s --format=%ct "$commit")
  short_version=$(date -u -r "$timestamp" '+%Y.%-m.%-d')
  build_number=$(git -C .. rev-list --count "$commit")
  version="$short_version ($revision)"
  about="Source revision $revision"
fi

swift build -c "$config"
bin=$(swift build -c "$config" --show-bin-path)/XQueueGUI
mkdir -p build
stage=$(mktemp -d build/.XcodeQueue.XXXXXX)
cleanup_stage() {
  result=$?
  trap - EXIT
  # After the swap, the old copy is here. A protected file there must not
  # turn an already-published, verified build into a reported failure.
  if ! rm -rf "$stage"; then
    echo "Warning: could not fully remove the old build in $stage" >&2
  fi
  exit "$result"
}
trap cleanup_stage EXIT
trap 'exit 1' HUP INT TERM
app="$stage/XcodeQueue.app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Helpers" "$app/Contents/Resources"
if [ "$config" = release ]; then
  # SwiftPM's debug map includes absolute build paths. Strip only the copy
  # we are about to sign, leaving the original available for debugging.
  xcrun strip -S -no_code_signature_warning -o "$app/Contents/MacOS/XQueueGUI" "$bin"
else
  cp "$bin" "$app/Contents/MacOS/XQueueGUI"
fi

swift Resources/AppIcon.swift "$stage/AppIcon.iconset"
iconutil -c icns -o "$app/Contents/Resources/AppIcon.icns" "$stage/AppIcon.iconset"
# The standard macOS About panel shows Credits.rtf beneath the numeric versions.
printf '{\\rtf1\\ansi\\qc\\fs22 %s}\n' "$about" > "$app/Contents/Resources/Credits.rtf"

# The same cmd/xq the command line uses, built at packaging time.
helper="$app/Contents/Helpers/xq"
if [ -n "${XQ_BIN:-}" ]; then
  cp "$XQ_BIN" "$helper"
else
  (cd .. && go build -trimpath -buildvcs=false -ldflags "-X main.sourceStamp=$source_stamp" -o "gui/$helper" ./cmd/xq)
fi
chmod 755 "$helper"

cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>$bundle_id</string>
  <key>CFBundleName</key><string>XcodeQueue</string>
  <key>CFBundleExecutable</key><string>XQueueGUI</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleIconFile</key><string>AppIcon.icns</string>
  <key>CFBundleShortVersionString</key><string>$short_version</string>
  <key>CFBundleVersion</key><string>$build_number</string>
  <key>XQVersion</key><string>$version</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
plutil -lint -s "$app/Contents/Info.plist"

# Sign the nested tool first, then the app, so the helper is covered by the
# app's seal and still runs as a standalone copy.
if [ "$identity" = "-" ]; then
  codesign --force --sign - --identifier dev.xcodequeue.xq "$helper" >/dev/null
  codesign --force --sign - "$app" >/dev/null
else
  codesign --force --timestamp --options runtime --sign "$identity" --identifier dev.xcodequeue.xq "$helper"
  codesign --force --timestamp --options runtime --sign "$identity" "$app"
fi
codesign --verify --deep --strict "$app"
"$helper" --help >/dev/null
if [ -z "${XQ_BIN:-}" ]; then
  packaged_version=$("$helper" --version)
  if [ "$packaged_version" != "xq $version" ]; then
    echo "Packaged xq version does not match the app" >&2
    exit 1
  fi
fi

# Publish only a verified bundle. Swap on the same volume so even a failed
# rename leaves the last working app in place. The trap removes the old copy.
swift - "$app" build/XcodeQueue.app <<'SWIFT'
import Darwin
let source = CommandLine.arguments[1], destination = CommandLine.arguments[2]
let flags = access(destination, F_OK) == 0 ? RENAME_SWAP : RENAME_EXCL
if renamex_np(source, destination, UInt32(flags)) != 0 {
    perror("Publishing XcodeQueue.app")
    exit(1)
}
SWIFT
echo "Built XcodeQueue $version at build/XcodeQueue.app with Contents/Helpers/xq"
