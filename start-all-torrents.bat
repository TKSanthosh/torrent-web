@echo off
setlocal EnableExtensions
cd /d "%~dp0"
set "PATH=%USERPROFILE%\.cargo\bin;%PATH%"

echo ============================================================
echo  TorrentWeb Multi-Engine Launcher (Rust :3000 / Node :3001 / Go :3002)
echo ============================================================
echo Note: Each engine uses its own download folder to avoid file corruption.
echo.

set "RUST_STARTED=0"
set "NODE_STARTED=0"
set "GO_STARTED=0"

REM --- 1. Rust (port 3000) ---
tasklist /FI "IMAGENAME eq torrent-web.exe" 2>nul | find /I "torrent-web.exe" >nul
if not errorlevel 1 (
  echo Stopping previous Rust torrent-web.exe...
  taskkill /IM torrent-web.exe /T /F >nul 2>&1
  timeout /t 1 /nobreak >nul
)
pushd "%~dp0torrent-web"
echo [1/3] Building Rust release binary...
cargo build --release
if errorlevel 1 (
  echo [Rust] Build failed.
  popd
) else (
  set "PORT=3000"
  set "TORRENT_DOWNLOAD_DIR=%USERPROFILE%\Downloads"
  set "TORRENT_STATE_DIR=%~dp0torrent-web\.torrent-web-state"
  start "TorrentWeb-Rust-3000" /D "%~dp0torrent-web" cmd /k "target\release\torrent-web.exe"
  set "RUST_STARTED=1"
  popd
)

REM --- 2. Node.js (port 3001) ---
pushd "%~dp0torrent-web-node"
if not exist "node_modules" (
  echo [2/3] Installing Node.js dependencies...
  call npm install
)
where node >nul 2>nul
if errorlevel 1 (
  echo [Node.js] Node.js not found on PATH; skipping.
) else (
  echo [2/3] Starting Node.js server on http://localhost:3001 ...
  set "PORT=3001"
  set "TORRENT_DOWNLOAD_DIR=%USERPROFILE%\Downloads"
  start "TorrentWeb-Node-3001" /D "%~dp0torrent-web-node" cmd /k "node server.js"
  set "NODE_STARTED=1"
)
popd

REM --- 3. Go (port 3002, optional if Go SDK installed) ---
where go >nul 2>nul
if errorlevel 1 (
  echo [3/3] Go SDK not installed; skipping port 3002. ^(Install from https://go.dev/dl/^)
) else (
  tasklist /FI "IMAGENAME eq torrent-web-go.exe" 2>nul | find /I "torrent-web-go.exe" >nul
  if not errorlevel 1 (
    taskkill /IM torrent-web-go.exe /T /F >nul 2>&1
    timeout /t 1 /nobreak >nul
  )
  pushd "%~dp0torrent-web-go"
  echo [3/3] Building Go binary...
  go mod tidy
  go build -ldflags="-s -w" -o torrent-web-go.exe .
  if errorlevel 1 (
    echo [Go] Build failed.
  ) else (
    set "PORT=3002"
    set "TORRENT_DOWNLOAD_DIR=%USERPROFILE%\Downloads"
    start "TorrentWeb-Go-3002" /D "%~dp0torrent-web-go" cmd /k "torrent-web-go.exe"
    set "GO_STARTED=1"
  )
  popd
)

timeout /t 2 /nobreak >nul
if "%RUST_STARTED%"=="1" start "" "http://localhost:3000"
if "%NODE_STARTED%"=="1" start "" "http://localhost:3001"
if "%GO_STARTED%"=="1" start "" "http://localhost:3002"

echo.
echo Launched available engines. Close individual console windows to stop them.
endlocal
