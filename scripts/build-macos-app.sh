#!/usr/bin/env bash
set -euo pipefail

GO_BIN="${1:?usage: build-macos-app.sh <go_binary> <gui_binary> <output_app_dir> [icon_icns]}"
GUI_BIN="${2:?usage: build-macos-app.sh <go_binary> <gui_binary> <output_app_dir> [icon_icns]}"
APP_DIR="${3:?usage: build-macos-app.sh <go_binary> <gui_binary> <output_app_dir> [icon_icns]}"
ICON_ICNS="${4:-}"
BUNDLE_ID="${BUNDLE_ID:-local.ic7300.lanbridge}"

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
if [ -z "${ICON_ICNS}" ]; then
    if [ -f "${SCRIPT_DIR}/../macos/AppIcon.icns" ]; then
        ICON_ICNS="${SCRIPT_DIR}/../macos/AppIcon.icns"
    elif [ -f "${SCRIPT_DIR}/AppIcon.icns" ]; then
        ICON_ICNS="${SCRIPT_DIR}/AppIcon.icns"
    fi
fi

TMP_APP="${APP_DIR}.tmp"
if [ -d "${TMP_APP}" ]; then
    mv "${TMP_APP}" "${TMP_APP}.stale.$$"
fi
mkdir -p "${TMP_APP}/Contents/MacOS" "${TMP_APP}/Contents/Resources"

cp "${GUI_BIN}" "${TMP_APP}/Contents/MacOS/IcomLanBridge"
cp "${GO_BIN}"  "${TMP_APP}/Contents/MacOS/icom-lan-bridge"
chmod 755 "${TMP_APP}/Contents/MacOS/IcomLanBridge" "${TMP_APP}/Contents/MacOS/icom-lan-bridge"

ICON_PLIST_ENTRY=""
if [ -n "${ICON_ICNS}" ] && [ -f "${ICON_ICNS}" ]; then
    cp "${ICON_ICNS}" "${TMP_APP}/Contents/Resources/AppIcon.icns"
    ICON_PLIST_ENTRY="    <key>CFBundleIconFile</key>
    <string>AppIcon</string>"
fi

cat > "${TMP_APP}/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleDevelopmentRegion</key>
    <string>zh_CN</string>
    <key>CFBundleDisplayName</key>
    <string>IcomLanBridge</string>
    <key>CFBundleExecutable</key>
    <string>IcomLanBridge</string>
${ICON_PLIST_ENTRY}
    <key>CFBundleIdentifier</key>
    <string>${BUNDLE_ID}</string>
    <key>CFBundleInfoDictionaryVersion</key>
    <string>6.0</string>
    <key>CFBundleName</key>
    <string>IcomLanBridge</string>
    <key>CFBundlePackageType</key>
    <string>APPL</string>
    <key>CFBundleShortVersionString</key>
    <string>0.3.0</string>
    <key>CFBundleVersion</key>
    <string>3</string>
    <key>LSMinimumSystemVersion</key>
    <string>14.0</string>
    <key>NSHighResolutionCapable</key>
    <true/>
    <key>NSMicrophoneUsageDescription</key>
    <string>IcomLanBridge 需要访问麦克风权限以从 IC-7300 USB Audio CODEC 采集接收音频。</string>
</dict>
</plist>
EOF

codesign --force --deep --sign - "${TMP_APP}"

if [ -d "${APP_DIR}" ]; then
    OLD_APP="${APP_DIR}.old.$$"
    mv "${APP_DIR}" "${OLD_APP}"
    mv "${TMP_APP}" "${APP_DIR}"
    /bin/rm -rf "${OLD_APP}"
else
    mv "${TMP_APP}" "${APP_DIR}"
fi
touch "${APP_DIR}"

echo "Built ${APP_DIR} (CFBundleIdentifier=${BUNDLE_ID})"
