# Install mxkeysd as a logon scheduled task (no admin). Run from repo root:
#   powershell -ExecutionPolicy Bypass -File scripts\install-windows.ps1
$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")

$binDir = Join-Path $env:LOCALAPPDATA "mxkeysd"
$bin = Join-Path $binDir "mxkeysd.exe"
$cfg = Join-Path $binDir "config.toml"

Write-Host "building..."
$env:GOFLAGS = ""
go build -o $bin .\cmd\mxkeysd

New-Item -ItemType Directory -Force -Path $binDir | Out-Null
if (-not (Test-Path $cfg)) {
  Copy-Item config.example.toml $cfg
  Write-Host "created $cfg -- EDIT IT (name/trigger/psk), then re-register the task"
}

# Kill a previous instance so the new binary can replace it.
Stop-Process -Name mxkeysd -ErrorAction SilentlyContinue

schtasks /Query /TN mxkeysd 2>$null | Out-Null
if ($LASTEXITCODE -eq 0) { schtasks /Delete /TN mxkeysd /F }
schtasks /Create /TN mxkeysd /SC ONLOGON /RL LIMITED /TR "`"$bin`" -config `"$cfg`"" /F
schtasks /Run /TN mxkeysd
Write-Host "installed as scheduled task 'mxkeysd' (starts at logon)."
Write-Host "run `"$bin`" -probe to verify the keyboard is visible."
