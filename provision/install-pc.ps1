<#
.SYNOPSIS
  Admin PowerShell on the gaming PC: WSL2 distro `agents`, .wslconfig, keep-alive task, Incus setup.
  With -Overflow, on a machine lent as an overflow host: WSL2 distro `agents-overflow`, Incus setup and
  the waker, and nothing that keeps the distro running (docs/overflow.md).
.DESCRIPTION
  Everything runs on top of Windows. No partitions, boot config or formatting are touched; the only
  large thing created is one WSL VHDX inside -InstallDir.
  Safe to re-run: existing pieces are detected and left alone.
.PARAMETER AcceptVmp
  Required only when the Virtual Machine Platform feature is not yet enabled (see the warning printed).
.PARAMETER InstallDir
  Where the distro's VHDX lives. Default: <drive with the most free space>\agent-box\wsl\<distro>.
.PARAMETER BoxtrayPath
  Path to boxtray.exe. If given, a per-user Scheduled Task starts it at logon.
.PARAMETER BoxdPath
  Path to the Linux boxd binary (GOOS=linux go build ./cmd/boxd). If given, setup-host.sh installs it as
  agent-box-boxd.service and puts it on the tailnet with tailscale serve (docs/ui.md).
.PARAMETER TailscaleAuthKey
  Auth key for `tailscale up`. Falls back to $env:TS_AUTHKEY. Passed to the distro via WSLENV; never written to disk.
.PARAMETER BuildBase
  Also build the `agent-base` image (takes several minutes).
.PARAMETER MemoryGB
  WSL VM memory ceiling written to .wslconfig. Default: installed RAM minus 6 GB for Windows (26 on the 32 GB PC).
.PARAMETER Overflow
  Set this machine up as an overflow host (docs/overflow.md) instead of an always-on one. The distro is
  `agents-overflow`, so it sits beside an `agents` distro without touching it. Differences from the PC:
  .wslconfig is left alone (it is shared with every other WSL distro on the machine), no keep-alive task
  and no tray are registered, boxd gets "role": "overflow", and the distro is shut down when setup ends.
  -Overflow needs -BoxdPath and -BoxwakePath: without boxd the waker never sees the runtime ready
  and never shuts it down, and without the waker nothing starts it.
.PARAMETER BoxwakePath
  With -Overflow: path to boxwake.exe (go build ./cmd/boxwake). It is copied to
  %LOCALAPPDATA%\agent-box, its config is written and a Scheduled Task starts it at logon. It listens
  on loopback only; the `tailscale serve` command that puts it on the tailnet is printed, not run.
.PARAMETER PoolGB
  With -Overflow: the most disk the boxes, their images and the cache may ever take, in GB (Incus's
  pool, which grows only as it is used). Default: 80% of the free space on the distro's drive, at most
  200. The drive must have 10 GB more than this free.
.PARAMETER CacheGB
  With -Overflow: the size of the cache volume the boxes share, in GB. Default 30, as on the PC.
.PARAMETER Remote
  The name clients use for this host (setup-host.sh --remote). Default: pc, or laptop with -Overflow.
.PARAMETER SwapGB
  WSL swap written to .wslconfig. Default 24, more than boxes have been seen to use at once: the tray pushes frozen boxes
  out to swap in My PC, so the RAM goes back to Windows.
#>
[CmdletBinding()]
param(
    [switch]$AcceptVmp,
    [string]$InstallDir,
    [string]$BoxtrayPath,
    [string]$BoxdPath,
    [string]$TailscaleAuthKey,
    [switch]$BuildBase,
    [int]$MemoryGB = 0,
    [int]$SwapGB = 24,
    [switch]$Overflow,
    [string]$BoxwakePath,
    [string]$Remote,
    [int]$PoolGB = 0,
    [int]$CacheGB = 0
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2
$Distro = 'agents'
if ($Overflow) { $Distro = 'agents-overflow' }
if (-not $Remote) { $Remote = 'pc'; if ($Overflow) { $Remote = 'laptop' } }
if ($Remote -cnotmatch '^[a-z][a-z0-9-]*$') { throw "Remote '$Remote' must be lowercase letters, digits and hyphens." }
if ($Overflow -and $Remote -eq 'pc') { throw "-Remote pc is the always-on host's name: give the overflow host another." }
$RootfsUrl = 'https://cloud-images.ubuntu.com/wsl/releases/24.04/current/ubuntu-noble-wsl-amd64-wsl.rootfs.tar.gz'
$RootfsSums = 'https://cloud-images.ubuntu.com/wsl/releases/24.04/current/SHA256SUMS'
$StageDir = '/opt/agent-box-provision'
$KeepAliveTask = 'agent-box-wsl-keepalive'
$TrayTask = 'agent-box-tray'
$WakeTask = 'agent-box-boxwake'
$WakeDisk = ''
$EnforcerTask = 'agent-box-enforcer'

function Step([string]$m) { Write-Host "==> $m" -ForegroundColor Cyan }
function Note([string]$m) { Write-Host "    $m" }

# wsl.exe prints UTF-16; decode it properly.
function Invoke-Wsl {
    param([string[]]$WslArgs, [switch]$AllowFail)
    $old = [Console]::OutputEncoding
    $oldEap = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'   # PS 5.1 turns native stderr into errors under 'Stop'
    [Console]::OutputEncoding = [Text.Encoding]::Unicode
    try { $out = & wsl.exe @WslArgs 2>&1 | ForEach-Object { "$_" } } finally { [Console]::OutputEncoding = $old; $ErrorActionPreference = $oldEap }
    if ($LASTEXITCODE -ne 0 -and -not $AllowFail) { throw "wsl $($WslArgs -join ' ') failed (exit $LASTEXITCODE): $out" }
    return $out
}
# Commands inside the distro are plain UTF-8 text from Linux, not UTF-16.
function Invoke-InDistro {
    param([string[]]$CmdArgs, [switch]$AllowFail)
    $oldEap = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { $out = & wsl.exe -d $Distro -u root --exec @CmdArgs 2>&1 | ForEach-Object { "$_" } } finally { $ErrorActionPreference = $oldEap }
    if ($LASTEXITCODE -ne 0 -and -not $AllowFail) { throw "in distro: $($CmdArgs -join ' ') failed (exit $LASTEXITCODE): $out" }
    return $out
}

$id = [Security.Principal.WindowsIdentity]::GetCurrent()
if (-not (New-Object Security.Principal.WindowsPrincipal($id)).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Run this from an elevated (Administrator) PowerShell.'
}
$ProvisionDir = $PSScriptRoot
foreach ($f in 'setup-host.sh', 'incus-preseed.yaml', 'default-profile.yaml', 'agent-base.yaml', 'wsl.conf', 'reaper.sh', 'block-tailnet.sh', 'systemd/agent-box-reaper.service', 'systemd/agent-box-reaper.timer', 'update-boxd.sh', 'systemd/agent-box-update.service', 'systemd/agent-box-update.timer', 'https-cert.sh', 'systemd/agent-box-https-cert.service', 'systemd/agent-box-https-cert.timer', 'systemd/agent-box-boxd.service') {
    if (-not (Test-Path (Join-Path $ProvisionDir $f))) { throw "Missing $f next to install-pc.ps1." }
}
if ($BoxtrayPath -and -not (Test-Path -LiteralPath $BoxtrayPath)) { throw "BoxtrayPath not found: $BoxtrayPath" }
if ($BoxdPath -and -not (Test-Path -LiteralPath $BoxdPath)) { throw "BoxdPath not found: $BoxdPath" }
if ($BoxwakePath -and -not $Overflow) { throw '-BoxwakePath is for an overflow host: add -Overflow.' }
if ($BoxwakePath -and -not (Test-Path -LiteralPath $BoxwakePath)) { throw "BoxwakePath not found: $BoxwakePath" }
if ($Overflow -and $BoxtrayPath) { throw 'An overflow host has no tray: drop -BoxtrayPath.' }
if ($Overflow -and -not ($BoxdPath -and $BoxwakePath)) { throw '-Overflow needs -BoxdPath and -BoxwakePath: the waker starts the distro and boxd tells it when to shut it down.' }
if (($PoolGB -or $CacheGB) -and -not $Overflow) { throw '-PoolGB and -CacheGB are for an overflow host: add -Overflow.' }
if ($PoolGB -lt 0 -or $CacheGB -lt 0) { throw '-PoolGB and -CacheGB are sizes in GB.' }
if ($Overflow -and ($PSBoundParameters.ContainsKey('MemoryGB') -or $PSBoundParameters.ContainsKey('SwapGB'))) {
    throw '-Overflow leaves .wslconfig alone, so -MemoryGB and -SwapGB do nothing: drop them.'
}
# Not $env:USERDOMAIN: over SSH it reads WORKGROUP, which Task Scheduler can't resolve.
$me = [Security.Principal.WindowsIdentity]::GetCurrent().Name
if (-not $TailscaleAuthKey) { $TailscaleAuthKey = $env:TS_AUTHKEY }
# A waker from an earlier install would start or stop the distro under this one.
if ($Overflow) {
    Stop-ScheduledTask -TaskName $WakeTask -ErrorAction SilentlyContinue
    Get-Process -Name boxwake -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
}

# --- 1. Windows features ---------------------------------------------------
Step 'Checking Windows features (WSL, Virtual Machine Platform)'
$wslFeat = Get-WindowsOptionalFeature -Online -FeatureName Microsoft-Windows-Subsystem-Linux
$vmpFeat = Get-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform
$needWsl = $wslFeat.State -ne 'Enabled'
$needVmp = $vmpFeat.State -ne 'Enabled'
if ($needWsl) { Note 'Windows Subsystem for Linux: not enabled' } else { Note 'Windows Subsystem for Linux: enabled' }
if ($needVmp) { Note 'Virtual Machine Platform: not enabled' } else { Note 'Virtual Machine Platform: enabled' }

if ($needVmp) {
    Write-Host ''
    Write-Host 'WARNING - about the Virtual Machine Platform' -ForegroundColor Yellow
    Write-Host '  WSL2 needs it. Turning it on makes Windows itself run on top of a small hypervisor.'
    Write-Host '  - Games can lose a few percent of performance (usually 1-5%, more in some CPU-bound titles).'
    Write-Host '  - Some anti-cheat systems object to a hypervisor being active (some refuse to start the game).'
    Write-Host '  - It is reversible: Disable-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform,'
    Write-Host '    then reboot. Nothing about disks or boot setup changes.'
    Write-Host ''
    if (-not $AcceptVmp) {
        throw 'Not enabling Virtual Machine Platform without -AcceptVmp. Re-run with -AcceptVmp if you accept the above.'
    }
}
if ($needWsl -or $needVmp) {
    $restart = $false
    if ($needWsl) {
        Note 'enabling Microsoft-Windows-Subsystem-Linux'
        $r = Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Windows-Subsystem-Linux -NoRestart
        if ($r.RestartNeeded) { $restart = $true }
    }
    if ($needVmp) {
        Note 'enabling VirtualMachinePlatform'
        $r = Enable-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform -NoRestart
        if ($r.RestartNeeded) { $restart = $true }
    }
    if ($restart) {
        Write-Host 'A reboot is required. Reboot Windows, then run install-pc.ps1 again.' -ForegroundColor Yellow
        exit 3
    }
}
if (-not (Get-Command wsl.exe -ErrorAction SilentlyContinue)) { throw 'wsl.exe not found.' }
if ($Overflow) {
    # Both are settings of the whole machine's WSL, which its owner's other distros (Docker
    # Desktop's) run on: an update can restart them. The distro is imported as version 2 by name.
    Step 'WSL itself'
    Note 'left as it is: no wsl --update, no default version (setup-host.sh says so if the kernel is older than 6.12)'
} else {
Invoke-Wsl @('--set-default-version', '2') -AllowFail | Out-Null
# Incus 7.x needs Linux 6.12+; current WSL ships 6.18. A VM that is already running keeps its old kernel until wsl --shutdown.
Step 'Updating WSL (wsl --update)'
Invoke-Wsl @('--update') -AllowFail | Out-Null
Note 'done (setup-host.sh checks that the kernel is 6.12 or newer)'
}

# --- 2. .wslconfig (merge) -------------------------------------------------
# Not on an overflow host: the file is shared with every WSL distro on the machine, and its owner
# uses the machine. The distro gets what WSL gives by default (half of RAM), and setup-host.sh
# sizes the boxes from that.
$cfgChanged = $false
if ($Overflow) {
    Step '%USERPROFILE%\.wslconfig'
    Note 'left alone (an overflow host shares it with the owner''s other distros)'
} else {
Step 'Merging %USERPROFILE%\.wslconfig'
if ($MemoryGB -le 0) {
    # Installed modules, not TotalPhysicalMemory: that is a little under (hardware reserved) and would round to 25.
    $ramGB = [int][math]::Floor((Get-CimInstance Win32_PhysicalMemory | Measure-Object -Property Capacity -Sum).Sum / 1GB)
    $MemoryGB = [math]::Max(4, $ramGB - 6)
    Note "memory: $MemoryGB GB of $ramGB GB (6 GB left for Windows)"
}
$wantCfg = [ordered]@{
    'wsl2'         = [ordered]@{ 'memory' = "${MemoryGB}GB"; 'swap' = "${SwapGB}GB"; 'vmIdleTimeout' = '-1' }
    'experimental' = [ordered]@{ 'autoMemoryReclaim' = 'gradual'; 'sparseVhd' = 'true' }
}
$cfgPath = Join-Path $env:USERPROFILE '.wslconfig'
# >>> wslconfig merge (provision/test-wslconfig.ps1 runs this block on test files)
# Read the bytes and decode them strictly ourselves: PowerShell 5.1's Get-Content assumes the ANSI
# code page without a BOM. Only UTF-8 (with or without a BOM) and UTF-16 with a BOM are rewritten,
# in the encoding they came in; each line keeps its own terminator (CRLF, LF or none at the end).
$lines = New-Object System.Collections.Generic.List[string]
$terms = New-Object System.Collections.Generic.List[string]
$enc = New-Object Text.UTF8Encoding($false, $true)
if (Test-Path -LiteralPath $cfgPath) {
    $bytes = [IO.File]::ReadAllBytes($cfgPath)
    $skip = 0
    $refuse = "$cfgPath is not valid UTF-8 or UTF-16, so it is left alone. Save it as UTF-8 (Notepad: Save As, Encoding UTF-8) and re-run, or set these by hand: [wsl2] memory=${MemoryGB}GB, swap=${SwapGB}GB, vmIdleTimeout=-1; [experimental] autoMemoryReclaim=gradual, sparseVhd=true."
    # UTF-32 first: its little-endian BOM starts with UTF-16's.
    if ($bytes.Length -ge 4 -and (($bytes[0] -eq 0xFF -and $bytes[1] -eq 0xFE -and $bytes[2] -eq 0 -and $bytes[3] -eq 0) -or ($bytes[0] -eq 0 -and $bytes[1] -eq 0 -and $bytes[2] -eq 0xFE -and $bytes[3] -eq 0xFF))) { throw $refuse }
    if ($bytes.Length -ge 3 -and $bytes[0] -eq 0xEF -and $bytes[1] -eq 0xBB -and $bytes[2] -eq 0xBF) { $enc = New-Object Text.UTF8Encoding($true, $true); $skip = 3 }
    elseif ($bytes.Length -ge 2 -and $bytes[0] -eq 0xFF -and $bytes[1] -eq 0xFE) { $enc = New-Object Text.UnicodeEncoding($false, $true, $true); $skip = 2 }
    elseif ($bytes.Length -ge 2 -and $bytes[0] -eq 0xFE -and $bytes[1] -eq 0xFF) { $enc = New-Object Text.UnicodeEncoding($true, $true, $true); $skip = 2 }
    try { $text = $enc.GetString($bytes, $skip, $bytes.Length - $skip) }
    catch { throw $refuse }
    $pos = 0
    while ($pos -lt $text.Length) {
        $nl = $text.IndexOfAny([char[]]"`r`n", $pos)
        if ($nl -lt 0) { $lines.Add($text.Substring($pos)); $terms.Add(''); break }
        $t = "$($text[$nl])"
        if ($text[$nl] -eq "`r" -and $nl + 1 -lt $text.Length -and $text[$nl + 1] -eq "`n") { $t = "`r`n" }
        $lines.Add($text.Substring($pos, $nl - $pos)); $terms.Add($t)
        $pos = $nl + $t.Length
    }
}
$eol = "`r`n"   # for new lines: the file's first terminator, else CRLF
foreach ($t in $terms) { if ($t) { $eol = $t; break } }
function Add-CfgLine([int]$at, [string]$line) {
    $term = $eol
    if ($at -eq $lines.Count -and $at -gt 0 -and $terms[$at - 1] -eq '') { $terms[$at - 1] = $eol; $term = '' }   # keep "no final newline"
    $lines.Insert($at, $line); $terms.Insert($at, $term)
}
function Join-Cfg { $sb = New-Object Text.StringBuilder; for ($i = 0; $i -lt $lines.Count; $i++) { [void]$sb.Append($lines[$i]).Append($terms[$i]) }; $sb.ToString() }
$original = Join-Cfg
foreach ($section in $wantCfg.Keys) {
    $start = -1
    for ($i = 0; $i -lt $lines.Count; $i++) { if ($lines[$i].Trim() -ieq "[$section]") { $start = $i; break } }
    if ($start -lt 0) {
        if ($lines.Count -gt 0 -and $lines[$lines.Count - 1].Trim() -ne '') { Add-CfgLine $lines.Count '' }
        Add-CfgLine $lines.Count "[$section]"
        $start = $lines.Count - 1
    }
    $end = $lines.Count
    for ($i = $start + 1; $i -lt $lines.Count; $i++) { if ($lines[$i].Trim() -match '^\[.+\]$') { $end = $i; break } }
    foreach ($key in $wantCfg[$section].Keys) {
        $val = $wantCfg[$section][$key]
        $found = $false
        for ($i = $start + 1; $i -lt $end; $i++) {
            if ($lines[$i] -match '^\s*([A-Za-z0-9_.]+)\s*=') {
                if ($Matches[1] -ieq $key) { $lines[$i] = "$key=$val"; $found = $true; break }
            }
        }
        if (-not $found) {
            $at = $end   # before the blank lines that end the section
            while ($at -gt $start + 1 -and $lines[$at - 1].Trim() -eq '') { $at-- }
            Add-CfgLine $at "$key=$val"; $end++
        }
    }
}
$cfgChanged = (Join-Cfg) -ne $original
if ($cfgChanged) {
    if (Test-Path -LiteralPath $cfgPath) {
        $bak = "$cfgPath.agent-box.bak"
        if (-not (Test-Path -LiteralPath $bak)) { Copy-Item -LiteralPath $cfgPath -Destination $bak; Note "backup: $bak" }
    }
    [IO.File]::WriteAllText($cfgPath, (Join-Cfg), $enc)
    Note "updated $cfgPath (other settings kept)"
} else {
    Note 'already up to date'
}
# <<< wslconfig merge
}

# --- 3. Import the distro --------------------------------------------------
Step "WSL distro '$Distro'"
$installed = @(Invoke-Wsl @('--list', '--quiet') -AllowFail | ForEach-Object { $_.Trim([char]0xFEFF, ' ', "`0") } | Where-Object { $_ })
if ($installed -contains $Distro) {
    Note 'already imported; skipping download and import'
} else {
    if (-not $InstallDir) {
        $best = Get-CimInstance Win32_LogicalDisk -Filter 'DriveType=3' | Sort-Object FreeSpace -Descending | Select-Object -First 1
        if (-not $best) { throw 'No fixed drive found; pass -InstallDir.' }
        $InstallDir = Join-Path ($best.DeviceID + '\') "agent-box\wsl\$Distro"
        Note ("most free space: {0} ({1:N0} GB free)" -f $best.DeviceID, ($best.FreeSpace / 1GB))
    }
    if ((Test-Path -LiteralPath $InstallDir) -and (Get-ChildItem -LiteralPath $InstallDir -Force | Select-Object -First 1)) {
        throw "InstallDir '$InstallDir' is not empty. Pick an empty folder or delete leftovers."
    }
    $drive = (Split-Path -Qualifier $InstallDir)
    $free = (Get-CimInstance Win32_LogicalDisk -Filter "DeviceID='$drive'").FreeSpace
    if ($free -lt 30GB) { throw "Less than 30 GB free on $drive; refusing." }
    Write-Host "    Will create the distro's disk (a VHDX file) in: $InstallDir"

    $dl = Join-Path $env:TEMP 'agent-box-dl'
    New-Item -ItemType Directory -Force -Path $dl | Out-Null
    $tar = Join-Path $dl 'ubuntu-noble-wsl-amd64-wsl.rootfs.tar.gz'
    $ProgressPreference = 'SilentlyContinue'
    $sums = (Invoke-WebRequest -UseBasicParsing -Uri $RootfsSums).Content
    # PowerShell 5.1 returns bytes when the server doesn't say the file is text.
    if ($sums -is [byte[]]) { $sums = [Text.Encoding]::ASCII.GetString($sums) }
    $wantHash = $null
    foreach ($l in ($sums -split "`n")) { if ($l -match '^([0-9a-fA-F]{64})\s+\*?(\S+)') { if ($Matches[2] -eq 'ubuntu-noble-wsl-amd64-wsl.rootfs.tar.gz') { $wantHash = $Matches[1] } } }
    if (-not $wantHash) { throw "Could not find the rootfs checksum in $RootfsSums" }
    $have = $null
    if (Test-Path -LiteralPath $tar) { $have = (Get-FileHash -Algorithm SHA256 -LiteralPath $tar).Hash }
    if ($have -ine $wantHash) {
        Note "downloading $RootfsUrl"
        Invoke-WebRequest -UseBasicParsing -Uri $RootfsUrl -OutFile $tar
        $have = (Get-FileHash -Algorithm SHA256 -LiteralPath $tar).Hash
        if ($have -ine $wantHash) { Remove-Item -LiteralPath $tar -Force; throw 'Rootfs checksum mismatch; deleted the download.' }
    }
    Note 'checksum OK'
    New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
    Invoke-Wsl @('--import', $Distro, $InstallDir, $tar, '--version', '2') | Out-Null
    Note "imported as '$Distro'"
    # Sparse VHDX so freed space returns to Windows. Best effort: older/newer wsl.exe builds differ on this flag.
    Invoke-Wsl @('--manage', $Distro, '--set-sparse', 'true') -AllowFail | Out-Null
}

# --- 4. Copy provision files into the distro (tar over a pipe; works with automount off) ---
Step "Copying provision files to $StageDir in the distro"
Invoke-InDistro @('sh', '-c', "rm -rf $StageDir && mkdir -p $StageDir") | Out-Null
$tarExe = Join-Path $env:SystemRoot 'System32\tar.exe'
if (-not (Test-Path $tarExe)) { throw 'tar.exe not found (needs Windows 10 1803+).' }
$cmd = "`"$tarExe`" -cf - -C `"$ProvisionDir`" setup-host.sh incus-preseed.yaml default-profile.yaml agent-base.yaml wsl.conf reaper.sh block-tailnet.sh update-boxd.sh https-cert.sh systemd | wsl.exe -d $Distro -u root --exec tar -xf - -C $StageDir"
& cmd.exe /c $cmd
if ($LASTEXITCODE -ne 0) { throw 'Copying provision files into the distro failed.' }
if ($BoxdPath) {
    $bd = (Resolve-Path -LiteralPath $BoxdPath).Path
    $cmd = "`"$tarExe`" -cf - -C `"$(Split-Path $bd)`" `"$(Split-Path -Leaf $bd)`" | wsl.exe -d $Distro -u root --exec tar -xf - -C $StageDir"
    & cmd.exe /c $cmd
    if ($LASTEXITCODE -ne 0) { throw 'Copying boxd into the distro failed.' }
    if ((Split-Path -Leaf $bd) -ne 'boxd') { Invoke-InDistro @('mv', "$StageDir/$(Split-Path -Leaf $bd)", "$StageDir/boxd") | Out-Null }
    Note 'boxd copied'
}
Invoke-InDistro @('sh', '-c', "sed -i 's/\r$//' $StageDir/*.sh $StageDir/*.yaml $StageDir/wsl.conf && chmod +x $StageDir/setup-host.sh") | Out-Null
Note 'copied'

# --- 5. /etc/wsl.conf ------------------------------------------------------
Step '/etc/wsl.conf (systemd on, automount off, interop off)'
$same = Invoke-InDistro @('sh', '-c', "cmp -s $StageDir/wsl.conf /etc/wsl.conf && echo same || echo differs")
if (($same | Select-Object -Last 1) -eq 'same') {
    Note 'already in place'
} else {
    Invoke-InDistro @('cp', "$StageDir/wsl.conf", '/etc/wsl.conf') | Out-Null
    Note 'written; restarting the distro so systemd starts'
    Invoke-Wsl @('--terminate', $Distro) | Out-Null
}
if ($cfgChanged) {
    $running = @(Invoke-Wsl @('--list', '--running', '--quiet') -AllowFail | ForEach-Object { $_.Trim([char]0xFEFF, ' ', "`0") } | Where-Object { $_ -and $_ -notmatch 'no running' })
    if ($running.Count -gt 0) {
        Write-Warning ".wslconfig changed while WSL is running ($($running -join ', ')). The new settings apply after 'wsl --shutdown' (this stops ALL WSL distros). Not doing that automatically."
    }
}

Step 'Waiting for systemd in the distro'
$state = ''
for ($i = 0; $i -lt 60; $i++) {
    $state = (Invoke-InDistro @('systemctl', 'is-system-running') -AllowFail | Select-Object -Last 1)
    if ($state -in 'running', 'degraded') { break }
    Start-Sleep -Seconds 2
}
if ($state -notin 'running', 'degraded') { throw "systemd did not come up (state '$state'). Check /etc/wsl.conf and wsl --version." }
Note "systemd: $state"

# --- 6. Keep-alive scheduled task -----------------------------------------
# Not on an overflow host: its distro runs only while a run needs it, and the waker holds it then.
if ($Overflow) {
    Step 'Keep-alive task'
    Note 'none: the waker starts the distro for a run and shuts it down when it idles'
} else {
Step "Scheduled Task '$KeepAliveTask' (keeps the distro alive)"
$wslExe = Join-Path $env:SystemRoot 'System32\wsl.exe'
$action = New-ScheduledTaskAction -Execute $wslExe -Argument "-d $Distro --exec sleep infinity"
$trigs = @((New-ScheduledTaskTrigger -AtStartup), (New-ScheduledTaskTrigger -AtLogOn -User $me))
$princ = New-ScheduledTaskPrincipal -UserId $me -LogonType S4U -RunLevel Limited
$sett = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
Register-ScheduledTask -TaskName $KeepAliveTask -Action $action -Trigger $trigs -Principal $princ -Settings $sett -Force `
    -Description 'agent-box: keep the WSL distro running so Incus boxes stay up' | Out-Null
Note "registered for $me (at startup and at logon)"
Start-ScheduledTask -TaskName $KeepAliveTask -ErrorAction SilentlyContinue
}

# --- 7. Tray at logon ------------------------------------------------------
if ($BoxtrayPath) {
    Step "Scheduled Task '$TrayTask' (boxtray at logon)"
    $full = (Resolve-Path -LiteralPath $BoxtrayPath).Path
    $tAction = New-ScheduledTaskAction -Execute $full -WorkingDirectory (Split-Path $full)
    $tTrig = New-ScheduledTaskTrigger -AtLogOn -User $me
    $tPrinc = New-ScheduledTaskPrincipal -UserId $me -LogonType Interactive -RunLevel Limited
    $tSett = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) `
        -MultipleInstances IgnoreNew -RestartCount 5 -RestartInterval (New-TimeSpan -Minutes 1)   # this doesn't restart an error exit (#97)
    Register-ScheduledTask -TaskName $TrayTask -Action $tAction -Trigger $tTrig -Principal $tPrinc -Settings $tSett -Force `
        -Description 'agent-box tray' | Out-Null
    Note "registered: $full"

    # The tray only runs while Tyler is logged on. After an unattended reboot
    # nothing would enforce the mode (found 2026-11-24: the memory cap stayed
    # at 12GiB for 20 hours). This second task runs `boxtray --headless` from
    # startup, logged on or not, as S4U like the keep-alive (no stored
    # password; WSL needs only the user's token). It runs Full and stands
    # aside whenever the interactive tray runs.
    Step "Scheduled Task '$EnforcerTask' (boxtray --headless at startup)"
    # A running instance would keep the old binary (and blocks replacing the exe).
    # One that updated itself runs outside its task, so stopping the task misses it.
    Stop-ScheduledTask -TaskName $EnforcerTask -ErrorAction SilentlyContinue
    Get-CimInstance Win32_Process -Filter "Name='boxtray.exe'" | Where-Object { $_.CommandLine -like '*--headless*' } |
        ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
    $eAction = New-ScheduledTaskAction -Execute $full -Argument '--headless' -WorkingDirectory (Split-Path $full)
    $ePrinc = New-ScheduledTaskPrincipal -UserId $me -LogonType S4U -RunLevel Limited
    $eSett = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
        -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
    Register-ScheduledTask -TaskName $EnforcerTask -Action $eAction -Trigger (New-ScheduledTaskTrigger -AtStartup) -Principal $ePrinc -Settings $eSett -Force `
        -Description 'agent-box: enforce the mode (Full) while nobody is logged on; the tray takes over at logon' | Out-Null
    Note "registered for $me (at startup)"
    Start-ScheduledTask -TaskName $EnforcerTask -ErrorAction SilentlyContinue
} else {
    Step 'boxtray'
    if ($Overflow) { Note 'none: an overflow host has no modes for a tray to set' }
    else { Note 'no -BoxtrayPath given; not registering the tray' }
}

# --- 8. Run setup-host.sh --------------------------------------------------
Step 'Running setup-host.sh inside the distro (Incus, project, profile, Tailscale)'
# Tailscale is opt-in in setup-host.sh; the PC is reached through it, so it always asks for it.
$shArgs = @('--tailscale', '--remote', $Remote)
if ($Overflow) { $shArgs += '--overflow' }
if ($BuildBase) { $shArgs += '--build-base' }
$oldWslenv = $env:WSLENV
$setEnv = @()
try {
    $pass = @()
    if ($Overflow) {
        # The boxes' pool is sized here, from the Windows drive that holds the distro's disk: inside
        # WSL that disk shows its nominal size (1 TB), not what the drive has. WSL's registry says
        # where the disk is, on a first run and on any later one.
        $base = Get-ChildItem 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss' -ErrorAction SilentlyContinue |
            ForEach-Object { Get-ItemProperty $_.PSPath } | Where-Object { $_.PSObject.Properties['DistributionName'] -and $_.DistributionName -eq $Distro } |
            Select-Object -First 1 -ExpandProperty BasePath
        if (-not $base) { throw "WSL's registry doesn't say where the '$Distro' distro's disk is." }
        $drive = Split-Path -Qualifier ($base -replace '^\\\\\?\\', '')
        $WakeDisk = $drive + '\'
        $freeGB = [int][math]::Floor((Get-CimInstance Win32_LogicalDisk -Filter "DeviceID='$drive'").FreeSpace / 1GB)
        $cache = 30; if ($CacheGB) { $cache = $CacheGB }
        # A pool that exists keeps its size, which is Incus's to say.
        $have = (Invoke-InDistro @('sh', '-c', 'incus storage get default size 2>/dev/null') -AllowFail | Select-Object -Last 1)
        if ("$have" -match '^(\d+)GiB$') {
            if ($PoolGB -and $PoolGB -ne [int]$Matches[1]) { Write-Warning "-PoolGB $PoolGB is ignored: the pool exists, at $($Matches[1]) GB." }
            $PoolGB = [int]$Matches[1]
            Note "boxes' pool: $PoolGB GB, as it was made ($freeGB GB free on $drive)"
            # The cache volume keeps its size too: setup-host.sh sets it on every run.
            if (-not $CacheGB) {
                $haveCache = (Invoke-InDistro @('sh', '-c', 'incus storage volume get default cache size --project agents 2>/dev/null') -AllowFail | Select-Object -Last 1)
                if ("$haveCache" -match '^(\d+)GiB$') { $CacheGB = [int]$Matches[1] }
            }
        } else {
            if (-not $PoolGB) { $PoolGB = [math]::Min(200, [int][math]::Floor($freeGB * 0.8)) }
            elseif ($freeGB -lt $PoolGB + 10) { throw "-PoolGB $PoolGB needs $($PoolGB + 10) GB free on $drive (the pool and 10 GB to spare), and it has $freeGB." }
            if ($PoolGB -lt $cache + 30) {
                throw "The boxes' pool would be $PoolGB GB, and it must hold the $cache GB cache volume and one medium box (30 GB): $($cache + 30) GB. Free more of $drive ($freeGB GB free now), or pass -PoolGB and -CacheGB (docs/overflow.md)."
            }
            Note "boxes' pool: at most $PoolGB GB of $drive ($freeGB GB free), cache volume $cache GB"
        }
        if (-not $env:AGENTS_POOL_SIZE) { $env:AGENTS_POOL_SIZE = "${PoolGB}GiB"; $setEnv += 'AGENTS_POOL_SIZE' }
        if ($CacheGB -and -not $env:AGENTS_CACHE_SIZE) { $env:AGENTS_CACHE_SIZE = "${CacheGB}GiB"; $setEnv += 'AGENTS_CACHE_SIZE' }
        # setup-host.sh's own overrides reach it only when WSLENV names them.
        foreach ($v in 'AGENTS_CPU_CAP', 'AGENTS_MEM_CAP', 'AGENTS_MAX_BOXES', 'AGENTS_DISK_CAP', 'AGENTS_POOL_SIZE', 'AGENTS_CACHE_SIZE') {
            if (Test-Path "Env:\$v") { $pass += $v; Note "$v=$((Get-Item "Env:\$v").Value)" }
        }
    }
    if ($TailscaleAuthKey) {
        $env:TS_AUTHKEY = $TailscaleAuthKey
        $pass += 'TS_AUTHKEY'
        Note 'Tailscale auth key will be passed through the environment (not stored)'
    } else {
        Note 'no auth key: Tailscale will be installed but not joined'
    }
    if ($pass.Count -gt 0) { $env:WSLENV = (@($oldWslenv) + $pass | Where-Object { $_ }) -join ':' }
    & wsl.exe -d $Distro -u root --exec bash "$StageDir/setup-host.sh" @shArgs
    if ($LASTEXITCODE -ne 0) { throw "setup-host.sh failed (exit $LASTEXITCODE). Fix the cause and re-run install-pc.ps1." }
} finally {
    $env:WSLENV = $oldWslenv
    foreach ($v in $setEnv) { Remove-Item "Env:\$v" -ErrorAction SilentlyContinue }
    if ($TailscaleAuthKey -and $env:TS_AUTHKEY -eq $TailscaleAuthKey) { Remove-Item Env:\TS_AUTHKEY -ErrorAction SilentlyContinue }
}

# --- 9. The waker (overflow host) -------------------------------------------
if ($Overflow) {
    Step 'boxwake (the waker)'
    $cfgDir = Join-Path $env:APPDATA 'agent-box'
    $wakeCfg = Join-Path $cfgDir 'boxwake.json'
    if (Test-Path -LiteralPath $wakeCfg) {
        Note "kept $wakeCfg as it is"
        $kept = $null
        try { $kept = (Get-Content -LiteralPath $wakeCfg -Raw | ConvertFrom-Json) } catch { }
        if ($kept -and -not @($kept.owners | Where-Object { $_ }).Count) {
            # Written by an install that had no auth key, so no tailnet login to name. An empty
            # list lets nobody in, so filling it from boxd's overwrites nothing of the owner's.
            $owners = @()
            $raw = Invoke-InDistro @('cat', '/etc/agent-box/boxd.json') -AllowFail
            try { $owners = @((($raw -join "`n") | ConvertFrom-Json).owners | Where-Object { $_ }) } catch { }
            if ($owners.Count) {
                $kept.owners = @($owners)
                [IO.File]::WriteAllText($wakeCfg, ($kept | ConvertTo-Json), (New-Object Text.UTF8Encoding($false)))
                Note 'it named no owner: set to boxd''s (the tailnet login the distro joined as)'
            }
        }
        if (-not $kept -or -not @($kept.owners | Where-Object { $_ }).Count) { Write-Warning "$wakeCfg names no owner, so the waker lets nobody in: add your tailnet login to `"owners`"." }
    } else {
        # The owners are boxd's: the tailnet login the distro joined as. Read there, never written
        # into the repo.
        $owners = @()
        $raw = Invoke-InDistro @('cat', '/etc/agent-box/boxd.json') -AllowFail
        try { $owners = @((($raw -join "`n") | ConvertFrom-Json).owners | Where-Object { $_ }) } catch { }
        New-Item -ItemType Directory -Force -Path $cfgDir | Out-Null
        $list = (@($owners | ForEach-Object { '"' + ($_ -replace '["\\]', '') + '"' }) -join ', ')
        # No BOM: boxwake reads it as JSON.
        # The drive whose free space the waker reports and keeps 10 GB of: the distro's.
        $diskLine = ''
        if ($WakeDisk) { $diskLine = ",`r`n  `"disk`": `"$($WakeDisk -replace '\\', '\\')`"" }
        [IO.File]::WriteAllText($wakeCfg, "{`r`n  `"distro`": `"$Distro`",`r`n  `"owners`": [$list]$diskLine`r`n}`r`n", (New-Object Text.UTF8Encoding($false)))
        Note "wrote $wakeCfg"
        if ($owners.Count -eq 0) { Write-Warning "No owner was found (is the distro on the tailnet?). Add your tailnet login to `"owners`" in $wakeCfg, or the waker lets nobody in." }
    }
    if ($BoxwakePath) {
        $logDir = Join-Path $env:LOCALAPPDATA 'agent-box'
        New-Item -ItemType Directory -Force -Path $logDir | Out-Null
        # Its own copy (the old waker was stopped at the top), so the task doesn't hang on a build folder.
        $wake = Join-Path $logDir 'boxwake.exe'
        Copy-Item -LiteralPath (Resolve-Path -LiteralPath $BoxwakePath).Path -Destination $wake -Force
        # S4U, as the keep-alive on the PC: no window, no stored password, and WSL needs only the
        # user's token. It starts at logon and runs until the machine restarts, signed in or not.
        $wAction = New-ScheduledTaskAction -Execute $wake -Argument "-config `"$wakeCfg`" -log `"$(Join-Path $logDir 'boxwake.log')`"" -WorkingDirectory (Split-Path $wake)
        $wPrinc = New-ScheduledTaskPrincipal -UserId $me -LogonType S4U -RunLevel Limited
        $wSett = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
            -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
        Register-ScheduledTask -TaskName $WakeTask -Action $wAction -Trigger (New-ScheduledTaskTrigger -AtLogOn -User $me) -Principal $wPrinc -Settings $wSett -Force `
            -Description 'agent-box: the overflow host''s waker (starts the distro for a run, shuts it down when idle)' | Out-Null
        Note "registered for $me (at logon): $wake"
    } else {
        Note 'no -BoxwakePath given; not registering the waker'
    }
    # An overflow host's runtime is off until a run wakes it.
    Step "Shutting the '$Distro' distro down"
    Invoke-Wsl @('--terminate', $Distro) -AllowFail | Out-Null
    Note 'off (this one distro only; wsl --shutdown is never run)'
    if ($BoxwakePath) { Start-ScheduledTask -TaskName $WakeTask -ErrorAction SilentlyContinue }

    Write-Host ''
    Write-Host 'Done. Three things are left, all yours to run:' -ForegroundColor Green
    Write-Host '  1. Put the waker on your tailnet, for your own login only (this opens nothing to the internet):'
    Write-Host '       tailscale serve --bg --https=7790 http://127.0.0.1:7790'
    Write-Host '  2. Add the client cert on the machine that runs box. The distro is off now, and the add needs it up,'
    Write-Host '     so hold it up for ten minutes in another window (it goes off again by itself):'
    Write-Host "       wsl -d $Distro --exec sleep 600"
    Write-Host '     Then make the client''s token. It lives only while the distro is up, so it is made now, not at install:'
    Write-Host "       wsl -d $Distro -u root --exec bash $StageDir/setup-host.sh --remote $Remote --overflow --client-only"
    Write-Host '     and run the "incus remote add" line it prints, on the client.'
    Write-Host '  3. List the host in the client''s agent-box\hosts.json: the entry is printed above.'
    Write-Host "  To undo all of it: docs/overflow.md, 'Taking it off again'."
    return
}

Write-Host ''
Write-Host 'Done. Next: add the agents'' client cert (the command printed above) and build the image if you skipped it.' -ForegroundColor Green
