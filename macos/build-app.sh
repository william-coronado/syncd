#!/bin/bash
# Builds Syncd.app, the menu bar app, with the Command Line Tools alone.
#
#   macos/build-app.sh             build macos/Syncd.app
#   macos/build-app.sh --install   also copy it to ~/Applications
#
# The app runs the installed syncd; deploy/deploy.sh installs that. It is
# signed ad hoc, so it is for the Mac that built it, and macOS may ask again
# for access to network volumes after a rebuild.
set -euo pipefail
cd "$(dirname "$0")"

install=false
case "${1:-}" in
    "") ;;
    --install) install=true ;;
    *) echo "usage: $0 [--install]" >&2; exit 2 ;;
esac

swift build -c release --product SyncdBar
binary="$(swift build -c release --show-bin-path)/SyncdBar"

app=Syncd.app
rm -rf "$app"
mkdir -p "$app/Contents/MacOS"
cp "$binary" "$app/Contents/MacOS/SyncdBar"
cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleExecutable</key><string>SyncdBar</string>
    <key>CFBundleIdentifier</key><string>com.syncd.bar</string>
    <key>CFBundleName</key><string>Syncd</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>1.0</string>
    <key>CFBundleVersion</key><string>$(git rev-list --count HEAD 2>/dev/null || echo 1)</string>
    <key>LSMinimumSystemVersion</key><string>15.0</string>
    <key>LSUIElement</key><true/>
    <key>NSNetworkVolumesUsageDescription</key><string>syncd syncs folders on network shares.</string>
</dict>
</plist>
PLIST
plutil -lint -s "$app/Contents/Info.plist"
codesign --force --sign - "$app"
codesign --verify --strict "$app"
echo "built $PWD/$app"

if $install; then
    target="$HOME/Applications/Syncd.app"
    mkdir -p "$HOME/Applications"
    # Copy beside the old one, then swap, so a failed copy leaves it alone.
    rm -rf "$target.new"
    cp -R "$app" "$target.new"
    rm -rf "$target"
    mv "$target.new" "$target"
    echo "installed $target (quit and reopen Syncd if it is running)"
fi
