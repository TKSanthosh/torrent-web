# TorrentWeb

Web-based BitTorrent client built in **Rust** (`librqbit` + `axum`), **Node.js** (`webtorrent` + `express`), and **Go** (`anacrolix/torrent` + `net/http`) with a responsive dark-mode web UI.

## Engines
- `torrent-web/` — Rust (`http://localhost:3000`, recommended for maximum throughput)
- `torrent-web-node/` — Node.js (`http://localhost:3001`)
- `torrent-web-go/` — Go (`http://localhost:3002`)
- `start-all-torrents.bat` — Windows multi-engine launcher

## Features
- Add via `magnet:` URI, `.torrent` URL, 40-char infohash, or drag-and-drop `.torrent` file upload
- Live download/upload speeds, peer breakdown (`live (seeders) · connecting / seen`), and ETA
- Configurable metadata timeout with cancellation, live upload speed cap, pause/resume/remove
- Session persistence & fastresume (Rust) and default saving to `%USERPROFILE%\Downloads`
