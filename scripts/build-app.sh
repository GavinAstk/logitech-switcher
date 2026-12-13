#!/bin/bash
# 构建 mxkeysd.app（标准 macOS 应用形态）到 out/，ad-hoc 签名。
# 交付体验 = 双击打开 → 第一次弹「输入监控」授权 → 点允许 → 自动注册登录项。
set -euo pipefail
cd "$(dirname "$0")/.."

APP="out/mxkeysd.app"
BIN="$APP/Contents/MacOS/mxkeysd"
rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"

echo "==> building..."
STAMP="-X main.buildStamp=$(date +%Y%m%d-%H%M)"
go build -ldflags="$STAMP" -o "$BIN" ./cmd/mxkeysd
cp cmd/mxkeysd/assets/mxkeysd.icns "$APP/Contents/Resources/mxkeysd.icns"

cat > "$APP/Contents/Info.plist" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleExecutable</key><string>mxkeysd</string>
  <key>CFBundleIdentifier</key><string>com.mxkeysd.app</string>
  <key>CFBundleName</key><string>mxkeysd</string>
  <key>CFBundleDisplayName</key><string>mxkeysd</string>
  <key>CFBundleIconFile</key><string>mxkeysd</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>1.0</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>LSUIElement</key><true/>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
</dict>
</plist>
EOF
plutil -lint "$APP/Contents/Info.plist" >/dev/null

# Stable signing identity: TCC keys Input Monitoring grants to the signing
# identity, so rebuilds keep the grant (ad-hoc signs a fresh cdhash every
# time and forces re-authorization). One-time setup on a new machine:
#   scripts/make-dev-cert.sh
if security find-identity -v -p codesigning | grep -q mxkeysd-dev; then
  codesign -fs mxkeysd-dev --identifier com.mxkeysd.app "$APP"
else
  codesign -fs - --identifier com.mxkeysd.app "$APP"
  echo "==> WARNING: mxkeysd-dev identity missing; ad-hoc signed (TCC grant will not survive rebuilds). Run scripts/make-dev-cert.sh."
fi
echo "==> built: $APP"
