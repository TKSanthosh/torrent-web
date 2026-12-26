@echo off
cd /d "%~dp0"
if not exist "node_modules" (
  echo Installing Node.js dependencies...
  call npm install
  if errorlevel 1 (
    pause
    exit /b 1
  )
)
echo Starting TorrentWeb (Node.js) with auto-reload on http://localhost:3001 ...
node --watch-path=server.js --watch-path=public server.js
pause
