import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import express from 'express';
import multer from 'multer';
import WebTorrent from 'webtorrent';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const INDEX_HTML = fs.readFileSync(path.join(__dirname, 'public', 'index.html'), 'utf8');

export const DEFAULT_TRACKERS = [
  'udp://tracker.opentrackr.org:1337/announce',
  'udp://open.stealth.si:80/announce',
  'udp://tracker.torrent.eu.org:451/announce',
  'udp://exodus.desync.com:6969/announce',
  'udp://tracker.openbittorrent.com:6969/announce',
  'udp://open.demonii.com:1337/announce',
  'udp://tracker.dler.org:6969/announce',
  'udp://explodie.org:6969/announce',
  'udp://tracker.theoks.net:6969/announce',
  'udp://tracker.qu.ax:6969/announce',
  'udp://tracker.bittor.pw:1337/announce',
  'udp://tracker-udp.gbitt.info:80/announce',
  'https://tracker.tamersunion.org:443/announce',
  'https://tracker.moeblog.cn:443/announce',
  'http://tracker.dler.com:6969/announce',
  'wss://tracker.openwebtorrent.com',
  'wss://tracker.webtorrent.dev',
];

export function isSupportedTorrentUri(uri) {
  return (
    uri.startsWith('magnet:') ||
    uri.startsWith('http://') ||
    uri.startsWith('https://') ||
    /^[0-9a-fA-F]{40}$/.test(uri)
  );
}

export function extractMagnetName(uri) {
  try {
    const parsed = new URL(uri);
    const dn = parsed.searchParams.get('dn')?.trim();
    if (dn) return dn;
  } catch {
    // Non-URL input (e.g. bare infohash) falls back to truncation below.
  }
  return uri.slice(0, 64);
}

export function formatDurationMs(ms) {
  if (!Number.isFinite(ms) || ms <= 0) return null;
  const totalSec = Math.ceil(ms / 1000);
  const h = Math.floor(totalSec / 3600);
  const m = Math.floor((totalSec % 3600) / 60);
  const s = totalSec % 60;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

function clampTimeoutSecs(raw) {
  const n = Number(raw);
  if (!Number.isFinite(n)) return 3600;
  return Math.min(86400, Math.max(5, Math.floor(n)));
}

function countSeeders(torrent) {
  let seeders = 0;
  for (const wire of torrent.wires || []) {
    if (wire.peerPieces && torrent.pieces?.length) {
      // A wire with all pieces bitfield bits set is a seeder.
      let all = true;
      for (let i = 0; i < torrent.pieces.length; i += 1) {
        if (!wire.peerPieces.get(i)) {
          all = false;
          break;
        }
      }
      if (all) seeders += 1;
    }
  }
  return seeders;
}

export function createTorrentServer({
  downloadDir = path.resolve(process.env.TORRENT_DOWNLOAD_DIR || path.join(os.homedir(), 'Downloads')),
  clientOptions = {},
} = {}) {
  fs.mkdirSync(downloadDir, { recursive: true });

  const client = new WebTorrent({
    maxConns: 250,
    utp: true,
    natUpnp: true,
    natPmp: true,
    lsd: true,
    ...clientOptions,
  });

  client.on('error', (err) => {
    console.error('[WebTorrent client error]', err.message);
  });

  const app = express();
  app.use(express.json());
  const upload = multer({
    storage: multer.memoryStorage(),
    limits: { fileSize: 32 * 1024 * 1024 },
  });

  let nextId = 1;
  /** @type {Map<number, { id: number, uri: string, name: string, torrent: any, error: string | null, timer: NodeJS.Timeout | null, stateOverride: string | null }>} */
  const entries = new Map();
  let currentLimits = { download_bps: null, upload_bps: null, stop_upload: false };

  function findByUri(uri) {
    for (const entry of entries.values()) {
      if (entry.uri === uri && entry.stateOverride !== 'error') {
        return entry;
      }
    }
    return null;
  }

  function attachEntryListeners(entry, torrent, timeoutMs) {
    entry.torrent = torrent;
    if (timeoutMs > 0) {
      entry.timer = setTimeout(() => {
        if (!torrent.ready && !torrent.destroyed) {
          entry.stateOverride = 'error';
          entry.error = `Metadata fetch timed out after ${Math.round(timeoutMs / 1000)}s (no reachable peers)`;
          try {
            torrent.destroy({ destroyStore: false });
          } catch {
            // ignore destroy errors on timed-out metadata lookup
          }
        }
      }, timeoutMs);
    }

    torrent.once('ready', () => {
      if (entry.timer) {
        clearTimeout(entry.timer);
        entry.timer = null;
      }
      entry.name = torrent.name || entry.name;
      entry.stateOverride = null;
    });

    torrent.on('error', (err) => {
      if (entry.timer) {
        clearTimeout(entry.timer);
        entry.timer = null;
      }
      entry.stateOverride = 'error';
      entry.error = err?.message || String(err);
    });
  }

  app.get('/', (_req, res) => {
    res.set('Cache-Control', 'no-store').type('html').send(INDEX_HTML);
  });

  app.get('/api/info', (_req, res) => {
    res.json({
      download_dir: downloadDir,
      version: '1.0.0',
    });
  });

  app.get('/api/limits', (_req, res) => {
    res.json(currentLimits);
  });

  app.post('/api/limits', (req, res) => {
    const dl = Number(req.body?.download_bps) > 0 ? Math.floor(Number(req.body.download_bps)) : null;
    const stopUpload = Boolean(req.body?.stop_upload);
    const ul = stopUpload
      ? 0
      : Number(req.body?.upload_bps) > 0
        ? Math.floor(Number(req.body.upload_bps))
        : null;
    client.throttleDownload(dl ?? -1);
    client.throttleUpload(ul === null ? -1 : ul);
    currentLimits = { download_bps: dl, upload_bps: ul, stop_upload: stopUpload };
    res.json(currentLimits);
  });

  app.get('/api/torrents', (_req, res) => {
    const items = [];
    for (const entry of entries.values()) {
      const t = entry.torrent;
      const isReady = Boolean(t?.ready);
      const isError = entry.stateOverride === 'error';
      const isPaused = Boolean(t?.paused);
      let state = 'fetching metadata';
      if (isError) state = 'error';
      else if (isPaused) state = 'paused';
      else if (isReady) state = 'live';

      const dlSpeed = !isPaused && isReady ? Math.round(t.downloadSpeed || 0) : 0;
      const ulSpeed = !isPaused && isReady ? Math.round(t.uploadSpeed || 0) : 0;
      const seen = t?._peers?.size ?? 0;
      const live = t?.numPeers ?? 0;
      const connecting = Math.max(0, (t?._numConns ?? 0) - live);

      items.push({
        id: entry.id,
        name: t?.name || entry.name,
        state,
        progress_bytes: isReady ? Math.round(t.downloaded || 0) : 0,
        total_bytes: isReady ? Math.round(t.length || 0) : 0,
        finished: Boolean(t?.done),
        download_speed_bps: dlSpeed,
        upload_speed_bps: ulSpeed,
        peers_live: live,
        peers_seeders: isReady ? countSeeders(t) : 0,
        peers_connecting: connecting,
        peers_seen: seen,
        eta: isReady && !t.done ? formatDurationMs(t.timeRemaining) : null,
        error: entry.error,
      });
    }
    items.sort((a, b) => a.id - b.id);
    res.json(items);
  });

  app.post('/api/torrents/magnet', (req, res) => {
    const uri = String(req.body?.uri || '').trim();
    if (!uri) {
      return res.status(400).json({ error: 'magnet URI or URL cannot be empty' });
    }
    if (!isSupportedTorrentUri(uri)) {
      return res.status(400).json({
        error: 'expected a magnet: link, http(s):// .torrent URL, or 40-char infohash',
      });
    }

    const existing = findByUri(uri);
    if (existing) {
      return res.json({ id: existing.id, status: 'already_queued' });
    }

    for (const [id, entry] of entries.entries()) {
      if (entry.uri === uri && entry.stateOverride === 'error') {
        entries.delete(id);
      }
    }

    const id = nextId++;
    const timeoutSecs = clampTimeoutSecs(req.body?.metadata_timeout_secs);
    const entry = {
      id,
      uri,
      name: extractMagnetName(uri),
      torrent: null,
      error: null,
      timer: null,
      timeoutSecs,
      stateOverride: 'fetching metadata',
    };
    entries.set(id, entry);

    const torrent = client.add(uri, {
      path: downloadDir,
      announce: DEFAULT_TRACKERS,
    });
    attachEntryListeners(entry, torrent, timeoutSecs * 1000);

    return res.json({ id, status: 'queued' });
  });

  app.post('/api/torrents/upload', upload.single('file'), (req, res) => {
    if (!req.file || !req.file.buffer?.length) {
      return res.status(400).json({ error: 'missing or empty .torrent file' });
    }

    const id = nextId++;
    const entry = {
      id,
      uri: `upload:${req.file.originalname}:${id}`,
      name: req.file.originalname || `Torrent #${id}`,
      torrent: null,
      error: null,
      timer: null,
      stateOverride: null,
    };
    entries.set(id, entry);

    try {
      const torrent = client.add(req.file.buffer, {
        path: downloadDir,
        announce: DEFAULT_TRACKERS,
      });
      attachEntryListeners(entry, torrent, 0);
      return res.json({ id, status: 'added' });
    } catch (err) {
      entries.delete(id);
      return res.status(400).json({ error: err?.message || 'invalid .torrent file' });
    }
  });

  app.post('/api/torrents/:id/pause', (req, res) => {
    const id = Number(req.params.id);
    const entry = entries.get(id);
    if (!entry || !entry.torrent) {
      return res.status(404).json({ error: 'torrent not found' });
    }
    entry.torrent.pause();
    return res.status(204).end();
  });

  app.post('/api/torrents/:id/resume', (req, res) => {
    const id = Number(req.params.id);
    const entry = entries.get(id);
    if (!entry || !entry.torrent) {
      return res.status(404).json({ error: 'torrent not found' });
    }
    entry.torrent.resume();
    return res.status(204).end();
  });

  app.post('/api/torrents/:id/retry', (req, res) => {
    const id = Number(req.params.id);
    const entry = entries.get(id);
    if (!entry) {
      return res.status(404).json({ error: 'torrent not found' });
    }
    if (entry.timer) {
      clearTimeout(entry.timer);
      entry.timer = null;
    }
    entry.error = null;

    if (entry.torrent && !entry.torrent.destroyed) {
      entry.stateOverride = entry.torrent.ready ? null : 'fetching metadata';
      entry.torrent.resume();
      return res.status(204).end();
    }

    if (entry.uri.startsWith('upload:')) {
      return res.status(400).json({ error: 're-upload the .torrent file to retry' });
    }

    entry.stateOverride = 'fetching metadata';
    const timeoutMs = (entry.timeoutSecs || 45) * 1000;
    const torrent = client.add(entry.uri, {
      path: downloadDir,
      announce: DEFAULT_TRACKERS,
    });
    attachEntryListeners(entry, torrent, timeoutMs);
    return res.status(204).end();
  });

  app.post('/api/torrents/:id/vlc', (req, res) => {
    const id = Number(req.params.id);
    const entry = entries.get(id);
    const t = entry?.torrent;
    if (!entry || !t || !t.files?.length) {
      return res.status(404).json({ error: 'media file not ready yet' });
    }
    const videoExts = new Set(['.mkv', '.mp4', '.avi', '.mov', '.webm', '.m4v', '.ts', '.flv']);
    let bestVideo = null;
    let bestAny = null;
    for (const f of t.files) {
      const full = path.join(downloadDir, f.path);
      if (!fs.existsSync(full)) continue;
      const ext = path.extname(f.name).toLowerCase();
      if (videoExts.has(ext) && (!bestVideo || f.length > bestVideo.length)) {
        bestVideo = { length: f.length, full };
      }
      if (!bestAny || f.length > bestAny.length) {
        bestAny = { length: f.length, full };
      }
    }
    const chosen = bestVideo || bestAny;
    if (!chosen) {
      return res.status(404).json({ error: 'media file not created on disk yet' });
    }
    const vlcCandidates = [
      'C:\\Program Files\\VideoLAN\\VLC\\vlc.exe',
      'C:\\Program Files (x86)\\VideoLAN\\VLC\\vlc.exe',
    ];
    const vlcExe = vlcCandidates.find((p) => fs.existsSync(p));
    if (vlcExe) {
      spawn(vlcExe, [chosen.full], { detached: true, stdio: 'ignore' }).unref();
    } else if (process.platform === 'win32') {
      spawn('cmd', ['/c', 'start', '', chosen.full], { detached: true, stdio: 'ignore' }).unref();
    } else {
      spawn('vlc', [chosen.full], { detached: true, stdio: 'ignore' }).unref();
    }
    return res.json({ status: 'launched', path: chosen.full });
  });

  app.delete('/api/torrents/:id', (req, res) => {
    const id = Number(req.params.id);
    const entry = entries.get(id);
    if (!entry) {
      return res.status(404).json({ error: 'torrent not found' });
    }
    if (entry.timer) {
      clearTimeout(entry.timer);
      entry.timer = null;
    }
    entries.delete(id);

    const deleteFiles = req.query.delete_files === 'true';
    if (entry.torrent && !entry.torrent.destroyed) {
      entry.torrent.destroy({ destroyStore: deleteFiles }, () => {});
    }
    return res.status(204).end();
  });

  async function close() {
    for (const entry of entries.values()) {
      if (entry.timer) clearTimeout(entry.timer);
    }
    await new Promise((resolve) => client.destroy(resolve));
  }

  return { app, client, close };
}

const isMain = process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const port = Number(process.env.PORT) || 3001;
  const { app, close } = createTorrentServer();
  const server = app.listen(port, '0.0.0.0', () => {
    console.log(`TorrentWeb (Node.js) running at http://localhost:${port}`);
  });

  const shutdown = async () => {
    console.log('Shutting down cleanly...');
    server.close();
    await close();
    process.exit(0);
  };
  process.on('SIGINT', shutdown);
  process.on('SIGTERM', shutdown);
}
