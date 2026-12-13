#!/bin/bash
# 发布并托管 Windows 产物：交叉编译两个 exe + 拷贝更新脚本到 out/，
# 在 43537 端口起 HTTP 服务（已在跑则先替换），打印 Windows 端一条命令。
# 之后 Windows PowerShell 只需: irm http://<mac-ip>:43537/win-update.ps1 | iex
# （win 脚本自身也会自动发现对端地址，多数情况连 IP 都不用记）
set -euo pipefail
cd "$(dirname "$0")/.."
PORT=${MXKEYSD_HTTP_PORT:-43537}

./scripts/build-exe-windows.sh
cp scripts/win-update.ps1 out/win-update.ps1
cp scripts/win-diag.ps1 out/win-diag.ps1

# 旧服务占端口：直接换掉，保证服务的是刚构建的产物
lsof -tiTCP:"$PORT" -sTCP:LISTEN 2>/dev/null | xargs -r kill 2>/dev/null || true
sleep 0.5
(nohup python3 scripts/mxserver.py >/tmp/mxhttp.log 2>&1 &)
sleep 1
curl -fsI "http://127.0.0.1:$PORT/mxkeysd.exe" >/dev/null || { echo "server failed to start (see /tmp/mxhttp.log)"; exit 1; }

echo "==> serving out/ on :$PORT (GET=下载, POST /upload=诊断回传)"
echo "==> Windows 更新:   irm http://<mac-ip>:$PORT/win-update.ps1 | iex"
echo "==> Windows 诊断:   irm http://<mac-ip>:$PORT/win-diag.ps1 | iex   (日志自动传回我这边)"
echo "    (win 端脚本会自动从运行中的 mxkeysd 连接里发现 mac 地址，无需手填 IP)"
