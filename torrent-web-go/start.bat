@echo off
cd /d "%~dp0"
where go >nul 2>nul
if errorlevel 1 (
  echo Go is not installed or not on PATH. Install Go from https://go.dev/dl/ and retry.
  pause
  exit /b 1
)
echo Starting TorrentWeb (Go) with auto-reload on http://localhost:3002 ...
powershell -NoProfile -ExecutionPolicy Bypass -Command ^
  "$root = Get-Location; function Stamp { (@('go.mod','main.go','index.html') | Where-Object { Test-Path $_ } | ForEach-Object { (Get-Item $_).LastWriteTimeUtc.Ticks }) -join ':' }; function RunGo { Get-Process torrent-web-go -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue; Start-Sleep -Milliseconds 300; go mod tidy; go build -ldflags='-s -w' -o torrent-web-go.exe .; if ($LASTEXITCODE -eq 0) { Start-Process -FilePath (Join-Path $root 'torrent-web-go.exe') -WorkingDirectory $root -NoNewWindow -PassThru } }; $s = Stamp; $p = RunGo; while ($true) { Start-Sleep -Seconds 2; $n = Stamp; if ($n -ne $s) { $s = $n; Write-Host 'Change detected! Reloading...' -ForegroundColor Yellow; $p = RunGo } }"
pause
