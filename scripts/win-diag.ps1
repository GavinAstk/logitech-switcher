<# mxkeysd Windows diagnostics: one command collects process/port/IP/log
# state and uploads the whole report back to the Mac — no manual copy-pasting.
#   irm http://<mac-ip>:43537/win-diag.ps1 | iex
# The Mac address is discovered automatically (the running mxkeysd peer
# connection on 5358). Override: $env:MXKEYSD_SERVER="http://10.0.0.5:43537"
#>
$ErrorActionPreference = "Continue"

function Find-Server {
    if ($env:MXKEYSD_SERVER) { return $env:MXKEYSD_SERVER }
    $ips = @(Get-NetTCPConnection -LocalPort 5358 -State Established -ErrorAction SilentlyContinue |
        Select-Object -ExpandProperty RemoteAddress -Unique |
        Where-Object { $_ -notmatch '^(127\.|::1|0\.0\.0\.0)' })
    foreach ($ip in $ips) {
        $u = "http://${ip}:43537"
        try {
            Invoke-WebRequest -Uri "$u/win-diag.ps1" -UseBasicParsing -TimeoutSec 3 -Method Head | Out-Null
            return $u
        }
        catch { continue }
    }
    return $null
}
$Server = Find-Server
$rep = New-Object System.Collections.Generic.List[string]
$rep.Add("== mxkeysd win-diag $(Get-Date -Format 'o') ==")
$rep.Add("computer: $env:COMPUTERNAME  user: $env:USERNAME")

# Smart App Control state (1 = unsigned exes blocked with no override)
$sac = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\CI\Policy" `
    -Name VerifiedAndReputablePolicyState -ErrorAction SilentlyContinue).VerifiedAndReputablePolicyState
$rep.Add("smart-app-control-state: $sac")

# binary presence + download mark
$exe = Join-Path $env:USERPROFILE ".local\bin\mxkeysd.exe"
if (Test-Path $exe) {
    $gi = Get-Item $exe
    $streams = (Get-Item $exe -Stream * -ErrorAction SilentlyContinue).Stream -join ","
    $rep.Add("exe: $($gi.Length) bytes mtime=$($gi.LastWriteTime.ToString('o')) streams=$streams")
} else { $rep.Add("exe: MISSING") }

# is it running, and who actually owns the command port (a squatter on 5358
# mimics "online" while every give dies — check the owning process name!)
$procs = @(Get-Process mxkeysd -ErrorAction SilentlyContinue)
if ($procs.Count) {
    $rep.Add("process: pids=$(($procs.Id) -join ',') started=$(($procs | ForEach-Object { $_.StartTime.ToString('MM-dd HH:mm:ss') }) -join ',') path=$(($procs[0].Path))")
} else { $rep.Add("process: NOT RUNNING") }

# disk space on the log volume: ENOSPC makes every log Write return an
# error instantly — indistinguishable from a wedged flusher without this
# line (2026-12-07 freezes: error-type write failures were silent)
$logDrive = (Get-Item (Join-Path $env:LOCALAPPDATA "mxkeysd") -ErrorAction SilentlyContinue).PSDrive.Name
if ($logDrive) {
    $free = [math]::Round((Get-PSDrive $logDrive).Free / 1GB, 2)
    $rep.Add("disk-free: ${free}GB on ${logDrive}: (log volume)")
}
$logs = @(Get-Item (Join-Path $env:LOCALAPPDATA "mxkeysd\mxkeysd.log*") -ErrorAction SilentlyContinue | Sort-Object LastWriteTime -Descending)
if ($logs.Count) {
    $ageS = [int](((Get-Date) - $logs[0].LastWriteTime).TotalSeconds)
    $rep.Add("log-age: ${ageS}s from $($logs[0].Name) (alive heartbeat logs every 5m; old age + running process = wedged, restart it)")
} else { $rep.Add("log: MISSING at $env:LOCALAPPDATA\mxkeysd\mxkeysd.log") }
$conns = @(Get-NetTCPConnection -LocalPort 5358 -State Listen -ErrorAction SilentlyContinue)
if ($conns.Count) {
    foreach ($c in $conns) {
        $op = Get-Process -Id $c.OwningProcess -ErrorAction SilentlyContinue
        $rep.Add("listener5358: $($c.LocalAddress) pid=$($c.OwningProcess) name=$($op.ProcessName)")
    }
} else { $rep.Add("listener5358: NOTHING LISTENING") }

# every LAN address with interface state (dual-homed routing forensics)
foreach ($i in Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue |
         Where-Object { $_.IPAddress -like "192.168.*" }) {
    $rep.Add("ip: $($i.IPAddress)/$($i.PrefixLength) if=$($i.InterfaceAlias) state=$($i.ConnectionState)")
}
foreach ($r in Get-NetRoute -DestinationPrefix "0.0.0.0/0" -ErrorAction SilentlyContinue |
         Sort-Object RouteMetric) {
    $rep.Add("default-route: gw=$($r.NextHop) if=$(($r | Get-NetIPInterface -ErrorAction SilentlyContinue).InterfaceAlias) metric=$($r.RouteMetric)")
}

# unexpected-process-exit forensics: Application-log events mentioning
# mxkeysd in the last 6 hours (crashes show as Application Error 1000/1001)
$rep.Add("== recent WER/application errors (6h) ==")
$since = (Get-Date).AddHours(-6)
try {
    $evts = Get-WinEvent -FilterHashtable @{LogName='Application'; StartTime=$since} -ErrorAction Stop |
        Where-Object { $_.Message -match 'mxkeysd' } | Select-Object -First 10
    if (-not $evts) { $rep.Add("(none)") }
    foreach ($e in $evts) {
        $msg = ($e.Message -split "`n" | Select-Object -First 8) -join " | "
        $rep.Add("$($e.TimeCreated.ToString('o')) [$($e.ProviderName)] $msg")
    }
} catch { $rep.Add("(event query failed: $_)") }

# who is connected to our command port right now: a foreign process sharing
# the psk shows up here with an unfamiliar owning process name
$rep.Add("== 5358 tcp peers ==")
$peers = @(Get-NetTCPConnection -LocalPort 5358 -ErrorAction SilentlyContinue |
    Where-Object { $_.State -ne 'Listen' })
if (-not $peers) { $rep.Add("(none)") }
foreach ($c in $peers) {
    $op = Get-Process -Id $c.OwningProcess -ErrorAction SilentlyContinue
    $rep.Add("$($c.State) local=$($c.LocalAddress):$($c.LocalPort) remote=$($c.RemoteAddress):$($c.RemotePort) pid=$($c.OwningProcess) name=$($op.ProcessName)")
}

# full recent log: 60 lines kept getting truncated before the smoking gun
$rep.Add("== log tail (last 2000) ==")
# newest first: if the flusher rolled to a side file the main log is stale
foreach ($lf in @($logs | Select-Object -First 2)) {
    $rep.Add("-- tail of $($lf.Name) --")
    $rep.AddRange([string[]]@(Get-Content $lf.FullName -Tail 1000))
}
if (-not $logs.Count) { $rep.Add("(no log at $env:LOCALAPPDATA\mxkeysd\mxkeysd.log)") }

# independent witness: direct-write heartbeat + stack dumps from self-restart
$heal = Join-Path $env:LOCALAPPDATA "mxkeysd\mxkeysd-heal.log"
$rep.Add("== heal log (direct-write witness) ==")
if (Test-Path $heal) {
    $hage = [int](((Get-Date) - (Get-Item $heal).LastWriteTime).TotalSeconds)
    $rep.Add("heal-age: ${hage}s")
    $rep.AddRange([string[]]@(Get-Content $heal -Tail 400))
} else { $rep.Add("(no heal file)") }

$text = $rep -join "`n"
Write-Host $text
if (-not $Server) {
    Write-Host "`n[!] no update server found (is mxkeysd running on the Mac?); report NOT uploaded — copy it manually." -ForegroundColor Yellow
} else {
    try {
        Invoke-RestMethod -Uri "$Server/upload?name=win-$env:COMPUTERNAME" -Method Post `
            -Body ([System.Text.Encoding]::UTF8.GetBytes($text)) -ContentType "text/plain" -TimeoutSec 10 | Out-Null
        Write-Host "`n==> report uploaded to $Server" -ForegroundColor Green
    } catch {
        Write-Host "`n[!] upload failed: $_" -ForegroundColor Yellow
    }
}
