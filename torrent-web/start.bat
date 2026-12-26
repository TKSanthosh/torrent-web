@echo off
cd /d "%~dp0"
set "PATH=%USERPROFILE%\.cargo\bin;%PATH%"
tasklist /FI "IMAGENAME eq torrent-web.exe" 2>nul | find /I "torrent-web.exe" >nul
if not errorlevel 1 (
  echo Stopping previous TorrentWeb instance...
  taskkill /IM torrent-web.exe /T /F >nul 2>&1
  timeout /t 1 /nobreak >nul
)
echo Checking/building latest release binary...
cargo build --release
if errorlevel 1 (
  echo Build failed!
  pause
  exit /b 1
)
echo Starting TorrentWeb on http://localhost:3000 ...
"target\release\torrent-web.exe"
pause
