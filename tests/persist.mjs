// Persistence test: the server must restore now/queue/pos from STATE_FILE
// across a restart, and must drop files that vanished from disk out of the
// restored queue (restore filter). Self-contained: spawns server.js with a
// temp VIDEOS_DIR and a STATE_FILE inside it.
// Usage: node tests/persist.mjs

import { strict as assert } from 'node:assert';
import { spawn } from 'node:child_process';
import { mkdtempSync, writeFileSync, rmSync, unlinkSync, chmodSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';
import { stopServer, rmWithRetry } from './helpers.mjs';

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..');
const PORT = 18900 + Math.floor(Math.random() * 90);
const BASE = `http://127.0.0.1:${PORT}`;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const dir = mkdtempSync(join(tmpdir(), 'wp-persist-'));
writeFileSync(join(dir, 'x.mp4'), Buffer.alloc(10000, 1));
writeFileSync(join(dir, 'y.mp4'), Buffer.alloc(8000, 2));
const STATE_FILE = join(dir, 'state.json');

const start = () =>
  spawn(process.execPath, [join(ROOT, 'server.js')], {
    env: { ...process.env, PORT: String(PORT), VIDEOS_DIR: dir, STATE_FILE },
    stdio: ['ignore', 'pipe', 'pipe'],
  });

let server = start();

const post = async (obj) => {
  const res = await fetch(`${BASE}/cmd`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(obj) });
  assert.equal(res.status, 204);
};

async function waitFor(want, ms = 5000, what = '') {
  const t0 = Date.now();
  while (Date.now() - t0 < ms) {
    try {
      if (await want()) return;
    } catch {}
    await sleep(100);
  }
  throw new Error(`timeout: ${what}`);
}
const waitUp = () => waitFor(async () => (await fetch(`${BASE}/files`)).ok, 5000, 'server up');
// "down" shows up as a refused connection (fetch throws), not as a status code
const waitDown = () =>
  waitFor(async () => {
    try {
      await fetch(`${BASE}/files`, { signal: AbortSignal.timeout(300) });
      return false; // still serving
    } catch {
      return true; // connection refused: down
    }
  }, 5000, 'server down');

// connect one SSE stream, grab the very first event (the hello), disconnect
async function grabHello() {
  const ctrl = new AbortController();
  try {
    const res = await fetch(`${BASE}/events?id=probe&nick=probe`, { signal: ctrl.signal });
    const reader = res.body.getReader();
    const dec = new TextDecoder();
    let buf = '';
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      const i = buf.indexOf('\n\n');
      if (i >= 0) {
        const line = buf.split('\n').find((l) => l.startsWith('data: '));
        return JSON.parse(line.slice(6));
      }
    }
  } finally {
    ctrl.abort();
  }
  throw new Error('no hello event arrived');
}

const restart = async () => {
  server.kill();
  await waitDown();
  server = start();
  await waitUp();
};

// restartWith: kill the server FIRST, then write the state file, then
// start — the exit-time write of a running server would otherwise
// overwrite the hand-written snapshot (the write happens on the kill).
const restartWith = async (saved) => {
  server.kill();
  await waitDown();
  writeFileSync(STATE_FILE, JSON.stringify(saved));
  server = start();
  await waitUp();
};

const cleanup = async (code) => {
  try { chmodSync(dir, 0o700); } catch {} // a locked dir would block the rm
  await stopServer(server, dir); // kill -> wait for the exit -> rm (F6/C1)
  process.exit(code);
};

try {
  await waitUp();

  // build a live room: playing x.mp4 at 42s, y.mp4 queued
  await post({ type: 'load', from: 'm', name: 'x.mp4' });
  await post({ type: 'enqueue', from: 'm', name: 'y.mp4' });
  await post({ type: 'position', from: 'm', t: 42, p: false });

  // restart on the same STATE_FILE: the room must come back
  await restart();
  const h = await grabHello();
  assert.equal(h.type, 'hello');
  assert.equal(h.now, 'x.mp4', 'now not restored');
  assert.deepEqual(h.queue, ['y.mp4'], 'queue not restored');
  // pos: M1-A — a restored room is ownerless; hello serves the FROZEN
  // restored position (nobody advanced the clock during the downtime).
  // The paused flag travels as-is from the room state (forcing p=true
  // would pause a reconnecting master: gate regression master_restart).
  assert.equal(h.pos, 42, `restored pos ${h.pos}, want the frozen 42`);
  assert.equal(h.p, false, 'restored paused flag must travel as-is');

  // second scenario: a queued file deleted from disk must not come back
  unlinkSync(join(dir, 'y.mp4'));
  await restart();
  const h2 = await grabHello();
  assert.deepEqual(h2.queue, [], 'vanished file stayed in the restored queue');
  assert.equal(h2.now, 'x.mp4', 'existing now was dropped by the restore filter');

  // audit3 F2: a garbage wall in state.json must not NaN the restored age
  // (NaN used to serialize as hello.pos = null for every late joiner)
  writeFileSync(STATE_FILE, JSON.stringify({ now: 'x.mp4', queue: ['y.mp4'], pos: 7, paused: false, dur: 60, wall: 'x' }));
  await restart();
  const h3 = await grabHello();
  assert.equal(h3.now, 'x.mp4', 'garbage wall dropped the restore');
  assert.ok(Number.isFinite(h3.pos) && h3.pos >= 7 && h3.pos <= 10, `garbage wall must not poison hello.pos, got ${h3.pos}`);

  // m2-503: a restart with an UNREADABLE videos dir (transient, e.g. a
  // pending mount) must not drop the persisted room — restore follows the
  // runtime w1-1/I-3 semantics: a null listing is "cannot read", not "empty".
  // Root cannot be locked out of a directory, so this scenario needs a
  // non-root runner and is skipped for root.
  if (typeof process.getuid !== 'function' || process.getuid() !== 0) {
    writeFileSync(STATE_FILE, JSON.stringify({ now: 'x.mp4', queue: ['y.mp4'], pos: 100, paused: false, dur: 600, wall: Date.now() }));
    // execute-only: readdir fails (list() -> null) while state.json stays
    // readable — the production shape (STATE_FILE lives outside VIDEOS_DIR,
    // e.g. /var/lib/watchparty), so ONLY the listing is lost
    chmodSync(dir, 0o111);
    await restart();
    const h4 = await grabHello();
    assert.equal(h4.now, 'x.mp4', 'unreadable dir wiped the restored now');
    assert.deepEqual(h4.queue, ['y.mp4'], 'unreadable dir wiped the restored queue');
    assert.ok(Number.isFinite(h4.pos) && h4.pos >= 100 && h4.pos <= 103, `unreadable dir dropped the restored pos: ${h4.pos}`);
    chmodSync(dir, 0o700); // dir readable again: the disk filter applies once more
    await restart();
    const h5 = await grabHello();
    assert.equal(h5.now, 'x.mp4', 'recovered dir lost the restored now');
    assert.deepEqual(h5.queue, [], 'recovered dir must filter vanished files again');
  } else {
    console.log('SKIP: the m2-503 scenario needs a non-root runner (root reads through a locked dir)');
  }

  // F10 S3 (B1-1 + M2-02): the paused flag restores INDEPENDENTLY of the
  // position. A room that was paused while it had no position yet (a lone
  // follower paused it; no clock owner ever beat) must come back PAUSED.
  // The strict compare also kills the coercion nit: a hand-corrupted
  // paused:"false" must NOT become a pause.
  await restartWith({ now: 'x.mp4', queue: [], pos: null, paused: true, wall: Date.now() });
  const h6 = await grabHello();
  assert.equal(h6.p, true, `the paused room lost its pause across the restart: ${JSON.stringify(h6)}`);
  assert.equal(h6.pos, undefined, `the room has no position — the hello must not invent one: ${JSON.stringify(h6)}`);

  // a numeric position keeps the pause and the position
  await restartWith({ now: 'x.mp4', queue: [], pos: 12, paused: true, wall: Date.now() });
  const h7 = await grabHello();
  assert.equal(h7.p, true, `the restored room lost its pause: ${JSON.stringify(h7)}`);
  assert.equal(h7.pos, 12, `the restored position moved: ${JSON.stringify(h7)}`);

  // a hand-corrupted paused:"false" is not a pause (the strict compare)
  await restartWith({ now: 'x.mp4', queue: [], pos: 12, paused: 'false', wall: Date.now() });
  const h8 = await grabHello();
  assert.equal(h8.p, false, `the string "false" was coerced into a pause: ${JSON.stringify(h8)}`);

  console.log('PASS: room state persisted across restarts, vanished files filtered');
  await cleanup(0);
} catch (e) {
  console.error('FAIL:', e.message);
  await cleanup(1);
}
