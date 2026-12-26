$ErrorActionPreference = "Continue"
$env:PATH = "$env:USERPROFILE\.cargo\bin;" + $env:PATH
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
Set-Location $root

function Get-SourceStamp {
    $files = @(
        (Join-Path $root "Cargo.toml"),
        (Join-Path $root "src\main.rs"),
        (Join-Path $root "src\index.html")
    )
    ($files | Where-Object { Test-Path $_ } | ForEach-Object {
        (Get-Item $_).LastWriteTimeUtc.Ticks
    }) -join ":"
}

function Stop-RunningServer {
    Get-Process torrent-web -ErrorAction SilentlyContinue | ForEach-Object {
        Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue
    }
    Start-Sleep -Milliseconds 400
}

function Start-WatchCycle {
    Stop-RunningServer
    Write-Host "[$(Get-Date -Format 'HH:mm:ss')] Building release binary..." -ForegroundColor Cyan
    & cargo build --release
    if ($LASTEXITCODE -ne 0) {
        Write-Host "[$(Get-Date -Format 'HH:mm:ss')] Build failed; waiting for next file change..." -ForegroundColor Red
        return $null
    }
    $exe = Join-Path $root "target\release\torrent-web.exe"
    Write-Host "[$(Get-Date -Format 'HH:mm:ss')] Starting TorrentWeb on http://localhost:3000" -ForegroundColor Green
    Start-Process -FilePath $exe -WorkingDirectory $root -NoNewWindow -PassThru
}

$lastStamp = Get-SourceStamp
$proc = Start-WatchCycle

try {
    while ($true) {
        Start-Sleep -Seconds 2
        $currentStamp = Get-SourceStamp
        if ($currentStamp -ne $lastStamp) {
            $lastStamp = $currentStamp
            Write-Host "`n[$(Get-Date -Format 'HH:mm:ss')] Change detected! Reloading TorrentWeb..." -ForegroundColor Yellow
            $proc = Start-WatchCycle
        }
    }
} finally {
    Stop-RunningServer
}
