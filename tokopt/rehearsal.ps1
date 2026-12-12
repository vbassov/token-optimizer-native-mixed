#Requires -Version 7.0
<#
.SYNOPSIS
Rehearse the plugin without Python (CUTOVER-PLAN.md step 3, in git history at dc0a5264:docs/archive/native/). CI only.

.DESCRIPTION
Copies the tracked plugin files into a temporary directory without any .py file,
puts the given tokopt.exe at tokopt\bin, takes Python off PATH, then runs every
hook line of hooks/hooks.json, every commands/*.md bash block and every
user-facing tokopt command against a throwaway home. It also lists callers
(commands, skills, desktop mod) that still name a Python script, and runs one
hook as a release copy (a tokopt.exe.digest marker next to the binary): it must
run while the marker matches the shipped tokopt\ sources, and stand down as
stale after a .go file or a dbassets file changed.

Two passes, each in a fresh home:
  bare    no Python anywhere: shows what silently stops working.
  canary  fake python*.exe / py.exe on PATH and in TOKEN_OPTIMIZER_PYTHON that
          only record the call: shows every attempt to start Python.

A case fails on: an unexpected exit code, exit 75, a Python start, a hand-off
log line, output or a written file naming Python or a .py script, an expected
file that was not written, a changed scheduled task, a bootstrap attempt, a
timeout, or a detached process that does not end.

Safety: HOME, USERPROFILE, CLAUDE_CONFIG_DIR, APPDATA, LOCALAPPDATA, TEMP,
PROGRAMDATA and the snapshot directory are inside the temporary directory
(checked before every run). claude.exe and schtasks.exe are stubs first on
PATH. kill-stale only runs with --dry-run, purge only previews, cleanup only
runs with --dry-run. Only processes started from the temporary directory, or
started directly by this script, are ever stopped.

Exit code: 0 all cases passed, 1 some failed, 2 the rehearsal could not run.

.EXAMPLE
pwsh -File tokopt/rehearsal.ps1 -Exe tokopt/dist/tokopt.exe
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Exe,
    [string]$RepoRoot = (Split-Path -Parent $PSScriptRoot),
    [string]$WorkDir,
    [ValidateSet('bare', 'canary')][string[]]$Pass = @('bare', 'canary'),
    [string]$Only = '*',
    [switch]$Keep,
    [switch]$AllowOutsideCI
)

Set-StrictMode -Version 3.0
$ErrorActionPreference = 'Stop'

if (-not $IsWindows) { Write-Host 'rehearsal: Windows only.'; exit 2 }
if ($env:GITHUB_ACTIONS -ne 'true' -and -not $AllowOutsideCI) {
    Write-Host 'rehearsal: refusing to run outside GitHub Actions (real hooks must not run on a user PC).'
    Write-Host '           Pass -AllowOutsideCI only on a throwaway machine.'
    exit 2
}

# ---- constants -----------------------------------------------------------------

$HandoffExit = 75
$DetachedWaitSec = 90
$ProjectSessions = @{
    one   = '11111111-1111-4111-8111-111111111111'
    two   = '22222222-2222-4222-8222-222222222222'
    three = '33333333-3333-4333-8333-333333333333'
    new   = '44444444-4444-4444-8444-444444444444'
}
# Anything a person or the model reads.
# "python" as a program name, not the language in a list such as "python/typescript".
$TextPattern = '(?i)\bmeasure\.py\b|python-launcher|(?<![\w/-])python(?:3|w)?(?:\.exe)?\b(?!/)|\b[\w-]+\.py\b'
# Files the plugin writes: narrower, so a data value such as a file name does not count.
$FilePattern = '(?i)\bmeasure\.py\b|python-launcher|\bfleet\.py\b|\bpull_checkpoint\.py\b|\bpythonw?3?(?:\.exe)?["'']?\s+["'']?[^\s"'']*\.py\b'
$CallerPattern = '(?i)\bmeasure\.py\b|MEASURE_PY|python-launcher|\bfleet\.py\b|\bpull_checkpoint\.py\b|\bpython3?\s+["''$\w./\\{}-]*\.py\b'
$Utf8 = [System.Text.UTF8Encoding]::new($false)

# ---- helpers -------------------------------------------------------------------

Add-Type -Namespace Rehearsal -Name Native -MemberDefinition @'
[System.Runtime.InteropServices.DllImport("kernel32.dll", CharSet = System.Runtime.InteropServices.CharSet.Unicode)]
public static extern uint GetLongPathNameW(string shortPath, System.Text.StringBuilder longPath, uint length);
'@

# 8.3 names (RUNNER~1) are rejected by redaction when they reach CLAUDE_CONFIG_DIR.
function Get-LongPath([string]$Path) {
    $full = [IO.Path]::GetFullPath($Path)
    $buffer = [System.Text.StringBuilder]::new(32768)
    $length = [Rehearsal.Native]::GetLongPathNameW($full, $buffer, $buffer.Capacity)
    if ($length -eq 0) { return $full }
    $buffer.ToString()
}

function Write-Text([string]$Path, [string]$Text) {
    [IO.Directory]::CreateDirectory([IO.Path]::GetDirectoryName($Path)) | Out-Null
    [IO.File]::WriteAllText($Path, $Text, $Utf8)
}

function Read-Shared([string]$Path) {
    try {
        $stream = [IO.FileStream]::new($Path, 'Open', 'Read', 'ReadWrite, Delete')
        try { return [IO.StreamReader]::new($stream).ReadToEnd() } finally { $stream.Dispose() }
    } catch [IO.IOException] { return '' }
}

function ConvertTo-Line($Value) { $Value | ConvertTo-Json -Compress -Depth 20 }

function Get-Snippet([string]$Text, [string]$Pattern) {
    $found = [regex]::Match($Text, $Pattern)
    if (-not $found.Success) { return $null }
    $start = [Math]::Max(0, $found.Index - 40)
    $length = [Math]::Min($Text.Length - $start, $found.Length + 80)
    ($Text.Substring($start, $length) -replace '\s+', ' ').Trim()
}

function Get-FreePort {
    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    $listener.Start()
    $port = $listener.LocalEndpoint.Port
    $listener.Stop()
    $port
}

function New-StartInfo([string]$File, [string[]]$Arguments, [hashtable]$Environment, [string]$Cwd) {
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = $File
    foreach ($argument in $Arguments) { $info.ArgumentList.Add($argument) }
    $info.WorkingDirectory = $Cwd
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    $info.StandardInputEncoding = $Utf8
    $info.StandardOutputEncoding = $Utf8
    $info.StandardErrorEncoding = $Utf8
    $info.Environment.Clear()
    foreach ($key in $Environment.Keys) { $info.Environment[$key] = [string]$Environment[$key] }
    $info
}

function Invoke-Proc([string]$File, [string[]]$Arguments, [string]$Stdin, [hashtable]$Environment, [string]$Cwd, [int]$TimeoutSec) {
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $process = [Diagnostics.Process]::Start((New-StartInfo $File $Arguments $Environment $Cwd))
    $out = $process.StandardOutput.ReadToEndAsync()
    $err = $process.StandardError.ReadToEndAsync()
    try {
        if ($Stdin) { $process.StandardInput.Write($Stdin) }
        $process.StandardInput.Close()
    } catch [IO.IOException] {
        # The program ended without reading its input.
    }
    $timedOut = -not $process.WaitForExit($TimeoutSec * 1000)
    if ($timedOut) {
        $process.Kill($true) # our own child and its tree
        $null = $process.WaitForExit(5000)
    }
    $elapsed = $watch.Elapsed.TotalSeconds
    # A detached grandchild may hold the pipes open for a while.
    $drained = [Threading.Tasks.Task]::WaitAll([Threading.Tasks.Task[]]@($out, $err), 120000)
    [pscustomobject]@{
        Code     = if ($timedOut) { -1 } else { $process.ExitCode }
        Out      = if ($out.IsCompletedSuccessfully) { $out.Result } else { '' }
        Err      = if ($err.IsCompletedSuccessfully) { $err.Result } else { '' }
        TimedOut = $timedOut
        Drained  = $drained
        Seconds  = $elapsed
    }
}

# ---- tools ---------------------------------------------------------------------

function Find-GitRoot {
    $git = (Get-Command git.exe -CommandType Application | Select-Object -First 1).Source
    $dir = Split-Path -Parent $git
    for ($i = 0; $i -lt 4 -and $dir; $i++) {
        if (Test-Path -LiteralPath (Join-Path $dir 'bin\bash.exe')) { return $dir }
        $dir = Split-Path -Parent $dir
    }
    throw "Git Bash was not found next to $git"
}

# One stub program; its file name decides what it pretends to be.
function Build-Stub([string]$Dir) {
    $source = Join-Path $Dir 'stub.cs'
    Write-Text $source @'
using System;
using System.Diagnostics;
using System.IO;
class Stub {
    static int Main(string[] args) {
        string exe = Process.GetCurrentProcess().MainModule.FileName;
        string name = Path.GetFileNameWithoutExtension(exe).ToLowerInvariant();
        string log = Path.Combine(Path.GetDirectoryName(exe), "calls.log");
        string line = name + "\t" + string.Join(" ", args).Replace('\r', ' ').Replace('\n', ' ') + Environment.NewLine;
        for (int i = 0; i < 50; i++) {
            try { File.AppendAllText(log, line); break; }
            catch (IOException) { System.Threading.Thread.Sleep(20); }
        }
        if (name == "claude") { Console.WriteLine("2.1.199 (Claude Code)"); return 0; }
        return name == "schtasks" ? 1 : 9;
    }
}
'@
    $csc = Join-Path $env:SystemRoot 'Microsoft.NET\Framework64\v4.0.30319\csc.exe'
    if (-not (Test-Path -LiteralPath $csc)) { throw "csc.exe not found at $csc" }
    $stub = Join-Path $Dir 'stub.exe'
    $output = & $csc /nologo /target:exe "/out:$stub" $source 2>&1
    if ($LASTEXITCODE -ne 0) { throw "stub build failed: $output" }
    $stub
}

# ---- sandbox -------------------------------------------------------------------

function New-Sandbox([string]$Mode, [string]$Base, [string]$Stub, [string]$GitRoot, [string[]]$Tracked, [string]$Version) {
    $root = Join-Path $Base $Mode
    $homeDir = Join-Path $root 'home'
    $config = Join-Path $homeDir '.claude'
    $plugin = Join-Path $config "plugins\cache\rehearsal\token-optimizer\$Version"
    $sb = [pscustomobject]@{
        Mode    = $Mode
        Root    = $root
        Home    = $homeDir
        Config  = $config
        Plugin  = $plugin
        Snap    = Join-Path $homeDir 'snap'
        Project = Join-Path $root 'project'
        Stubs   = Join-Path $root 'stubs'
        Work    = Join-Path $root 'work'
        Exe     = Join-Path $plugin 'tokopt\bin\tokopt.exe'
        Bash    = Join-Path $GitRoot 'bin\bash.exe'
        Git     = Join-Path $GitRoot 'cmd\git.exe'
        Env     = @{}
    }
    $temp = Join-Path $homeDir 'AppData\Local\Temp'
    foreach ($dir in $config, $sb.Snap, $sb.Project, $sb.Stubs, $sb.Work, $temp,
        (Join-Path $homeDir 'AppData\Roaming'), (Join-Path $root 'programdata'), $plugin) {
        [IO.Directory]::CreateDirectory($dir) | Out-Null
    }

    # The plugin: tracked files only, never a .py file.
    foreach ($relative in $Tracked) {
        if ($relative -like '*.py') { continue }
        $from = Join-Path $RepoRoot $relative
        if (-not (Test-Path -LiteralPath $from -PathType Leaf)) { continue }
        $to = Join-Path $plugin $relative
        [IO.Directory]::CreateDirectory([IO.Path]::GetDirectoryName($to)) | Out-Null
        [IO.File]::Copy($from, $to, $true)
    }
    [IO.Directory]::CreateDirectory((Split-Path -Parent $sb.Exe)) | Out-Null
    [IO.File]::Copy($Exe, $sb.Exe, $true)
    $left = @(Get-ChildItem -LiteralPath $plugin -Recurse -Force -File -Filter '*.py' | Where-Object Extension -EQ '.py')
    if ($left.Count) { throw "the plugin copy still holds $($left.Count) .py files" }

    $names = @('claude', 'schtasks')
    if ($Mode -eq 'canary') { $names += 'python', 'python3', 'pythonw', 'py', 'pyw' }
    foreach ($name in $names) { [IO.File]::Copy($Stub, (Join-Path $sb.Stubs "$name.exe"), $true) }

    $system32 = Join-Path $env:SystemRoot 'System32'
    $path = @($sb.Stubs, (Join-Path $GitRoot 'cmd'), (Join-Path $GitRoot 'mingw64\bin'), (Join-Path $GitRoot 'usr\bin'),
        $system32, (Join-Path $system32 'Wbem'), (Join-Path $system32 'WindowsPowerShell\v1.0'))
    foreach ($dir in $path | Select-Object -Skip 1) {
        foreach ($name in 'python.exe', 'python3.exe', 'pythonw.exe', 'py.exe', 'pyw.exe') {
            if (Test-Path -LiteralPath (Join-Path $dir $name)) { throw "a real $name is in $dir, which the rehearsal needs on PATH" }
        }
    }

    $env_ = @{}
    foreach ($name in 'SystemRoot', 'windir', 'SystemDrive', 'ComSpec', 'PATHEXT', 'OS', 'NUMBER_OF_PROCESSORS',
        'PROCESSOR_ARCHITECTURE', 'ProgramFiles', 'ProgramFiles(x86)', 'ProgramW6432', 'CommonProgramFiles',
        'USERNAME', 'COMPUTERNAME') {
        $value = [Environment]::GetEnvironmentVariable($name)
        if ($value) { $env_[$name] = $value }
    }
    $env_['PATH'] = $path -join ';'
    $env_['HOME'] = $homeDir
    $env_['USERPROFILE'] = $homeDir
    $env_['HOMEDRIVE'] = $homeDir.Substring(0, 2)
    $env_['HOMEPATH'] = $homeDir.Substring(2)
    $env_['CLAUDE_CONFIG_DIR'] = $config
    $env_['APPDATA'] = Join-Path $homeDir 'AppData\Roaming'
    $env_['LOCALAPPDATA'] = Join-Path $homeDir 'AppData\Local'
    $env_['TEMP'] = $temp
    $env_['TMP'] = $temp
    $env_['PROGRAMDATA'] = Join-Path $root 'programdata'
    $env_['ALLUSERSPROFILE'] = Join-Path $root 'programdata'
    # Also marks the run as sandboxed: tokopt then never touches the scheduled task or the daemon.
    $env_['TOKEN_OPTIMIZER_SNAPSHOT_DIR'] = $sb.Snap
    $env_['CLAUDE_PLUGIN_DATA'] = Join-Path $config 'plugins\data\token-optimizer-rehearsal'
    $env_['CLAUDE_PLUGIN_ROOT'] = $plugin.Replace('\', '/')
    $env_['CLAUDE_CODE_SESSION_ID'] = $ProjectSessions.one
    $env_['CLAUDE_SESSION_ID'] = $ProjectSessions.one
    $env_['TOKEN_OPTIMIZER_NATIVE_DOWNLOAD'] = '0'
    $env_['GIT_CONFIG_NOSYSTEM'] = '1'
    if ($Mode -eq 'canary') { $env_['TOKEN_OPTIMIZER_PYTHON'] = Join-Path $sb.Stubs 'python.exe' }
    $sb.Env = $env_
    $sb
}

function Assert-Sandbox($Sandbox, [hashtable]$Environment) {
    $inside = $Sandbox.Root.TrimEnd('\') + '\'
    foreach ($name in 'HOME', 'USERPROFILE', 'CLAUDE_CONFIG_DIR', 'APPDATA', 'LOCALAPPDATA', 'TEMP', 'TMP',
        'PROGRAMDATA', 'TOKEN_OPTIMIZER_SNAPSHOT_DIR', 'CLAUDE_PLUGIN_DATA') {
        $value = $Environment[$name]
        if (-not $value -or -not [IO.Path]::GetFullPath($value).StartsWith($inside, [StringComparison]::OrdinalIgnoreCase)) {
            throw "unsafe environment: $name = '$value' is outside $inside"
        }
    }
    if ($Environment.ContainsKey('TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER')) {
        throw 'unsafe environment: TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER is set'
    }
    if (($Environment['PATH'] -split ';')[0] -ne $Sandbox.Stubs) { throw 'unsafe environment: the stubs are not first on PATH' }
    foreach ($name in 'claude.exe', 'schtasks.exe') {
        if (-not (Test-Path -LiteralPath (Join-Path $Sandbox.Stubs $name))) { throw "unsafe environment: no $name stub" }
    }
}

# What a native program started from Git Bash really receives.
function Assert-BashEnvironment($Sandbox) {
    Assert-Sandbox $Sandbox $Sandbox.Env
    $script = Join-Path $Sandbox.Work 'env.sh'
    Write-Text $script "cmd.exe //d //c set`n"
    $run = Invoke-Proc $Sandbox.Bash @($script.Replace('\', '/')) '' $Sandbox.Env $Sandbox.Project 60
    if ($run.Code -ne 0) { throw "Git Bash preflight failed: $($run.Err)" }
    $seen = @{}
    foreach ($line in $run.Out -split "\r?\n") {
        $at = $line.IndexOf('=')
        if ($at -gt 0) { $seen[$line.Substring(0, $at)] = $line.Substring($at + 1) }
    }
    foreach ($name in 'HOME', 'USERPROFILE', 'CLAUDE_CONFIG_DIR', 'APPDATA', 'LOCALAPPDATA', 'TEMP',
        'PROGRAMDATA', 'TOKEN_OPTIMIZER_SNAPSHOT_DIR') {
        $got = "$($seen[$name])".Replace('/', '\').TrimEnd('\')
        if ($got -ne $Sandbox.Env[$name].TrimEnd('\')) { throw "Git Bash changes $name to '$got'" }
    }
}

# ---- seed data -----------------------------------------------------------------

function New-Transcript($Sandbox, [string]$Session, [DateTime]$Start, [int]$Turns, [string]$Model, [bool]$Sidechain) {
    $lines = [Collections.Generic.List[string]]::new()
    $tools = 'Read', 'Bash', 'Edit'
    for ($i = 0; $i -lt $Turns; $i++) {
        $at = $Start.AddSeconds($i * 120)
        $tool = "toolu_$($Session.Substring(0, 8))_$([int]$Sidechain)_$i"
        $common = @{ sessionId = $Session; version = '2.1.0'; cwd = $Sandbox.Project; isSidechain = $Sidechain }
        $user = $common + @{ type = 'user'; timestamp = $at.ToString('yyyy-MM-ddTHH:mm:ss.000Z')
            message = @{ role = 'user'; content = "Step ${i}: refactor the parser" } }
        $assistant = $common + @{ type = 'assistant'; timestamp = $at.AddSeconds(30).ToString('yyyy-MM-ddTHH:mm:ss.000Z')
            requestId = "req_$tool"
            message = @{ id = "msg_$tool"; role = 'assistant'; model = $Model
                usage = @{ input_tokens = 900 + 11 * $i; output_tokens = 120 + 7 * $i
                    cache_read_input_tokens = 4000 * $i; cache_creation_input_tokens = 500
                    cache_creation = @{ ephemeral_1h_input_tokens = 300; ephemeral_5m_input_tokens = 200 } }
                content = @(
                    @{ type = 'text'; text = 'Decided to keep the parser small. Done.' },
                    @{ type = 'tool_use'; id = $tool; name = $tools[$i % 3]
                        input = @{ file_path = (Join-Path $Sandbox.Project 'main.go'); command = 'go test ./...' } }) } }
        $result = $common + @{ type = 'user'; timestamp = $at.AddSeconds(60).ToString('yyyy-MM-ddTHH:mm:ss.000Z')
            message = @{ role = 'user'; content = @(
                    @{ type = 'tool_result'; tool_use_id = $tool; content = ("package main`n" * (1 + $i % 5)) }) } }
        foreach ($record in $user, $assistant, $result) { $lines.Add((ConvertTo-Line $record)) }
    }
    ($lines -join "`n") + "`n"
}

function Initialize-Home($Sandbox, [string]$Version) {
    $config = $Sandbox.Config
    $project = $Sandbox.Project
    $now = [DateTime]::UtcNow
    $old = $now.AddDays(-60)

    Write-Text (Join-Path $config 'CLAUDE.md') ("# Rules`n`nNEVER commit secrets.`nALWAYS run the tests.`n" + ("Keep answers short.`n" * 40))
    Write-Text (Join-Path $config 'settings.json') (@{
            env            = @{ MAX_THINKING_TOKENS = '10000' }
            permissions    = @{ deny = @('Read(./node_modules/**)') }
            mcpServers     = @{ alpha = @{ command = 'node'; args = @('alpha.js') } }
            enabledPlugins = @{ 'token-optimizer@rehearsal' = $true }
        } | ConvertTo-Json -Depth 10)
    Write-Text (Join-Path $config 'plugins\installed_plugins.json') (@{
            version = 2
            plugins = @{ 'token-optimizer@rehearsal' = @(@{ installPath = $Sandbox.Plugin; version = $Version }) }
        } | ConvertTo-Json -Depth 10)
    foreach ($skill in 'review', 'stale-skill') {
        $file = Join-Path $config "skills\$skill\SKILL.md"
        Write-Text $file "---`nname: $skill`ndescription: Review a diff for bugs.`n---`n`nRead the diff.`n"
        [IO.File]::SetLastWriteTimeUtc($file, $old)
        [IO.Directory]::SetLastWriteTimeUtc((Split-Path -Parent $file), $old)
    }
    Write-Text (Join-Path $config 'agents\explorer.md') "---`nname: explorer`ndescription: Search the code.`n---`nSearch.`n"
    Write-Text (Join-Path $config 'commands\ship.md') "Run the tests, then commit.`n"
    Write-Text (Join-Path $config 'rules\go.md') "Use the standard library first.`n"

    Write-Text (Join-Path $project 'main.go') ("package main`n`nfunc main() { compute() }`n" + ("// parser notes`n" * 60))
    Write-Text (Join-Path $project 'util.go') "package main`n`nfunc compute() int { return 1 }`n"
    Write-Text (Join-Path $project 'go.mod') "module rehearsal`n`ngo 1.22`n"
    Write-Text (Join-Path $project 'CLAUDE.md') "# Project`n`nSmall Go program.`n"
    foreach ($git in @(
            , @('init', '-q', '-b', 'main')
            , @('add', '-A')
            , @('-c', 'user.name=rehearsal', '-c', 'user.email=rehearsal@example.invalid', '-c', 'commit.gpgsign=false', 'commit', '-q', '-m', 'seed')
        )) {
        $run = Invoke-Proc $Sandbox.Git $git '' $Sandbox.Env $project 60
        if ($run.Code -ne 0) { throw "git $($git -join ' ') failed: $($run.Err)" }
    }

    $slug = $project -replace '[^A-Za-z0-9]', '-'
    $transcripts = Join-Path $config "projects\$slug"
    $Sandbox | Add-Member -NotePropertyName Transcripts -NotePropertyValue $transcripts -Force
    Write-Text (Join-Path $transcripts 'memory\MEMORY.md') "- [Style](style.md) - short answers`n"
    Write-Text (Join-Path $transcripts 'memory\style.md') "Set 2026-01-05. Answer briefly.`n"
    foreach ($spec in @(
            @{ id = $ProjectSessions.one; days = 0; turns = 40; model = 'claude-opus-4-5-20251101' },
            @{ id = $ProjectSessions.two; days = 3; turns = 8; model = 'claude-sonnet-4-5-20250929' },
            @{ id = $ProjectSessions.three; days = 9; turns = 14; model = 'claude-opus-4-5-20251101' })) {
        $start = $now.AddDays(-$spec.days).AddMinutes(-($spec.turns * 2 + 5))
        $file = Join-Path $transcripts "$($spec.id).jsonl"
        Write-Text $file (New-Transcript $Sandbox $spec.id $start $spec.turns $spec.model $false)
        [IO.File]::SetLastWriteTimeUtc($file, $start.AddMinutes($spec.turns * 2))
    }
    Write-Text (Join-Path $transcripts "$($ProjectSessions.one)\subagents\agent-a1.jsonl") `
    (New-Transcript $Sandbox $ProjectSessions.one $now.AddMinutes(-30) 3 'claude-haiku-4-5-20251001' $true)
}

# ---- observation ---------------------------------------------------------------

# Every file the run may write: the home (without the plugin copy) and the project.
function Get-State($Sandbox) {
    $options = [IO.EnumerationOptions]::new()
    $options.RecurseSubdirectories = $true
    $options.AttributesToSkip = [IO.FileAttributes]::ReparsePoint
    $state = @{}
    $pluginPrefix = $Sandbox.Plugin + '\'
    $gitDir = Join-Path $Sandbox.Project '.git'
    foreach ($top in $Sandbox.Home, $Sandbox.Project) {
        foreach ($file in [IO.DirectoryInfo]::new($top).EnumerateFiles('*', $options)) {
            if ($file.FullName.StartsWith($pluginPrefix) -or $file.FullName.StartsWith($gitDir)) { continue }
            try { $state[$file.FullName] = @($file.Length, $file.LastWriteTimeUtc.Ticks) } catch [IO.IOException] { }
        }
    }
    $state
}

function Get-Changed([hashtable]$Before, [hashtable]$After) {
    foreach ($file in $After.Keys) {
        if (-not $Before.ContainsKey($file) -or $Before[$file][0] -ne $After[$file][0] -or $Before[$file][1] -ne $After[$file][1]) { $file }
    }
}

function Get-Calls($Sandbox) {
    $log = Join-Path $Sandbox.Stubs 'calls.log'
    if (Test-Path -LiteralPath $log) { @((Read-Shared $log) -split "\r?\n" | Where-Object { $_ }) } else { @() }
}

# Processes whose program file is inside this sandbox: only the rehearsal started those.
function Get-SandboxProcess($Sandbox) {
    $inside = $Sandbox.Root + '\'
    Get-Process -Name tokopt, claude, schtasks, python, python3, pythonw, py, pyw -ErrorAction SilentlyContinue |
        Where-Object {
            $path = $null
            try { $path = $_.Path } catch { }
            $path -and $path.StartsWith($inside, [StringComparison]::OrdinalIgnoreCase)
        }
}

function Wait-Detached($Sandbox) {
    $deadline = [DateTime]::UtcNow.AddSeconds($DetachedWaitSec)
    do {
        $running = @(Get-SandboxProcess $Sandbox)
        if (-not $running.Count) { return $null }
        Start-Sleep -Milliseconds 250
    } while ([DateTime]::UtcNow -lt $deadline)
    $names = foreach ($process in $running) {
        $line = (Get-CimInstance Win32_Process -Filter "ProcessId = $($process.Id)" -ErrorAction SilentlyContinue)
        if ($line) { $line.CommandLine } else { $process.ProcessName }
        try { $process.Kill($true) } catch { }
    }
    "detached process still running after ${DetachedWaitSec}s: $($names -join ' | ')"
}

# ---- cases ---------------------------------------------------------------------

function New-Case([hashtable]$Set) {
    $case = @{
        Name = ''; Kind = 'cmd'; Args = @(); Stdin = ''; Exit = @(0); Writes = @(); Says = ''
        Env = @{}; Script = ''; Timeout = 180; Budget = 0; Setup = $null; Teardown = $null; Fixed = ''
        Trace = ''  # for a hook: the front door's expected answer, when not the normal one
        Program = ''; ArgList = @()  # for an exec-form hook: run directly, no shell
    }
    foreach ($key in $Set.Keys) { $case[$key] = $Set[$key] }
    $case
}

function New-Cmd([string]$Line, [hashtable]$Set = @{}) {
    $words = @($Line -split ' ')
    New-Case (@{ Name = "cmd: $Line"; Args = $words } + $Set)
}

function Get-HookLines([string]$Plugin) {
    $json = Get-Content -LiteralPath (Join-Path $Plugin 'hooks\hooks.json') -Raw | ConvertFrom-Json
    foreach ($property in $json.hooks.PSObject.Properties) {
        foreach ($group in $property.Value) {
            foreach ($hook in $group.hooks) {
                # Exec form ("args" present): Claude Code starts "command" directly,
                # each element one argument; `hook --root <root>` precedes the target.
                $argList = if ($hook.PSObject.Properties['args']) { @($hook.args) } else { $null }
                $target = if ($null -ne $argList) { @($argList | Select-Object -Skip 3) -join ' ' } elseif ($hook.command -match 'hook --root "\$D" (?<t>[^;]+);') { $Matches.t.Trim() } else { $hook.command }
                [pscustomobject]@{ Event = $property.Name; Target = $target; Command = $hook.command; ArgList = $argList
                    Timeout = [int]$hook.timeout; Used = $false }
            }
        }
    }
}

#   How a case runs a hooks.json line: an exec-form line starts its program with
#   its arguments (placeholders filled in at run time); a shell-form line runs as
#   a bash script, as Claude Code runs it through Git Bash.
function Get-HookRun($Sandbox, $Line, [string]$Name) {
    if ($null -ne $Line.ArgList) { return @{ Program = $Line.Command; ArgList = @($Line.ArgList) } }
    $script = Join-Path $Sandbox.Work $Name
    Write-Text $script ($Line.Command + "`n")
    @{ Script = $script }
}

function Get-HookCases($Sandbox, [object[]]$Lines) {
    $sid = $ProjectSessions.one
    $project = $Sandbox.Project
    $transcript = Join-Path $Sandbox.Transcripts "$sid.jsonl"
    $mainGo = Join-Path $project 'main.go'
    $bigOutput = (1..900 | ForEach-Object { "src/main.go:${_}: result := compute(${_}) // parser" }) -join "`n"
    $bigMcp = 'rehearsal-marker ' + ((1..1500 | ForEach-Object { "row $_ of the tool answer" }) -join "`n")

    function Payload([string]$Name, [hashtable]$More = @{}) {
        ConvertTo-Line (@{ session_id = $sid; transcript_path = $transcript; cwd = $project; hook_event_name = $Name } + $More)
    }
    function Tool([string]$Name, [string]$Id, [hashtable]$In, $Out) {
        Payload 'PostToolUse' @{ tool_name = $Name; tool_use_id = $Id; tool_input = $In; tool_response = $Out }
    }

    # event, target pattern, label, payload, extra case settings
    $scenarios = @(
        @('SessionStart', 'session-start', 'startup', (Payload 'SessionStart' @{ source = 'startup' }), @{ Writes = @('quality-cache-.*\.json$') }),
        @('SessionStart', 'session-start', 'compact', (Payload 'SessionStart' @{ source = 'compact' }), @{}),
        @('UserPromptSubmit', 'user-prompt-submit', 'prompt', (Payload 'UserPromptSubmit' @{ prompt = 'Refactor the parser in main.go and run the tests' }), @{}),
        @('PreToolUse', 'read-cache', 'first read', (Payload 'PreToolUse' @{ tool_name = 'Read'; tool_use_id = 'toolu_rh_r1'; tool_input = @{ file_path = $mainGo } }),
            @{ Writes = @('\\(session-store|read-cache)\\') }),
        @('PreToolUse', 'read-cache', 'same file again', (Payload 'PreToolUse' @{ tool_name = 'Read'; tool_use_id = 'toolu_rh_r2'; tool_input = @{ file_path = $mainGo } }), @{}),
        @('PreToolUse', 'refetch', 'mcp call', (Payload 'PreToolUse' @{ tool_name = 'mcp__srv__list'; tool_use_id = 'toolu_rh_m0'; tool_input = @{ q = 'parser' } }), @{}),
        @('PreToolUse', 'checkpoint-trigger', 'agent fan-out', (Payload 'PreToolUse' @{ tool_name = 'Agent'; tool_use_id = 'toolu_rh_a0'; tool_input = @{ description = 'search'; prompt = 'find compute' } }),
            @{ Writes = @('\\checkpoints\\.+\.md$'); Setup = { param($sandbox)
                    # The prompt case above took a checkpoint, which starts a 90 s cooldown.
                    $cache = Join-Path $sandbox.Config "token-optimizer\quality-cache-$($ProjectSessions.one).json"
                    Remove-Item -LiteralPath $cache -Force -ErrorAction SilentlyContinue
                } }),
        @('SubagentStart', 'codemap', 'explore agent',(Payload 'SubagentStart' @{ agent_type = 'Explore'; agent_id = 'agent-rh1' }),
            @{ Env = @{ TOKEN_OPTIMIZER_CODEMAP_HINT = '1' } }),
        @('PostToolUse', 'post-tool-use', 'large mcp result', (Tool 'mcp__srv__list' 'toolu_rh_mcp' @{ q = 'parser' } @(@{ type = 'text'; text = $bigMcp })),
            @{ Writes = @('\\tool-archive\\') }),
        @('PostToolUse', 'post-tool-use', 'large bash output', (Tool 'Bash' 'toolu_rh_bash' @{ command = 'grep -rn compute src' } @{ stdout = $bigOutput; stderr = ''; interrupted = $false; isImage = $false }), @{}),
        @('PostToolUse', 'post-tool-use', 'powershell', (Tool 'PowerShell' 'toolu_rh_ps' @{ command = 'Get-ChildItem' } @{ stdout = 'main.go'; stderr = ''; interrupted = $false }), @{}),
        @('PostToolUse', 'post-tool-use', 'read', (Tool 'Read' 'toolu_rh_r1' @{ file_path = $mainGo } @{ type = 'text'; file = @{ filePath = $mainGo; content = "package main`n"; numLines = 1; startLine = 1; totalLines = 1 } }), @{}),
        @('PostToolUse', 'post-tool-use', 'edit', (Tool 'Edit' 'toolu_rh_e' @{ file_path = $mainGo; old_string = 'a'; new_string = 'b' } @{ filePath = $mainGo; structuredPatch = @() }), @{}),
        @('PostToolUse', 'post-tool-use', 'grep', (Tool 'Grep' 'toolu_rh_g' @{ pattern = 'compute' } @{ mode = 'content'; content = $bigOutput; numLines = 900 }), @{}),
        @('PostToolUse', 'post-tool-use', 'agent', (Tool 'Agent' 'toolu_rh_a0' @{ description = 'search' } @{ content = @(@{ type = 'text'; text = 'compute is in util.go' }) }), @{}),
        @('PostToolUseFailure', 'post-tool-use', 'failed bash', (Payload 'PostToolUseFailure' @{ tool_name = 'Bash'; tool_use_id = 'toolu_rh_f'; tool_input = @{ command = 'make test' }; error = "Exit code 2`nerror: case failed" }), @{}),
        @('PreCompact', 'dynamic-compact-instructions', 'auto', (Payload 'PreCompact' @{ trigger = 'auto' }), @{}),
        @('PreCompact', 'trigger auto', 'auto', (Payload 'PreCompact' @{ trigger = 'auto' }), @{ Writes = @('\\checkpoints\\.+\.md$') }),
        @('PreCompact', 'read-cache.*--clear', 'auto', (Payload 'PreCompact' @{ trigger = 'auto' }), @{}),
        @('PostCompact', 'quality-cache', 'after compaction', (Payload 'PostCompact' @{ trigger = 'auto' }), @{ Writes = @("quality-cache-$sid\.json$") }),
        @('CwdChanged', 'read-cache.*--clear', 'new directory', (Payload 'CwdChanged' @{ old_cwd = $project; new_cwd = $project }), @{}),
        @('Stop', 'stop', 'turn end', (Payload 'Stop' @{ stop_hook_active = $false; last_assistant_message = 'Done.' }), @{ Writes = @('hook-status\.json$') }),
        @('StopFailure', 'stop-failure', 'api error', (Payload 'StopFailure' @{ error = 'server_error' }), @{ Writes = @('\\checkpoints\\.+\.md$') }),
        @('SessionEnd', 'stop', 'session end', (Payload 'SessionEnd' @{ reason = 'prompt_input_exit' }),
            @{ Writes = @('trends\.db$', 'dashboard\.html$'); Setup = { param($sandbox)
                    $file = Join-Path $sandbox.Transcripts "$($ProjectSessions.one).jsonl"
                    [IO.File]::AppendAllText($file, (New-Transcript $sandbox $ProjectSessions.one ([DateTime]::UtcNow.AddMinutes(-2)) 1 'claude-opus-4-5-20251101' $false), $Utf8)
                    # The Stop case above started the flush's 2-minute throttle and a detached
                    # rebuild: the flush starts the next one only 10 minutes after the last page
                    # and the last start (the stamp), and the rebuild's launch claim holds 60 s.
                    foreach ($name in '.last-session-end-refresh', 'dashboard.html', 'dashboard.flush-rebuild.stamp', 'dashboard.heal.lock') {
                        $file = Join-Path $sandbox.Snap $name
                        if (Test-Path -LiteralPath $file) { [IO.File]::SetLastWriteTimeUtc($file, [DateTime]::UtcNow.AddMinutes(-15)) }
                    }
                } })
    )

    $counter = 0
    foreach ($scenario in $scenarios) {
        $event_, $pattern, $label, $payload, $extra = $scenario
        $found = @($Lines | Where-Object { $_.Event -eq $event_ -and $_.Target -match $pattern })
        # "stop" also matches the StopFailure arguments; the event keeps them apart.
        if ($found.Count -ne 1) {
            New-Case @{ Name = "hook: $event_ [$pattern] $label"; Kind = 'static'; Fixed = "hooks.json has $($found.Count) lines for this scenario (expected 1)" }
            continue
        }
        $line = $found[0]
        $line.Used = $true
        $counter++
        New-Case (@{ Name = "hook: $event_ [$($line.Target -replace '^.*/', '')] $label"; Kind = 'hook'
                Stdin = $payload; Budget = $line.Timeout; Timeout = $line.Timeout + 30 } + (Get-HookRun $Sandbox $line "hook$counter.sh") + $extra)
    }
    foreach ($line in $Lines | Where-Object { -not $_.Used }) {
        New-Case @{ Name = "hook: $($line.Event) [$($line.Target)]"; Kind = 'static'; Fixed = 'no rehearsal payload for this hooks.json line' }
    }
}

# A release copy: the bootstrap installs the binary with a tokopt.exe.digest
# marker, and the front door (binaryMatchesSources) runs it only while the
# marker equals the digest of the shipped sources, <plugin>\tokopt. The other
# cases run a local build (no marker), so they never reach that check.
function Set-ReleaseMarker($Sandbox) {
    $sources = Join-Path $Sandbox.Plugin 'tokopt'
    $run = Invoke-Proc $Sandbox.Exe @('source-digest', $sources) '' $Sandbox.Env $Sandbox.Project 60
    $digest = $run.Out.Trim()
    if ($run.Code -ne 0 -or $digest -notmatch '^[0-9a-f]{64}$') { throw "source-digest $sources failed (exit $($run.Code))" }
    Write-Text "$($Sandbox.Exe).digest" "$digest`n"
}

# The shipped file a case changes: 'go' is tokopt\main.go, 'asset' a file of
# the first dbassets folder below tokopt\.
function Get-ReleaseFile($Sandbox, [string]$Kind) {
    $sources = Join-Path $Sandbox.Plugin 'tokopt'
    if ($Kind -eq 'go') { return Join-Path $sources 'main.go' }
    $assets = Get-ChildItem -LiteralPath $sources -Recurse -Directory -Filter 'dbassets' | Select-Object -First 1
    if (-not $assets) { throw "no dbassets folder below $sources" }
    (Get-ChildItem -LiteralPath $assets.FullName -File -Filter '*.js' | Select-Object -First 1).FullName
}

function Edit-ReleaseFile($Sandbox, [string]$Kind) {
    $file = Get-ReleaseFile $Sandbox $Kind
    [IO.File]::Copy($file, (Join-Path $Sandbox.Work "release-$Kind.orig"), $true)
    [IO.File]::AppendAllText($file, "`n// rehearsal: a changed source`n", $Utf8)
}

function Reset-ReleaseCopy($Sandbox, [string]$Kind) {
    if ($Kind) {
        $saved = Join-Path $Sandbox.Work "release-$Kind.orig"
        if (Test-Path -LiteralPath $saved) {
            [IO.File]::Copy($saved, (Get-ReleaseFile $Sandbox $Kind), $true)
            Remove-Item -LiteralPath $saved -Force
        }
    }
    Remove-Item -LiteralPath "$($Sandbox.Exe).digest" -Force -ErrorAction SilentlyContinue
}

function Get-ReleaseCopyCases($Sandbox, [object[]]$Lines) {
    $found = @($Lines | Where-Object { $_.Event -eq 'CwdChanged' -and $_.Target -match 'read-cache.*--clear' })
    if ($found.Count -ne 1) {
        New-Case @{ Name = 'release copy'; Kind = 'static'; Fixed = "hooks.json has $($found.Count) CwdChanged read-cache lines (expected 1)" }
        return
    }
    $line = $found[0]
    $run = Get-HookRun $Sandbox $line 'release-copy.sh'
    $sid = $ProjectSessions.one
    $payload = ConvertTo-Line @{ session_id = $sid; transcript_path = (Join-Path $Sandbox.Transcripts "$sid.jsonl"); cwd = $Sandbox.Project
        hook_event_name = 'CwdChanged'; old_cwd = $Sandbox.Project; new_cwd = $Sandbox.Project }
    $common = @{ Kind = 'hook'; Stdin = $payload; Budget = $line.Timeout; Timeout = $line.Timeout + 30 } + $run
    # Matching: the usual hook checks (never 'stale', no bootstrap started).
    New-Case (@{ Name = 'release copy: marker matches the sources'
            Setup = { param($sandbox) Set-ReleaseMarker $sandbox }
            Teardown = { param($sandbox) Reset-ReleaseCopy $sandbox '' } } + $common)
    New-Case (@{ Name = 'release copy: a changed .go file makes it stale'; Trace = 'stale'
            Setup = { param($sandbox) Set-ReleaseMarker $sandbox; Edit-ReleaseFile $sandbox 'go' }
            Teardown = { param($sandbox) Reset-ReleaseCopy $sandbox 'go' } } + $common)
    New-Case (@{ Name = 'release copy: a changed dbassets file makes it stale'; Trace = 'stale'
            Setup = { param($sandbox) Set-ReleaseMarker $sandbox; Edit-ReleaseFile $sandbox 'asset' }
            Teardown = { param($sandbox) Reset-ReleaseCopy $sandbox 'asset' } } + $common)
}

# The first bash block of each slash command, exactly as the model runs it.
function Get-MarkdownCases($Sandbox) {
    foreach ($file in Get-ChildItem -LiteralPath (Join-Path $Sandbox.Plugin 'commands') -Filter '*.md') {
        $block = [regex]::Match((Get-Content -LiteralPath $file.FullName -Raw), '(?ms)^```bash\r?\n(.*?)^```')
        if (-not $block.Success) { continue }
        $script = Join-Path $Sandbox.Work "command-$($file.BaseName).sh"
        Write-Text $script ($block.Groups[1].Value -replace "`r`n", "`n")
        New-Case @{ Name = "slash: /$($file.BaseName)"; Kind = 'bash'; Script = $script }
    }
}

function Get-CommandCases($Sandbox) {
    $sid = $ProjectSessions.one
    $project = $Sandbox.Project
    $transcript = Join-Path $Sandbox.Transcripts "$sid.jsonl"
    $capture = ConvertTo-Line @{ session_id = $sid; transcript_path = $transcript; cwd = $project; hook_event_name = 'PreCompact' }
    $restore = ConvertTo-Line @{ session_id = $ProjectSessions.new; cwd = $project; hook_event_name = 'SessionStart'; source = 'compact' }
    $either = @{ Exit = @(0, 1) }

    # Data first: the reports read what collect writes.
    New-Cmd 'collect' @{ Timeout = 600 }
    New-Cmd 'quick --json'
    New-Cmd 'quick'
    New-Cmd 'report'
    New-Cmd 'health'
    New-Cmd 'kill-stale --dry-run'
    New-Cmd 'doctor' $either
    New-Cmd 'drift'
    New-Cmd 'cohorts'
    New-Cmd 'trends'
    New-Cmd 'trends --json'
    New-Cmd 'savings'
    New-Cmd 'session-cost'
    New-Cmd 'cache-report'
    New-Cmd 'compression-stats'
    New-Cmd 'coach'
    New-Cmd 'coach --json'
    New-Cmd 'quality'
    New-Cmd 'recommendations'
    New-Cmd 'subagent-cache status'
    New-Cmd 'subagent-cache enable'
    New-Cmd 'subagent-cache disable'
    New-Cmd 'compact-advice'
    New-Cmd 'next'
    New-Cmd 'pilot-report'
    New-Cmd 'counted-total'
    New-Cmd 'counted-total --json'
    New-Cmd 'cold-guard status'
    New-Cmd 'cold-guard pool --json'
    New-Cmd 'cold-guard set ask'
    New-Cmd 'cold-guard set warn'
    New-Cmd 'autocompact-advice'
    New-Cmd 'apply-safe --json'
    New-Cmd 'apply-safe --list'
    New-Cmd 'deterministic-candidates'
    New-Cmd 'snapshot before' @{ Writes = @('snapshot_before\.json$') }
    New-Cmd 'snapshot after' @{ Writes = @('snapshot_after\.json$') }
    New-Cmd 'compare'

    # --quiet and --serve: a plain dashboard run would open a browser on this machine.
    New-Cmd 'dashboard --user --quiet --force' @{ Writes = @('dashboard\.html$'); Timeout = 600 }
    $port = Get-FreePort
    New-Case @{ Name = 'cmd: dashboard --serve'; Kind = 'serve'; Args = @('dashboard', '--serve', '--port', "$port", '--force'); Env = @{ REHEARSAL_PORT = "$port" } }

    New-Cmd 'daemon-status' $either
    New-Cmd 'daemon-consent --get'
    New-Cmd 'setup-daemon --dry-run' $either
    New-Cmd 'setup-daemon --uninstall --dry-run' $either

    New-Cmd 'setup-smart-compact --status'
    # The plugin's hooks.json already provides it, so nothing is written.
    New-Cmd 'setup-smart-compact' @{ Says = 'Smart Compaction (active via|managed by) plugin hooks\.json' }
    New-Cmd 'setup-smart-compact --uninstall'
    New-Cmd 'check-hook' $either
    New-Cmd 'setup-hook'
    New-Cmd 'setup-hook --uninstall'
    New-Cmd 'setup-quality-bar --status'
    New-Cmd 'setup-quality-bar'
    New-Cmd 'setup-quality-bar --uninstall'
    New-Cmd 'compact-instructions'
    New-Cmd 'compact-instructions --install'

    New-Cmd 'compact-capture --trigger start-fresh' @{ Stdin = $capture; Writes = @('\\checkpoints\\.+\.md$') }
    New-Cmd 'list-checkpoints'
    New-Cmd 'checkpoint-stats'
    New-Cmd 'compact-restore --compact' @{ Stdin = $restore }
    New-Cmd 'resume-lean'
    New-Cmd "resume-lean $sid --print"
    New-Cmd 'continue-last'
    New-Case @{ Name = 'cmd: pull-checkpoint'; Args = @('pull-checkpoint', '--prompt', 'refactor the parser', '--cwd', $project) }
    New-Cmd 'expand toolu_rh_mcp' @{ Says = 'rehearsal-marker' }

    New-Cmd 'v5 status'
    New-Cmd 'v5 status --json'
    New-Cmd 'v5 welcome'
    New-Cmd 'git-context'
    New-Cmd 'read-cache-stats'
    New-Cmd 'read-cache-clear'
    New-Cmd 'attention-score'
    New-Cmd 'attention-optimize'
    New-Cmd 'memory-review'
    New-Cmd 'jsonl-inspect'
    New-Cmd 'jsonl-trim'
    New-Cmd 'jsonl-dedup'
    New-Cmd 'codemap refresh --budget 60'
    New-Cmd 'codemap find compute'
    New-Cmd 'codemap stats'
    New-Cmd 'inject-routing --dry-run'
    New-Cmd 'inject-coach --dry-run'
    New-Cmd 'setup-coach-injection'
    New-Cmd 'setup-coach-injection --uninstall'
    New-Case @{ Name = 'cmd: route --task'; Args = @('route', '--task', 'fix a typo in the readme') }
    New-Cmd 'mcp disable alpha'
    New-Cmd 'mcp enable alpha'
    New-Cmd 'skill archive stale-skill'
    New-Cmd 'skill restore stale-skill'
    New-Cmd 'plugin-cleanup --dry-run'
    New-Cmd 'archive-cleanup'
    New-Cmd 'consent --show'
    New-Cmd 'pricing-tier'
    New-Cmd 'set-baseline --opus 0.5'
    New-Cmd 'security-report'
    New-Cmd 'purge'
    New-Cmd 'cleanup --dry-run'

    New-Cmd 'keepwarm-consent-status'
    New-Cmd 'keepwarm-consent-asked'
    New-Cmd 'keepwarm-enable' @{ Exit = @(1); Says = 'paused while we prove it is safe' }
    New-Cmd 'keepwarm-disable'
    New-Cmd 'keepwarm-backfill'
    New-Cmd 'keepwarm-forecast'
    New-Cmd 'keepwarm-report'
    New-Cmd 'keepwarm-quota-value'
    New-Cmd 'keepwarm-scheduler status'
    New-Cmd 'keepwarm-tick'

    # The desktop mod's calls.
    New-Cmd "status-bar --session $sid --json"
    New-Case @{ Name = 'cmd: mod-action (diagnostic)'; Args = @('mod-action'); Stdin = '{"action":"diagnostic","reason":"rehearsal"}' }
    New-Cmd 'mod-action --selftest'
    New-Cmd 'keepwarm-decide status --json'

    New-Cmd 'fleet detect'
    New-Cmd 'fleet scan'
    New-Cmd 'fleet audit'
    New-Cmd 'fleet report'
    $fleetPort = Get-FreePort
    New-Case @{ Name = 'cmd: fleet dashboard --serve'; Kind = 'serve'; Args = @('fleet', 'dashboard', '--serve', '--port', "$fleetPort"); Env = @{ REHEARSAL_PORT = "$fleetPort" } }
}

# Callers that still name a Python script: they cannot work once the files are gone.
function Get-CallerCases($Sandbox) {
    $files = @()
    $files += Get-ChildItem -LiteralPath (Join-Path $Sandbox.Plugin 'commands') -Filter '*.md'
    $files += Get-ChildItem -LiteralPath (Join-Path $Sandbox.Plugin 'skills') -Recurse -Filter '*.md'
    foreach ($part in 'desktop\token-optimizer-desktop\hooks', 'desktop\token-optimizer-desktop\src') {
        $dir = Join-Path $Sandbox.Plugin $part
        if (Test-Path -LiteralPath $dir) {
            $files += Get-ChildItem -LiteralPath $dir -Recurse -File | Where-Object Extension -In '.ts', '.tsx', '.js', '.json'
        }
    }
    $bad = 0
    foreach ($file in $files) {
        $hits = @(Select-String -LiteralPath $file.FullName -Pattern $CallerPattern)
        if (-not $hits.Count) { continue }
        $bad++
        $relative = $file.FullName.Substring($Sandbox.Plugin.Length + 1)
        New-Case @{ Name = "caller: $relative"; Kind = 'static'
            Fixed = "$($hits.Count) line(s) name a Python script, first at line $($hits[0].LineNumber)" }
    }
    if (-not $bad) { New-Case @{ Name = 'caller: no file names a Python script'; Kind = 'static' } }
}

# ---- running a case ------------------------------------------------------------

function Invoke-Serve($Sandbox, $Case, [hashtable]$Environment) {
    $port = [int]$Environment['REHEARSAL_PORT']
    $process = [Diagnostics.Process]::Start((New-StartInfo $Sandbox.Exe $Case.Args $Environment $Sandbox.Project))
    $out = $process.StandardOutput.ReadToEndAsync()
    $err = $process.StandardError.ReadToEndAsync()
    $process.StandardInput.Close()
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $listening = $false
    while (-not $listening -and -not $process.HasExited -and $watch.Elapsed.TotalSeconds -lt $Case.Timeout) {
        $client = [Net.Sockets.TcpClient]::new()
        try { $client.Connect([Net.IPAddress]::Loopback, $port); $listening = $true }
        catch [Net.Sockets.SocketException] { Start-Sleep -Milliseconds 250 }
        finally { $client.Dispose() }
    }
    $code = 0
    if (-not $listening) { $code = if ($process.HasExited) { $process.ExitCode } else { -1 } }
    if (-not $process.HasExited) {
        $process.Kill($true) # the server this case started
        $null = $process.WaitForExit(5000)
    }
    $drained = [Threading.Tasks.Task]::WaitAll([Threading.Tasks.Task[]]@($out, $err), 30000)
    [pscustomobject]@{
        Code = $code; TimedOut = (-not $listening -and $code -eq -1); Drained = $drained; Seconds = $watch.Elapsed.TotalSeconds
        Out = if ($out.IsCompletedSuccessfully) { $out.Result } else { '' }
        Err = if ($err.IsCompletedSuccessfully) { $err.Result } else { '' }
        Listening = $listening
    }
}

function Invoke-Case($Sandbox, $Case) {
    $why = [Collections.Generic.List[string]]::new()
    if ($Case.Kind -eq 'static') {
        if ($Case.Fixed) { $why.Add($Case.Fixed) }
        return [pscustomobject]@{ Why = $why; Out = ''; Err = '' }
    }
    $environment = $Sandbox.Env.Clone()
    foreach ($key in $Case.Env.Keys) { $environment[$key] = $Case.Env[$key] }
    $trace = Join-Path $Sandbox.Work 'trace.txt'
    if ($Case.Kind -eq 'hook') {
        Remove-Item -LiteralPath $trace -Force -ErrorAction SilentlyContinue
        $environment['TOKOPT_HOOK_TRACE'] = $trace
    }
    Assert-Sandbox $Sandbox $environment
    if ($Case.Setup) { & $Case.Setup $Sandbox }

    $marker = Join-Path $Sandbox.Plugin 'tokopt\bin\.bootstrap-attempt'
    Remove-Item -LiteralPath $marker -Force -ErrorAction SilentlyContinue
    $before = Get-State $Sandbox
    $callsBefore = @(Get-Calls $Sandbox).Count

    $run = switch ($Case.Kind) {
        'serve' { Invoke-Serve $Sandbox $Case $environment }
        'cmd' { Invoke-Proc $Sandbox.Exe $Case.Args $Case.Stdin $environment $Sandbox.Project $Case.Timeout }
        default {
            if ($Case.Program) {
                # Claude Code fills the placeholders in as plain strings, no shell.
                $root = $environment['CLAUDE_PLUGIN_ROOT']
                $argList = @($Case.ArgList | ForEach-Object { ([string]$_).Replace('${CLAUDE_PLUGIN_ROOT}', $root) })
                Invoke-Proc $Case.Program.Replace('${CLAUDE_PLUGIN_ROOT}', $root) $argList $Case.Stdin $environment $Sandbox.Project $Case.Timeout
            } else {
                Invoke-Proc $Sandbox.Bash @($Case.Script.Replace('\', '/')) $Case.Stdin $environment $Sandbox.Project $Case.Timeout
            }
        }
    }
    $leftover = Wait-Detached $Sandbox
    $after = Get-State $Sandbox
    $changed = @(Get-Changed $before $after)
    $bootstrapped = Test-Path -LiteralPath $marker
    if ($Case.Teardown) { & $Case.Teardown $Sandbox }

    if ($Case.Kind -eq 'serve') {
        if (-not $run.Listening) { $why.Add("server never listened (exit $($run.Code))") }
    } elseif ($run.TimedOut) {
        $why.Add("timed out after $($Case.Timeout)s")
    } elseif ($run.Code -eq $HandoffExit) {
        $why.Add('exit 75 (hand-off to Python)')
    } elseif ($run.Code -notin $Case.Exit) {
        $why.Add("exit $($run.Code), expected $($Case.Exit -join ' or ')")
    }
    if ($run.Code -eq $HandoffExit -and $Case.Kind -eq 'serve') { $why.Add('exit 75 (hand-off to Python)') }
    if ($Case.Budget -and -not $run.TimedOut -and $run.Seconds -gt $Case.Budget) {
        $why.Add(('took {0:N1}s, over the hook timeout of {1}s' -f $run.Seconds, $Case.Budget))
    }
    if (-not $run.Drained) { $why.Add('output pipes stayed open for 120s') }
    if ($leftover) { $why.Add($leftover) }

    foreach ($call in @(Get-Calls $Sandbox) | Select-Object -Skip $callsBefore) {
        $name, $arguments = $call -split "`t", 2
        if ($name -match '^(python|py)') { $why.Add("started Python: $name $arguments") }
        elseif ($name -eq 'schtasks' -and $arguments -match '(?i)/(create|delete|change|run|end)\b') { $why.Add("changed a scheduled task: $arguments") }
    }

    foreach ($file in $changed) {
        $leaf = [IO.Path]::GetFileName($file)
        if ($leaf -like '*-handoffs-*.log' -or $leaf -eq 'front-door-errors.log') {
            $text = Read-Shared $file
            $old = if ($before.ContainsKey($file)) { [int]$before[$file][0] } else { 0 }
            $added = if ($text.Length -gt $old) { $text.Substring($old) } else { $text }
            foreach ($line in $added -split "\r?\n" | Where-Object { $_ }) {
                $why.Add("hand-off [$($leaf -replace '-handoffs-.*|-errors\.log', '')]: $($line -replace '^\S+ ', '')")
            }
        } elseif ($leaf -match '\.(json|jsonl|md|log|html|txt|cmd|xml|sh)$' -and $after[$file][0] -lt 20MB) {
            $snippet = Get-Snippet (Read-Shared $file) $FilePattern
            if ($snippet) { $why.Add("wrote Python into $($file.Substring($Sandbox.Root.Length + 1)): $snippet") }
        }
    }

    foreach ($stream in @(@('stdout', $run.Out), @('stderr', $run.Err))) {
        $snippet = Get-Snippet $stream[1] $TextPattern
        if ($snippet) { $why.Add("$($stream[0]) names Python: $snippet") }
    }
    foreach ($pattern in $Case.Writes) {
        if (-not ($changed | Where-Object { $_ -match $pattern })) { $why.Add("did not write a file matching $pattern") }
    }
    if ($Case.Says -and $run.Out -notmatch $Case.Says) { $why.Add("stdout lacks '$($Case.Says)'") }
    if ($Case.Kind -eq 'hook') {
        $path = if (Test-Path -LiteralPath $trace) { (Read-Shared $trace).Trim() } else { '' }
        if (-not $path) { $why.Add('tokopt did not dispatch the hook') }
        elseif ($Case.Trace) { if ($path -ne $Case.Trace) { $why.Add("hook front door answered '$path', expected '$($Case.Trace)'") } }
        elseif ($path -in 'stale', 'exit', 'python') { $why.Add("hook front door answered '$path' and did nothing natively") }
        if ($run.Out.TrimStart().StartsWith('{')) {
            try { $null = $run.Out | ConvertFrom-Json -ErrorAction Stop } catch { $why.Add('stdout starts like JSON but does not parse') }
        }
    }
    if ($Case.Trace -eq 'stale') {
        if (-not $bootstrapped) { $why.Add('a stale release copy did not start the bootstrap') }
    } elseif ($bootstrapped) { $why.Add('the binary was treated as missing or stale (bootstrap started)') }
    [pscustomobject]@{ Why = $why; Out = $run.Out; Err = $run.Err }
}

# ---- main ----------------------------------------------------------------------

$results = [ordered]@{}
$base = $null
$sandboxes = @()
$exitCode = 2
try {
    $Exe = (Resolve-Path -LiteralPath $Exe).Path
    $RepoRoot = (Resolve-Path -LiteralPath $RepoRoot).Path
    if (-not $WorkDir) { $WorkDir = if ($env:RUNNER_TEMP) { $env:RUNNER_TEMP } else { [IO.Path]::GetTempPath() } }
    $WorkDir = Get-LongPath $WorkDir
    $base = Join-Path $WorkDir ('tokopt-rh-' + [guid]::NewGuid().ToString('N').Substring(0, 8))
    [IO.Directory]::CreateDirectory($base) | Out-Null

    $gitRoot = Find-GitRoot
    $tracked = @((& (Join-Path $gitRoot 'cmd\git.exe') -C $RepoRoot -c core.quotepath=off ls-files) | Where-Object { $_ })
    if ($LASTEXITCODE -ne 0 -or -not $tracked.Count) { throw "git ls-files failed in $RepoRoot" }
    $version = (Get-Content -LiteralPath (Join-Path $RepoRoot '.claude-plugin\plugin.json') -Raw | ConvertFrom-Json).version
    $stub = Build-Stub $base

    foreach ($mode in $Pass) {
        Write-Host "== pass: $mode"
        $sandbox = New-Sandbox $mode $base $stub $gitRoot $tracked $version
        $sandboxes += $sandbox
        Assert-BashEnvironment $sandbox
        Initialize-Home $sandbox $version

        $lines = @(Get-HookLines $sandbox.Plugin)
        # Commands before slash commands: /apply-safe reads what `collect` writes.
        # The release-copy cases last: they change shipped files (and undo it).
        $cases = @(Get-HookCases $sandbox $lines) + @(Get-CommandCases $sandbox) +
        @(Get-MarkdownCases $sandbox) + @(Get-CallerCases $sandbox) + @(Get-ReleaseCopyCases $sandbox $lines)
        foreach ($case in $cases | Where-Object { $_.Name -like $Only }) {
            try { $result = Invoke-Case $sandbox $case }
            catch {
                if ("$_" -like 'unsafe environment*') { throw }
                $result = [pscustomobject]@{ Why = [Collections.Generic.List[string]]@("harness error: $_"); Out = ''; Err = '' }
            }
            if (-not $results.Contains($case.Name)) { $results[$case.Name] = @{} }
            $results[$case.Name][$mode] = $result
            $verdict = if ($result.Why.Count) { 'FAIL' } else { 'ok' }
            Write-Host ('  {0,-4} {1}' -f $verdict, $case.Name)
        }
    }

    # ---- report ----------------------------------------------------------------
    if (-not $results.Count) { throw "no case matches -Only '$Only'" }
    $table = foreach ($name in $results.Keys) {
        $row = [ordered]@{ Case = $name }
        $reasons = [Collections.Generic.List[string]]::new()
        foreach ($mode in $Pass) {
            $result = $results[$name][$mode]
            $row[$mode] = if (-not $result) { '-' } elseif ($result.Why.Count) { 'FAIL' } else { 'ok' }
            if ($result) { foreach ($reason in $result.Why) { if (-not $reasons.Contains($reason)) { $reasons.Add($reason) } } }
        }
        $row['Why'] = $reasons
        [pscustomobject]$row
    }
    $failed = @($table | Where-Object { $_.Why.Count })

    Write-Host "`n== result table"
    $width = [Math]::Min(90, ($table.Case | Measure-Object -Property Length -Maximum).Maximum)
    $head = "{0,-$width}  " -f 'case'
    foreach ($mode in $Pass) { $head += '{0,-7}' -f $mode }
    Write-Host ($head + 'first reason')
    foreach ($row in $table) {
        $text = "{0,-$width}  " -f $row.Case
        foreach ($mode in $Pass) { $text += '{0,-7}' -f $row.$mode }
        if ($row.Why.Count) { $text += $row.Why[0] }
        Write-Host $text
    }

    if ($failed.Count) {
        Write-Host "`n== to do ($($failed.Count) failing cases)"
        foreach ($row in $failed) {
            Write-Host "- $($row.Case)"
            foreach ($reason in $row.Why | Select-Object -First 8) { Write-Host "    $reason" }
            foreach ($mode in $Pass) {
                $result = $results[$row.Case][$mode]
                if (-not $result -or -not $result.Why.Count) { continue }
                $tail = ("$($result.Out)`n$($result.Err)").Trim()
                if ($tail) {
                    if ($tail.Length -gt 600) { $tail = '...' + $tail.Substring($tail.Length - 600) }
                    Write-Host "    output ($mode):"
                    foreach ($line in $tail -split "\r?\n") { Write-Host "      | $line" }
                }
                break
            }
        }
    }
    Write-Host "`n$($results.Count - $failed.Count) of $($results.Count) cases passed."

    if ($env:GITHUB_STEP_SUMMARY) {
        $markdown = [Collections.Generic.List[string]]::new()
        $markdown.Add("### Rehearsal without Python: $($results.Count - $failed.Count) of $($results.Count) passed")
        $markdown.Add('| case | ' + ($Pass -join ' | ') + ' | why |')
        $markdown.Add('|---|' + ('---|' * $Pass.Count) + '---|')
        foreach ($row in $failed) {
            $cells = foreach ($mode in $Pass) { $row.$mode }
            $reasons = ($row.Why | Select-Object -First 4) -join '<br>'
            $markdown.Add("| $($row.Case) | " + ($cells -join ' | ') + " | $($reasons -replace '\|', '\|' -replace '[\r\n]+', ' ') |")
        }
        Add-Content -LiteralPath $env:GITHUB_STEP_SUMMARY -Value $markdown -Encoding utf8
    }
    $exitCode = if ($failed.Count) { 1 } else { 0 }
} catch {
    Write-Host "rehearsal could not run: $_"
    Write-Host $_.ScriptStackTrace
    $exitCode = 2
} finally {
    foreach ($sandbox in $sandboxes) { $null = Wait-Detached $sandbox }
    if ($base -and (Test-Path -LiteralPath $base)) {
        if ($Keep) { Write-Host "kept: $base" }
        else {
            try { Remove-Item -LiteralPath $base -Recurse -Force }
            catch { Write-Host "could not remove $base : $_" }
        }
    }
}
exit $exitCode
