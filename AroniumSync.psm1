# AroniumSync.psm1 - one-writer file sync for Aronium Lite between two laptops.
# Windows PowerShell 5.1. Keep this file ASCII-only (5.1 reads BOM-less files as ANSI).
#
# Shared (OneDrive) folder:  latest.db, latest.json, writer.json, history\
# Per-laptop folder (baseDir): config.json, state\, backups\, sync.log, SYNC-PAUSED.txt
#
# Every side effect that touches the desktop (toasts, the Aronium process, message boxes,
# scheduled tasks, the registry) goes through a small function so tests can mock it.

Set-StrictMode -Version 2.0

$script:FingerprintTables = @('Document', 'DocumentItem', 'Payment', 'Product', 'Customer', 'Stock', 'StartingCash', 'ZReport')
$script:PerPcTables = @('ApplicationProperty', 'PosPrinterSelection', 'PosPrinterSelectionSettings', 'PosPrinterSettings',
    'PrintStation', 'PrintStationPosPrinterSelection', 'SecurityKey')
$script:Actions = @('update-now', 'later', 'takeover', 'restart-aronium', 'restart-later')
$script:CounterBump = 500
$script:Utf8NoBom = New-Object System.Text.UTF8Encoding $false

# ---------------------------------------------------------------- config / files / log

function Get-SyncConfig {
    [CmdletBinding()]
    param([Parameter(Mandatory)][string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) { throw "Config not found: $Path" }
    $raw = [IO.File]::ReadAllText($Path) | ConvertFrom-Json
    $cfg = @{}
    foreach ($p in $raw.PSObject.Properties) { $cfg[$p.Name] = $p.Value }
    $defaults = @{
        role               = 'reader'
        oneDriveFolder     = '%OneDrive%\aronium'
        dbPath             = '%LOCALAPPDATA%\Aronium\Data\pos.db'
        aroniumExe         = ''
        aroniumProcessName = 'Aronium'
        staleMinutes       = 60
        ownerContact       = 'the owner'
        historyDays        = 30
        keepBackups        = 10
        autoUpdate         = $true
        baseDir           = '%LOCALAPPDATA%\AroniumSync'
        mutexName          = 'Local\AroniumSync'
    }
    foreach ($k in $defaults.Keys) { if (-not $cfg.ContainsKey($k) -or $null -eq $cfg[$k]) { $cfg[$k] = $defaults[$k] } }
    if (-not $cfg.ContainsKey('shopHours') -or $null -eq $cfg['shopHours']) {
        $cfg['shopHours'] = [pscustomobject]@{ open = '08:00'; close = '21:00'; days = @('Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun') }
    }
    foreach ($k in @('oneDriveFolder', 'dbPath', 'aroniumExe', 'baseDir')) {
        $cfg[$k] = [Environment]::ExpandEnvironmentVariables([string]$cfg[$k])
    }
    $base = $cfg['baseDir']
    $derived = @{
        stateDir   = Join-Path $base 'state'
        backupDir  = Join-Path $base 'backups'
        logPath    = Join-Path $base 'sync.log'
        pauseFlag  = Join-Path $base 'SYNC-PAUSED.txt'
        sqlitePath = Join-Path $base 'bin\sqlite3.exe'
    }
    foreach ($k in $derived.Keys) {
        if (-not $cfg.ContainsKey($k) -or [string]::IsNullOrEmpty([string]$cfg[$k])) { $cfg[$k] = $derived[$k] }
        else { $cfg[$k] = [Environment]::ExpandEnvironmentVariables([string]$cfg[$k]) }
    }
    $cfg['configPath'] = (Resolve-Path -LiteralPath $Path).ProviderPath
    return $cfg
}

function Set-SyncConfigField {
    # Rewrites one top-level field, keeping the rest of config.json as the owner wrote it.
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$Name, [Parameter(Mandatory)]$Value)
    $raw = [IO.File]::ReadAllText($Config.configPath) | ConvertFrom-Json
    if ($raw.PSObject.Properties.Name -contains $Name) { $raw.$Name = $Value }
    else { $raw | Add-Member -NotePropertyName $Name -NotePropertyValue $Value }
    Write-FileAtomic -Path $Config.configPath -Text ($raw | ConvertTo-Json -Depth 5)
    $Config[$Name] = $Value
}

function Set-SyncConfigRole {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][ValidateSet('seller', 'reader')][string]$Role)
    Set-SyncConfigField -Config $Config -Name 'role' -Value $Role
}

function Write-SyncLog {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$Message, [string]$Level = 'INFO')
    try {
        $dir = Split-Path -Parent $Config.logPath
        if (-not (Test-Path -LiteralPath $dir)) { New-Item -ItemType Directory -Force -Path $dir | Out-Null }
        $line = '{0} [{1}] {2} {3}' -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $env:COMPUTERNAME, $Level, $Message
        [IO.File]::AppendAllText($Config.logPath, $line + "`r`n", $script:Utf8NoBom)
    } catch { }
}

function Write-FileAtomic {
    # Write to a temp name in the same folder, then swap it in, so a reader never sees half a file.
    param([Parameter(Mandatory)][string]$Path, [Parameter(Mandatory)][string]$Text)
    $dir = Split-Path -Parent $Path
    if (-not (Test-Path -LiteralPath $dir)) { New-Item -ItemType Directory -Force -Path $dir | Out-Null }
    $tmp = Join-Path $dir ('.' + (Split-Path -Leaf $Path) + '.' + [guid]::NewGuid().ToString('N') + '.tmp')
    [IO.File]::WriteAllText($tmp, $Text, $script:Utf8NoBom)
    Move-FileReplace -Source $tmp -Destination $Path
}

function Move-FileReplace {
    param([Parameter(Mandatory)][string]$Source, [Parameter(Mandatory)][string]$Destination)
    if (Test-Path -LiteralPath $Destination) { [IO.File]::Replace($Source, $Destination, [NullString]::Value) }
    else { [IO.File]::Move($Source, $Destination) }
}

function Read-JsonFile {
    param([Parameter(Mandatory)][string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) { return $null }
    try { return ([IO.File]::ReadAllText($Path) | ConvertFrom-Json) } catch { return $null }
}

function Write-JsonFile {
    param([Parameter(Mandatory)][string]$Path, [Parameter(Mandatory)]$Object)
    Write-FileAtomic -Path $Path -Text ($Object | ConvertTo-Json -Depth 6)
}

function Get-SharePaths {
    param([Parameter(Mandatory)][hashtable]$Config)
    $s = $Config.oneDriveFolder
    return @{
        Dir        = $s
        LatestDb   = Join-Path $s 'latest.db'
        LatestJson = Join-Path $s 'latest.json'
        WriterJson = Join-Path $s 'writer.json'
        History    = Join-Path $s 'history'
    }
}

function Get-SyncState {
    param([Parameter(Mandatory)][hashtable]$Config)
    $o = Read-JsonFile (Join-Path $Config.stateDir 'state.json')
    $h = @{}
    if ($o) { foreach ($p in $o.PSObject.Properties) { $h[$p.Name] = $p.Value } }
    foreach ($k in @('notifiedSha', 'notifiedAt', 'laterSha', 'staleToastFor', 'pausedFingerprint', 'ackFingerprint', 'pausedToastAt', 'notWriterToastAt',
            'lastPublishedAt', 'supersededPublishedAt', 'updatePin')) {
        if (-not $h.ContainsKey($k)) { $h[$k] = $null }
    }
    return $h
}

function Save-SyncState {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][hashtable]$State)
    Write-JsonFile -Path (Join-Path $Config.stateDir 'state.json') -Object ([pscustomobject]$State)
}

function Get-RestoreStamp {
    param([Parameter(Mandatory)][hashtable]$Config)
    return Read-JsonFile (Join-Path $Config.stateDir 'restore-stamp.json')
}

function Save-RestoreStamp {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)]$Stamp)
    Write-JsonFile -Path (Join-Path $Config.stateDir 'restore-stamp.json') -Object $Stamp
}

function Get-FileSha256 {
    param([Parameter(Mandatory)][string]$Path)
    return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

function ConvertTo-SyncTime {
    param($Value)
    if ($null -eq $Value) { return $null }
    if ($Value -is [DateTimeOffset]) { return $Value }
    if ($Value -is [datetime]) { return [DateTimeOffset]$Value }
    return [DateTimeOffset]::Parse([string]$Value, [Globalization.CultureInfo]::InvariantCulture)
}

function Format-SyncTime {
    param([Parameter(Mandatory)][datetime]$Now)
    return ([DateTimeOffset]$Now).ToString('yyyy-MM-ddTHH:mm:sszzz', [Globalization.CultureInfo]::InvariantCulture)
}

function Get-SyncMutex {
    # Returns an acquired mutex or $null if another sync step is running.
    param([Parameter(Mandatory)][hashtable]$Config, [int]$WaitSeconds = 0)
    $m = New-Object System.Threading.Mutex($false, $Config.mutexName)
    try {
        if ($m.WaitOne([TimeSpan]::FromSeconds($WaitSeconds))) { return $m }
    } catch [System.Threading.AbandonedMutexException] { return $m }
    $m.Dispose()
    return $null
}

function Exit-SyncMutex {
    param($Mutex)
    if ($Mutex) { try { $Mutex.ReleaseMutex() } catch { }; $Mutex.Dispose() }
}

# ---------------------------------------------------------------- sqlite

function Invoke-Sqlite {
    # Runs sqlite3.exe with the script on stdin (avoids PowerShell 5.1 argument-quoting bugs).
    # Returns stdout lines. Throws on a non-zero exit code or any stderr output.
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [Parameter(Mandatory)][string]$Database,
        [Parameter(Mandatory)][string]$Sql,
        [switch]$ReadOnly
    )
    if (-not (Test-Path -LiteralPath $Config.sqlitePath)) { throw "sqlite3.exe not found at $($Config.sqlitePath)" }
    if ($Database.Contains('"')) { throw 'Database path may not contain a double quote' }
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $Config.sqlitePath
    $flags = '-batch -bail -noheader -list'
    if ($ReadOnly) { $flags += ' -readonly' }
    $psi.Arguments = $flags + ' "' + $Database + '"'
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.StandardOutputEncoding = $script:Utf8NoBom
    $psi.StandardErrorEncoding = $script:Utf8NoBom
    # .NET Framework opens stdin with Console.InputEncoding; when that is UTF-8 (code page 65001,
    # e.g. launched from pwsh or with Windows' "Beta: UTF-8" setting) it writes a BOM first and
    # sqlite3 rejects the script. Force BOM-less UTF-8 for the duration of the start.
    $oldIn = $null
    try { $oldIn = [Console]::InputEncoding; [Console]::InputEncoding = $script:Utf8NoBom } catch { $oldIn = $null }
    try { $p = [System.Diagnostics.Process]::Start($psi) }
    finally { if ($oldIn) { try { [Console]::InputEncoding = $oldIn } catch { } } }
    $outTask = $p.StandardOutput.ReadToEndAsync()
    $errTask = $p.StandardError.ReadToEndAsync()
    $bytes = $script:Utf8NoBom.GetBytes(".timeout 5000`n" + $Sql + "`n")
    $p.StandardInput.BaseStream.Write($bytes, 0, $bytes.Length)
    $p.StandardInput.BaseStream.Flush()
    $p.StandardInput.Close()
    $p.WaitForExit()
    $out = $outTask.Result
    $err = $errTask.Result
    $code = $p.ExitCode
    $p.Dispose()
    if ($code -ne 0 -or -not [string]::IsNullOrWhiteSpace($err)) {
        throw ("sqlite3 failed (exit {0}): {1}" -f $code, ($err.Trim() -replace '\s+', ' '))
    }
    return @($out -split "`r?`n" | Where-Object { $_ -ne '' })
}

function ConvertTo-SqlLiteral {
    param([Parameter(Mandatory)][string]$Value)
    return "'" + $Value.Replace("'", "''") + "'"
}

function ConvertTo-DotPath {
    # Path for a sqlite3 dot-command: forward slashes inside double quotes (no backslash escapes).
    param([Parameter(Mandatory)][string]$Path)
    if ($Path.Contains('"')) { throw 'Path may not contain a double quote' }
    return '"' + $Path.Replace('\', '/') + '"'
}

function Backup-SqliteDb {
    # Online backup of a live database. Safe while Aronium is open; retries if the DB is busy.
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$Source, [Parameter(Mandatory)][string]$Destination, [int]$Attempts = 3)
    for ($i = 1; $i -le $Attempts; $i++) {
        try {
            if (Test-Path -LiteralPath $Destination) { Remove-Item -LiteralPath $Destination -Force }
            Invoke-Sqlite -Config $Config -Database $Source -ReadOnly -Sql ('.backup ' + (ConvertTo-DotPath $Destination)) | Out-Null
            return
        } catch {
            if ($i -ge $Attempts -or $_.Exception.Message -notmatch 'locked|busy') { throw }
            Start-Sleep -Seconds 2
        }
    }
}

function Test-SqliteIntegrity {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$Database)
    try {
        $r = @(Invoke-Sqlite -Config $Config -Database $Database -ReadOnly -Sql 'PRAGMA integrity_check;')
        return ($r.Count -eq 1 -and $r[0] -eq 'ok')
    } catch { return $false }
}

function Get-TableColumns {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$Database, [Parameter(Mandatory)][string[]]$Tables)
    $list = ($Tables | ForEach-Object { ConvertTo-SqlLiteral $_ }) -join ','
    $sql = "SELECT m.name || '|' || p.name FROM sqlite_master m JOIN pragma_table_info(m.name) p WHERE m.type = 'table' AND m.name IN ($list) ORDER BY m.name, p.cid;"
    $cols = @{}
    foreach ($line in (Invoke-Sqlite -Config $Config -Database $Database -ReadOnly -Sql $sql)) {
        $t, $c = $line.Split('|', 2)
        if (-not $cols.ContainsKey($t)) { $cols[$t] = New-Object System.Collections.Generic.List[string] }
        $cols[$t].Add($c)
    }
    return $cols
}

function Get-DataFingerprint {
    # count + max(Id) + newest date for each sales/stock/master table. Per-PC tables are excluded.
    # Returns one canonical string, e.g. "Document=13810/14100/2025-01-14 05:59:01;DocumentItem=...".
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$Database)
    $cols = Get-TableColumns -Config $Config -Database $Database -Tables $script:FingerprintTables
    $parts = @()
    foreach ($t in $script:FingerprintTables) {
        if (-not $cols.ContainsKey($t)) { $parts += "SELECT '$t=missing'"; continue }
        $c = $cols[$t]
        $idExpr = if ($c.Contains('Id')) { "coalesce(max(Id), '')" } else { "''" }
        $dates = @(@('DateUpdated', 'DateCreated', 'Date') | Where-Object { $c.Contains($_) })
        if (@($dates).Count -eq 0) { $dateExpr = "''" }
        elseif (@($dates).Count -eq 1) { $dateExpr = "coalesce(max($($dates[0])), '')" }
        else { $dateExpr = "coalesce(max(max(" + ((@($dates) | ForEach-Object { "coalesce($_, '')" }) -join ', ') + ")), '')" }
        $parts += "SELECT '$t=' || count(*) || '/' || $idExpr || '/' || $dateExpr FROM [$t]"
    }
    $lines = Invoke-Sqlite -Config $Config -Database $Database -ReadOnly -Sql (($parts -join "`nUNION ALL`n") + ';')
    $map = @{}
    foreach ($l in $lines) { $k = $l.Split('=', 2)[0]; $map[$k] = $l }
    return (($script:FingerprintTables | ForEach-Object { $map[$_] }) -join ';')
}

# ---------------------------------------------------------------- desktop side effects (mocked in tests)

function Get-AroniumProcess {
    # Aronium processes in this session: by configured name, or by the configured exe path
    # (so a wrong process name in config.json does not hide a running Aronium).
    param([Parameter(Mandatory)][hashtable]$Config)
    $session = [System.Diagnostics.Process]::GetCurrentProcess().SessionId
    $found = @(Get-Process -Name $Config.aroniumProcessName -ErrorAction SilentlyContinue | Where-Object { $_.SessionId -eq $session })
    if ($Config.aroniumExe) {
        foreach ($p in @(Get-Process -ErrorAction Stop | Where-Object { $_.SessionId -eq $session })) {
            $path = $null
            try { $path = $p.Path } catch { }
            if ($path -and $path -eq $Config.aroniumExe -and -not ($found | Where-Object { $_.Id -eq $p.Id })) { $found += $p }
        }
    }
    return $found
}

function Test-FileOpenElsewhere {
    # 'open' if another process holds the file (exclusive open fails with a sharing violation),
    # 'free' if not, 'unknown' if Windows would not say (e.g. no write access), 'missing' if absent.
    param([Parameter(Mandatory)][string]$Path, [ValidateSet('Read', 'ReadWrite')][string]$Access = 'ReadWrite')
    if (-not (Test-Path -LiteralPath $Path)) { return 'missing' }
    try {
        $fs = [IO.File]::Open($Path, [IO.FileMode]::Open, [IO.FileAccess]$Access, [IO.FileShare]::None)
        $fs.Dispose()
        return 'free'
    } catch {
        $e = $_.Exception
        while ($e.InnerException) { $e = $e.InnerException }
        if ($e -is [UnauthorizedAccessException]) { return 'unknown' }
        if ($e -is [IO.IOException]) { return 'open' }
        return 'unknown'
    }
}

function Get-AroniumRunningReason {
    # Fail-safe "is Aronium running?" for anything that replaces pos.db.
    # Returns $null only when every check says no; otherwise a short reason.
    param([Parameter(Mandatory)][hashtable]$Config)
    try {
        if (@(Get-AroniumProcess -Config $Config).Count -gt 0) { return 'process found' }
    } catch {
        return 'could not list processes (' + $_.Exception.Message + ')'
    }
    if ($Config.aroniumExe -and (Test-FileOpenElsewhere -Path $Config.aroniumExe) -eq 'open') {
        return 'the Aronium program file is in use'
    }
    if ((Test-FileOpenElsewhere -Path $Config.dbPath) -eq 'open') { return 'pos.db is open in another program' }
    return $null
}

function Test-AroniumProcessName {
    # Install-time check of aroniumProcessName against what is actually running.
    # Status: 'ok' (a live process has that name), 'mismatch' (Aronium runs under another name),
    # 'not-running' (nothing to compare against).
    param([Parameter(Mandatory)][hashtable]$Config)
    $session = [System.Diagnostics.Process]::GetCurrentProcess().SessionId
    $all = @(Get-Process -ErrorAction SilentlyContinue | Where-Object { $_.SessionId -eq $session })
    if (@($all | Where-Object { $_.ProcessName -eq $Config.aroniumProcessName }).Count -gt 0) {
        return @{ Status = 'ok'; Names = @($Config.aroniumProcessName) }
    }
    $hits = @()
    foreach ($p in $all) {
        $path = $null
        try { $path = $p.Path } catch { }
        if (-not $path) { continue }
        if (($Config.aroniumExe -and $path -eq $Config.aroniumExe) -or ((Split-Path -Leaf $path) -like 'Aronium*')) { $hits += $p.ProcessName }
    }
    if ($hits.Count -gt 0) { return @{ Status = 'mismatch'; Names = @($hits | Sort-Object -Unique) } }
    return @{ Status = 'not-running'; Names = @() }
}

function Close-AroniumGracefully {
    # Asks Aronium to close (same as clicking X) and waits. NEVER force-kills: it may be mid-sale.
    param([Parameter(Mandatory)][hashtable]$Config, [int]$TimeoutSeconds = 30)
    $procs = @(Get-AroniumProcess -Config $Config)
    foreach ($p in $procs) { try { [void]$p.CloseMainWindow() } catch { } }
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    foreach ($p in $procs) {
        $left = [int][Math]::Max(0, ($deadline - (Get-Date)).TotalMilliseconds)
        try { [void]$p.WaitForExit($left) } catch { }
    }
    return (@(Get-AroniumProcess -Config $Config).Count -eq 0)
}

function Start-Aronium {
    param([Parameter(Mandatory)][hashtable]$Config)
    if ($Config.aroniumExe -and (Test-Path -LiteralPath $Config.aroniumExe)) {
        # Aronium loads Lang\ (and other files) relative to its working directory. Started from
        # System32 or the script folder it shows raw keys like "Order.Subtotal", so start it in its own folder.
        Start-Process -FilePath $Config.aroniumExe -WorkingDirectory (Split-Path -Parent $Config.aroniumExe) | Out-Null
        return $true
    }
    Write-SyncLog -Config $Config -Level WARN -Message 'Aronium exe path not set or missing; not relaunching.'
    return $false
}

# ---------------------------------------------------------------- real-time sync (rtsync) hooks

function Remove-RtSyncObjects {
    # The real-time sidecar keeps its log, Id map and triggers inside pos.db (_rt_*). They belong
    # to one laptop, so a copy published to OneDrive must not carry them: drop them from the copy.
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$Database)
    $rows = @(Invoke-Sqlite -Config $Config -Database $Database -Sql "SELECT type || ' ' || name FROM sqlite_master WHERE name LIKE '\_rt\_%' ESCAPE '\' AND type IN ('trigger','table') ORDER BY type DESC;")
    $sql = New-Object System.Text.StringBuilder
    foreach ($r in $rows) {
        if (-not $r) { continue }
        $kind, $name = $r.Split(' ', 2)
        if ($name -notmatch '^_rt_[A-Za-z0-9_]+$') { continue }
        [void]$sql.AppendLine(('DROP {0} IF EXISTS [{1}];' -f $kind.ToUpperInvariant(), $name))
    }
    if ($sql.Length -gt 0) { Invoke-Sqlite -Config $Config -Database $Database -Sql $sql.ToString() | Out-Null }
}

function Get-RtLaterPath {
    param([Parameter(Mandatory)][hashtable]$Config)
    return (Join-Path $Config.stateDir 'rt-later.flag')
}

function Set-RtLater {
    # The cashier clicked Later on "restart Aronium": the sidecar waits an hour before asking again.
    param([Parameter(Mandatory)][hashtable]$Config)
    if (-not (Test-Path -LiteralPath $Config.stateDir)) { New-Item -ItemType Directory -Force -Path $Config.stateDir | Out-Null }
    Write-FileAtomic -Path (Get-RtLaterPath -Config $Config) -Text (Get-Date -Format 's')
}

function Invoke-RestartAronium {
    # Restart Aronium so its selling screen loads the other laptop's product and price changes.
    # Closes gracefully (never force-kills: it may be mid-sale) and reopens in its own folder.
    param([Parameter(Mandatory)][hashtable]$Config)
    if (@(Get-AroniumProcess -Config $Config).Count -gt 0) {
        if (-not (Close-AroniumGracefully -Config $Config -TimeoutSeconds 30)) {
            Show-SyncToast -Config $Config -Kind 'rt-prices' -Text 'Aronium did not close (a sale or dialog may be open). Finish it, then try Restart again.'
            return 'busy'
        }
    }
    [void](Start-Aronium -Config $Config)
    Write-SyncLog -Config $Config -Message 'Aronium restarted to load changes from the other laptop.'
    return 'restarted'
}

function Invoke-RtNotify {
    # Called by the sidecar (rt-notify.ps1). Kind 'restart' restarts Aronium; anything else is a toast.
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [Parameter(Mandatory)][ValidatePattern('^[a-z-]{1,32}$')][string]$Kind,
        [string]$Text = '',
        [string[]]$Buttons = @()
    )
    if ($Kind -eq 'restart') { return (Invoke-RestartAronium -Config $Config) }
    # Idle-safe kinds: never close Aronium while someone uses it or a receipt is open.
    if ($Kind -eq 'safe-close') { return (Invoke-SafeClose -Config $Config -IdleMinutes 15) }
    if ($Kind -in @('safe-restart', 'safe-restart-now')) {
        $idle = $(if ($Kind -eq 'safe-restart-now') { 2 } else { 15 })
        $r = Invoke-SafeClose -Config $Config -IdleMinutes $idle -Text 'Loading new prices and products, Aronium will reopen in a moment.'
        if ($r -ne 'closed') { return $r }
        [void](Start-Aronium -Config $Config)
        return 'restarted'
    }
    if ($Kind -eq 'start-aronium') {
        if (@(Get-AroniumProcess -Config $Config).Count -gt 0) { return 'started' }
        [void](Start-Aronium -Config $Config)
        return 'started'
    }
    if ($Kind -eq 'rebaseline') {
        # Real-time sync was turned off after a full exchange: this laptop's pos.db now holds the
        # other laptop's sales too. Take it as the new baseline so it isn't paused as "sold here".
        Set-BaselineStamp -Config $Config
        Write-SyncLog -Config $Config -Message 'Real-time sync off: restore baseline reset to the current data.'
        return 'rebaselined'
    }
    if ($Text.Length -gt 300) { $Text = $Text.Substring(0, 300) }
    $ok = @($Buttons | Where-Object { $_ -in @('restart-aronium', 'restart-later') })
    # A possible double stock entry stays on screen until someone has seen it, and each product
    # gets its own toast: a delivery entered twice warns for many lines at once.
    Show-SyncToast -Config $Config -Kind ('rt-' + $Kind) -Text $Text -Buttons $ok -Persistent:($Kind -in @('paused', 'killed', 'double-entry', 'double-delivery')) `
        -Id (Get-RtToastId -Kind $Kind -Text $Text)
    return 'shown'
}

function Get-RtToastId {
    # Toast id for a sidecar notice. One per kind (a repeat replaces the old toast), except
    # double-entry warnings: one per text, so different products stack and a repeat still replaces.
    param([Parameter(Mandatory)][string]$Kind, [string]$Text = '')
    $id = 'aronium-sync-rt-' + $Kind
    if ($Kind -notin @('double-entry', 'double-delivery')) { return $id }
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try { $h = $sha.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($Text)) } finally { $sha.Dispose() }
    return $id + '-' + (($h[0..5] | ForEach-Object { $_.ToString('x2') }) -join '')
}

function Show-ConfirmBox {
    # Yes/No box, topmost, with No as the default button. Returns $true only on Yes.
    param([Parameter(Mandatory)][string]$Text)
    Add-Type -AssemblyName System.Windows.Forms
    $owner = New-Object System.Windows.Forms.Form
    $owner.TopMost = $true
    try {
        $r = [System.Windows.Forms.MessageBox]::Show($owner, $Text, 'Aronium Sync',
            [System.Windows.Forms.MessageBoxButtons]::YesNo, [System.Windows.Forms.MessageBoxIcon]::Warning,
            [System.Windows.Forms.MessageBoxDefaultButton]::Button2)
        return ($r -eq [System.Windows.Forms.DialogResult]::Yes)
    } finally { $owner.Dispose() }
}

function Show-SyncToast {
    # Every toast is also written to sync.log (Focus Assist can hide toasts).
    # Kind doubles as the toast id (unless Id is given), so a repeat replaces the old toast instead of stacking.
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [Parameter(Mandatory)][string]$Kind,
        [Parameter(Mandatory)][string]$Text,
        [string[]]$Buttons = @(),
        [switch]$Persistent,
        [string]$Id = ''
    )
    Write-SyncLog -Config $Config -Level TOAST -Message ("[{0}] {1}" -f $Kind, $Text)
    if (-not (Get-Module -ListAvailable -Name BurntToast)) {
        Write-SyncLog -Config $Config -Level WARN -Message 'BurntToast not installed; toast written to log only.'
        return
    }
    try {
        Import-Module BurntToast -ErrorAction Stop
        $texts = @((New-BTText -Text 'Aronium Sync'), (New-BTText -Text $Text))
        $binding = New-BTBinding -Children $texts
        $visual = New-BTVisual -BindingGeneric $binding
        $labels = @{ 'update-now' = 'Update now'; 'later' = 'Later'; 'takeover' = 'Take over'; 'restart-aronium' = 'Restart now'; 'restart-later' = 'Later' }
        $btns = @()
        foreach ($b in $Buttons) {
            if ($script:Actions -notcontains $b) { continue }
            $btns += New-BTButton -Content $labels[$b] -Arguments ('aronium-sync:' + $b) -ActivationType Protocol
        }
        # A Reminder toast stays on screen until dismissed, but Windows wants a button, so add Dismiss.
        if ($Persistent) { $btns += New-BTButton -Dismiss }
        $contentArgs = @{ Visual = $visual }
        if ($btns.Count -gt 0) { $contentArgs.Actions = New-BTAction -Buttons $btns }
        if ($Persistent) { $contentArgs.Scenario = 'Reminder' }
        $content = New-BTContent @contentArgs
        if (-not $Id) { $Id = 'aronium-sync-' + $Kind }
        Submit-BTNotification -Content $content -UniqueIdentifier $Id
    } catch {
        Write-SyncLog -Config $Config -Level WARN -Message ("Toast failed: " + $_.Exception.Message)
    }
}

# ---------------------------------------------------------------- shop hours

function Test-ShopHours {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][datetime]$Now)
    $h = $Config.shopHours
    $day = $Now.DayOfWeek.ToString().Substring(0, 3)
    if (@($h.days) -notcontains $day) { return $false }
    $open = [TimeSpan]::Parse($h.open); $close = [TimeSpan]::Parse($h.close)
    $t = $Now.TimeOfDay
    return ($t -ge $open -and $t -lt $close)
}

# ---------------------------------------------------------------- publish (seller)

function Invoke-Publish {
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [datetime]$Now = (Get-Date),
        [string]$HostName = $env:COMPUTERNAME
    )
    $mutex = Get-SyncMutex -Config $Config -WaitSeconds 60
    if (-not $mutex) { Write-SyncLog -Config $Config -Message 'Publish skipped: another sync step is running.'; return 'busy' }
    $share = Get-SharePaths -Config $Config
    $tmp = $null
    try {
        if (-not (Test-Path -LiteralPath (Split-Path -Parent $share.Dir))) {
            throw "OneDrive folder not found ($(Split-Path -Parent $share.Dir)). Is OneDrive signed in?"
        }
        foreach ($d in @($share.Dir, $share.History, $Config.stateDir)) {
            if (-not (Test-Path -LiteralPath $d)) { New-Item -ItemType Directory -Force -Path $d | Out-Null }
        }

        # Only the writer publishes. After a takeover on the other laptop, this one must stop.
        $writer = Read-JsonFile $share.WriterJson
        if ($writer -and $writer.host -and $writer.host -ne $HostName) {
            Write-SyncLog -Config $Config -Level WARN -Message "Not publishing: writer is now $($writer.host)."
            Show-NotWriterToast -Config $Config -Now $Now
            return 'not-writer'
        }
        if (-not $writer) {
            Write-JsonFile -Path $share.WriterJson -Object ([pscustomobject]@{ host = $HostName; since = (Format-SyncTime $Now) })
        }
        # writer.json can arrive after latest.json (OneDrive syncs files in any order), e.g. when this
        # laptop boots after the other one took over. A copy from another laptop that is newer than
        # anything this laptop published or knowingly replaced means someone else is selling now.
        $current = Read-JsonFile $share.LatestJson
        if ($current -and $current.host -and $current.host -ne $HostName -and $current.published_at) {
            $state = Get-SyncState -Config $Config
            $floor = $null
            foreach ($t in @($state.lastPublishedAt, $state.supersededPublishedAt)) {
                $v = ConvertTo-SyncTime $t
                if ($v -and (-not $floor -or $v -gt $floor)) { $floor = $v }
            }
            if (-not $floor -or (ConvertTo-SyncTime $current.published_at) -gt $floor) {
                Write-SyncLog -Config $Config -Level WARN -Message ("Not publishing: latest.json is from {0} ({1}), newer than this laptop's last publish." -f $current.host, $current.published_at)
                Show-NotWriterToast -Config $Config -Now $Now
                return 'not-writer'
            }
        }

        if (-not (Test-Path -LiteralPath $Config.dbPath)) { throw "Aronium database not found at $($Config.dbPath)" }
        $tmp = Join-Path $Config.stateDir ('publish-' + [guid]::NewGuid().ToString('N') + '.db')
        Backup-SqliteDb -Config $Config -Source $Config.dbPath -Destination $tmp
        Remove-RtSyncObjects -Config $Config -Database $tmp
        if (-not (Test-SqliteIntegrity -Config $Config -Database $tmp)) { throw 'integrity check failed on the backup copy' }
        $sha = Get-FileSha256 $tmp
        $fp = Get-DataFingerprint -Config $Config -Database $tmp

        $prev = Read-JsonFile $share.LatestJson
        $changed = (-not $prev) -or ($prev.sha256 -ne $sha) -or -not (Test-Path -LiteralPath $share.LatestDb)
        if ($changed) {
            $up = Join-Path $share.Dir ('.latest.db.' + [guid]::NewGuid().ToString('N') + '.uploading')
            Copy-Item -LiteralPath $tmp -Destination $up -Force
            Move-FileReplace -Source $up -Destination $share.LatestDb
            $hist = Join-Path $share.History ('pos-' + $Now.ToString('yyyyMMdd-HHmmss') + '.db')
            Copy-Item -LiteralPath $tmp -Destination $hist -Force
        }
        # latest.json is rewritten every run so readers can tell the seller is alive.
        Write-JsonFile -Path $share.LatestJson -Object ([pscustomobject]@{
                published_at = (Format-SyncTime $Now)
                host         = $HostName
                sha256       = $sha
                fingerprint  = $fp
                size         = (Get-Item -LiteralPath $tmp).Length
            })
        $state = Get-SyncState -Config $Config
        $state.lastPublishedAt = Format-SyncTime $Now
        Save-SyncState -Config $Config -State $state
        Remove-OldHistory -Config $Config -Now $Now
        Write-SyncLog -Config $Config -Message ("Published {0} (sha {1})" -f $(if ($changed) { 'new copy' } else { 'heartbeat, data unchanged' }), $sha.Substring(0, 12))
        return $(if ($changed) { 'published' } else { 'unchanged' })
    } catch {
        $reason = $_.Exception.Message
        if ($reason.Length -gt 150) { $reason = $reason.Substring(0, 150) + '...' }
        Write-SyncLog -Config $Config -Level ERROR -Message "Publish failed: $reason"
        Show-SyncToast -Config $Config -Kind 'publish-failed' -Text ("Backup failed at {0}: {1}" -f $Now.ToString('HH:mm'), $reason)
        return 'failed'
    } finally {
        if ($tmp -and (Test-Path -LiteralPath $tmp)) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
        Exit-SyncMutex $mutex
    }
}

function Show-NotWriterToast {
    # At most once an hour.
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][datetime]$Now)
    $state = Get-SyncState -Config $Config
    $last = ConvertTo-SyncTime $state.notWriterToastAt
    if (-not $last -or ([DateTimeOffset]$Now - $last).TotalMinutes -ge 60) {
        Show-SyncToast -Config $Config -Kind 'not-writer' -Persistent -Text ("This laptop is no longer the selling laptop. Do not sell on it. Call {0}." -f $Config.ownerContact)
        $state.notWriterToastAt = Format-SyncTime $Now
        Save-SyncState -Config $Config -State $state
    }
}

function Set-WriterClaim {
    # Makes this laptop the writer in writer.json and remembers which published copy it replaced,
    # so its own first publish is not mistaken for an old seller waking up (see Invoke-Publish).
    param([Parameter(Mandatory)][hashtable]$Config, [datetime]$Now = (Get-Date), [string]$HostName = $env:COMPUTERNAME)
    $share = Get-SharePaths -Config $Config
    if (-not (Test-Path -LiteralPath $share.Dir)) { New-Item -ItemType Directory -Force -Path $share.Dir | Out-Null }
    $prev = Read-JsonFile $share.WriterJson
    $latest = Read-JsonFile $share.LatestJson
    Write-JsonFile -Path $share.WriterJson -Object ([pscustomobject]@{
            host          = $HostName
            since         = (Format-SyncTime $Now)
            previous_host = $(if ($prev -and $prev.host -ne $HostName) { $prev.host } else { $null })
        })
    $state = Get-SyncState -Config $Config
    $state.supersededPublishedAt = $null
    if ($latest -and $latest.published_at) {
        $state.supersededPublishedAt = (ConvertTo-SyncTime $latest.published_at).ToString('yyyy-MM-ddTHH:mm:sszzz', [Globalization.CultureInfo]::InvariantCulture)
    }
    $state.notWriterToastAt = $null
    Save-SyncState -Config $Config -State $state
}

function Get-SellerSwitchBlock {
    # Why this laptop must not become the seller, or $null. Blocks when OneDrive holds a copy from
    # another laptop with different data that is newer than this laptop's pos.db: publishing would
    # throw away that laptop's sales and roll receipt numbers back.
    param([Parameter(Mandatory)][hashtable]$Config, [string]$HostName = $env:COMPUTERNAME)
    $latest = Read-JsonFile (Get-SharePaths -Config $Config).LatestJson
    if (-not $latest -or -not $latest.host -or $latest.host -eq $HostName -or -not $latest.published_at) { return $null }
    if (-not (Test-Path -LiteralPath $Config.dbPath)) { return $null }
    if ($latest.fingerprint -and $latest.fingerprint -eq (Get-DataFingerprint -Config $Config -Database $Config.dbPath)) { return $null }
    $theirs = ConvertTo-SyncTime $latest.published_at
    $mine = [DateTimeOffset](Get-Item -LiteralPath $Config.dbPath).LastWriteTime
    if ($theirs -le $mine) { return $null }
    return ("OneDrive has a newer copy from {0} (published {1}) than this laptop's data (last changed {2}). " +
        "Making this laptop the seller would overwrite that laptop's sales. See 'Give the selling role back' in README.md, " +
        "or use -Force if you are sure.") -f $latest.host, $theirs.LocalDateTime.ToString('yyyy-MM-dd HH:mm'), $mine.LocalDateTime.ToString('yyyy-MM-dd HH:mm')
}

function Remove-OldHistory {
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][datetime]$Now)
    $share = Get-SharePaths -Config $Config
    if (-not (Test-Path -LiteralPath $share.History)) { return }
    $cutoff = $Now.AddDays( - [int]$Config.historyDays)
    foreach ($f in Get-ChildItem -LiteralPath $share.History -Filter 'pos-*.db' -File) {
        $m = [regex]::Match($f.Name, '^pos-(\d{8}-\d{6})\.db$')
        if (-not $m.Success) { continue }
        $when = [datetime]::ParseExact($m.Groups[1].Value, 'yyyyMMdd-HHmmss', [Globalization.CultureInfo]::InvariantCulture)
        if ($when -lt $cutoff) { Remove-Item -LiteralPath $f.FullName -Force }
    }
}

# ---------------------------------------------------------------- divergence (reader)

# Only rows that ARE a sale count as "sales made here". Shifts (StartingCash), Z reports, stock
# recounts and DateUpdated churn on products or customers happen when Aronium is merely open on
# the viewing laptop; counting them paused sync for days with no sale to protect (v1.0.2).
$script:SaleTables = @('Document', 'DocumentItem', 'Payment')

function Get-SaleFingerprint {
    # "Document=<count>/<max Id>;DocumentItem=...;Payment=..." from a database, or from a full
    # fingerprint string (Get-DataFingerprint, as stored by v1.0.2 and earlier).
    param([hashtable]$Config, [string]$Database, [string]$FromFingerprint)
    $full = $(if ($FromFingerprint) { $FromFingerprint } else { Get-DataFingerprint -Config $Config -Database $Database })
    $map = @{}
    foreach ($part in ($full -split ';')) {
        $k, $v = $part.Split('=', 2)
        if ($script:SaleTables -contains $k) {
            $f = @($v.Split('/'))
            $map[$k] = '{0}/{1}' -f $f[0], $(if ($f.Count -gt 1 -and $f[1] -ne '') { $f[1] } else { '0' })
        }
    }
    return (($script:SaleTables | ForEach-Object { '{0}={1}' -f $_, $(if ($map.ContainsKey($_)) { $map[$_] } else { 'missing' }) }) -join ';')
}

function Get-NewSaleTables {
    # Sale tables that have more rows, or a higher max Id, now than in the baseline.
    param([Parameter(Mandatory)][string]$Baseline, [Parameter(Mandatory)][string]$Current)
    $parse = {
        param($s)
        $h = @{}
        foreach ($part in ($s -split ';')) {
            $k, $v = $part.Split('=', 2)
            if ($v -match '^(\d+)/(\d+)$') { $h[$k] = @([int64]$Matches[1], [int64]$Matches[2]) }
        }
        $h
    }
    $b = & $parse $Baseline
    $c = & $parse $Current
    $grew = @()
    foreach ($t in $script:SaleTables) {
        if (-not $c.ContainsKey($t) -or -not $b.ContainsKey($t)) { continue }
        if ($c[$t][0] -gt $b[$t][0] -or $c[$t][1] -gt $b[$t][1]) { $grew += $t }
    }
    return $grew
}

function Get-StampSales {
    # Sale baseline of a restore stamp; derived from the full fingerprint for stamps from v1.0.2 and earlier.
    param($Stamp)
    if (-not $Stamp) { return $null }
    if ($Stamp.PSObject.Properties.Name -contains 'sales' -and $Stamp.sales) { return [string]$Stamp.sales }
    if ($Stamp.fingerprint) { return (Get-SaleFingerprint -FromFingerprint ([string]$Stamp.fingerprint)) }
    return $null
}

function Set-BaselineStamp {
    # Used at install on the reader: "whatever is in pos.db now is not local sales".
    param([Parameter(Mandatory)][hashtable]$Config, [datetime]$Now = (Get-Date))
    if (-not (Test-Path -LiteralPath $Config.dbPath)) { return }
    $fp = Get-DataFingerprint -Config $Config -Database $Config.dbPath
    Save-RestoreStamp -Config $Config -Stamp ([pscustomobject]@{
            kind        = 'baseline'
            sha256      = $null
            published_at = $null
            restored_at = (Format-SyncTime $Now)
            fingerprint = $fp
            sales       = (Get-SaleFingerprint -FromFingerprint $fp)
        })
}

function Test-Divergence {
    # Were sales rung up on this laptop since its last restore (or install)? Only new Document,
    # DocumentItem or Payment rows count. Returns @{ Diverged; Fingerprint (sale fingerprint); Reason }.
    param([Parameter(Mandatory)][hashtable]$Config, $Latest)
    if (-not (Test-Path -LiteralPath $Config.dbPath)) { return @{ Diverged = $false; Fingerprint = $null; Reason = 'no local database' } }
    $sales = Get-SaleFingerprint -Config $Config -Database $Config.dbPath
    $base = Get-StampSales (Get-RestoreStamp -Config $Config)
    if ($base) {
        $grew = @(Get-NewSaleTables -Baseline $base -Current $sales)
        if ($grew.Count -eq 0) { return @{ Diverged = $false; Fingerprint = $sales; Reason = 'no new sales since last restore' } }
        return @{ Diverged = $true; Fingerprint = $sales; Reason = ('new ' + ($grew -join ', ') + ' rows since last restore') }
    }
    # No stamp: there is no baseline of this laptop's own, and nothing can be learned from the
    # seller's copy. Each laptop numbers receipts and payments by itself, so the same counts, Ids
    # and Numbers can be completely different sales (live case 2026-11-27). Pause; a person decides.
    return @{ Diverged = $true; Fingerprint = $sales; Reason = 'no restore stamp, so sales on this laptop cannot be ruled out' }
}

function Test-SyncPaused {
    # Checks the pause flag and divergence. Pauses (flag + persistent toast) when needed.
    # Returns $true if sync must not touch pos.db this run.
    param([Parameter(Mandatory)][hashtable]$Config, $Latest, [datetime]$Now = (Get-Date))
    $state = Get-SyncState -Config $Config
    $msg = "Sales were recorded on this laptop. Sync is paused so they aren't lost. Call {0}." -f $Config.ownerContact
    if (Test-Path -LiteralPath $Config.pauseFlag) {
        # A pause from the old, broader check (v1.0.2 and earlier) with no sale behind it: lift it.
        $d0 = Test-Divergence -Config $Config -Latest $Latest
        if (-not $d0.Diverged) {
            Remove-Item -LiteralPath $Config.pauseFlag -Force
            $state.pausedFingerprint = $null
            $state.ackFingerprint = $null
            Save-SyncState -Config $Config -State $state
            Write-SyncLog -Config $Config -Level WARN -Message ('Pause lifted: no sales on this laptop since the last restore (' + $d0.Reason + ').')
            return $false
        }
        $last = ConvertTo-SyncTime $state.pausedToastAt
        if (-not $last -or ([DateTimeOffset]$Now - $last).TotalMinutes -ge 60) {
            Show-SyncToast -Config $Config -Kind 'diverged' -Persistent -Text $msg
            $state.pausedToastAt = Format-SyncTime $Now
            Save-SyncState -Config $Config -State $state
        }
        Write-SyncLog -Config $Config -Message 'Sync paused (SYNC-PAUSED.txt present).'
        return $true
    }
    $d = Test-Divergence -Config $Config -Latest $Latest
    if (-not $d.Diverged) { return $false }

    # The flag was cleared by a person: accept the current local data as handled, once.
    if ($state.pausedFingerprint -and $state.pausedFingerprint -eq $d.Fingerprint) {
        $state.ackFingerprint = $d.Fingerprint
        $state.pausedFingerprint = $null
        Save-SyncState -Config $Config -State $state
        Write-SyncLog -Config $Config -Message 'Pause cleared by a person; next restore will replace local data (old file kept in backups).'
        return $false
    }
    if ($state.ackFingerprint -and $state.ackFingerprint -eq $d.Fingerprint) { return $false }

    $flagText = @(
        'Aronium Sync is PAUSED on this laptop.',
        ('Paused at: ' + $Now.ToString('yyyy-MM-dd HH:mm')),
        ('Reason: ' + $d.Reason + '.'),
        '',
        'A sale (receipt or payment) was rung up in Aronium on this (viewing) laptop. If sync carried on,',
        'they would be overwritten by the main laptop''s copy.',
        '',
        'What to do:',
        ' 1. Write down or re-enter on the main laptop any sales made here.',
        ' 2. Delete this file (or run clear-pause.ps1). The next sync replaces this laptop''s',
        '    data with the main laptop''s copy. The old file is kept in the backups folder.'
    ) -join "`r`n"
    Write-FileAtomic -Path $Config.pauseFlag -Text $flagText
    $state.pausedFingerprint = $d.Fingerprint
    $state.ackFingerprint = $null
    $state.pausedToastAt = Format-SyncTime $Now
    Save-SyncState -Config $Config -State $state
    Write-SyncLog -Config $Config -Level WARN -Message ("Divergence: " + $d.Reason + '. Sync paused.')
    Show-SyncToast -Config $Config -Kind 'diverged' -Persistent -Text $msg
    return $true
}

# ---------------------------------------------------------------- restore

function Copy-PerPcTables {
    # Copies the per-PC tables from the old local DB into the incoming copy (printers, app id, keys).
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$From, [Parameter(Mandatory)][string]$Into)
    $oldCols = Get-TableColumns -Config $Config -Database $From -Tables $script:PerPcTables
    $newCols = Get-TableColumns -Config $Config -Database $Into -Tables $script:PerPcTables
    $sb = New-Object System.Text.StringBuilder
    [void]$sb.AppendLine('ATTACH DATABASE ' + (ConvertTo-SqlLiteral $From) + ' AS old;')
    [void]$sb.AppendLine('BEGIN;')
    foreach ($t in $script:PerPcTables) {
        if (-not $newCols.ContainsKey($t) -or -not $oldCols.ContainsKey($t)) { continue }
        $common = @($newCols[$t] | Where-Object { $oldCols[$t].Contains($_) } | ForEach-Object { '[' + $_ + ']' })
        if ($common.Count -eq 0) { continue }
        $c = $common -join ', '
        [void]$sb.AppendLine("DELETE FROM main.[$t];")
        [void]$sb.AppendLine("INSERT INTO main.[$t] ($c) SELECT $c FROM old.[$t];")
    }
    [void]$sb.AppendLine('COMMIT;')
    [void]$sb.AppendLine('DETACH DATABASE old;')
    Invoke-Sqlite -Config $Config -Database $Into -Sql $sb.ToString() | Out-Null
}

function Invoke-Restore {
    # Swaps a verified copy of latest.db into pos.db. Callers check divergence first.
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [Parameter(Mandatory)][string]$IncomingPath,
        [Parameter(Mandatory)][string]$ExpectedSha,
        $Latest,
        [datetime]$Now = (Get-Date)
    )
    $running = Get-AroniumRunningReason -Config $Config
    if ($running) { throw "Aronium is running ($running); restore refused." }
    foreach ($suffix in @('-journal', '-wal')) {
        if (Test-Path -LiteralPath ($Config.dbPath + $suffix)) { throw "pos.db$suffix exists (Aronium may have crashed mid-save); restore refused." }
    }
    if ((Get-FileSha256 $IncomingPath) -ne $ExpectedSha) { throw 'Incoming copy does not match latest.json sha256; restore refused.' }
    if (-not (Test-SqliteIntegrity -Config $Config -Database $IncomingPath)) { throw 'Incoming copy failed integrity check; restore refused.' }

    $dbDir = Split-Path -Parent $Config.dbPath
    if (-not (Test-Path -LiteralPath $dbDir)) { New-Item -ItemType Directory -Force -Path $dbDir | Out-Null }
    $work = $Config.dbPath + '.incoming'
    Copy-Item -LiteralPath $IncomingPath -Destination $work -Force
    (Get-Item -LiteralPath $work).IsReadOnly = $false
    try {
        $hadLocal = Test-Path -LiteralPath $Config.dbPath
        if ($hadLocal) {
            Copy-PerPcTables -Config $Config -From $Config.dbPath -Into $work
            if (-not (Test-SqliteIntegrity -Config $Config -Database $work)) { throw 'Merged copy failed integrity check; restore refused.' }
            if (-not (Test-Path -LiteralPath $Config.backupDir)) { New-Item -ItemType Directory -Force -Path $Config.backupDir | Out-Null }
            $bak = Join-Path $Config.backupDir ('pos-' + $Now.ToString('yyyyMMdd-HHmmss') + '.bak')
            Copy-Item -LiteralPath $Config.dbPath -Destination $bak -Force
            Remove-OldBackups -Config $Config
            Move-FileReplace -Source $work -Destination $Config.dbPath
        } else {
            [IO.File]::Move($work, $Config.dbPath)
        }
    } finally {
        if (Test-Path -LiteralPath $work) { Remove-Item -LiteralPath $work -Force -ErrorAction SilentlyContinue }
    }

    $restoredFp = Get-DataFingerprint -Config $Config -Database $Config.dbPath
    Save-RestoreStamp -Config $Config -Stamp ([pscustomobject]@{
            kind         = 'restore'
            sha256       = $ExpectedSha
            published_at = $(if ($Latest) { $Latest.published_at } else { $null })
            restored_at  = (Format-SyncTime $Now)
            fingerprint  = $restoredFp
            sales        = (Get-SaleFingerprint -FromFingerprint $restoredFp)   # baseline: max Ids and counts of the sale tables
        })
    $state = Get-SyncState -Config $Config
    $state.ackFingerprint = $null; $state.pausedFingerprint = $null; $state.laterSha = $null; $state.notifiedSha = $null
    Save-SyncState -Config $Config -State $state
    Write-SyncLog -Config $Config -Message ("Restored copy {0} published {1}." -f $ExpectedSha.Substring(0, 12), $(if ($Latest) { $Latest.published_at } else { '?' }))
}

function Remove-OldBackups {
    param([Parameter(Mandatory)][hashtable]$Config)
    $all = @(Get-ChildItem -LiteralPath $Config.backupDir -Filter 'pos-*.bak' -File | Sort-Object Name -Descending)
    if ($all.Count -gt [int]$Config.keepBackups) {
        $all | Select-Object -Skip ([int]$Config.keepBackups) | ForEach-Object { Remove-Item -LiteralPath $_.FullName -Force }
    }
}

function Get-VerifiedIncoming {
    # Copies latest.db to a local temp file and checks it against latest.json.
    # Returns the temp path, or $null if OneDrive is still syncing (sha mismatch).
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)]$Latest)
    $share = Get-SharePaths -Config $Config
    if (-not (Test-Path -LiteralPath $share.LatestDb)) { return $null }
    if (-not (Test-Path -LiteralPath $Config.stateDir)) { New-Item -ItemType Directory -Force -Path $Config.stateDir | Out-Null }
    $tmp = Join-Path $Config.stateDir 'incoming.db'
    try { Copy-Item -LiteralPath $share.LatestDb -Destination $tmp -Force -ErrorAction Stop } catch { return $null }
    (Get-Item -LiteralPath $tmp).IsReadOnly = $false
    if ((Get-FileSha256 $tmp) -ne [string]$Latest.sha256) {
        Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
        return $null
    }
    return $tmp
}

# ---------------------------------------------------------------- check (reader, every 5 min)

function Invoke-Check {
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [datetime]$Now = (Get-Date),
        [string]$HostName = $env:COMPUTERNAME
    )
    $mutex = Get-SyncMutex -Config $Config -WaitSeconds 0
    if (-not $mutex) { Write-SyncLog -Config $Config -Message 'Check skipped: another sync step is running.'; return 'busy' }
    $incoming = $null
    try {
        if (Test-RtActive -Config $Config) {
            # Real-time sync owns pos.db on this laptop: a restore would wipe what it syncs.
            return 'realtime'
        }
        $share = Get-SharePaths -Config $Config
        $latest = Read-JsonFile $share.LatestJson

        if (Test-SyncPaused -Config $Config -Latest $latest -Now $Now) { return 'paused' }
        if (-not $latest -or -not $latest.sha256) { Write-SyncLog -Config $Config -Message 'No published copy yet (latest.json missing).'; return 'no-copy' }

        $state = Get-SyncState -Config $Config
        $published = ConvertTo-SyncTime $latest.published_at
        # Age counts from opening time at the earliest, so a seller that is simply not on yet
        # at opening does not raise the alarm straight away.
        $opened = [DateTimeOffset]($Now.Date + [TimeSpan]::Parse($Config.shopHours.open))
        $since = if ($published -gt $opened) { $published } else { $opened }
        $ageMin = ([DateTimeOffset]$Now - $since).TotalMinutes
        if ($ageMin -gt [double]$Config.staleMinutes -and (Test-ShopHours -Config $Config -Now $Now)) {
            if ($state.staleToastFor -ne [string]$latest.published_at) {
                $local = $published.LocalDateTime
                $when = if ($local.Date -eq $Now.Date) { $local.ToString('HH:mm') } else { $local.ToString('ddd HH:mm', [Globalization.CultureInfo]::InvariantCulture) }
                Show-SyncToast -Config $Config -Kind 'stale' -Buttons @('takeover') `
                    -Text ("Main laptop last synced at {0}. If it's down, use Take over." -f $when)
                $state.staleToastFor = [string]$latest.published_at
                Save-SyncState -Config $Config -State $state
            }
        }

        # A person cleared a pause (ackFingerprint set): restore even if the sha has not changed.
        $stamp = Get-RestoreStamp -Config $Config
        if ($stamp -and $stamp.sha256 -eq $latest.sha256 -and -not $state.ackFingerprint) { return 'up-to-date' }

        $incoming = Get-VerifiedIncoming -Config $Config -Latest $latest
        if (-not $incoming) {
            Write-SyncLog -Config $Config -Message 'latest.db does not match latest.json yet (OneDrive still syncing); will retry next run.'
            return 'waiting'
        }

        if (Get-AroniumRunningReason -Config $Config) {
            if ($state.laterSha -eq $latest.sha256) { return 'later' }
            $notifiedAt = ConvertTo-SyncTime $state.notifiedAt
            if ($state.notifiedSha -eq $latest.sha256 -and $notifiedAt -and ([DateTimeOffset]$Now - $notifiedAt).TotalMinutes -lt 60) { return 'notified' }
            Show-SyncToast -Config $Config -Kind 'update' -Buttons @('update-now', 'later') `
                -Text ("New data from the main laptop (as of {0}). Restart Aronium to see it." -f $published.LocalDateTime.ToString('HH:mm'))
            $state.notifiedSha = [string]$latest.sha256
            $state.notifiedAt = Format-SyncTime $Now
            Save-SyncState -Config $Config -State $state
            return 'notified'
        }

        Invoke-Restore -Config $Config -IncomingPath $incoming -ExpectedSha $latest.sha256 -Latest $latest -Now $Now
        return 'restored'
    } catch {
        Write-SyncLog -Config $Config -Level ERROR -Message ('Check failed: ' + $_.Exception.Message)
        return 'failed'
    } finally {
        if ($incoming -and (Test-Path -LiteralPath $incoming)) { Remove-Item -LiteralPath $incoming -Force -ErrorAction SilentlyContinue }
        Exit-SyncMutex $mutex
    }
}

# ---------------------------------------------------------------- toast actions

function Invoke-UpdateNow {
    param([Parameter(Mandatory)][hashtable]$Config, [datetime]$Now = (Get-Date))
    $mutex = Get-SyncMutex -Config $Config -WaitSeconds 60
    if (-not $mutex) { return 'busy' }
    $incoming = $null
    $relaunch = $false
    try {
        $share = Get-SharePaths -Config $Config
        $latest = Read-JsonFile $share.LatestJson
        if (Test-SyncPaused -Config $Config -Latest $latest -Now $Now) { return 'paused' }
        if (-not $latest -or -not $latest.sha256) { return 'no-copy' }
        $incoming = Get-VerifiedIncoming -Config $Config -Latest $latest
        if (-not $incoming) {
            Show-SyncToast -Config $Config -Kind 'update' -Text 'The new data is still downloading. Try again in a few minutes.'
            return 'waiting'
        }
        if (@(Get-AroniumProcess -Config $Config).Count -gt 0) {
            if (-not (Close-AroniumGracefully -Config $Config -TimeoutSeconds 30)) {
                Show-SyncToast -Config $Config -Kind 'update' -Text 'Please close Aronium, then click Update now again.'
                Write-SyncLog -Config $Config -Level WARN -Message 'Update now: Aronium did not close within 30s; left it running.'
                return 'aronium-open'
            }
        }
        $relaunch = $true
        try {
            Invoke-Restore -Config $Config -IncomingPath $incoming -ExpectedSha $latest.sha256 -Latest $latest -Now $Now
        } catch {
            Write-SyncLog -Config $Config -Level ERROR -Message ('Update now failed: ' + $_.Exception.Message)
            Show-SyncToast -Config $Config -Kind 'update' -Text ('Update failed: ' + $_.Exception.Message)
            return 'failed'
        }
        return 'restored'
    } finally {
        if ($incoming -and (Test-Path -LiteralPath $incoming)) { Remove-Item -LiteralPath $incoming -Force -ErrorAction SilentlyContinue }
        Exit-SyncMutex $mutex
        if ($relaunch) { [void](Start-Aronium -Config $Config) }
    }
}

function Set-LaterAction {
    param([Parameter(Mandatory)][hashtable]$Config)
    $latest = Read-JsonFile (Get-SharePaths -Config $Config).LatestJson
    $state = Get-SyncState -Config $Config
    $state.laterSha = $(if ($latest) { [string]$latest.sha256 } else { $state.notifiedSha })
    Save-SyncState -Config $Config -State $state
    Write-SyncLog -Config $Config -Message 'Later: will ask again when the next new copy arrives.'
}

function Invoke-Takeover {
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [datetime]$Now = (Get-Date),
        [string]$HostName = $env:COMPUTERNAME
    )
    # Already the selling laptop: a second takeover would just skip 500 more receipt numbers.
    $writerNow = Read-JsonFile (Get-SharePaths -Config $Config).WriterJson
    if ($Config.role -eq 'seller' -and $writerNow -and $writerNow.host -eq $HostName) {
        Show-SyncToast -Config $Config -Kind 'takeover' -Text 'This laptop is already the selling laptop. Nothing to do.'
        return 'already-seller'
    }
    # Never runs from one click: the confirm box comes first, with No as default.
    if (-not (Show-ConfirmBox -Text 'This makes THIS laptop the selling laptop. Receipt numbers jump by 500. Continue?')) {
        Write-SyncLog -Config $Config -Message 'Take over cancelled at the confirm box.'
        return 'cancelled'
    }
    $mutex = Get-SyncMutex -Config $Config -WaitSeconds 60
    if (-not $mutex) { return 'busy' }
    $incoming = $null
    try {
        $share = Get-SharePaths -Config $Config
        if (@(Get-AroniumProcess -Config $Config).Count -gt 0) {
            if (-not (Close-AroniumGracefully -Config $Config -TimeoutSeconds 30)) {
                Show-SyncToast -Config $Config -Kind 'takeover' -Text 'Please close Aronium, then click Take over again.'
                return 'aronium-open'
            }
        }
        if (-not (Test-Path -LiteralPath $Config.dbPath)) { throw "Aronium database not found at $($Config.dbPath)" }

        # Restore the newest copy first, unless this laptop has its own sales (then keep them).
        $latest = Read-JsonFile $share.LatestJson
        $note = ''
        $d = Test-Divergence -Config $Config -Latest $latest
        $state = Get-SyncState -Config $Config
        $acked = $state.ackFingerprint -and $state.ackFingerprint -eq $d.Fingerprint
        if ((Test-Path -LiteralPath $Config.pauseFlag) -or ($d.Diverged -and -not $acked)) {
            $note = ' Kept this laptop''s own data (it has sales the main laptop did not publish).'
            Write-SyncLog -Config $Config -Level WARN -Message 'Takeover: local data diverged; skipping restore and keeping local data.'
        } elseif ($latest -and $latest.sha256) {
            $stamp = Get-RestoreStamp -Config $Config
            if ($acked -or -not ($stamp -and $stamp.sha256 -eq $latest.sha256)) {
                $incoming = Get-VerifiedIncoming -Config $Config -Latest $latest
                if ($incoming) { Invoke-Restore -Config $Config -IncomingPath $incoming -ExpectedSha $latest.sha256 -Latest $latest -Now $Now }
                else {
                    $note = ' The newest copy was still downloading, so this laptop continues from its last copy.'
                    Write-SyncLog -Config $Config -Level WARN -Message 'Takeover: latest.db does not match latest.json; continuing from the last restored copy.'
                }
            }
        }

        if ((Get-TableColumns -Config $Config -Database $Config.dbPath -Tables @('Counter')).ContainsKey('Counter')) {
            Invoke-Sqlite -Config $Config -Database $Config.dbPath -Sql "BEGIN; UPDATE Counter SET Value = Value + $($script:CounterBump); COMMIT;" | Out-Null
        }
        Set-WriterClaim -Config $Config -Now $Now -HostName $HostName
        Set-SyncConfigRole -Config $Config -Role 'seller'
        Register-SyncTasks -Config $Config -Role 'seller'
        if (Test-Path -LiteralPath $Config.pauseFlag) { Remove-Item -LiteralPath $Config.pauseFlag -Force }
        Write-SyncLog -Config $Config -Message "Takeover: $HostName is now the selling laptop; Counter +$($script:CounterBump)."
    } catch {
        Write-SyncLog -Config $Config -Level ERROR -Message ('Take over failed: ' + $_.Exception.Message)
        Show-SyncToast -Config $Config -Kind 'takeover' -Text ('Take over failed: ' + $_.Exception.Message)
        return 'failed'
    } finally {
        if ($incoming -and (Test-Path -LiteralPath $incoming)) { Remove-Item -LiteralPath $incoming -Force -ErrorAction SilentlyContinue }
        Exit-SyncMutex $mutex
    }
    [void](Invoke-Publish -Config $Config -Now $Now -HostName $HostName)
    [void](Start-Aronium -Config $Config)
    Show-SyncToast -Config $Config -Kind 'takeover' -Text ('This laptop is now the selling laptop. Receipt numbers jumped by 500.' + $note)
    return 'taken-over'
}

# ---------------------------------------------------------------- protocol handler

function ConvertTo-SyncAction {
    # Strict whitelist. Returns one of $script:Actions, or $null for anything else.
    param([AllowNull()][AllowEmptyString()][string]$Uri)
    if ([string]::IsNullOrEmpty($Uri) -or $Uri.Length -gt 64) { return $null }
    $m = [regex]::Match($Uri, '^(?i:aronium-sync):(?://)?([a-z-]+)/?$')
    if (-not $m.Success) { return $null }
    $a = $m.Groups[1].Value
    if ($script:Actions -ccontains $a) { return $a }
    return $null
}

function Invoke-ProtocolAction {
    param([Parameter(Mandatory)][hashtable]$Config, [AllowNull()][AllowEmptyString()][string]$Uri)
    $action = ConvertTo-SyncAction -Uri $Uri
    if (-not $action) {
        $safe = if ($Uri) { ($Uri -replace '[^A-Za-z0-9:/._-]', '?') } else { '' }
        if ($safe.Length -gt 64) { $safe = $safe.Substring(0, 64) }
        Write-SyncLog -Config $Config -Level WARN -Message "Ignored unknown protocol action '$safe'."
        return 'rejected'
    }
    Write-SyncLog -Config $Config -Message "Toast button: $action"
    switch ($action) {
        'update-now' { [void](Invoke-UpdateNow -Config $Config) }
        'later' { Set-LaterAction -Config $Config }
        'takeover' { [void](Invoke-Takeover -Config $Config) }
        'restart-aronium' { [void](Invoke-RestartAronium -Config $Config) }
        'restart-later' { Set-RtLater -Config $Config }
    }
    return $action
}

# ---------------------------------------------------------------- install helpers (tasks, protocol)

function Get-PowerShellExe { return (Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe') }

function Get-ScriptCommand {
    # How a task or link runs one of our scripts. With rt\arsync-run.exe in the install (v1.1.8+)
    # it starts PowerShell with no window at all; powershell.exe -WindowStyle Hidden still flashes
    # a console or Windows Terminal for a moment.
    param([Parameter(Mandatory)][string]$ScriptPath)
    $launcher = Join-Path (Split-Path -Parent $ScriptPath) 'rt\arsync-run.exe'
    if (Test-Path -LiteralPath $launcher) { return @{ Exe = $launcher; Args = ('"{0}"' -f $ScriptPath) } }
    return @{ Exe = (Get-PowerShellExe); Args = ('-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File "{0}"' -f $ScriptPath) }
}
function Get-ProtocolCommand {
    param([Parameter(Mandatory)][string]$HandlerScript)
    $run = Get-ScriptCommand -ScriptPath $HandlerScript
    return ('"{0}" {1} "%1"' -f $run.Exe, $run.Args)
}

function Register-SyncProtocol {
    param([Parameter(Mandatory)][string]$HandlerScript)
    $key = 'HKCU:\Software\Classes\aronium-sync'
    New-Item -Path $key -Force | Out-Null
    Set-ItemProperty -Path $key -Name '(default)' -Value 'URL:Aronium Sync'
    Set-ItemProperty -Path $key -Name 'URL Protocol' -Value ''
    New-Item -Path "$key\shell\open\command" -Force | Out-Null
    Set-ItemProperty -Path "$key\shell\open\command" -Name '(default)' -Value (Get-ProtocolCommand -HandlerScript $HandlerScript)
}

function Unregister-SyncProtocol {
    $key = 'HKCU:\Software\Classes\aronium-sync'
    if (Test-Path $key) { Remove-Item -Path $key -Recurse -Force }
}

$script:TaskNames = @{ seller = 'AroniumSync Publish'; reader = 'AroniumSync Check' }

function Get-SyncTaskXml {
    # Task Scheduler XML: runs as the logged-on user, only when logged on (InteractiveToken),
    # so toasts can show. Seller: every 15 min + at logon + at shutdown/restart (event 1074).
    # Reader: every 5 min + at logon.
    param(
        [Parameter(Mandatory)][ValidateSet('seller', 'reader')][string]$Role,
        [Parameter(Mandatory)][string]$ScriptPath,
        [Parameter(Mandatory)][string]$UserId,
        [datetime]$Start = (Get-Date).Date,
        [switch]$NoEventTrigger
    )
    $esc = { param($s) [System.Security.SecurityElement]::Escape([string]$s) }
    $interval = if ($Role -eq 'seller') { 'PT15M' } else { 'PT5M' }
    $startStr = $Start.ToString('yyyy-MM-ddTHH:mm:ss', [Globalization.CultureInfo]::InvariantCulture)
    # The seller waits 3 min after logon so OneDrive can bring down writer.json / latest.json first.
    $logonDelay = if ($Role -eq 'seller') { '<Delay>PT3M</Delay>' } else { '' }
    $triggers = @"
    <TimeTrigger>
      <Repetition><Interval>$interval</Interval><StopAtDurationEnd>false</StopAtDurationEnd></Repetition>
      <StartBoundary>$startStr</StartBoundary>
      <Enabled>true</Enabled>
    </TimeTrigger>
    <LogonTrigger><Enabled>true</Enabled><UserId>$(& $esc $UserId)</UserId>$logonDelay</LogonTrigger>
"@
    if ($Role -eq 'seller' -and -not $NoEventTrigger) {
        $query = '<QueryList><Query Id="0" Path="System"><Select Path="System">*[System[Provider[@Name=''User32''] and EventID=1074]]</Select></Query></QueryList>'
        $triggers += @"

    <EventTrigger><Enabled>true</Enabled><Subscription>$(& $esc $query)</Subscription></EventTrigger>
"@
    }
    $run = Get-ScriptCommand -ScriptPath $ScriptPath
    $cmdArgs = $run.Args
    return @"
<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Aronium Sync ($Role)</Description></RegistrationInfo>
  <Triggers>
$triggers
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>$(& $esc $UserId)</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <ExecutionTimeLimit>PT10M</ExecutionTimeLimit>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>$(& $esc $run.Exe)</Command>
      <Arguments>$(& $esc $cmdArgs)</Arguments>
    </Exec>
  </Actions>
</Task>
"@
}

function Register-SyncTasks {
    # Registers the task for this role and removes the other role's task.
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][ValidateSet('seller', 'reader')][string]$Role)
    $appDir = Split-Path -Parent $Config.configPath
    $script = if ($Role -eq 'seller') { Join-Path $appDir 'publish.ps1' } else { Join-Path $appDir 'check.ps1' }
    $user = '{0}\{1}' -f $env:USERDOMAIN, $env:USERNAME
    $other = if ($Role -eq 'seller') { 'reader' } else { 'seller' }
    Unregister-ScheduledTask -TaskName $script:TaskNames[$other] -Confirm:$false -ErrorAction SilentlyContinue
    if ($Role -eq 'reader' -and (Test-RtActive -Config $Config)) {
        # Real-time sync owns pos.db here: the 5-minute restore check has nothing to do.
        Unregister-ScheduledTask -TaskName $script:TaskNames['reader'] -Confirm:$false -ErrorAction SilentlyContinue
        return
    }
    $xml = Get-SyncTaskXml -Role $Role -ScriptPath $script -UserId $user
    try {
        Register-ScheduledTask -TaskName $script:TaskNames[$Role] -Xml $xml -Force -ErrorAction Stop | Out-Null
    } catch {
        if ($Role -ne 'seller') { throw }
        # The shutdown (event 1074) trigger is a nice-to-have; register without it if Windows refuses.
        Write-SyncLog -Config $Config -Level WARN -Message ('Shutdown trigger refused (' + $_.Exception.Message + '); publishing every 15 min and at logon only.')
        $xml = Get-SyncTaskXml -Role $Role -ScriptPath $script -UserId $user -NoEventTrigger
        Register-ScheduledTask -TaskName $script:TaskNames[$Role] -Xml $xml -Force -ErrorAction Stop | Out-Null
    }
}

function Unregister-SyncTasks {
    foreach ($n in $script:TaskNames.Values) { Unregister-ScheduledTask -TaskName $n -Confirm:$false -ErrorAction SilentlyContinue }
}

function Set-SyncShortcuts {
    # Desktop icons: Clear pause on both laptops, Take over on the viewing laptop only.
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][ValidateSet('seller', 'reader')][string]$Role)
    $appDir = Split-Path -Parent $Config.configPath
    $desk = [Environment]::GetFolderPath('Desktop')
    $wsh = New-Object -ComObject WScript.Shell
    $want = @(@{ Name = 'Aronium Sync - Clear pause'; Script = 'clear-pause.ps1' })
    if ($Role -eq 'reader') { $want += @{ Name = 'Aronium Sync - Take over'; Script = 'takeover.ps1' } }
    else {
        $old = Join-Path $desk 'Aronium Sync - Take over.lnk'
        if (Test-Path -LiteralPath $old) { Remove-Item -LiteralPath $old -Force }
    }
    foreach ($s in $want) {
        $lnk = $wsh.CreateShortcut((Join-Path $desk ($s.Name + '.lnk')))
        $lnk.TargetPath = Get-PowerShellExe
        $lnk.Arguments = '-NoProfile -ExecutionPolicy Bypass -File "{0}"' -f (Join-Path $appDir $s.Script)
        $lnk.WorkingDirectory = $appDir
        $lnk.Save()
    }
}

function Set-SyncRole {
    # Switches this laptop between seller and reader in place (no uninstall, no downloads).
    # Returns @{ Status = 'reader' | 'seller' | 'already' | 'refused' | 'busy'; Message = text }.
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [Parameter(Mandatory)][ValidateSet('seller', 'reader')][string]$Role,
        [switch]$Force,
        [datetime]$Now = (Get-Date),
        [string]$HostName = $env:COMPUTERNAME
    )
    $share = Get-SharePaths -Config $Config
    $writer = Read-JsonFile $share.WriterJson
    if ($Role -eq 'seller' -and $Config.role -eq 'seller' -and $writer -and $writer.host -eq $HostName) {
        return @{ Status = 'already'; Message = 'This laptop is already the selling laptop.' }
    }
    if ($Role -eq 'reader' -and $Config.role -eq 'reader') {
        return @{ Status = 'already'; Message = 'This laptop is already the viewing laptop.' }
    }
    if ($Role -eq 'seller' -and -not $Force) {
        $block = Get-SellerSwitchBlock -Config $Config -HostName $HostName
        if ($block) { return @{ Status = 'refused'; Message = $block } }
        if ($writer -and $writer.host -and $writer.host -ne $HostName) {
            return @{ Status = 'refused'; Message = ("OneDrive says {0} is the selling laptop. Use Take over if it is down, or -Force if you are sure." -f $writer.host) }
        }
    }
    $mutex = Get-SyncMutex -Config $Config -WaitSeconds 60
    if (-not $mutex) { return @{ Status = 'busy'; Message = 'Another sync step is running. Try again in a minute.' } }
    try {
        if ($Role -eq 'seller') { Set-WriterClaim -Config $Config -Now $Now -HostName $HostName }
        else {
            # Whatever is in pos.db now is not "sales made here": the next check loads the seller's copy
            # (the current file is kept in backups).
            Set-BaselineStamp -Config $Config -Now $Now
        }
        Set-SyncConfigRole -Config $Config -Role $Role
        Register-SyncTasks -Config $Config -Role $Role
        Set-SyncShortcuts -Config $Config -Role $Role
        Write-SyncLog -Config $Config -Message "Role changed to $Role with set-role."
    } finally { Exit-SyncMutex $mutex }
    if ($Role -eq 'seller') {
        [void](Invoke-Publish -Config $Config -Now $Now -HostName $HostName)
        return @{ Status = 'seller'; Message = 'This laptop is now the selling laptop.' }
    }
    return @{ Status = 'reader'; Message = 'This laptop is now the viewing laptop. It loads the selling laptop''s copy within 5 minutes.' }
}

# ---------------------------------------------------------------- sqlite3.exe download (pinned)

# sqlite.org publishes SHA3-256, which .NET Framework / PowerShell 5.1 cannot compute.
# So the version is pinned and its SHA-256 recorded here. The SHA3-256 published on
# sqlite.org/download.html (e171f399...ab987) was checked when this pin was set (2026-11-26).
$script:SqliteZipUrl = 'https://www.sqlite.org/2026/sqlite-tools-win-x64-3540100.zip'
$script:SqliteZipSha256 = 'fb20997ade5583a5fbf1e36db7bc3c82c9416b3f314f16961e1572aa4e49487d'

function Install-PinnedSqlite {
    param([Parameter(Mandatory)][string]$DestinationDir)
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $work = Join-Path $env:TEMP ('aronium-sync-dl-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Force -Path $work | Out-Null
    try {
        $zip = Join-Path $work 'sqlite-tools.zip'
        $old = $ProgressPreference; $ProgressPreference = 'SilentlyContinue'
        try { Invoke-WebRequest -Uri $script:SqliteZipUrl -OutFile $zip -UseBasicParsing } finally { $ProgressPreference = $old }
        $got = Get-FileSha256 $zip
        if ($got -ne $script:SqliteZipSha256) { throw "sqlite download hash mismatch (got $got). Not installing it." }
        Expand-Archive -LiteralPath $zip -DestinationPath (Join-Path $work 'x') -Force
        if (-not (Test-Path -LiteralPath $DestinationDir)) { New-Item -ItemType Directory -Force -Path $DestinationDir | Out-Null }
        Copy-Item -LiteralPath (Join-Path $work 'x\sqlite3.exe') -Destination (Join-Path $DestinationDir 'sqlite3.exe') -Force
    } finally {
        Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
    }
}

# ---------------------------------------------------------------- self-update from GitHub Releases
#
# Clients have no git. update.ps1 asks the GitHub Releases API for the latest published release
# (drafts and plain pushes never show up there), downloads ar-sync-<tag>.zip and its .sha256,
# checks the hash, stages and checks the package, then copies it over the install folder.
# Only files that are in the package are touched, so config.json, state\, backups\, bin\,
# sync.log and SYNC-PAUSED.txt are never overwritten. Any failure after the copy rolls back.

$script:UpdateRepo = 'huenique/ar-sync'
# release-assets.githubusercontent.com is where GitHub now redirects release downloads.
$script:UpdateHosts = @('api.github.com', 'github.com', 'objects.githubusercontent.com', 'release-assets.githubusercontent.com')
$script:UpdateTaskName = 'AroniumSync Update'
$script:VersionPattern = '^v\d+\.\d+\.\d+$'
$script:ReleaseRequired = @('AroniumSync.psm1', 'update.ps1', 'publish.ps1', 'check.ps1', 'VERSION')

function Test-UpdateUrl {
    # Only HTTPS on the default port, only GitHub's own hosts.
    param([AllowNull()][AllowEmptyString()][string]$Url)
    $u = $null
    if ([string]::IsNullOrEmpty($Url) -or -not [Uri]::TryCreate($Url, [UriKind]::Absolute, [ref]$u)) { return $false }
    return ($u.Scheme -eq 'https' -and $u.IsDefaultPort -and $script:UpdateHosts -contains $u.Host.ToLowerInvariant())
}

function Invoke-UpdateHttp {
    # GET with redirects followed by hand, so every hop is checked against Test-UpdateUrl.
    # Returns the body as text, or writes it to OutFile.
    param([Parameter(Mandatory)][string]$Url, [string]$OutFile)
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $next = $Url
    for ($hop = 0; $hop -lt 6; $hop++) {
        if (-not (Test-UpdateUrl $next)) { throw "Refusing to download from $next (only GitHub over HTTPS)" }
        $req = [Net.HttpWebRequest]::Create($next)
        $req.AllowAutoRedirect = $false
        $req.UserAgent = 'ar-sync-updater'
        $req.Accept = $(if ($OutFile) { 'application/octet-stream' } else { 'application/vnd.github+json' })
        $req.Timeout = 60000
        $resp = $null
        try { $resp = $req.GetResponse() } catch {
            $e = $_.Exception
            while ($e.InnerException -and -not ($e -is [Net.WebException])) { $e = $e.InnerException }
            if ($e -is [Net.WebException] -and $e.Response) { $resp = $e.Response } else { throw }
        }
        $code = [int]$resp.StatusCode
        if ($code -ge 300 -and $code -lt 400) {
            $loc = $resp.Headers['Location']
            $resp.Close()
            if (-not $loc) { throw "Redirect without a Location from $next" }
            $next = ([Uri]::new([Uri]$next, $loc)).AbsoluteUri
            continue
        }
        try {
            if ($code -ne 200) { throw "HTTP $code from $next" }
            $stream = $resp.GetResponseStream()
            if ($OutFile) {
                $fs = [IO.File]::Create($OutFile)
                try { $stream.CopyTo($fs) } finally { $fs.Dispose() }
                return
            }
            $reader = New-Object IO.StreamReader($stream, [Text.Encoding]::UTF8)
            return $reader.ReadToEnd()
        } finally { $resp.Close() }
    }
    throw "Too many redirects from $Url"
}

function Invoke-UpdateApi {
    param([Parameter(Mandatory)][string]$Url)
    return ((Invoke-UpdateHttp -Url $Url) | ConvertFrom-Json)
}

function Invoke-UpdateDownload {
    param([Parameter(Mandatory)][string]$Url, [Parameter(Mandatory)][string]$OutFile)
    Invoke-UpdateHttp -Url $Url -OutFile $OutFile
}

function Get-UpdateRelease {
    # The latest published release, or the one with this tag.
    param([string]$Version)
    $base = 'https://api.github.com/repos/' + $script:UpdateRepo + '/releases/'
    if ($Version) { return (Invoke-UpdateApi -Url ($base + 'tags/' + $Version)) }
    return (Invoke-UpdateApi -Url ($base + 'latest'))
}

function ConvertTo-SyncVersion {
    param([Parameter(Mandatory)][string]$Tag)
    if ($Tag -notmatch $script:VersionPattern) { throw "'$Tag' is not a version like v1.2.3" }
    return [version]$Tag.Substring(1)
}

function Get-InstalledVersion {
    # Installs from before the updater have no VERSION file: treat them as v0.0.0.
    param([Parameter(Mandatory)][string]$AppDir)
    $p = Join-Path $AppDir 'VERSION'
    if (-not (Test-Path -LiteralPath $p)) { return 'v0.0.0' }
    $v = ([IO.File]::ReadAllText($p)).Trim()
    if ($v -notmatch $script:VersionPattern) { return 'v0.0.0' }
    return $v
}

function Assert-ReleaseFiles {
    # Throws if a package (or a release being built) would carry shop data or per-laptop files.
    param([Parameter(Mandatory)][AllowEmptyCollection()][string[]]$Paths)
    $bad = @()
    foreach ($p in $Paths) {
        $n = $p.Replace('\', '/').TrimStart('./')
        $leaf = ($n -split '/')[-1]
        $top = ($n -split '/')[0]
        if ($leaf -like '*.db' -or $leaf -like '*.db-*' -or $leaf -like '*.bak' -or $leaf -like '*.log' -or $leaf -eq 'config.json' -or
            $leaf -eq 'SYNC-PAUSED.txt' -or @('fixtures', 'state', 'backups', 'bin', 'update-backup') -contains $top) { $bad += $p }
    }
    if ($bad.Count -gt 0) { throw ('Refusing to package: ' + ($bad -join ', ')) }
}

function Invoke-PowerShellChild {
    # Runs a script in a fresh Windows PowerShell, so a staged module can be loaded without
    # touching the one this process is running. Returns @{ Code; Out }.
    param([Parameter(Mandatory)][string]$Script)
    $enc = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($Script))
    $out = & (Get-PowerShellExe) -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand $enc 2>&1
    return @{ Code = $LASTEXITCODE; Out = @($out | ForEach-Object { [string]$_ }) }
}

function ConvertTo-PsQuoted {
    param([Parameter(Mandatory)][string]$Value)
    return "'" + $Value.Replace("'", "''") + "'"
}

function Get-SyncDefinitionHash {
    # Hash of what install registers (role task, update task, toast link). If an update changes
    # it, the update re-registers them; otherwise it leaves Task Scheduler and the registry alone.
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$AppDir)
    $user = '{0}\{1}' -f $env:USERDOMAIN, $env:USERNAME
    $fixed = [datetime]'2000-01-01'
    $script = if ($Config.role -eq 'seller') { Join-Path $AppDir 'publish.ps1' } else { Join-Path $AppDir 'check.ps1' }
    $s = (Get-SyncTaskXml -Role $Config.role -ScriptPath $script -UserId $user -Start $fixed) + "`n" + "rt=$(Test-RtActive -Config $Config)`n" +
    (Get-ProtocolCommand -HandlerScript (Join-Path $AppDir 'protocol-handler.ps1')) + "`n" +
    (Get-UpdateTaskXml -ScriptPath (Join-Path $AppDir 'update.ps1') -UserId $user -Start $fixed) + "`n" +
    (Get-RtTaskXml -ScriptPath (Join-Path $AppDir 'rt-run.ps1') -UserId $user -Start $fixed)
    $sha = [Security.Cryptography.SHA256]::Create()
    try { return ([BitConverter]::ToString($sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($s))) -replace '-', '').ToLowerInvariant() }
    finally { $sha.Dispose() }
}

function Test-ModuleImport {
    # Imports the module at Path in a child PowerShell. With ConfigPath/AppDir, also returns that
    # module's definition hash; otherwise returns 'ok'. Throws if the module will not load.
    param([Parameter(Mandatory)][string]$ModulePath, [string]$ConfigPath, [string]$AppDir)
    $body = "Import-Module $(ConvertTo-PsQuoted $ModulePath) -Force -ErrorAction Stop`n"
    if ($ConfigPath) {
        $body += "`$c = Get-SyncConfig -Path $(ConvertTo-PsQuoted $ConfigPath)`n"
        $body += "Write-Output ('DEFS=' + (Get-SyncDefinitionHash -Config `$c -AppDir $(ConvertTo-PsQuoted $AppDir)))`n"
    } else { $body += "Write-Output 'DEFS=ok'`n" }
    $script = "`$ErrorActionPreference = 'Stop'`ntry {`n$body exit 0`n} catch { [Console]::Error.WriteLine(`$_.Exception.Message); exit 1 }"
    $r = Invoke-PowerShellChild -Script $script
    $line = @($r.Out | Where-Object { $_ -like 'DEFS=*' } | Select-Object -Last 1)
    if ($r.Code -ne 0 -or $line.Count -eq 0) { throw ('Module does not load: ' + (($r.Out -join ' ') -replace '\s+', ' ').Trim()) }
    return $line[0].Substring(5)
}

function Get-NormalPath {
    # Full, long-form path without a trailing slash. .NET Framework's GetFullPath also expands
    # 8.3 short names (C:\Users\M8F8E~1.OFL -> C:\Users\M.O FLORES CONS) for parts that exist.
    param([Parameter(Mandatory)][string]$Path)
    $full = [IO.Path]::GetFullPath($Path)
    if ($full.Length -gt 3) { $full = $full.TrimEnd('\') }
    return $full
}

function Get-RelativeFilePath {
    # Path of File relative to Root, whichever of them is in short (8.3) or long form.
    param([Parameter(Mandatory)][string]$Root, [Parameter(Mandatory)][string]$Path)
    $r = Get-NormalPath $Root
    $p = Get-NormalPath $Path
    $prefix = $r.TrimEnd('\') + '\'
    if (-not $p.StartsWith($prefix, [StringComparison]::OrdinalIgnoreCase)) { throw "'$Path' is not under '$Root'" }
    return $p.Substring($prefix.Length)
}

function Get-TreeFiles {
    # Every file under Root as @{ Rel; Full }. Relative paths are built from the entry names
    # while walking the tree, so they never depend on how Root itself was spelled.
    param([Parameter(Mandatory)][string]$Root)
    $rootFull = Get-NormalPath $Root
    $out = New-Object System.Collections.Generic.List[object]
    $walk = {
        param([string]$Dir, [string]$Rel)
        foreach ($f in [IO.Directory]::GetFiles($Dir)) {
            $name = [IO.Path]::GetFileName($f)
            $r = $(if ($Rel) { Join-Path $Rel $name } else { $name })
            $out.Add([pscustomobject]@{ Rel = $r; Full = (Join-Path $Dir $name) })
        }
        foreach ($d in [IO.Directory]::GetDirectories($Dir)) {
            $name = [IO.Path]::GetFileName($d)
            & $walk (Join-Path $Dir $name) $(if ($Rel) { Join-Path $Rel $name } else { $name })
        }
    }
    & $walk $rootFull ''
    return $out.ToArray()
}

function Test-UpdatePackage {
    # Checks an unpacked release before it goes anywhere near the install folder.
    param([Parameter(Mandatory)][string]$Dir, [Parameter(Mandatory)][string]$ExpectedVersion, [string]$ConfigPath, [string]$AppDir)
    $root = Get-NormalPath $Dir
    $tree = @(Get-TreeFiles -Root $root)
    Assert-ReleaseFiles -Paths @($tree | ForEach-Object { $_.Rel })
    $files = @($tree | ForEach-Object { Get-Item -LiteralPath $_.Full })
    foreach ($f in $script:ReleaseRequired) {
        if (-not (Test-Path -LiteralPath (Join-Path $root $f))) { throw "Package is missing $f" }
    }
    if ((Get-InstalledVersion -AppDir $root) -ne $ExpectedVersion) { throw "Package VERSION does not say $ExpectedVersion" }
    foreach ($f in @($files | Where-Object { $_.Extension -in @('.ps1', '.psm1') })) {
        $errs = $null
        [void][Management.Automation.Language.Parser]::ParseFile($f.FullName, [ref]$null, [ref]$errs)
        if (@($errs).Count -gt 0) { throw ("{0} does not parse: {1}" -f $f.Name, $errs[0].Message) }
    }
    return (Test-ModuleImport -ModulePath (Join-Path $root 'AroniumSync.psm1') -ConfigPath $ConfigPath -AppDir $AppDir)
}

function Copy-FileReplacing {
    # Copies Src over Dest. A program that is running (rt\arsync-run.exe runs the update task itself,
    # and the real-time supervisor) can't be overwritten, but Windows lets it be renamed: move it
    # aside as Dest.old-<id> and copy the new file in. Remove-StaleUpdateFiles deletes those later.
    param([Parameter(Mandatory)][string]$Src, [Parameter(Mandatory)][string]$Dest)
    try {
        Copy-Item -LiteralPath $Src -Destination $Dest -Force -ErrorAction Stop
    } catch [System.IO.IOException] {
        if (-not (Test-Path -LiteralPath $Dest)) { throw }
        $aside = $Dest + '.old-' + [guid]::NewGuid().ToString('N').Substring(0, 8)
        [IO.File]::Move($Dest, $aside)
        Copy-Item -LiteralPath $Src -Destination $Dest -Force -ErrorAction Stop
    }
}

function Remove-StaleUpdateFiles {
    # Deletes files an earlier update moved aside (*.old-<id>); ones still running stay until next time.
    param([Parameter(Mandatory)][string]$AppDir)
    Get-ChildItem -LiteralPath $AppDir -Recurse -File -Filter '*.old-*' -ErrorAction SilentlyContinue |
        Where-Object { $_.Name -match '\.old-[0-9a-f]{8}$' } |
        ForEach-Object { Remove-Item -LiteralPath $_.FullName -Force -ErrorAction SilentlyContinue }
}

function Copy-PackageIntoInstall {
    # Copies every package file into AppDir. Before overwriting, saves the old file in BackupDir;
    # files that did not exist yet are listed in BackupDir\added.txt so a rollback can remove them.
    param([Parameter(Mandatory)][string]$Stage, [Parameter(Mandatory)][string]$AppDir, [Parameter(Mandatory)][string]$BackupDir)
    $AppDir = Get-NormalPath $AppDir
    $BackupDir = Get-NormalPath $BackupDir
    $added = New-Object System.Collections.Generic.List[string]
    $addedPath = Join-Path $BackupDir 'added.txt'
    foreach ($f in @(Get-TreeFiles -Root $Stage)) {
        $rel = $f.Rel
        $dest = Join-Path $AppDir $rel
        $destDir = Split-Path -Parent $dest
        if (-not (Test-Path -LiteralPath $destDir)) { New-Item -ItemType Directory -Force -Path $destDir | Out-Null }
        if (Test-Path -LiteralPath $dest) {
            $bak = Join-Path (Join-Path $BackupDir 'files') $rel
            $bakDir = Split-Path -Parent $bak
            if (-not (Test-Path -LiteralPath $bakDir)) { New-Item -ItemType Directory -Force -Path $bakDir | Out-Null }
            Copy-Item -LiteralPath $dest -Destination $bak -Force
        } else {
            $added.Add($rel)
            [IO.File]::WriteAllLines($addedPath, $added.ToArray())
        }
        Copy-FileReplacing -Src $f.Full -Dest $dest
        Unblock-File -LiteralPath $dest -ErrorAction SilentlyContinue
    }
}

function Restore-InstallFromBackup {
    param([Parameter(Mandatory)][string]$AppDir, [Parameter(Mandatory)][string]$BackupDir)
    $AppDir = Get-NormalPath $AppDir
    $files = Join-Path (Get-NormalPath $BackupDir) 'files'
    if (Test-Path -LiteralPath $files) {
        foreach ($f in @(Get-TreeFiles -Root $files)) {
            Copy-FileReplacing -Src $f.Full -Dest (Join-Path $AppDir $f.Rel)
        }
    }
    $addedPath = Join-Path $BackupDir 'added.txt'
    if (Test-Path -LiteralPath $addedPath) {
        foreach ($rel in [IO.File]::ReadAllLines($addedPath)) {
            if (-not $rel) { continue }
            $p = Join-Path $AppDir $rel
            if (Test-Path -LiteralPath $p) { Remove-Item -LiteralPath $p -Force }
        }
    }
}

function Update-SyncRegistrations {
    # Re-registers the role task, the update task and the toast link using the NEW module,
    # in a child PowerShell (this process still has the old module loaded).
    param([Parameter(Mandatory)][hashtable]$Config, [Parameter(Mandatory)][string]$AppDir)
    $psm = Join-Path $AppDir 'AroniumSync.psm1'
    $script = "`$ErrorActionPreference = 'Stop'`ntry {`nImport-Module $(ConvertTo-PsQuoted $psm) -Force`n" +
    "`$c = Get-SyncConfig -Path $(ConvertTo-PsQuoted $Config.configPath)`n" +
    "Register-SyncProtocol -HandlerScript $(ConvertTo-PsQuoted (Join-Path $AppDir 'protocol-handler.ps1'))`n" +
    "Register-SyncTasks -Config `$c -Role `$c.role`nRegister-UpdateTask -Config `$c`n[void](Register-RtTask -Config `$c)`nexit 0`n" +
    "} catch { [Console]::Error.WriteLine(`$_.Exception.Message); exit 1 }"
    $r = Invoke-PowerShellChild -Script $script
    if ($r.Code -ne 0) { throw ('Re-registering tasks failed: ' + (($r.Out -join ' ') -replace '\s+', ' ').Trim()) }
}

function Invoke-SelfUpdate {
    # Returns 'updated' | 'up-to-date' | 'disabled' | 'pinned' | 'busy' | 'failed'.
    param(
        [Parameter(Mandatory)][hashtable]$Config,
        [string]$AppDir,
        [string]$Version,
        [switch]$Unpin,
        [int]$MutexWaitSeconds = 60
    )
    if (-not $AppDir) { $AppDir = Split-Path -Parent $Config.configPath }
    $AppDir = Get-NormalPath $AppDir   # long form: user folders with spaces get 8.3 short names
    if ($Version -and $Version -notmatch $script:VersionPattern) {
        Write-SyncLog -Config $Config -Level ERROR -Message "Update: '$Version' is not a version like v1.2.3."
        return 'failed'
    }
    $state = Get-SyncState -Config $Config
    if (-not $Version -and -not $Unpin) {
        if ($Config.ContainsKey('autoUpdate') -and $Config.autoUpdate -eq $false) {
            Write-SyncLog -Config $Config -Message 'Update: autoUpdate is off in config.json; not checking.'
            return 'disabled'
        }
        if ($state.updatePin) {
            Write-SyncLog -Config $Config -Message "Update: pinned to $($state.updatePin); not checking. Run update.ps1 -Unpin to follow new releases."
            return 'pinned'
        }
    }
    $mutex = Get-SyncMutex -Config $Config -WaitSeconds $MutexWaitSeconds
    if (-not $mutex) { Write-SyncLog -Config $Config -Message 'Update skipped: a sync step is running.'; return 'busy' }
    Remove-StaleUpdateFiles -AppDir $AppDir
    $work = $null
    $backup = Join-Path $AppDir 'update-backup'
    $copied = $false
    $registered = $false
    $tag = $(if ($Version) { $Version } else { 'latest' })
    try {
        $installed = Get-InstalledVersion -AppDir $AppDir
        $rel = Get-UpdateRelease -Version $Version
        $tag = [string]$rel.tag_name
        if ($tag -notmatch $script:VersionPattern) { throw "release tag '$tag' is not a version like v1.2.3" }
        if ($Version -and $tag -ne $Version) { throw "asked for $Version but GitHub returned $tag" }
        $cmp = (ConvertTo-SyncVersion $tag).CompareTo((ConvertTo-SyncVersion $installed))
        if (($Version -and $cmp -eq 0) -or (-not $Version -and $cmp -le 0)) {
            $state = Get-SyncState -Config $Config
            $state.updatePin = $(if ($Version) { $Version } else { $null })
            Save-SyncState -Config $Config -State $state
            Write-SyncLog -Config $Config -Message "Update: $installed is installed; release $tag is not newer. Nothing to do."
            return 'up-to-date'
        }

        $zipName = "ar-sync-$tag.zip"
        $zipAsset = @($rel.assets | Where-Object { $_.name -eq $zipName }) | Select-Object -First 1
        $shaAsset = @($rel.assets | Where-Object { $_.name -eq "$zipName.sha256" }) | Select-Object -First 1
        if (-not $zipAsset -or -not $shaAsset) { throw "release $tag is missing $zipName or $zipName.sha256" }
        foreach ($a in @($zipAsset, $shaAsset)) {
            if (-not (Test-UpdateUrl ([string]$a.browser_download_url))) { throw "refusing download from $($a.browser_download_url)" }
        }

        $work = Join-Path (Get-NormalPath $env:TEMP) ('ar-sync-update-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Force -Path $work | Out-Null
        $zip = Join-Path $work $zipName
        $shaFile = $zip + '.sha256'
        Invoke-UpdateDownload -Url ([string]$zipAsset.browser_download_url) -OutFile $zip
        Invoke-UpdateDownload -Url ([string]$shaAsset.browser_download_url) -OutFile $shaFile
        if (-not (Test-Path -LiteralPath $zip) -or -not (Test-Path -LiteralPath $shaFile)) { throw 'download did not produce both files' }
        $expected = (([IO.File]::ReadAllText($shaFile).Trim() -split '\s+')[0]).ToLowerInvariant()
        if ($expected -notmatch '^[0-9a-f]{64}$') { throw "$zipName.sha256 does not hold a SHA-256 hash" }
        if ((Get-FileSha256 $zip) -ne $expected) { throw "hash mismatch on $zipName; not installing it" }

        $stage = Join-Path $work 'stage'
        Expand-Archive -LiteralPath $zip -DestinationPath $stage -Force
        $newDefs = Test-UpdatePackage -Dir $stage -ExpectedVersion $tag -ConfigPath $Config.configPath -AppDir $AppDir
        $oldDefs = Get-SyncDefinitionHash -Config $Config -AppDir $AppDir

        if (Test-Path -LiteralPath $backup) { Remove-Item -LiteralPath $backup -Recurse -Force }
        New-Item -ItemType Directory -Force -Path $backup | Out-Null
        $copied = $true
        Copy-PackageIntoInstall -Stage $stage -AppDir $AppDir -BackupDir $backup
        if ((Get-InstalledVersion -AppDir $AppDir) -ne $tag) { throw 'VERSION in the install folder does not match after copying' }
        [void](Test-ModuleImport -ModulePath (Join-Path $AppDir 'AroniumSync.psm1'))
        if ($newDefs -ne $oldDefs) {
            $registered = $true
            Update-SyncRegistrations -Config $Config -AppDir $AppDir
            Write-SyncLog -Config $Config -Message 'Update: task or link definitions changed; re-registered them.'
        }

        $state = Get-SyncState -Config $Config
        $state.updatePin = $(if ($Version) { $Version } else { $null })
        Save-SyncState -Config $Config -State $state
        Write-SyncLog -Config $Config -Message "Update: $installed -> $tag installed."
        Show-SyncToast -Config $Config -Kind 'tool-update' -Text "Sync tool updated to $tag."
        return 'updated'
    } catch {
        $reason = $_.Exception.Message
        if ($copied) {
            try {
                Restore-InstallFromBackup -AppDir $AppDir -BackupDir $backup
                if ($registered) {
                    Register-SyncProtocol -HandlerScript (Join-Path $AppDir 'protocol-handler.ps1')
                    Register-SyncTasks -Config $Config -Role $Config.role
                    Register-UpdateTask -Config $Config
                }
                $reason += ' Rolled back to the previous version.'
            } catch { $reason += ' ROLLBACK FAILED: ' + $_.Exception.Message }
        }
        Write-SyncLog -Config $Config -Level ERROR -Message "Update to $tag failed: $reason"
        Show-SyncToast -Config $Config -Kind 'tool-update' -Text "Sync tool update to $tag failed: $reason"
        return 'failed'
    } finally {
        if ($work -and (Test-Path -LiteralPath $work)) { Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue }
        Exit-SyncMutex $mutex
    }
}

function Start-UpdateCheck {
    # Starts update.ps1 in its own windowless process and returns at once. Never in-process: an
    # update replaces this module and the supervisor's own files. update.ps1 never closes Aronium;
    # the sidecar swap after it is the same as at logon. Run hourly by rt-run.ps1, so any time a
    # laptop is on counts (the Update task's 03:00 and logon triggers miss laptops that sleep).
    param([Parameter(Mandatory)][string]$AppDir)
    $run = Get-ScriptCommand -ScriptPath (Join-Path $AppDir 'update.ps1')
    return (Start-Process -FilePath $run.Exe -ArgumentList $run.Args -WorkingDirectory $AppDir -WindowStyle Hidden -PassThru)
}

function Get-UpdateTaskXml {
    # Daily at 03:00 (or as soon as the laptop is on after that) and 10 minutes after logon.
    param([Parameter(Mandatory)][string]$ScriptPath, [Parameter(Mandatory)][string]$UserId, [datetime]$Start = (Get-Date).Date)
    $esc = { param($s) [System.Security.SecurityElement]::Escape([string]$s) }
    $startStr = $Start.Date.AddHours(3).ToString('yyyy-MM-ddTHH:mm:ss', [Globalization.CultureInfo]::InvariantCulture)
    $run = Get-ScriptCommand -ScriptPath $ScriptPath
    $cmdArgs = $run.Args
    return @"
<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Aronium Sync (update from GitHub releases)</Description></RegistrationInfo>
  <Triggers>
    <CalendarTrigger>
      <StartBoundary>$startStr</StartBoundary>
      <Enabled>true</Enabled>
      <ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay>
    </CalendarTrigger>
    <LogonTrigger><Enabled>true</Enabled><UserId>$(& $esc $UserId)</UserId><Delay>PT10M</Delay></LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>$(& $esc $UserId)</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>true</RunOnlyIfNetworkAvailable>
    <ExecutionTimeLimit>PT30M</ExecutionTimeLimit>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>$(& $esc $run.Exe)</Command>
      <Arguments>$(& $esc $cmdArgs)</Arguments>
    </Exec>
  </Actions>
</Task>
"@
}

function Register-UpdateTask {
    param([Parameter(Mandatory)][hashtable]$Config)
    $appDir = Split-Path -Parent $Config.configPath
    $user = '{0}\{1}' -f $env:USERDOMAIN, $env:USERNAME
    $xml = Get-UpdateTaskXml -ScriptPath (Join-Path $appDir 'update.ps1') -UserId $user
    Register-ScheduledTask -TaskName $script:UpdateTaskName -Xml $xml -Force -ErrorAction Stop | Out-Null
}

function New-ReleasePackage {
    # Builds ar-sync-<tag>.zip (files at the zip root) and ar-sync-<tag>.zip.sha256 in OutDir.
    # Files are paths relative to Root. Returns @{ Zip; Sha256File; Hash }.
    param(
        [Parameter(Mandatory)][string]$Root,
        [Parameter(Mandatory)][string]$Version,
        [Parameter(Mandatory)][string[]]$Files,
        [Parameter(Mandatory)][string]$OutDir
    )
    if ($Version -notmatch $script:VersionPattern) { throw "'$Version' is not a version like v1.2.3" }
    Assert-ReleaseFiles -Paths $Files
    foreach ($f in $script:ReleaseRequired) { if ($Files -notcontains $f) { throw "Release must include $f" } }
    if ((Get-InstalledVersion -AppDir $Root) -ne $Version) { throw "VERSION says $(Get-InstalledVersion -AppDir $Root), not $Version" }
    if (-not (Test-Path -LiteralPath $OutDir)) { New-Item -ItemType Directory -Force -Path $OutDir | Out-Null }
    $zip = Join-Path $OutDir "ar-sync-$Version.zip"
    if (Test-Path -LiteralPath $zip) { Remove-Item -LiteralPath $zip -Force }
    Add-Type -AssemblyName System.IO.Compression, System.IO.Compression.FileSystem
    $archive = [IO.Compression.ZipFile]::Open($zip, [IO.Compression.ZipArchiveMode]::Create)
    try {
        foreach ($f in $Files) {
            $src = Join-Path $Root $f
            if (-not (Test-Path -LiteralPath $src -PathType Leaf)) { throw "Missing file: $f" }
            [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $src, $f.Replace('\', '/'))
        }
    } finally { $archive.Dispose() }
    $hash = Get-FileSha256 $zip
    $shaFile = $zip + '.sha256'
    [IO.File]::WriteAllText($shaFile, ("{0}  ar-sync-{1}.zip`n" -f $hash, $Version), (New-Object Text.UTF8Encoding $false))
    return @{ Zip = $zip; Sha256File = $shaFile; Hash = $hash }
}

# ---------------------------------------------------------------- real-time sync (arsync-rt)

$script:RtTaskName = 'AroniumSync RT'

function Get-RtConfigPath {
    param([Parameter(Mandatory)][hashtable]$Config)
    return (Join-Path (Split-Path -Parent $Config.configPath) 'rt.json')
}

function Test-RtActive {
    # True once real-time sync is set up on this laptop (rt.json exists). From then on the
    # one-way restore never runs here; going back means arsync-rt kill, then removing rt.json.
    param([Parameter(Mandatory)][hashtable]$Config)
    return (Test-Path -LiteralPath (Get-RtConfigPath -Config $Config))
}

function Get-RtGoLiveDir {
    param([Parameter(Mandatory)][hashtable]$Config)
    return (Join-Path $Config.oneDriveFolder 'rt-golive')
}

function New-RtKey {
    $b = New-Object byte[] 32
    $rng = [Security.Cryptography.RandomNumberGenerator]::Create()
    try { $rng.GetBytes($b) } finally { $rng.Dispose() }
    return (($b | ForEach-Object { $_.ToString('x2') }) -join '')
}

function Initialize-RtConfig {
    # Writes rt.json for this laptop and returns its path, or $null while it cannot yet: the
    # till waits for the key the office laptop puts in OneDrive\aronium\rt-golive\key.txt.
    # The key never leaves the two laptops and their OneDrive. settings.json in the same folder
    # may carry relayUrl; it is picked up on every start.
    param([Parameter(Mandatory)][hashtable]$Config)
    $path = Get-RtConfigPath -Config $Config
    $dir = Get-RtGoLiveDir -Config $Config
    $keyFile = Join-Path $dir 'key.txt'
    $settings = Read-JsonFile (Join-Path $dir 'settings.json')
    $old = Read-JsonFile $path
    $key = $null
    $prop = { param($o, $n) if ($o -and $o.PSObject.Properties[$n]) { [string]$o.PSObject.Properties[$n].Value } else { '' } }
    if (& $prop $old 'key') { $key = & $prop $old 'key' }
    elseif (Test-Path -LiteralPath $keyFile) { $key = ([IO.File]::ReadAllText($keyFile)).Trim() }
    elseif ($Config.role -eq 'reader') {
        if (-not (Test-Path -LiteralPath $dir)) { New-Item -ItemType Directory -Force -Path $dir | Out-Null }
        $key = New-RtKey
        Write-FileAtomic -Path $keyFile -Text $key
        Write-SyncLog -Config $Config -Message 'Real-time sync: made the shared key for the two laptops.'
    }
    if (-not $key -or $key -notmatch '^[0-9a-f]{64}$') { return $null }
    $appDir = Split-Path -Parent $Config.configPath
    $till = ($Config.role -eq 'seller')
    $rt = [ordered]@{
        node         = $(if ($till) { 'A' } else { 'B' })
        peer         = $(if ($till) { 'B' } else { 'A' })
        role         = $(if ($till) { 'till' } else { 'office' })
        dbPath       = $Config.dbPath
        listen       = '127.0.0.1:47800'
        peerUrls     = @()
        key          = $key
        shareDir     = $Config.oneDriveFolder
        aroniumImage = ([string]$Config.aroniumProcessName + '.exe')
        notifyCmd    = $(if (Test-Path -LiteralPath (Join-Path $appDir 'rt\arsync-run.exe')) { @((Join-Path $appDir 'rt\arsync-run.exe'), (Join-Path $appDir 'rt-notify.ps1')) } else { @((Get-PowerShellExe), '-NoProfile', '-ExecutionPolicy', 'Bypass', '-WindowStyle', 'Hidden', '-File', (Join-Path $appDir 'rt-notify.ps1')) })
        laterFile    = (Join-Path $Config.stateDir 'rt-later.flag')
        openHour     = [int](([string]$Config.shopHours.open).Split(':')[0])
        closeHour    = [int](([string]$Config.shopHours.close).Split(':')[0])
    }
    if (& $prop $settings 'relayUrl') { $rt['relayUrl'] = & $prop $settings 'relayUrl' }
    elseif (& $prop $old 'relayUrl') { $rt['relayUrl'] = & $prop $old 'relayUrl' }
    $json = $rt | ConvertTo-Json -Depth 4
    $cur = $(if (Test-Path -LiteralPath $path) { [IO.File]::ReadAllText($path) } else { '' })
    if ($cur -ne $json) { Write-FileAtomic -Path $path -Text $json }
    return $path
}

function Get-RtTaskXml {
    # The real-time sidecar's supervisor (rt-run.ps1): at logon, and every 15 minutes in case it
    # stopped. One instance at a time, no time limit.
    param([Parameter(Mandatory)][string]$ScriptPath, [Parameter(Mandatory)][string]$UserId, [datetime]$Start = (Get-Date).Date)
    $esc = { param($s) [System.Security.SecurityElement]::Escape([string]$s) }
    $startStr = $Start.ToString('yyyy-MM-ddTHH:mm:ss', [Globalization.CultureInfo]::InvariantCulture)
    $run = Get-ScriptCommand -ScriptPath $ScriptPath
    $cmdArgs = $run.Args
    return @"
<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Aronium Sync (real-time)</Description></RegistrationInfo>
  <Triggers>
    <TimeTrigger>
      <Repetition><Interval>PT15M</Interval><StopAtDurationEnd>false</StopAtDurationEnd></Repetition>
      <StartBoundary>$startStr</StartBoundary>
      <Enabled>true</Enabled>
    </TimeTrigger>
    <LogonTrigger><Enabled>true</Enabled><UserId>$(& $esc $UserId)</UserId></LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>$(& $esc $UserId)</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>$(& $esc $run.Exe)</Command>
      <Arguments>$(& $esc $cmdArgs)</Arguments>
    </Exec>
  </Actions>
</Task>
"@
}

function Register-RtTask {
    # Registers and starts the real-time supervisor when this install carries arsync-rt.
    param([Parameter(Mandatory)][hashtable]$Config)
    $appDir = Split-Path -Parent $Config.configPath
    if (-not (Test-Path -LiteralPath (Join-Path $appDir 'rt\arsync-rt.exe'))) { return $false }
    $user = '{0}\{1}' -f $env:USERDOMAIN, $env:USERNAME
    $xml = Get-RtTaskXml -ScriptPath (Join-Path $appDir 'rt-run.ps1') -UserId $user
    Register-ScheduledTask -TaskName $script:RtTaskName -Xml $xml -Force -ErrorAction Stop | Out-Null
    Start-ScheduledTask -TaskName $script:RtTaskName -ErrorAction SilentlyContinue
    return $true
}

function Confirm-RtTask {
    # Called by publish.ps1 and check.ps1 (new code on every run): registers the real-time task
    # when this install carries arsync-rt but the task is missing (an update from an older
    # version re-registers tasks with the older code). Never throws.
    param([Parameter(Mandatory)][hashtable]$Config)
    try {
        $appDir = Split-Path -Parent $Config.configPath
        if (-not (Test-Path -LiteralPath (Join-Path $appDir 'rt\arsync-rt.exe'))) { return 'no-sidecar' }
        if (Get-ScheduledTask -TaskName $script:RtTaskName -ErrorAction SilentlyContinue) { return 'present' }
        [void](Register-RtTask -Config $Config)
        Write-SyncLog -Config $Config -Message 'Real-time sync: registered and started the AroniumSync RT task.'
        return 'registered'
    } catch {
        Write-SyncLog -Config $Config -Level WARN -Message ('Real-time task not registered: ' + $_.Exception.Message)
        return 'failed'
    }
}

function Get-RtBinary {
    # The sidecar runs from a copy named after its hash, so an update can replace
    # rt\arsync-rt.exe while the old one is still running.
    param([Parameter(Mandatory)][string]$AppDir)
    $src = Join-Path $AppDir 'rt\arsync-rt.exe'
    if (-not (Test-Path -LiteralPath $src)) { return $null }
    $sha = Get-FileSha256 $src
    $binDir = Join-Path $AppDir 'rtbin'
    if (-not (Test-Path -LiteralPath $binDir)) { New-Item -ItemType Directory -Force -Path $binDir | Out-Null }
    $bin = Join-Path $binDir ('arsync-rt-' + $sha.Substring(0, 12) + '.exe')
    if (-not (Test-Path -LiteralPath $bin)) {
        Copy-Item -LiteralPath $src -Destination ($bin + '.part') -Force
        Move-Item -LiteralPath ($bin + '.part') -Destination $bin -Force
    }
    return $bin
}


# ---------------------------------------------------------------- idle-safe close / restart

function Get-IdleSeconds {
    # Seconds since the last keyboard or mouse input in this session.
    if (-not ('ArSyncIdle' -as [type])) {
        Add-Type -TypeDefinition @'
using System; using System.Runtime.InteropServices;
public static class ArSyncIdle {
    [StructLayout(LayoutKind.Sequential)] struct LASTINPUTINFO { public uint cbSize; public uint dwTime; }
    [DllImport("user32.dll")] static extern bool GetLastInputInfo(ref LASTINPUTINFO p);
    public static double Seconds() {
        LASTINPUTINFO i = new LASTINPUTINFO(); i.cbSize = (uint)Marshal.SizeOf(i);
        if (!GetLastInputInfo(ref i)) return 0;
        return unchecked((uint)Environment.TickCount - i.dwTime) / 1000.0;
    }
}
'@
    }
    return [ArSyncIdle]::Seconds()
}

function Test-AroniumReceiptEmpty {
    # True only when Aronium shows its selling screen with an empty receipt and nothing else open.
    # Aronium keeps an unpaid receipt in memory only (PosOrder stays empty, checked 2026-11-29),
    # and closing it drops that receipt silently, so anything uncertain counts as "not empty".
    param([Parameter(Mandatory)][hashtable]$Config)
    $procs = @(Get-AroniumProcess -Config $Config)
    if ($procs.Count -ne 1) { return $false }
    try {
        Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes
        $A = [Windows.Automation.AutomationElement]
        $cond = New-Object Windows.Automation.PropertyCondition($A::ProcessIdProperty, $procs[0].Id)
        $wins = $A::RootElement.FindAll([Windows.Automation.TreeScope]::Children, $cond)
        if ($wins.Count -ne 1) { return $false }
        $win = $wins[0]
        $winCond = New-Object Windows.Automation.PropertyCondition($A::ControlTypeProperty, [Windows.Automation.ControlType]::Window)
        if ($win.FindAll([Windows.Automation.TreeScope]::Descendants, $winCond).Count -gt 0) { return $false }   # a dialog is open
        # Dialogs and forms (change price, payment, product editing) add text boxes; the selling
        # screen shows only its product search box (PART_TextBox).
        $editCond = New-Object Windows.Automation.PropertyCondition($A::ControlTypeProperty, [Windows.Automation.ControlType]::Edit)
        foreach ($ed in $win.FindAll([Windows.Automation.TreeScope]::Descendants, $editCond)) {
            if (-not $ed.Current.IsOffscreen -and $ed.Current.AutomationId -ne 'PART_TextBox') { return $false }
        }
        $txt = New-Object Windows.Automation.PropertyCondition($A::NameProperty, 'No items')
        $e = $win.FindFirst([Windows.Automation.TreeScope]::Descendants, $txt)
        return ($null -ne $e -and -not $e.Current.IsOffscreen)
    } catch { return $false }
}

function Test-AroniumSafeToClose {
    param([Parameter(Mandatory)][hashtable]$Config, [int]$IdleMinutes = 15)
    if ((Get-IdleSeconds) -lt ($IdleMinutes * 60)) { return $false }
    return (Test-AroniumReceiptEmpty -Config $Config)
}

function Invoke-SafeClose {
    # Closes Aronium only when nobody has used the laptop for IdleMinutes and the receipt is empty.
    # Graceful only; never force. Returns 'closed', 'not-running', 'not-safe' or 'busy'.
    param([Parameter(Mandatory)][hashtable]$Config, [int]$IdleMinutes = 15, [string]$Text = 'Syncing with the till, Aronium will reopen in a moment.')
    if (@(Get-AroniumProcess -Config $Config).Count -eq 0) { return 'not-running' }
    if (-not (Test-AroniumSafeToClose -Config $Config -IdleMinutes $IdleMinutes)) { return 'not-safe' }
    Show-SyncToast -Config $Config -Kind 'rt-reopen' -Text $Text
    if (-not (Close-AroniumGracefully -Config $Config -TimeoutSeconds 30)) {
        Write-SyncLog -Config $Config -Level WARN -Message 'Idle close: Aronium did not close in 30 s; leaving it open.'
        return 'busy'
    }
    Write-SyncLog -Config $Config -Message "Idle close: Aronium closed (idle $IdleMinutes min, empty receipt)."
    return 'closed'
}

Export-ModuleMember -Function *-*
