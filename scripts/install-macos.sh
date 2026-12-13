#!/bin/bash
# mxkeysd 安装 —— 标准 .app 形态，全程无 sudo（和装普通软件一样）：
#
#   ./scripts/install-macos.sh
#
# 1) 编译 out/mxkeysd.app 并拷入 /Applications
# 2) 打开它：第一次启动系统弹「输入监控」授权窗 → 点「允许」
# 3) app 自己通过 SMAppService 注册登录项（开机自启，系统设置→通用→登录项 可见）
# 配置自动创建于 ~/Library/Application Support/mxkeysd/config.toml
# （psk 已自动生成，把它同步到 Windows 机器即可）。日志同目录 mxkeysd.log。
#
#   ./scripts/install-macos.sh --uninstall   # 移除 app + 撤销授权/登录项
set -euo pipefail
cd "$(dirname "$0")/.."

APP_SRC="out/mxkeysd.app"
APP_DST="/Applications/mxkeysd.app"
CFG="$HOME/Library/Application Support/mxkeysd/config.toml"

if [ "${1:-}" = "--uninstall" ]; then
  rm -rf "$APP_DST"
  tccutil reset SystemPolicyListenEvent com.mxkeysd.app 2>/dev/null || true
  launchctl remove com.mxkeysd.agent 2>/dev/null || true
  echo "已移除 app。登录项开关若仍显示：系统设置→通用→登录项 里关掉即可。"
  echo "配置保留在 $CFG（可自行删除）。"
  exit 0
fi

# 旧「系统级守护进程」形态残留清理（当年那套需要 root；现在不再需要）
if launchctl print system/com.mxkeysd.daemon >/dev/null 2>&1; then
  echo "检测到旧版系统守护进程（root LaunchDaemon），需要先停掉它——输一次密码："
  sudo launchctl bootout system/com.mxkeysd.daemon || true
  sudo rm -f /Library/LaunchDaemons/com.mxkeysd.daemon.plist
  sudo rm -rf "/Library/Application Support/mxkeysd"
  echo "旧守护进程已清理（此步骤仅本次升级需要，今后重装不再要密码）。"
fi
# 旧用户 LaunchAgent 残留
launchctl bootout "gui/$(id -u)/com.mxkeysd.agent" 2>/dev/null || true
rm -f "$HOME/Library/LaunchAgents/com.mxkeysd.agent.plist"

./scripts/build-app.sh

# /Applications 归 admin 组可写——拷进去不需要 sudo
if [ -w /Applications ]; then
  rm -rf "$APP_DST"
  cp -R "$APP_SRC" "$APP_DST"
else
  APP_DST="$HOME/Applications/mxkeysd.app"
  mkdir -p "$HOME/Applications"
  rm -rf "$APP_DST"
  cp -R "$APP_SRC" "$APP_DST"
fi

# 构建中间产物 out/mxkeysd.app 一旦残留，LaunchServices 会把它也索引出来——
# 用户在授权弹窗/启动器里就会看到两个 mxkeysd。正式拷贝完成后立刻注销并删除。
LSR="/System/Library/Frameworks/CoreServices.framework/Versions/A/Frameworks/LaunchServices.framework/Versions/A/Support/lsregister"
"$LSR" -u "$PWD/$APP_SRC" 2>/dev/null || true
rm -rf "$APP_SRC"
echo "==> 已清理构建中间产物 $APP_SRC"

echo "==> opening mxkeysd…"
open "$APP_DST"
echo
echo "第一次启动会弹出「mxkeysd 想要接收来自其他 App 的输入」——点【允许】即完成全部授权；"
echo "app 随后自动注册开机自启（系统设置→通用→登录项）。"
echo "配置: $CFG   日志: 同目录 mxkeysd.log"
echo "验证: ./scripts/tcc-mac.sh status"
