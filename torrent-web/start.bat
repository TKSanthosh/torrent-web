@echo off
cd /d "%~dp0"
echo Starting TorrentWeb with auto-reload (watching Cargo.toml, src\main.rs, src\index.html)...
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0watch.ps1"
pause
