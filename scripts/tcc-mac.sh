#!/bin/bash
# mxkeysd 权限/状态助手（.app 形态）
#
#   scripts/tcc-mac.sh status          # app 实测权限 + 最近日志
#   scripts/tcc-mac.sh grant           # 重新触发系统授权弹窗（等同重开 app）
#   scripts/tcc-mac.sh revoke          # 纯命令撤回输入监控授权（bundle id 生效）
#   scripts/tcc-mac.sh revoke-iterm    # 顺带清掉旧的 iTerm/Terminal 继承条目
#
# .app 有 bundle id（com.mxkeysd.app），TCC 的授予=第一次打开时的系统弹窗，
# 撤回=tccutil reset，全部无需手动进设置面板。
set -uo pipefail
cd "$(dirname "$0")/.."

APP="/Applications/mxkeysd.app"
[[ -d "$APP" ]] || APP="$HOME/Applications/mxkeysd.app"
BIN="$APP/Contents/MacOS/mxkeysd"
LOG="$HOME/Library/Application Support/mxkeysd/mxkeysd.log"
BUNDLE="com.mxkeysd.app"

cmd="${1:-status}"
case "$cmd" in
  status)
    if [ ! -x "$BIN" ]; then
      echo "mxkeysd.app 未安装——先跑 ./scripts/install-macos.sh"; exit 1
    fi
    # 终端里 -probe 测的是终端 App 自己的授权（TCC 责任进程归因），
    # 与 app 无关——真实的 app 裁决只能从它自己的日志读。
    echo "== app verdict (from its own log) =="
    grep 'input-monitoring tcc state' "$LOG" 2>/dev/null | tail -1 | sed 's/^/  /' || echo "  (no log yet)"
    echo "== process =="
    pgrep -x mxkeysd >/dev/null && echo "  running pid $(pgrep -x mxkeysd | head -1)" || echo "  not running"
    echo "== app log (last 5) =="
    tail -5 "$LOG" 2>/dev/null | sed 's/^/  /' || echo "  (no log yet)"
    ;;
  grant)
    [ -d "$APP" ] || { echo "先跑 ./scripts/install-macos.sh"; exit 1; }
    # 重开 app：state=unknown 时 IOHIDRequestAccess 弹系统窗（点允许即授权）；
    # 已 denied 不弹（macOS 规定），先 revoke 再 grant。
    open "$APP"
    echo "如未弹窗说明已有裁决；被拒过就先 ./scripts/tcc-mac.sh revoke 再试。"
    ;;
  revoke)
    tccutil reset SystemPolicyListenEvent "$BUNDLE" \
      && echo "已撤回 $BUNDLE 的输入监控授权（下次启动会重新弹窗）"
    ;;
  revoke-iterm)
    tccutil reset SystemPolicyListenEvent com.googlecode.iterm2 && echo "iTerm entry revoked"
    tccutil reset SystemPolicyListenEvent com.apple.Terminal && echo "Terminal entry revoked"
    ;;
  *)
    sed -n '2,12p' "$0"; exit 2;;
esac
