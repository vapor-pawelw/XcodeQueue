#!/bin/sh
# Build a double-clickable XcodeQueue.app (ad-hoc signed) into gui/build/.
# Usage: scripts/build-app.sh [debug|release]
set -eu
cd "$(dirname "$0")/.."
config=${1:-release}
swift build -c "$config"
bin=$(swift build -c "$config" --show-bin-path)/XQueueGUI
app=build/XcodeQueue.app
rm -rf "$app"
mkdir -p "$app/Contents/MacOS"
cp "$bin" "$app/Contents/MacOS/XQueueGUI"
cat > "$app/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>dev.xcodequeue.gui</string>
  <key>CFBundleName</key><string>XcodeQueue</string>
  <key>CFBundleExecutable</key><string>XQueueGUI</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>0.1</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
codesign --force --sign - "$app" >/dev/null
echo "Built $app"
