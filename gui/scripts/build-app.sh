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
swift build -c "$config"
bin=$(swift build -c "$config" --show-bin-path)/XQueueGUI
app=build/XcodeQueue.app
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Helpers"
cp "$bin" "$app/Contents/MacOS/XQueueGUI"

# The same cmd/xq the command line uses, built at packaging time.
if [ -n "${XQ_BIN:-}" ]; then
  cp "$XQ_BIN" "$app/Contents/Helpers/xq"
else
  (cd .. && go build -trimpath -o "gui/$app/Contents/Helpers/xq" ./cmd/xq)
fi
chmod 755 "$app/Contents/Helpers/xq"

cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>$bundle_id</string>
  <key>CFBundleName</key><string>XcodeQueue</string>
  <key>CFBundleExecutable</key><string>XQueueGUI</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>0.1</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST

# Sign the nested tool first, then the app, so the helper is covered by the
# app's seal and still runs as a standalone copy.
if [ "$identity" = "-" ]; then
  codesign --force --sign - --identifier dev.xcodequeue.xq "$app/Contents/Helpers/xq" >/dev/null
  codesign --force --sign - "$app" >/dev/null
else
  codesign --force --timestamp --options runtime --sign "$identity" --identifier dev.xcodequeue.xq "$app/Contents/Helpers/xq"
  codesign --force --timestamp --options runtime --sign "$identity" "$app"
fi
codesign --verify --deep --strict "$app"
"$app/Contents/Helpers/xq" --help >/dev/null
echo "Built $app (xq packaged at Contents/Helpers/xq)"
