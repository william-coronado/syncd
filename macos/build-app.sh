#!/bin/bash
# Builds Syncd.app, the menu bar app, with the Command Line Tools alone.
#
#   macos/build-app.sh             build macos/Syncd.app
#   macos/build-app.sh --install   build it into ~/Applications instead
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
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "$binary" "$app/Contents/MacOS/SyncdBar"
# Holds the 1024 px image only. With images of 16 or 32 px in it too, macOS 27
# shrinks those onto a grey tile; left to scale the large one, it does not.
cp AppIcon.icns "$app/Contents/Resources/AppIcon.icns"
cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleExecutable</key><string>SyncdBar</string>
    <key>CFBundleIconFile</key><string>AppIcon</string>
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

if $install; then
    target="$HOME/Applications/Syncd.app"
    mkdir -p "$HOME/Applications"
    # Copy beside the old one, then swap. Stopped anywhere, the old app is put
    # back, or is still there as Syncd.app.old for the next run to put back.
    restore_old() { if [[ -d "$target.old" && ! -e "$target" ]]; then mv "$target.old" "$target"; fi; }
    trap restore_old EXIT
    trap 'exit 1' INT TERM HUP
    restore_old
    rm -rf "$target.new" "$target.old"
    cp -R "$app" "$target.new"
    if [[ -e "$target" ]]; then mv "$target" "$target.old"; fi
    mv "$target.new" "$target"
    rm -rf "$target.old"
    echo "installed $target (quit and reopen Syncd if it is running)"
    # One copy only: a second one here is easy to open by mistake, and goes
    # stale. Unless ~/Applications is this folder: then it is the installed one.
    if [[ ! "$app" -ef "$target" ]] && ! rm -rf "$app"; then
        echo "warning: could not remove $PWD/$app; delete it by hand" >&2
    fi
else
    echo "built $PWD/$app"
fi
