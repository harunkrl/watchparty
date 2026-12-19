// P1 server robustness, persistence, protocol & rate-limit regression tests.
// Uses PORT=0 (ephemeral port) so it never collides with other test bands.
// Usage: node tests/p1_server.mjs

import { strict as assert } from 'node:assert';
import { spawn } from 'node:child_process';
import { mkdtempSync, writeFileSync, readFileSync, existsSync, chmodSync, mkdirSync, symlinkSync } from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import { tmpdir } from 'node:os';
import { join, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';
import { stopServer, rmWithRetry } from './helpers.mjs';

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

async function startServer(files = ['a.mkv', 'b.mkv'], opts = {}) {
  const dir = opts.dir || mkdtempSync(join(tmpdir(), 'wp-p1-'));
  for (const f of files) writeFileSync(join(dir, f), Buffer.alloc(4096, 1));
  const stateFile = opts.stateFile || join(dir, 'state.json');
  if (opts.rawState !== undefined) writeFileSync(stateFile, opts.rawState);
  if (opts.rawBak !== undefined) writeFileSync(`${stateFile}.bak`, opts.rawBak);
  const proc = spawn(process.execPath, [join(ROOT, 'server.js')], {
    env: { ...process.env, PORT: '0', VIDEOS_DIR: dir, STATE_FILE: stateFile, ...(opts.env || {}) },
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let out = '';
  proc.stdout.on('data', (d) => (out += d));
  proc.stderr.on('data', (d) => (out += d));
  const m = await waitUntil(() => {
    if (proc.exitCode !== null || proc.signalCode !== null) {
      throw new Error(`server exited prematurely (${proc.exitCode}/${proc.signalCode}):\n${out}`);
    }
    return /on http:\/\/0\.0\.0\.0:(\d+)/.exec(out);
  }, 8000, 'server boot log');
  const port = Number(m[1]);
  const base = `http://127.0.0.1:${port}`;
  await waitUntil(async () => (await fetch(`${base}/health`).catch(() => null))?.ok, 5000, 'server health');
  return {
    dir,
    stateFile,
    port,
    base,
    proc,
    out: () => out,
    stop: async () => {
      try { chmodSync(dir, 0o700); } catch {}
      await stopServer(proc, dir);
    },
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

async function firstHello(base, id = 'probe') {
  const c = rawSse(base, id, id);
  await waitUntil(() => c.events.some((e) => e.type === 'hello'), 3000, 'hello');
  const h = c.events.find((e) => e.type === 'hello');
  c.close();
  return h;
}

async function post(base, obj, headers = {}) {
  return fetch(`${base}/cmd`, {
    method: 'POST',
    headers: { 'content-type': 'application/json', ...headers },
    body: JSON.stringify(obj),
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

// 1. restoreState handles JSON null/primitives/arrays (falling back to .bak) and filters non-string now/queue
await scenario('[P1-1] restoreState falls back on JSON null/primitives and rejects non-string now/queue', async () => {
  // (a) state.json is JSON "null" -> falls back to .bak without crashing
  const s1 = await startServer(['a.mkv', 'b.mkv'], {
    rawState: 'null',
    rawBak: JSON.stringify({ now: 'a.mkv', queue: ['b.mkv'], pos: 15, paused: true, dur: 60, wall: Date.now() }),
  });
  try {
    const h = await firstHello(s1.base, 'p1a');
    assert.equal(h.now, 'a.mkv', `expected backup restore now=a.mkv, got ${h.now}`);
    assert.deepEqual(h.queue, ['b.mkv']);
    assert.equal(h.p, true);
    assert.equal(h.pos, 15);
    assert.ok(/backup/i.test(s1.out()), 'fallback to .bak should be logged');
  } finally {
    await s1.stop();
  }

  // (b) state.json is JSON array "[]" with no .bak -> clean empty room, no boot crash
  const s2 = await startServer(['a.mkv'], { rawState: '[]' });
  try {
    const h = await firstHello(s2.base, 'p1b');
    assert.equal(h.now, null);
    assert.deepEqual(h.queue, []);
  } finally {
    await s2.stop();
  }

  // (c) non-string now/queue rejected even when VIDEOS_DIR is unreadable (list() === null)
  if (typeof process.getuid !== 'function' || process.getuid() !== 0) {
    const dir = mkdtempSync(join(tmpdir(), 'wp-p1-unreadable-'));
    const stateDir = mkdtempSync(join(tmpdir(), 'wp-p1-state-'));
    const stateFile = join(stateDir, 'state.json');
    writeFileSync(join(dir, 'a.mkv'), Buffer.alloc(1024, 1));
    writeFileSync(stateFile, JSON.stringify({ now: 123, queue: [42, null, '', 'a.mkv'], pos: 5, paused: false, wall: Date.now() }));
    chmodSync(dir, 0o111);
    const s3 = await startServer([], { dir, stateFile });
    try {
      const h = await firstHello(s3.base, 'p1c');
      assert.equal(h.now, null, `non-string now leaked into hello: ${JSON.stringify(h.now)}`);
      assert.deepEqual(h.queue, ['a.mkv'], `non-string queue items leaked: ${JSON.stringify(h.queue)}`);
    } finally {
      await s3.stop();
      rmWithRetry(stateDir);
    }
  }
});

// 2. persistAndExit clears persistRetryTimer, closes server, and writes durable JSON via writable handle
await scenario('[P1-2] persistAndExit cleans up retry timer and writes valid state atomically', async () => {
  const s = await startServer(['a.mkv', 'b.mkv']);
  try {
    // Make dir read-only so debounced flush fails and arms persistRetryTimer
    chmodSync(s.dir, 0o500);
    assert.equal((await post(s.base, { type: 'load', from: 'm', name: 'a.mkv' })).status, 204);
    assert.equal((await post(s.base, { type: 'enqueue', from: 'm', name: 'b.mkv' })).status, 204);
    await waitUntil(() => /state persistence failed/i.test(s.out()), 6000, 'failed persist log');

    // Restore permissions right before SIGTERM: exit write must succeed cleanly without racing retry timer
    chmodSync(s.dir, 0o700);
    const exited = new Promise((r) => s.proc.once('exit', (code, sig) => r({ code, sig })));
    s.proc.kill('SIGTERM');
    const res = await Promise.race([exited, sleep(5000).then(() => null)]);
    assert.ok(res && res.code === 0, `expected clean exit(0), got ${JSON.stringify(res)}\n${s.out()}`);
    assert.ok(existsSync(s.stateFile), 'state.json not written on exit');
    assert.ok(!existsSync(`${s.stateFile}.tmp`), 'stale state.json.tmp left behind');
    const saved = JSON.parse(readFileSync(s.stateFile, 'utf8'));
    assert.equal(saved.now, 'a.mkv');
    assert.deepEqual(saved.queue, ['b.mkv']);
  } finally {
    await s.stop();
  }
});

// 3. Pause/play clock inflation fix in hello.pos
await scenario('[P1-3] pause snapshots elapsed time and play does not add paused duration to hello.pos', async () => {
  const s = await startServer(['a.mkv']);
  try {
    assert.equal((await post(s.base, { type: 'load', from: 'm', name: 'a.mkv' })).status, 204);
    assert.equal((await post(s.base, { type: 'position', from: 'm', t: 100, p: false, file: 'a.mkv' })).status, 204);
    await sleep(600); // ~0.6s playing
    assert.equal((await post(s.base, { type: 'pause', from: 'm' })).status, 204);
    await sleep(1600); // 1.6s spent PAUSED with no heartbeats
    assert.equal((await post(s.base, { type: 'play', from: 'm' })).status, 204);

    const h = await firstHello(s.base, 'joiner');
    assert.equal(h.p, false, 'room should be playing after play');
    assert.ok(
      h.pos >= 100.4 && h.pos < 101.4,
      `paused duration inflated hello.pos: got ${h.pos} (expected ~100.6, not ~102.2)`
    );
  } finally {
    await s.stop();
  }
});

// 4. POST /cmd UTF-8 split-chunk reassembly & true byte-length cap
await scenario('[P1-4] POST /cmd preserves multi-byte UTF-8 split across chunks and caps by true bytes', async () => {
  const s = await startServer(['a.mkv']);
  try {
    const alice = rawSse(s.base, 'alice', 'Alice');
    const bob = rawSse(s.base, 'bob', 'Bob');
    await waitUntil(() => alice.events.some((e) => e.type === 'join' && e.nick === 'Bob'), 3000, 'bob joined');

    const msg = 'selam ğşİ 🎬 watchparty';
    const payload = Buffer.from(JSON.stringify({ type: 'chat', from: 'bob', text: msg }), 'utf8');
    // Split directly inside the 4-byte UTF-8 sequence of 🎬
    const emojiIdx = payload.indexOf(Buffer.from('🎬', 'utf8'));
    assert.ok(emojiIdx > 0, 'emoji bytes not found');
    const part1 = payload.subarray(0, emojiIdx + 2);
    const part2 = payload.subarray(emojiIdx + 2);

    const rawResp = await new Promise((resolve, reject) => {
      const sock = net.connect(s.port, '127.0.0.1', () => {
        sock.write(
          `POST /cmd HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: ${payload.length}\r\nConnection: close\r\n\r\n`
        );
        sock.write(part1);
        setTimeout(() => sock.write(part2), 30);
      });
      let data = '';
      sock.on('data', (c) => (data += c.toString('utf8')));
      sock.on('close', () => resolve(data));
      sock.on('error', reject);
    });
    assert.match(rawResp, /^HTTP\/1\.1 204 /, `split UTF-8 POST failed: ${rawResp.slice(0, 60)}`);

    await waitUntil(() => alice.events.some((e) => e.type === 'chat'), 3000, 'chat received');
    const got = alice.events.find((e) => e.type === 'chat');
    assert.equal(got.text, msg, `UTF-8 corrupted across TCP chunk split: ${JSON.stringify(got.text)}`);

    // True byte cap: 2500 4-byte emoji = 5000 UTF-16 code units (< 8192) but 10000+ UTF-8 bytes (> 8192) -> 413
    const overBytes = await post(s.base, { type: 'chat', from: 'bob', text: '🎬'.repeat(2500) });
    assert.equal(overBytes.status, 413, `expected 413 for >8192 UTF-8 bytes, got ${overBytes.status}`);

    // Unconvertible object fields like {toString: null} do not crash into 500
    const weird = await post(s.base, { type: { toString: null, valueOf: null }, from: 'bob' });
    assert.equal(weird.status, 204);

    bob.close();
    alice.close();
  } finally {
    await s.stop();
  }
});

// 5. traceCmd rate-limit eviction cannot be bypassed by rotating >64 distinct types
await scenario('[P1-5] traceCmd keeps active rate limits intact under 100 rotating fake types', async () => {
  const s = await startServer(['a.mkv']);
  try {
    const sender = rawSse(s.base, 'u', 'U');
    await waitUntil(() => sender.events.some((e) => e.type === 'hello'), 3000, 'sender registered');

    // Seed 'chat' rate limit
    assert.equal((await post(s.base, { type: 'chat', from: 'u', text: 'first' })).status, 204);
    // Flood 100 distinct rotating fake types inside the same 1s window
    for (let i = 0; i < 100; i++) {
      await post(s.base, { type: `fake${i}`, from: 'u' });
    }
    // Send 15 more chats inside the same window — 'chat' must STILL be rate-limited!
    for (let i = 0; i < 15; i++) {
      await post(s.base, { type: 'chat', from: 'u', text: `burst ${i}` });
    }
    await sleep(1250); // let 1s summary timers flush

    const lines = s.out().split('\n');
    const chatLines = lines.filter((l) => l.startsWith('cmd: chat'));
    assert.ok(chatLines.length <= 2, `rotating types bypassed chat rate limit (${chatLines.length} lines): ${JSON.stringify(chatLines)}`);
    const otherLines = lines.filter((l) => l.startsWith('cmd: other'));
    assert.ok(otherLines.length >= 1 && otherLines.length <= 2, `overflow types did not collapse into cmd: other: ${JSON.stringify(otherLines)}`);
    const fakeLines = lines.filter((l) => l.startsWith('cmd: fake'));
    assert.ok(fakeLines.length <= 64, `traceState exceeded cap (${fakeLines.length} fake lines)`);

    sender.close();
  } finally {
    await s.stop();
  }
});

// 6. /events id cap (>128 -> 400) & centralized env var bounds (negative knobs & whitespace PORT)
await scenario('[P1-6] /events rejects id > 128 chars (400) and negative env knobs fall back cleanly', async () => {
  const s = await startServer(['a.mkv'], {
    env: {
      SSE_MAX_BUFFER: '-1',
      EXIT_DRAIN_MS: '-50',
      STALE_TTL_MS: '-10',
      STALE_MAX: '-1',
      CLAIM_FRESH_MS: '-100',
    },
  });
  try {
    // id > 128 -> 400
    const tooLong = await fetch(`${s.base}/events?id=${'x'.repeat(129)}&nick=Long`);
    assert.equal(tooLong.status, 400, `expected 400 for 129-char id, got ${tooLong.status}`);

    // id == 128 -> 200 and receives hello (proves negative SSE_MAX_BUFFER fell back to 4MB, not -1!)
    const h = await firstHello(s.base, 'y'.repeat(128));
    assert.equal(h.type, 'hello');

    // PORT=" " must fall back to 8090 (not ephemeral port 0!)
    const probeDir = mkdtempSync(join(tmpdir(), 'wp-p1-port-'));
    const p = spawn(process.execPath, [join(ROOT, 'server.js')], {
      env: { ...process.env, PORT: '   ', VIDEOS_DIR: probeDir, STATE_FILE: join(probeDir, 'state.json') },
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    let pout = '';
    p.stdout.on('data', (d) => (pout += d));
    p.stderr.on('data', (d) => (pout += d));
    try {
      await waitUntil(() => /0\.0\.0\.0:8090|EADDRINUSE.*8090/.test(pout), 5000, `PORT=" " did not resolve to 8090:\n${pout}`);
    } finally {
      await stopServer(p, probeDir);
    }
  } finally {
    await s.stop();
  }
});

// 7. Unregistered chat -> 409 + declarative CMD_GATES (stale enqueue, wrong-file play/pause)
await scenario('[P1-7] unregistered chat returns 409; stale enqueue and wrong-file play/pause are blocked', async () => {
  const s = await startServer(['a.mkv', 'b.mkv'], { env: { STALE_TTL_MS: '5000' } });
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');

    // Unregistered chat -> 409
    const r409 = await post(s.base, { type: 'chat', from: 'unreg', nick: 'Ghost', text: 'nope' });
    assert.equal(r409.status, 409, `expected 409 for unregistered chat, got ${r409.status}`);

    // Load a.mkv
    assert.equal((await post(s.base, { type: 'load', from: 'm', name: 'a.mkv' })).status, 204);

    // Wrong-file pause -> dropped, room stays playing, poster marked stale, notice emitted
    assert.equal((await post(s.base, { type: 'pause', from: 'old', file: 'b.mkv' })).status, 204);
    await sleep(200);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).paused, false, 'wrong-file pause paused the room');
    assert.ok(obs.events.some((e) => e.type === 'notice' && /moved on/.test(e.text)), 'wrong-file pause did not emit moved-on notice');

    // Stale poster cannot enqueue either
    assert.equal((await post(s.base, { type: 'enqueue', from: 'old', name: 'b.mkv' })).status, 204);
    await sleep(200);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).queueLen, 0, 'stale client was allowed to enqueue');

    // Legacy file-less pause/play and fresh enqueue still work
    assert.equal((await post(s.base, { type: 'pause', from: 'm' })).status, 204);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).paused, true);
    assert.equal((await post(s.base, { type: 'play', from: 'm', file: 'b.mkv' })).status, 204); // wrong-file play dropped
    assert.equal((await (await fetch(`${s.base}/health`)).json()).paused, true, 'wrong-file play resumed the room');
    assert.equal((await post(s.base, { type: 'play', from: 'obs' })).status, 204); // fresh file-less play works
    assert.equal((await (await fetch(`${s.base}/health`)).json()).paused, false);
    assert.equal((await post(s.base, { type: 'enqueue', from: 'obs', name: 'b.mkv' })).status, 204);
    assert.equal((await (await fetch(`${s.base}/health`)).json()).queueLen, 1);

    obs.close();
  } finally {
    await s.stop();
  }
});

// 8. F-S1 (cross-review R2): list()/listSubs() list only servable entries
await scenario('[P1-8] /files, /subs and /library hide directories and escaping symlinks; the poison is not loadable, enqueueable or restored', async () => {
  let s = await startServer(['a.mkv', 'b.mkv']);
  try {
    mkdirSync(join(s.dir, 'dir.mkv'));
    symlinkSync('/etc/passwd', join(s.dir, 'evil.mkv')); // escapes VIDEOS: 404 on /v/
    symlinkSync(join(s.dir, 'a.mkv'), join(s.dir, 'alias.mkv')); // in-dir: servable
    writeFileSync(join(s.dir, 'a.tr.srt'), 'sub');
    mkdirSync(join(s.dir, 'dir.srt'));
    const files = await (await fetch(`${s.base}/files`)).json();
    assert.deepEqual(files, ['a.mkv', 'alias.mkv', 'b.mkv'], `files = ${JSON.stringify(files)}`);
    const subs = await (await fetch(`${s.base}/subs`)).json();
    assert.deepEqual(subs, ['a.tr.srt'], `subs = ${JSON.stringify(subs)}`);
    const lib = await (await fetch(`${s.base}/library`)).json();
    assert.deepEqual(lib.map((x) => x.name), ['a.mkv', 'alias.mkv', 'b.mkv'], `library = ${JSON.stringify(lib)}`);

    const obs = rawSse(s.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');
    for (const name of ['evil.mkv', 'dir.mkv']) {
      assert.equal((await post(s.base, { type: 'load', from: 'obs', name })).status, 204);
      assert.equal((await post(s.base, { type: 'enqueue', from: 'obs', name })).status, 204);
      await sleep(100);
      const h = await (await fetch(`${s.base}/health`)).json();
      assert.equal(h.now, null, `${name} was loaded`);
      assert.equal(h.queueLen, 0, `${name} was enqueued`);
    }
    obs.close();
  } finally {
    await s.stop();
  }
  // a persisted poison is not restored either: the room comes back idle
  const dir2 = mkdtempSync(join(tmpdir(), 'wp-p1-poison-'));
  symlinkSync('/etc/passwd', join(dir2, 'evil.mkv'));
  mkdirSync(join(dir2, 'dir.mkv'));
  s = await startServer(['a.mkv', 'b.mkv'], {
    dir: dir2,
    rawState: JSON.stringify({ now: 'evil.mkv', pos: 3, paused: false, queue: ['dir.mkv', 'b.mkv'] }),
  });
  try {
    const h = await (await fetch(`${s.base}/health`)).json();
    assert.equal(h.now, null, `restored the poison now=${h.now}`);
    assert.equal(h.queueLen, 1, `restored a non-servable queue entry: ${h.queueLen}`);
  } finally {
    await s.stop();
  }
});

// 9. F-S2 (cross-review R2, DECIDED): the file-less position path stays relayed and is logged
await scenario('[P1-9] a file-less position is relayed (decided legacy path) and logged; a non-owner file-matching position is not relayed', async () => {
  const s = await startServer(['a.mkv', 'b.mkv']);
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');
    assert.equal((await post(s.base, { type: 'load', from: 'm', name: 'a.mkv' })).status, 204);
    const positions = () => obs.events.filter((e) => e.type === 'position');

    // file-less: relayed (first heartbeat claims the clock) and LOGGED — the decision is visible, not silent
    assert.equal((await post(s.base, { type: 'position', from: 'old', t: 999, p: false })).status, 204);
    await waitUntil(() => positions().some((e) => e.from === 'old' && e.t === 999), 3000, 'file-less position relayed');
    assert.ok(/file-less position from "old" relayed/.test(s.out()), 'the file-less position was not logged');
    assert.ok(!obs.events.some((e) => e.type === 'notice' && /moved on/.test(e.text)), 'a file-less position must not emit the moved-on notice');

    // another id's file-matching position: not the owner -> one impostor notice, nothing relayed
    assert.equal((await post(s.base, { type: 'position', from: 'm', t: 5, p: true, file: 'a.mkv' })).status, 204);
    await waitUntil(() => obs.events.some((e) => e.type === 'notice' && /two masters/.test(e.text)), 3000, 'impostor notice');
    assert.equal(positions().filter((e) => e.from === 'm').length, 0, 'a non-owner position was relayed');
    const h = await firstHello(s.base, 'joiner');
    assert.ok(h.pos >= 999 && h.pos < 1005, `hello.pos = ${h.pos}: the owner's position did not land`);
    obs.close();
  } finally {
    await s.stop();
  }
});

// 10. F-S4 (cross-review R2): a forged POST-only id flood cannot relay one notice per id
await scenario('[P1-10] 70 forged impostor ids relay one room-wide notice; a connected second master still gets its own', async () => {
  const s = await startServer(['a.mkv', 'b.mkv'], { env: { CLAIM_FRESH_MS: '60000' } });
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    const m2 = rawSse(s.base, 'm2', 'Second');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');
    assert.equal((await post(s.base, { type: 'load', from: 'm1', name: 'a.mkv' })).status, 204);
    assert.equal((await post(s.base, { type: 'position', from: 'm1', t: 1, p: false, file: 'a.mkv' })).status, 204);
    for (let i = 0; i < 70; i++) {
      assert.equal((await post(s.base, { type: 'position', from: `forged-${i}`, t: 999, p: false, file: 'a.mkv' })).status, 204);
    }
    assert.equal((await post(s.base, { type: 'position', from: 'm2', t: 999, p: false, file: 'a.mkv' })).status, 204);
    await sleep(300);
    const heard = obs.events.filter((e) => e.type === 'notice' && /two masters/.test(e.text));
    assert.equal(heard.length, 1, `the room heard ${heard.length} two-masters notices, want 1`);
    assert.ok(m2.events.some((e) => e.type === 'notice' && e.from === 'm2' && /two masters/.test(e.text)), 'the connected second master did not get its own notice');
    const h = await firstHello(s.base, 'joiner');
    assert.ok(h.pos < 5, `hello.pos = ${h.pos}: a forged position poisoned the room`);
    obs.close();
    m2.close();
  } finally {
    await s.stop();
  }
});

// 11. INVITE_HOST overrides hello.invite (and suppresses inviteAlt)
await scenario('[P1-11] INVITE_HOST overrides advertised hello invite address', async () => {
  const s = await startServer(['a.mkv'], { env: { INVITE_HOST: 'watch.custom.ts.net' } });
  try {
    const h = await firstHello(s.base, 'inv1');
    assert.equal(h.invite, `http://watch.custom.ts.net:${s.port}`, `hello.invite = ${h.invite}`);
    assert.equal(h.inviteAlt, undefined, `hello.inviteAlt = ${h.inviteAlt}`);
  } finally {
    await s.stop();
  }
});

// 12. Server-side queue and listener/roster caps (MAX_QUEUE, MAX_LISTENERS)
await scenario('[P1-12] MAX_QUEUE caps enqueue and restore; MAX_LISTENERS caps SSE connections at 503', async () => {
  let s = await startServer(['a.mkv', 'b.mkv', 'c.mkv', 'd.mkv'], {
    env: { MAX_QUEUE: '2', MAX_LISTENERS: '2' },
    rawState: JSON.stringify({ now: null, queue: ['a.mkv', 'b.mkv', 'c.mkv', 'a.mkv'], paused: false }),
  });
  try {
    const h0 = await (await fetch(`${s.base}/health`)).json();
    assert.equal(h0.queueLen, 2, `restored queue exceeded MAX_QUEUE: ${h0.queueLen}`);

    const c1 = rawSse(s.base, 'c1', 'One');
    const c2 = rawSse(s.base, 'c2', 'Two');
    await waitUntil(() => c1.events.some((e) => e.type === 'hello') && c2.events.some((e) => e.type === 'hello'), 3000, 'two listeners connected');

    // 3rd SSE connection rejected with 503
    const r503 = await fetch(`${s.base}/events?id=c3&nick=Three`);
    assert.equal(r503.status, 503, `expected 503 at MAX_LISTENERS=2, got ${r503.status}`);

    // Enqueue beyond MAX_QUEUE=2 is ignored and emits notice
    assert.equal((await post(s.base, { type: 'enqueue', from: 'c1', name: 'c.mkv' })).status, 204);
    await waitUntil(() => c1.events.some((e) => e.type === 'notice' && /queue is full/.test(e.text)), 3000, 'queue full notice');
    assert.equal((await (await fetch(`${s.base}/health`)).json()).queueLen, 2, 'queue grew past MAX_QUEUE');

    // Closing one listener frees the slot for c3
    c2.close();
    await waitUntil(async () => (await (await fetch(`${s.base}/health`)).json()).listeners === 1, 3000, 'c2 disconnected');
    const h3 = await firstHello(s.base, 'c3');
    assert.equal(h3.type, 'hello');
    c1.close();
  } finally {
    await s.stop();
  }
});

// 13. Non-owner file-less position is dropped and NOT logged as relayed
await scenario('[P1-13] non-owner file-less position does not emit relayed log', async () => {
  const s = await startServer(['a.mkv', 'b.mkv'], { env: { CLAIM_FRESH_MS: '60000' } });
  try {
    const obs = rawSse(s.base, 'obs', 'Obs');
    await waitUntil(() => obs.events.some((e) => e.type === 'hello'), 3000, 'hello');
    assert.equal((await post(s.base, { type: 'load', from: 'm1', name: 'a.mkv' })).status, 204);
    assert.equal((await post(s.base, { type: 'position', from: 'm1', t: 10, p: false, file: 'a.mkv' })).status, 204);
    assert.equal((await post(s.base, { type: 'position', from: 'impostor', t: 99, p: false })).status, 204);
    await sleep(200);
    assert.ok(!/file-less position from "impostor" relayed/.test(s.out()), `dropped non-owner position logged as relayed:\n${s.out()}`);
    obs.close();
  } finally {
    await s.stop();
  }
});

const failed = results.filter(([r]) => r === 'FAIL');
if (failed.length) {
  console.error(`\n${failed.length}/${results.length} P1 server test(s) failed:`);
  for (const [, name] of failed) console.error(`  - ${name}`);
  process.exit(1);
}
console.log(`\nPASS: all ${results.length} P1 server pins held`);
