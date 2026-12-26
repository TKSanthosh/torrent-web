import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {
  createTorrentServer,
  extractMagnetName,
  formatDurationMs,
  isSupportedTorrentUri,
} from '../server.js';

test('URI validation accepts valid links and rejects invalid strings', () => {
  assert.equal(isSupportedTorrentUri('magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567'), true);
  assert.equal(isSupportedTorrentUri('https://example.com/file.torrent'), true);
  assert.equal(isSupportedTorrentUri('0123456789abcdef0123456789abcdef01234567'), true);
  assert.equal(isSupportedTorrentUri('not a link'), false);
});

test('extractMagnetName decodes dn query parameter cleanly', () => {
  const uri = 'magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Sample%20Movie%20%282026%29';
  assert.equal(extractMagnetName(uri), 'Sample Movie (2026)');
});

test('formatDurationMs formats seconds, minutes, and hours', () => {
  assert.equal(formatDurationMs(45000), '45s');
  assert.equal(formatDurationMs(125000), '2m 5s');
  assert.equal(formatDurationMs(3720000), '1h 2m');
  assert.equal(formatDurationMs(Infinity), null);
});

test('HTTP endpoints serve UI, validate inputs, and adjust limits', async () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'tw-node-test-'));
  const { app, close } = createTorrentServer({
    downloadDir: tmpDir,
    clientOptions: { dht: false, tracker: false, lsd: false, natUpnp: false, natPmp: false },
  });

  const server = app.listen(0, '127.0.0.1');
  await new Promise((resolve) => server.once('listening', resolve));
  const { port } = server.address();
  const baseUrl = `http://127.0.0.1:${port}`;

  try {
    const htmlRes = await fetch(`${baseUrl}/`);
    assert.equal(htmlRes.status, 200);
    const html = await htmlRes.text();
    assert.match(html, /TorrentWeb/);

    const infoRes = await fetch(`${baseUrl}/api/info`);
    assert.equal(infoRes.status, 200);
    const info = await infoRes.json();
    assert.equal(info.download_dir, tmpDir);

    const badRes = await fetch(`${baseUrl}/api/torrents/magnet`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ uri: 'invalid-uri' }),
    });
    assert.equal(badRes.status, 400);

    const limRes = await fetch(`${baseUrl}/api/limits`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ upload_bps: 1048576, download_bps: null }),
    });
    assert.equal(limRes.status, 200);
    const lim = await limRes.json();
    assert.equal(lim.upload_bps, 1048576);

    const delRes = await fetch(`${baseUrl}/api/torrents/9999`, { method: 'DELETE' });
    assert.equal(delRes.status, 404);
  } finally {
    server.close();
    await close();
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
