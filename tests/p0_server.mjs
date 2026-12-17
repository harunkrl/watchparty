// P0 server security, stability & protocol hardening regression tests.
// Uses PORT=0 (ephemeral port) so it never collides with other test bands.
// Usage: node tests/p0_server.mjs

import { strict as assert } from 'node:assert';
import { spawn } from 'node:child_process';
import { mkdtempSync, mkdirSync, writeFileSync, readdirSync, readlinkSync } from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import { tmpdir } from 'node:os';
import { join, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';
import { stopServer } from './helpers.mjs';

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function waitUntil(fn, ms = 5000, label = 'condition') {
  return new Promise((resolve, reject) => {
    const t0 = Date.now();
    const iv = setInterval(async () => {
      let v;
      try {
        v = await fn();
      } catch (e) {
        clearInterval(iv);
        return reject(e);
      }
      if (v) return (clearInterval(iv), resolve(v));
      if (Date.now() - t0 > ms) return (clearInterval(iv), reject(new Error(`timeout: ${label}`)));
    }, 25);
  });
}

async function startServer(files = ['a.mkv', 'b.mkv'], extraEnv = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'wp-p0-'));
  for (const f of files) {
    if (typeof f === 'string') writeFileSync(join(dir, f), Buffer.alloc(4096, 1));
    else writeFileSync(join(dir, f.name), f.data);
  }
  const proc = spawn(process.execPath, [join(ROOT, 'server.js')], {
    env: { ...process.env, PORT: '0', VIDEOS_DIR: dir, STATE_FILE: join(dir, 'state.json'), ...extraEnv },
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let out = '';
  proc.stdout.on('data', (d) => (out += d));
  proc.stderr.on('data', (d) => (out += d));
  const m = await waitUntil(() => /on http:\/\/0\.0\.0\.0:(\d+)/.exec(out), 8000, 'server boot log');
  const port = Number(m[1]);
  const base = `http://127.0.0.1:${port}`;
  await waitUntil(async () => (await fetch(`${base}/health`).catch(() => null))?.ok, 5000, 'server health');
  return {
    dir,
    port,
    base,
    proc,
    out: () => out,
    stop: () => stopServer(proc, dir),
  };
}

function rawSse(base, id, nick = id) {
  const events = [];
  let res = null;
  let buf = '';
  const req = http.get(
    `${base}/events?id=${encodeURIComponent(id)}&nick=${encodeURIComponent(nick)}`,
    (r) => {
      res = r;
      r.setEncoding('utf8');
      r.on('data', (c) => {
        buf += c;
        while (true) {
          const i = buf.indexOf('\n\n');
          if (i < 0) break;
          const chunk = buf.slice(0, i);
          buf = buf.slice(i + 2);
          if (chunk.startsWith('data: ')) events.push(JSON.parse(chunk.slice(6)));
        }
      });
    }
  );
  req.on('error', () => {});
  return {
    events,
    close: () => {
      try { req.destroy(); } catch {}
      try { res?.destroy(); } catch {}
    },
  };
}

async function post(base, obj, headers = {}) {
  return fetch(`${base}/cmd`, {
    method: 'POST',
    headers: { 'content-type': 'application/json', ...headers },
    body: JSON.stringify(obj),
  });
}

async function rawRequest(port, rawHttp) {
  return new Promise((resolve, reject) => {
    const s = net.connect(port, '127.0.0.1', () => s.write(rawHttp));
    let data = '';
    s.on('data', (c) => (data += c.toString('utf8')));
    s.on('end', () => resolve(data));
    s.on('close', () => resolve(data));
    s.on('error', (e) => (data ? resolve(data) : reject(e)));
    setTimeout(() => { s.destroy(); resolve(data); }, 3000);
  });
}

const results = [];
async function scenario(name, fn) {
  try {
    await fn();
    results.push(['PASS', name]);
    console.log(`PASS ${name}`);
  } catch (e) {
    results.push(['FAIL', `${name} — ${e.message}`]);
    console.error(`FAIL ${name}: ${e.message}`);
  }
}

// 1. Malformed req.url must return 400 and never crash the server
await scenario('[P0-1] malformed req.url returns 400 without crashing server', async () => {
  const s = await startServer(['a.mkv']);
  try {
    const r1 = await rawRequest(s.port, 'GET //:bad HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n');
    assert.match(r1, /^HTTP\/1\.1 400 /, `expected 400 for //:bad, got: ${JSON.stringify(r1.slice(0, 80))}`);
    const r2 = await rawRequest(s.port, 'GET http://[::1 HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n');
    assert.match(r2, /^HTTP\/1\.1 400 /, `expected 400 for http://[::1, got: ${JSON.stringify(r2.slice(0, 80))}`);
    const h = await fetch(`${s.base}/health`);
    assert.equal(h.status, 200, 'server must stay alive after malformed URLs');
  } finally {
    await s.stop();
  }
});

// 2. Aborted /v/ range requests must destroy ReadStream and not leak FDs
await scenario('[P0-2] aborted /v/ range streams do not leak file descriptors', async () => {
  const bigData = Buffer.alloc(16 * 1024 * 1024, 0x42);
  const s = await startServer([{ name: 'big.mp4', data: bigData }]);
  try {
    const countBigFds = () => {
      try {
        const fds = readdirSync(`/proc/${s.proc.pid}/fd`);
        let n = 0;
        for (const fd of fds) {
          try {
            if (readlinkSync(`/proc/${s.proc.pid}/fd/${fd}`).endsWith('/big.mp4')) n++;
          } catch {}
        }
        return n;
      } catch {
        return -1; // non-Linux fallback
      }
    };

    for (let i = 0; i < 25; i++) {
      await new Promise((resolve) => {
        const sock = net.connect(s.port, '127.0.0.1', () => {
          sock.write(
            `GET /v/big.mp4 HTTP/1.1\r\nHost: localhost\r\nRange: bytes=${i * 1024}-\r\nConnection: close\r\n\r\n`
          );
        });
        sock.once('data', () => {
          sock.destroy();
          resolve();
        });
        sock.on('error', () => resolve());
        sock.on('close', () => resolve());
      });
    }
    if (countBigFds() >= 0) {
      await waitUntil(() => countBigFds() === 0, 3000, `leaked big.mp4 fds (still open: ${countBigFds()})`);
    }
    const h = await fetch(`${s.base}/health`);
    assert.equal(h.status, 200);
  } finally {
    await s.stop();
  }
});

// 3. Canonical-casing wireTyped gate rejects Go-decodable mismatched-case & protocol-inversion payloads
await scenario('[P0-3] wireTyped rejects non-canonical known keys (incl. Type/T protocol inversion)', async () => {
  const s = await startServer(['a.mkv']);
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    const sender = rawSse(s.base, 'm', 'M');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello') && sender.events.some((e) => e.type === 'hello'), 3000, 'hello');
    assert.equal((await post(s.base, { type: 'load', from: 'm', name: 'a.mkv' })).status, 204);
    assert.equal((await post(s.base, { type: 'position', from: 'm', t: 1, p: true })).status, 204);
    await waitUntil(() => obs.events.some((e) => e.type === 'position' && e.t === 1), 3000, 'seed pos');

    // R2 protocol inversion: valid JSON types on non-canonical keys ("Type":"seek", "T":1e9)
    await post(s.base, { type: 'chat', from: 'm', Type: 'seek', T: 1e9, nick: 'Alice', text: 'boom' });
    // Mixed-case poison vectors that Go's encoding/json would match
    await post(s.base, { type: 'position', from: 'm', t: 5, P: 'no' });
    await post(s.base, { type: 'position', from: 'm', t: 6, P: false }); // even valid bool type on non-canonical P must drop
    await post(s.base, { type: 'chat', from: 'm', text: 'hi', DUR: 'bad' });
    await post(s.base, { type: 'chat', from: 'm', text: 'hi', INVITEALT: 123 });
    await post(s.base, { type: 'chat', from: 'm', text: 'hi', NICK: {} });
    await sleep(300);

    assert.ok(!obs.events.some((e) => e.type === 'position' && e.t >= 5), 'non-canonical P position was relayed');
    assert.ok(!obs.events.some((e) => e.type === 'chat'), 'non-canonical chat / protocol-inversion payload was relayed');
    assert.ok(!obs.events.some((e) => e.Type === 'seek'), 'protocol-inversion event leaked');
    // Must not have entered chatLog either (check late joiner replay)
    const late = rawSse(s.base, 'late-r2', 'LateR2');
    await waitUntil(() => late.events.some((e) => e.type === 'hello'), 3000, 'late hello');
    await sleep(150);
    assert.equal(late.events.filter((e) => e.type === 'chat').length, 0, 'protocol-inversion chat polluted chatLog');
    late.close();

    const h = await (await fetch(`${s.base}/health`)).json();
    assert.equal(h.paused, true, 'non-canonical P mutated paused state');
    assert.ok(s.out().includes('is not canonical') || s.out().includes('dropped a'), `drop log missing:\n${s.out()}`);

    // Non-object JSON primitives/arrays rejected with 400
    for (const raw of ['null', '"str"', '123', '[]']) {
      const r = await fetch(`${s.base}/cmd`, {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: raw,
      });
      assert.equal(r.status, 400, `expected 400 for body=${raw}, got ${r.status}`);
    }

    // Unknown fields and Object.prototype property names (constructor/toString) must not trigger bogus prototype drops
    await post(s.base, { type: 'position', from: 'm', t: 8, p: false, EXTRA_FIELD: 'ok' });
    await waitUntil(() => obs.events.some((e) => e.type === 'position' && e.t === 8), 3000, 'legit pos');
    assert.equal(obs.events.find((e) => e.type === 'position' && e.t === 8).EXTRA_FIELD, 'ok');
    await post(s.base, { type: 'seek', from: 'm', t: 12, toString: 'x', constructor: 'y' });
    await waitUntil(() => obs.events.some((e) => e.type === 'seek' && e.t === 12), 3000, 'prototype-named extra keys seek');
    sender.close();
    obs.close();
  } finally {
    await s.stop();
  }
});

// 4. /v/ and /sub/ hardening: flat-dir, extension allowlist, st.isFile()
await scenario('[P0-4] /v/ and /sub/ reject subdirs, non-media extensions, and directories', async () => {
  const s = await startServer(['a.mkv', 'a.srt']);
  try {
    mkdirSync(join(s.dir, 'nested'));
    writeFileSync(join(s.dir, 'nested', 'inner.mp4'), Buffer.alloc(1024, 2));
    writeFileSync(join(s.dir, 'nested', 'inner.srt'), '1\n00:00:00,000 --> 00:00:01,000\nhi\n');
    writeFileSync(join(s.dir, 'secret.txt'), 'top-secret');
    mkdirSync(join(s.dir, 'dir.mp4')); // directory with video extension

    // Subdirs (raw and percent-encoded)
    assert.equal((await fetch(`${s.base}/v/nested/inner.mp4`)).status, 404);
    assert.equal((await fetch(`${s.base}/v/${encodeURIComponent('nested/inner.mp4')}`)).status, 404);
    assert.equal((await fetch(`${s.base}/v/${encodeURIComponent('nested\\inner.mp4')}`)).status, 404);
    assert.equal((await fetch(`${s.base}/sub/nested/inner.srt`)).status, 404);
    assert.equal((await fetch(`${s.base}/sub/${encodeURIComponent('nested/inner.srt')}`)).status, 404);

    // Null byte
    assert.equal((await fetch(`${s.base}/v/${encodeURIComponent('a.mkv\0.mp4')}`)).status, 404);

    // Non-media / mismatched extension
    assert.equal((await fetch(`${s.base}/v/secret.txt`)).status, 404);
    assert.equal((await fetch(`${s.base}/v/state.json`)).status, 404);
    assert.equal((await fetch(`${s.base}/v/a.srt`)).status, 404);
    assert.equal((await fetch(`${s.base}/sub/a.mkv`)).status, 404);
    assert.equal((await fetch(`${s.base}/sub/secret.txt`)).status, 404);

    // Directory with media extension (GET & HEAD)
    assert.equal((await fetch(`${s.base}/v/dir.mp4`)).status, 404);
    assert.equal((await fetch(`${s.base}/v/dir.mp4`, { method: 'HEAD' })).status, 404);

    // Legitimate top-level media still works
    assert.equal((await fetch(`${s.base}/v/a.mkv`)).status, 200);
    assert.equal((await fetch(`${s.base}/sub/a.srt`)).status, 200);
  } finally {
    await s.stop();
  }
});

// 5. CSRF / DNS rebinding guard: reject Origin (403) and require application/json Content-Type (415)
await scenario('[P0-5] POST /cmd rejects browser Origin (403) and non-JSON Content-Type (415)', async () => {
  const s = await startServer(['a.mkv']);
  try {
    for (const origin of ['http://evil.example', 'null', `http://127.0.0.1:${s.port}`]) {
      const r = await post(s.base, { type: 'load', from: 'csrf', name: 'a.mkv' }, { origin });
      assert.equal(r.status, 403, `expected 403 for Origin=${origin}, got ${r.status}`);
    }
    // Non-JSON / missing Content-Type -> 415
    for (const ct of ['text/plain', 'text/plain; charset=utf-8', 'application/x-www-form-urlencoded', 'multipart/form-data; boundary=x']) {
      const r = await fetch(`${s.base}/cmd`, {
        method: 'POST',
        headers: { 'content-type': ct },
        body: JSON.stringify({ type: 'load', from: 'csrf', name: 'a.mkv' }),
      });
      assert.equal(r.status, 415, `expected 415 for Content-Type=${ct}, got ${r.status}`);
    }
    const rawNoCt = await rawRequest(
      s.port,
      'POST /cmd HTTP/1.1\r\nHost: localhost\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}'
    );
    assert.match(rawNoCt, /^HTTP\/1\.1 415 /, `expected 415 for missing Content-Type, got: ${rawNoCt.slice(0, 60)}`);

    const h = await (await fetch(`${s.base}/health`)).json();
    assert.equal(h.now, null, 'CSRF-blocked load mutated room state');

    // Legitimate non-browser client with case-insensitive application/json + charset param succeeds
    const ok = await post(s.base, { type: 'load', from: 'ok', name: 'a.mkv' }, { 'content-type': 'APPLICATION/JSON; charset=utf-8' });
    assert.equal(ok.status, 204);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).now, 'a.mkv');
  } finally {
    await s.stop();
  }
});

// 6. from-less or empty-from position cannot claim clockOwner
await scenario('[P0-6] from-less position cannot claim clockOwner or poison room', async () => {
  const s = await startServer(['a.mkv']);
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');
    await post(s.base, { type: 'load', from: 'm1', name: 'a.mkv' });

    await post(s.base, { type: 'position', t: 10, p: false }); // no from
    await post(s.base, { type: 'position', from: '', t: 11, p: false }); // empty from
    await sleep(250);

    assert.equal(obs.events.filter((e) => e.type === 'position').length, 0, 'from-less position relayed');
    assert.equal(obs.events.filter((e) => e.type === 'notice').length, 0, 'from-less position emitted notice');

    // Real master still claims cleanly with no impostor notice
    await post(s.base, { type: 'position', from: 'm1', t: 25, p: false });
    await waitUntil(() => obs.events.some((e) => e.type === 'position' && e.t === 25), 3000, 'real master position');
    assert.equal(obs.events.filter((e) => e.type === 'notice').length, 0, 'spurious two-masters notice');
    obs.close();
  } finally {
    await s.stop();
  }
});

// 7. Stale ended/skip & wrong-file ended are blocked
await scenario('[P0-7] stale ended/skip and wrong-file ended cannot advance queue', async () => {
  const s = await startServer(['a.mkv', 'b.mkv', 'c.mkv'], { STALE_TTL_MS: '5000' });
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');
    await post(s.base, { type: 'load', from: 'm1', name: 'a.mkv' });
    await post(s.base, { type: 'position', from: 'm1', t: 5, p: false, file: 'a.mkv' });
    await post(s.base, { type: 'enqueue', from: 'm1', name: 'b.mkv' });
    await post(s.base, { type: 'enqueue', from: 'm1', name: 'c.mkv' });
    await waitUntil(() => obs.events.some((e) => e.type === 'queue' && e.queue.length === 2), 3000, 'queue seeded');

    // Mark 'old' stale via wrong-file position
    await post(s.base, { type: 'position', from: 'old', t: 1, p: false, file: 'b.mkv' });
    // Stale skip must be dropped
    await post(s.base, { type: 'skip', from: 'old' });
    await sleep(250);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).now, 'a.mkv', 'stale skip advanced queue');

    // Active owner sending wrong-file ended must be dropped (and marks owner stale)
    await post(s.base, { type: 'ended', from: 'm1', file: 'c.mkv' });
    await sleep(250);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).now, 'a.mkv', 'wrong-file ended advanced queue');

    // Now m1 is stale: even a file-less ended from m1 must be dropped
    await post(s.base, { type: 'ended', from: 'm1' });
    await sleep(250);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).now, 'a.mkv', 'stale ended advanced queue');

    // Fresh client skip still works
    await post(s.base, { type: 'skip', from: 'obs' });
    await waitUntil(() => obs.events.some((e) => e.type === 'load' && e.name === 'b.mkv'), 3000, 'fresh skip worked');

    // New master with matching file ended works, and legacy file-less ended works
    await post(s.base, { type: 'position', from: 'm2', t: 1, p: false, file: 'b.mkv' });
    // Release m1 claim by waiting or testing via fresh server with matching/file-less ended
    obs.close();
  } finally {
    await s.stop();
  }

  // Backward compatibility: matching-file ended and file-less ended still advance
  const s2 = await startServer(['a.mkv', 'b.mkv', 'c.mkv']);
  try {
    const obs = rawSse(s2.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');
    await post(s2.base, { type: 'load', from: 'm', name: 'a.mkv' });
    await post(s2.base, { type: 'position', from: 'm', t: 1, p: false, file: 'a.mkv' });
    await post(s2.base, { type: 'enqueue', from: 'm', name: 'b.mkv' });
    await post(s2.base, { type: 'enqueue', from: 'm', name: 'c.mkv' });
    await post(s2.base, { type: 'ended', from: 'm', file: 'a.mkv' });
    await waitUntil(() => obs.events.some((e) => e.type === 'load' && e.name === 'b.mkv'), 3000, 'matching-file ended');
    await post(s2.base, { type: 'ended', from: 'm' }); // legacy file-less
    await waitUntil(() => obs.events.some((e) => e.type === 'load' && e.name === 'c.mkv'), 3000, 'file-less ended');
    obs.close();
  } finally {
    await s2.stop();
  }
});

// 8. Chat nick anti-spoofing: registered SSE client uses roster nick; unregistered chat is dropped
await scenario('[P0-8] chat uses roster nick for registered clients and drops unregistered chat', async () => {
  const s = await startServer(['a.mkv']);
  try {
    const alice = rawSse(s.base, 'alice', 'Alice');
    const bob = rawSse(s.base, 'bob', 'Bob');
    await waitUntil(() => alice.events.some((e) => e.type === 'join' && e.nick === 'Bob'), 3000, 'bob joined');

    // Bob tries to spoof Alice's nick in chat -> server must stamp roster nick 'Bob'
    await post(s.base, { type: 'chat', from: 'bob', nick: 'Alice', text: 'spoof attempt' });
    await waitUntil(() => alice.events.some((e) => e.type === 'chat' && e.text === 'spoof attempt'), 3000, 'bob chat');
    const spoofed = alice.events.find((e) => e.type === 'chat' && e.text === 'spoof attempt');
    assert.equal(spoofed.nick, 'Bob', `registered sender spoofed nick as ${spoofed.nick}`);

    // Unregistered poster attempting chat (e.g. spoofing Alice) must be DROPPED with 409
    const ghostRes = await post(s.base, { type: 'chat', from: 'ghost', nick: 'Alice', text: 'ghost spoof' });
    assert.equal(ghostRes.status, 409, `expected 409 for unregistered chat, got ${ghostRes.status}`);
    await sleep(250);
    assert.ok(!alice.events.some((e) => e.type === 'chat' && e.text === 'ghost spoof'), 'unregistered chat was relayed');

    // Replayed chat history contains only registered chat with authoritative roster nick
    const late = rawSse(s.base, 'late', 'Late');
    await waitUntil(() => late.events.some((e) => e.type === 'chat' && e.text === 'spoof attempt'), 3000, 'replayed chat');
    await sleep(150);
    assert.equal(late.events.find((e) => e.type === 'chat' && e.text === 'spoof attempt').nick, 'Bob');
    assert.ok(!late.events.some((e) => e.type === 'chat' && e.text === 'ghost spoof'), 'unregistered chat entered chatLog');

    late.close();
    bob.close();
    alice.close();
  } finally {
    await s.stop();
  }
});

// 9. DNS rebinding guard: reject unexpected public Host headers with 403
await scenario('[P0-9] Host header guard rejects DNS-rebound hosts (403) and allows tailnet/LAN hosts', async () => {
  const s = await startServer(['a.mkv'], { ALLOWED_HOSTS: 'watch.custom.org', INVITE_HOST: 'invite.custom.net' });
  try {
    // Public/rebound Host rejected on GET /files and GET /v/...
    for (const badHost of ['evil.example:8090', 'evil.ts.net.attacker.com:8090', '127.0.0.1.evil.com:8090', '999.0.0.1:8090']) {
      const rFiles = await rawRequest(s.port, `GET /files HTTP/1.1\r\nHost: ${badHost}\r\nConnection: close\r\n\r\n`);
      assert.match(rFiles, /^HTTP\/1\.1 403 /, `expected 403 on /files for Host=${badHost}, got: ${rFiles.slice(0, 60)}`);
      const rVid = await rawRequest(s.port, `GET /v/a.mkv HTTP/1.1\r\nHost: ${badHost}\r\nConnection: close\r\n\r\n`);
      assert.match(rVid, /^HTTP\/1\.1 403 /, `expected 403 on /v/a.mkv for Host=${badHost}, got: ${rVid.slice(0, 60)}`);
    }
    // One-time-per-host warning mentioning ALLOWED_HOSTS (evil.example:8090 hit twice -> logged once)
    await sleep(100);
    const evilLogs = s.out().split('\n').filter((l) => l.includes('rejected Host "evil.example:8090"'));
    assert.equal(evilLogs.length, 1, `expected one-time rejected Host warning, got ${evilLogs.length}:\n${s.out()}`);
    assert.ok(evilLogs[0].includes('ALLOWED_HOSTS'), `warning should mention ALLOWED_HOSTS: ${evilLogs[0]}`);

    // Legitimate hosts allowed: IPv4, IPv6, localhost, single-label LAN, *.local, *.ts.net, ALLOWED_HOSTS, INVITE_HOST
    for (const okHost of [
      `127.0.0.1:${s.port}`,
      `[::1]:${s.port}`,
      `localhost:${s.port}`,
      `pve:${s.port}`,
      `box.local:${s.port}`,
      `box.tail1234.ts.net:${s.port}`,
      `watch.custom.org:${s.port}`,
      `invite.custom.net:${s.port}`,
    ]) {
      const r = await rawRequest(s.port, `GET /files HTTP/1.1\r\nHost: ${okHost}\r\nConnection: close\r\n\r\n`);
      assert.match(r, /^HTTP\/1\.1 200 /, `expected 200 on /files for Host=${okHost}, got: ${r.slice(0, 60)}`);
    }
  } finally {
    await s.stop();
  }
});

// 10. from-less control commands are dropped (load, pause, play, seek, enqueue, skip, ended)
await scenario('[P0-10] from-less control commands cannot mutate room state', async () => {
  const s = await startServer(['a.mkv', 'b.mkv']);
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');

    await post(s.base, { type: 'load', name: 'a.mkv' });
    await post(s.base, { type: 'load', from: '', name: 'a.mkv' });
    await post(s.base, { type: 'enqueue', name: 'b.mkv' });
    await post(s.base, { type: 'pause' });
    await post(s.base, { type: 'seek', t: 42 });
    await post(s.base, { type: 'skip' });
    await post(s.base, { type: 'ended' });
    await sleep(250);

    const h = await (await fetch(`${s.base}/health`)).json();
    assert.equal(h.now, null, 'from-less load mutated now');
    assert.equal(h.queueLen, 0, 'from-less enqueue mutated queue');
    assert.equal(h.paused, false, 'from-less pause mutated paused');
    assert.equal(obs.events.filter((e) => e.type !== 'hello').length, 0, 'from-less control cmd relayed');
    obs.close();
  } finally {
    await s.stop();
  }
});

// 11. Anchored Range regex: Range: bytes=- -> 416; malformed Range: bytes=0-abc -> 200 (never 206)
await scenario('[P0-11] malformed Range headers never return bogus 206 (bytes=- -> 416, bytes=0-abc -> 200)', async () => {
  const s = await startServer(['a.mkv']);
  try {
    const emptyRange = await fetch(`${s.base}/v/a.mkv`, { headers: { range: 'bytes=-' } });
    assert.equal(emptyRange.status, 416, `expected 416 for Range: bytes=-, got ${emptyRange.status}`);

    const badEnd = await fetch(`${s.base}/v/a.mkv`, { headers: { range: 'bytes=0-abc' } });
    assert.equal(badEnd.status, 200, `expected 200 (ignored malformed range) for Range: bytes=0-abc, got ${badEnd.status}`);

    const junkPrefix = await fetch(`${s.base}/v/a.mkv`, { headers: { range: 'foo bytes=0-5bar' } });
    assert.equal(junkPrefix.status, 200, `expected 200 for unanchored Range, got ${junkPrefix.status}`);

    const valid = await fetch(`${s.base}/v/a.mkv`, { headers: { range: 'bytes=0-9' } });
    assert.equal(valid.status, 206);
    assert.equal(valid.headers.get('content-range'), 'bytes 0-9/4096');
  } finally {
    await s.stop();
  }
});

const failed = results.filter(([r]) => r === 'FAIL');
if (failed.length) {
  console.error(`\n${failed.length}/${results.length} P0 server test(s) failed:`);
  for (const [, name] of failed) console.error(`  - ${name}`);
  process.exit(1);
}
console.log(`\nPASS: all ${results.length} P0 server pins held`);
