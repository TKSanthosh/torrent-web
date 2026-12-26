@echo off
cd /d "%~dp0"
where go >nul 2>nul
if errorlevel 1 (
  echo Go is not installed or not on PATH. Install Go from https://go.dev/dl/ and retry.
  pause
  exit /b 1
)
if not exist "torrent-web-go.exe" (
  echo Resolving Go modules and building release binary...
  go mod tidy
  if errorlevel 1 (
    pause
    exit /b 1
  )
  go build -ldflags="-s -w" -o torrent-web-go.exe .
  if errorlevel 1 (
    pause
    exit /b 1
  )
)
echo Starting TorrentWeb (Go) on http://localhost:3002 ...
torrent-web-go.exe
pause
