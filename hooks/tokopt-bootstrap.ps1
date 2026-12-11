# Install the tokopt binary this copy of the plugin was released with
# (tokopt/README.md, "Distribution"). Windows PowerShell 5.1 or later.
#
#   powershell -File hooks\tokopt-bootstrap.ps1 -Root <plugin root>
#
# Started detached and hidden by hooks\tokopt-launch.sh (no binary yet) and by
# tokopt itself (binary built from other sources). Trust: only the SHA-256 in
# the committed tokopt\tokopt.lock.json; the download is never run before its
# hash matches, and it is installed only when the lock also matches the Go
# sources shipped here (tokopt\). A build you made yourself (tokopt\bin\tokopt.exe with no
# .digest marker) is never touched. Always exits 0. Each plugin version has its
# own folder, so a binary an older release left in its former folder belongs to
# that older folder; nothing here reads or removes it.
param([Parameter(Mandatory = $true)][string]$Root)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
# A PSModulePath inherited from PowerShell 7 stops 5.1 loading its own cmdlets.
$env:PSModulePath = Join-Path $PSHOME 'Modules'
$repository = 'vbassov/token-optimizer-native-mixed'
$maxBytes = 64MB

function Get-Sha256([string]$Path) {
    (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

# Ask the (hash-verified) binary for the digest of the Go sources next to it.
# tokopt is a GUI-subsystem program, so its output is read through a pipe.
function Get-SourceDigest([string]$Exe, [string]$Sources) {
    $info = New-Object System.Diagnostics.ProcessStartInfo
    $info.FileName = $Exe
    $info.Arguments = 'source-digest "' + $Sources + '"'
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardOutput = $true
    $process = [System.Diagnostics.Process]::Start($info)
    $text = $process.StandardOutput.ReadToEnd()
    if (-not $process.WaitForExit(60000)) { $process.Kill(); return '' }
    if ($process.ExitCode -ne 0) { return '' }
    $text.Trim()
}

$lockFile = $null
try {
    $bin = Join-Path $Root 'tokopt\bin'
    $exe = Join-Path $bin 'tokopt.exe'
    $marker = "$exe.digest"
    if ((Test-Path -LiteralPath $exe) -and -not (Test-Path -LiteralPath $marker)) { exit 0 } # a local build

    $lock = Get-Content -LiteralPath (Join-Path $Root 'tokopt\tokopt.lock.json') -Raw | ConvertFrom-Json
    $machine = $env:PROCESSOR_ARCHITEW6432
    if (-not $machine) { $machine = $env:PROCESSOR_ARCHITECTURE }
    switch ($machine) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { exit 0 }
    }
    $asset = "tokopt-windows-$arch.exe"
    $tag = [string]$lock.tag
    $expected = ([string]$lock.assets.$asset).ToLowerInvariant()
    $source = [string]$lock.source
    if ($tag -notmatch '^tokopt-[0-9a-f]{12}$' -or $expected -notmatch '^[0-9a-f]{64}$' -or $source -notmatch '^[0-9a-f]{64}$') { exit 0 }

    if ((Test-Path -LiteralPath $exe) -and ((Get-Content -LiteralPath $marker -Raw).Trim() -eq $source) -and ((Get-Sha256 $exe) -eq $expected)) { exit 0 }

    New-Item -ItemType Directory -Force -Path $bin | Out-Null

    # One bootstrap at a time; a lock older than ten minutes is a dead run.
    $lockPath = Join-Path $bin '.bootstrap.lock'
    if ((Test-Path -LiteralPath $lockPath) -and ((Get-Date) - (Get-Item -LiteralPath $lockPath).LastWriteTime).TotalMinutes -gt 10) {
        Remove-Item -LiteralPath $lockPath -Force
    }
    $lockFile = [System.IO.File]::Open($lockPath, [System.IO.FileMode]::CreateNew, [System.IO.FileAccess]::Write, [System.IO.FileShare]::None)

    # The plugin data folder keeps one download per release across plugin versions.
    $cached = $null
    if ($env:CLAUDE_PLUGIN_DATA) { $cached = Join-Path $env:CLAUDE_PLUGIN_DATA "tokopt\bin\$tag\$asset" }
    $new = "$exe.new"
    $fromCache = $cached -and (Test-Path -LiteralPath $cached) -and ((Get-Sha256 $cached) -eq $expected)
    if ($fromCache) {
        Copy-Item -LiteralPath $cached -Destination $new -Force
    } else {
        if ($env:TOKEN_OPTIMIZER_NATIVE_DOWNLOAD -eq '0') { exit 0 }
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
        $url = "https://github.com/$repository/releases/download/$tag/$asset"
        Invoke-WebRequest -Uri $url -OutFile $new -UseBasicParsing -TimeoutSec 120 -UserAgent 'token-optimizer-native'
    }
    if ((Get-Item -LiteralPath $new).Length -gt $maxBytes -or (Get-Sha256 $new) -ne $expected) {
        Remove-Item -LiteralPath $new -Force
        exit 0
    }
    if ($cached -and -not $fromCache) {
        try {
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $cached) | Out-Null
            Copy-Item -LiteralPath $new -Destination $cached -Force
        } catch {}
    }

    # The release must be the one built from the sources shipped here.
    # PowerShell only starts a file named *.exe as a program.
    $probe = Join-Path $bin 'tokopt.verify.exe'
    Move-Item -LiteralPath $new -Destination $probe -Force
    if ((Get-SourceDigest $probe (Join-Path $Root 'tokopt')) -ne $source) {
        Remove-Item -LiteralPath $probe -Force
        exit 0
    }

    # A running binary cannot be overwritten on Windows, but it can be renamed.
    Get-ChildItem -LiteralPath $bin -Filter 'tokopt.old-*.exe' | ForEach-Object {
        try { Remove-Item -LiteralPath $_.FullName -Force } catch {}
    }
    if (Test-Path -LiteralPath $exe) {
        Move-Item -LiteralPath $exe -Destination (Join-Path $bin "tokopt.old-$PID.exe") -Force
    }
    # Marker first: an exe without one reads as a local build and would run
    # unchecked. Until the move below, there is no exe to run at all.
    [System.IO.File]::WriteAllText($marker, "$source`n")
    Move-Item -LiteralPath $probe -Destination $exe -Force
} catch {
    # Offline, locked or half-installed: the next attempt starts over.
} finally {
    if ($lockFile) {
        foreach ($partial in 'tokopt.exe.new', 'tokopt.verify.exe') {
            Remove-Item -LiteralPath (Join-Path $Root "tokopt\bin\$partial") -Force -ErrorAction SilentlyContinue
        }
        $lockFile.Close()
        Remove-Item -LiteralPath (Join-Path $Root 'tokopt\bin\.bootstrap.lock') -Force -ErrorAction SilentlyContinue
    }
}
exit 0
