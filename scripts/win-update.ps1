<# mxkeysd Windows one-click update. Run on Windows (PowerShell):
#   irm http://<mac-ip>:43537/win-update.ps1 | iex
# The Mac address is discovered automatically: the running mxkeysd daemon's
# peer connection on port 5358 tells us where the other host lives, and we
# probe each candidate for the update server. Override explicitly with:
#   $env:MXKEYSD_SERVER="http://10.0.0.5:43537"
#>
$ErrorActionPreference = "Stop"

function Find-Server {
    if ($env:MXKEYSD_SERVER) { return $env:MXKEYSD_SERVER }
    # The daemon holds a steady TCP connection to its peer; the peer's
    # address is exactly the host running this update server.
    $ips = @(Get-NetTCPConnection -LocalPort 5358 -State Established -ErrorAction SilentlyContinue |
        Select-Object -ExpandProperty RemoteAddress -Unique |
        Where-Object { $_ -notmatch '^(127\.|::1|0\.0\.0\.0)' })
    foreach ($ip in $ips) {
        $u = "http://${ip}:43537"
        try {
            Invoke-WebRequest -Uri "$u/win-update.ps1" -UseBasicParsing -TimeoutSec 3 -Method Head | Out-Null
            Write-Host "==> discovered update server at $u (from running mxkeysd peer)" -ForegroundColor DarkGray
            return $u
        }
        catch { continue }
    }
    throw "cannot find the update server. Start mxkeysd (or set `$env:MXKEYSD_SERVER='http://<ip>:43537')."
}
$Server = Find-Server
$Bin = Join-Path $env:USERPROFILE ".local\bin"
New-Item -ItemType Directory -Force $Bin | Out-Null

# Smart App Control (state 1) silently blocks every unsigned exe with no
# "run anyway" option; say so up front instead of failing mysteriously.
$sac = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\CI\Policy" `
    -Name VerifiedAndReputablePolicyState -ErrorAction SilentlyContinue).VerifiedAndReputablePolicyState
if ($sac -eq 1) {
    Write-Host "[!] Smart App Control is ON: unsigned programs are blocked with no override." -ForegroundColor Yellow
    Write-Host "    Disable it: Windows Security -> App & browser control -> Smart App Control -> Off (irreversible)." -ForegroundColor Yellow
}

$files = @("mxkeysd.exe", "mxkeysd-cli.exe")
$tmp = Join-Path $env:TEMP ("mxkeysd-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force $tmp | Out-Null
try {
    foreach ($f in $files) {
        $dst = Join-Path $tmp $f
        # cache-buster: python http.server responses are cached hard by IE-era defaults
        Invoke-WebRequest -Uri "$Server/$f`?t=$(Get-Random)" -OutFile $dst -UseBasicParsing
        # downloads carry the "from internet" mark (MOTW); SmartScreen blocks the
        # exe on next launch unless we strip it here
        Unblock-File $dst
        $mb = [math]::Round((Get-Item $dst).Length / 1MB, 2)
        Write-Host "==> downloaded $f ($mb MB)"
    }

    # a running exe holds its file lock: kill first, then swap
    Get-Process mxkeysd -ErrorAction SilentlyContinue | Stop-Process -Force
    Start-Sleep -Milliseconds 700
    foreach ($f in $files) { Move-Item -Force (Join-Path $tmp $f) (Join-Path $Bin $f) }

    $exe = Join-Path $Bin "mxkeysd.exe"
    Start-Process $exe

    # External watchdog: an in-process self-restart can itself hang —
    # observed 2026-12-07 20:23 win: healDump landed, then the wedged
    # process's OWN CreateProcess froze; same pid minutes later, no child.
    # A scheduled task relaunches mxkeysd whenever it is NOT running;
    # immune to any in-process wedge. The wrapper checks process presence
    # first so a healthy daemon is never double-launched (a second
    # instance would fight for port 5358 for 15s before giving up).
    # The checker runs as wscript + VBS, NOT powershell: powershell.exe is
    # a console subsystem binary and flashes a console window every run
    # even with -WindowStyle Hidden (window exists before the style applies).
    # wscript.exe is GUI-subsystem: zero windows ever. The VBS asks WMI
    # (no child processes at all) whether mxkeysd is alive and only spawns
    # it when absent.
    $vbs = Join-Path $Bin "mxkeysd-keepalive.vbs"
    $vbsBody = @"
Set sh = CreateObject("WScript.Shell")
Set wmi = GetObject("winmgmts:\\.\root\cimv2")
Set running = wmi.ExecQuery("SELECT Name FROM Win32_Process WHERE Name='mxkeysd.exe'")
If running.Count = 0 Then sh.Run """$exe""", 0, False
"@
    Set-Content -Path $vbs -Value $vbsBody -Encoding ASCII
    $action = New-ScheduledTaskAction -Execute "wscript.exe" -Argument "`"$vbs`""
    # NB: no -RepetitionDuration — omitting it repeats forever on every
    # PowerShell edition ("(New-TimeSpan -Max)" does not parse on 5.1).
    $trigger = New-ScheduledTaskTrigger -Once -At (Get-Date) -RepetitionInterval (New-TimeSpan -Minutes 1)
    $settings = New-ScheduledTaskSettingsSet -Hidden -StartWhenAvailable -MultipleInstances IgnoreNew
    if (Get-ScheduledTask -TaskName "MXKeysdKeepAlive" -ErrorAction SilentlyContinue) {
        Unregister-ScheduledTask -TaskName "MXKeysdKeepAlive" -Confirm:$false
    }
    Register-ScheduledTask -TaskName "MXKeysdKeepAlive" -Action $action -Trigger $trigger -Settings $settings `
        -Description "mxkeysd keepalive: relaunches mxkeysd.exe every minute while it is not running" | Out-Null
    Write-Host "==> keepalive task installed (MXKeysdKeepAlive, checks every 1 min)" -ForegroundColor Green
    Start-Sleep -Seconds 2
    $p = Get-Process mxkeysd -ErrorAction SilentlyContinue
    if ($p) {
        Write-Host "==> running: pid=$($p.Id), built $((Get-Item $exe).LastWriteTime)" -ForegroundColor Green
    }
    else {
        Write-Host "[!] process did not start - SmartScreen/SAC likely blocked it. Launch $exe by hand and read the dialog." -ForegroundColor Red
    }
    $log = Join-Path $env:LOCALAPPDATA "mxkeysd\mxkeysd.log"
    if (Test-Path $log) { Write-Host "--- log tail ---"; Get-Content $log -Tail 5 }
}
finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
