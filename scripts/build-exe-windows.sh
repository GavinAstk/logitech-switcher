#!/bin/bash
# 交叉编译 out/mxkeysd.exe（Windows x64，GUI 子系统：双击无控制台黑框，
# 常驻托盘）。拷到 Windows 直接双击即可用：首次运行自动生成配置（随机
# psk）到 %LOCALAPPDATA%\mxkeysd\，日志同目录，托盘菜单可开开机自启
# （schtasks ONLOGON，免管理员）。
set -euo pipefail
cd "$(dirname "$0")/.."

[ -f cmd/mxkeysd/rsrc_windows_amd64.syso ] || \
  go run github.com/akavel/rsrc@latest -ico cmd/mxkeysd/assets/mxkeysd.ico -o cmd/mxkeysd/rsrc_windows_amd64.syso

# 构建戳：diag 能证明机器上实际跑的是哪次构建（服务文件 vs 进程）
STAMP="-X main.buildStamp=$(date +%Y%m%d-%H%M)"

GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-H windowsgui -s -w $STAMP" -o out/mxkeysd.exe ./cmd/mxkeysd
# 控制台子系统版：-probe 等诊断需要真实 stdout，GUI 版从 cmd 跑看不到输出。
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w $STAMP" -o out/mxkeysd-cli.exe ./cmd/mxkeysd
echo "==> built: out/mxkeysd.exe ($(du -h out/mxkeysd.exe | cut -f1)) + mxkeysd-cli.exe（诊断用 -probe）"
