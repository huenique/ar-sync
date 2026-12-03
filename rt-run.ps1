# rt-run.ps1 - keeps the real-time sync sidecar (rt\arsync-rt.exe) running for this user.
# Started by the "AroniumSync RT" task at logon and every 15 minutes (one instance at a time).
# Until the office laptop has made the shared key, it waits. The sidecar itself never closes
# Aronium; while it is joining, this laptop works exactly as before.
$ErrorActionPreference = 'Stop'
Import-Module (Join-Path $PSScriptRoot 'AroniumSync.psm1') -Force
$cfg = Get-SyncConfig -Path (Join-Path $PSScriptRoot 'config.json')
$log = Join-Path $PSScriptRoot 'rt.log'
$proc = $null
$running = $null
# Check for a new ar-sync release 5 minutes after start, then hourly, while this laptop is on.
$nextUpdate = (Get-Date).AddMinutes(5)
$updater = $null
while ($true) {
    if ((Get-Date) -ge $nextUpdate -and (-not $updater -or $updater.HasExited)) {
        $nextUpdate = (Get-Date).AddHours(1)
        try { $updater = Start-UpdateCheck -AppDir $PSScriptRoot } catch {
            Write-SyncLog -Config $cfg -Level WARN -Message ('rt-run: could not start the update check: ' + $_.Exception.Message)
        }
    }
    try {
        $rt = Initialize-RtConfig -Config $cfg
        $bin = Get-RtBinary -AppDir $PSScriptRoot
        if ($rt -and $bin) {
            if ($proc -and -not $proc.HasExited -and $running -ne $bin) {
                # A new sidecar arrived with an update: swap to it.
                Write-SyncLog -Config $cfg -Message 'Real-time sync: switching to the updated sidecar.'
                Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
                $proc.WaitForExit(10000) | Out-Null
                $proc = $null
            }
            if (-not $proc -or $proc.HasExited) {
                if ($proc) { Write-SyncLog -Config $cfg -Level WARN -Message ("Real-time sync sidecar exited ({0}); starting it again." -f $proc.ExitCode) }
                $proc = Start-Process -FilePath $bin -ArgumentList @('run', '-config', ('"' + $rt + '"'), '-log', ('"' + $log + '"')) `
                    -WorkingDirectory $PSScriptRoot -WindowStyle Hidden -PassThru
                $running = $bin
            }
            # Old sidecar copies.
            Get-ChildItem -LiteralPath (Join-Path $PSScriptRoot 'rtbin') -Filter 'arsync-rt-*.exe' -File -ErrorAction SilentlyContinue |
                Where-Object { $_.FullName -ne $bin } | ForEach-Object { Remove-Item -LiteralPath $_.FullName -Force -ErrorAction SilentlyContinue }
        }
    } catch {
        Write-SyncLog -Config $cfg -Level ERROR -Message ('rt-run: ' + $_.Exception.Message)
    }
    Start-Sleep -Seconds 30
}
