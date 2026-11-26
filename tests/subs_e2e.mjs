// The subtitle-landing pin (F1-A): tests/ pins /subs listing, /sub HTTP and
// /library pairing — but NOTHING asserted that a subtitle track actually
// LANDS IN MPV after a load. This suite drives the real client (real
// server, real mpv) through the flows a user hits and asserts, over the
// CLIENT'S own mpv IPC socket, that an external sidecar is SELECTED and its
// TEXT is live at a known timestamp:
//   (a) headless `play`            — StartLoad -> WaitLive -> AttachSubs
//   (b) lobby Enter-resume (pty)   — ResumeLobby re-attach in a paused room
//   (c) follower auto-join (pty)   — follower parked on the card, master
//                                    starts the SAME file
//   (d) `/sub <name>` attach (pty) — named sidecar becomes the selected track
//   (e) follower joins a LIVE room — hello live path (startLoad ->
//                                    continueLoad), master PLAYING and PAUSED
//   (f) slow link                  — a proxy delays the /v/ response head by
//                                    7000ms; the film must PLAY and the
//                                    sidecar must be SELECTED within 15s.
//                                    The ENGINE attaches the sidecar when
//                                    the file is observed live (poll
//                                    backstop, F1), so a slow load still
//                                    gets its subtitles.
//   History: (f) was RED on v1.10.0 — WaitLive's 5s budget gave up and
//   nothing retried, so a late-live load never got its sidecar.
//
// Ports: 20400-20499 is this suite's band (SERVER 20400-20449, PROXY
// 20450-20499, randomized inside it). Taken elsewhere: 18000-18999 (CI),
// 19500-19899 (status_render), 19950-19999 (room_pause), 20100+ (lobby.mjs).
// The mpv under test is whatever PATH resolves (prepend to override).
// Requires mpv + ffmpeg + script(1); SKIPs (exit 0) when missing.
// Run: node tests/subs_e2e.mjs [--bin client-go/watchparty]
import { execSync, spawn } from 'node:child_process';
import { appendFileSync, existsSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { createConnection } from 'node:net';
import { tmpdir } from 'node:os';
import http from 'node:http';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { stopServer, rmWithRetry } from './helpers.mjs';

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..');

function has(bin) {
  try { execSync(`command -v ${bin}`, { stdio: 'ignore' }); return true; } catch { return false; }
}
if (!has('mpv') || !has('ffmpeg') || !has('script')) {
  console.log('SKIP: need mpv, ffmpeg and script(1) in PATH');
  process.exit(0);
}
const argv = process.argv.slice(2);
const binIdx = argv.indexOf('--bin');
const BIN = binIdx >= 0 ? argv[binIdx + 1] : join(ROOT, 'client-go/watchparty');
if (!existsSync(BIN)) {
  console.error(`missing ${BIN} — build it first: cd client-go && go build -o watchparty .`);
  process.exit(2);
}

const PORT = 20400 + Math.floor(Math.random() * 50); // server: 20400-20449
const PROXY_PORT = PORT + 50;                        // slow-link proxy: 20450-20499
const BASE = `http://127.0.0.1:${PORT}`;
const SLOW_V_DELAY = 7000;                           // leg (f): /v/ head delay (must exceed mpv.LoadWait)
const JOIN_BUDGET = 8000;                            // leg (e): sidecar within 8s of the join
const SLOW_BUDGET = 15000;                           // leg (f): sidecar within 15s of the play
const MPV_ARGS = '--vo=null --ao=null --no-config --force-window=no';
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const T0 = Date.now();
const log = (...a) => console.log(`[${((Date.now() - T0) / 1000).toFixed(1)}s]`, ...a);
log(`mpv under test: ${execSync('mpv --version', { encoding: 'utf8' }).split('\n')[0].trim()}`);
const failures = [];
const check = (ok, what) => {
  console.log(`${ok ? 'PASS' : 'FAIL'} ${what}`);
  if (!ok) failures.push(what);
};

// ---------------------------------------------------------------- fixtures
const dir = mkdtempSync(join(tmpdir(), 'wp-subs-e2e-'));
const ptyLog = join(dir, 'pty.log');
execSync('ffmpeg -y -loglevel error -f lavfi -i testsrc2=duration=16:size=320x240:rate=10 ' +
  '-f lavfi -i sine=frequency=440:duration=16 -c:v libx264 -preset ultrafast -c:a aac ' +
  '-movflags +faststart ' + join(dir, 'movie.mp4')); // faststart: ONE range request can start the film
// unique text every 2s so a wrong-cue / dropped-cue regression cannot pass
const cue = (n, a, b, text) => `${n}\n00:00:${String(a).padStart(2, '0')},000 --> 00:00:${String(b).padStart(2, '0')},000\n${text}\n\n`;
writeFileSync(join(dir, 'movie.srt'),
  cue(1, 0, 2, 'EN cue one') + cue(2, 2, 4, 'EN cue two') + cue(3, 4, 6, 'EN cue three') +
  cue(4, 6, 8, 'EN cue four') + cue(5, 8, 10, 'EN cue five'));
writeFileSync(join(dir, 'movie.tr.srt'),
  cue(1, 0, 2, 'TR cue bir') + cue(2, 2, 4, 'TR cue iki') + cue(3, 4, 6, 'TR cue uc') +
  cue(4, 6, 8, 'TR cue dort') + cue(5, 8, 10, 'TR cue bes'));

// ----------------------------------------------------------------- server
const server = spawn(process.execPath, [join(ROOT, 'server.js')], {
  env: { ...process.env, PORT: String(PORT), VIDEOS_DIR: dir, STATE_FILE: join(dir, 'state.json') },
  stdio: ['ignore', 'pipe', 'pipe'],
});
let serverOut = '';
server.stdout.on('data', (d) => (serverOut += d));
server.stderr.on('data', (d) => (serverOut += d));

// The slow-link proxy (leg f, self-contained — not imported from the lab):
// forwards everything to the real server, but the CLIENT-FACING response
// head of every /v/ request is held back SLOW_V_DELAY ms (the upstream
// request runs immediately; only the client waits for the first byte).
// /subs /sub /events /cmd pass through untouched, so the ONLY thing that
// can lose the sidecar is the client's WaitLive attach gate.
function startSlowProxy(delayMs) {
  const proxy = http.createServer((req, res) => {
    const delayed = req.url.startsWith('/v/');
    const up = http.request(
      { host: '127.0.0.1', port: PORT, path: req.url, method: req.method, headers: req.headers },
      (ur) => {
        if (!delayed) { res.writeHead(ur.statusCode, ur.headers); ur.pipe(res); return; }
        const timer = setTimeout(() => { res.writeHead(ur.statusCode, ur.headers); ur.pipe(res); }, delayMs);
        res.on('close', () => clearTimeout(timer)); // an mpv seek abort must not leak the timer
      });
    up.on('error', () => { try { res.destroy(); } catch {} });
    req.pipe(up);
  });
  return new Promise((resolve) => proxy.listen(PROXY_PORT, '127.0.0.1', () => resolve(proxy)));
}
async function stopSlowProxy(proxy) {
  await new Promise((r) => { try { proxy.close(r); } catch { r(); } setTimeout(r, 1500); });
  try { proxy.closeAllConnections(); } catch {}
}

// ------------------------------------------------------------ client/pty
const QUERIES = [
  ['\x1b]11;?', '\x1b]11;rgb:0000/0000/0000\x1b\\'],
  ['\x1b]11;?\x07', '\x1b]11;rgb:0000/0000/0000\x1b\\'],
  ['\x1b[6n', '\x1b[1;1R'],
  ['\x1b[?2026$p', '\x1b[?2026;2$y'],
  ['\x1b[>0;q', '\x1bP>|probe(1.0)\x1b\\'],
  ['\x1b[?u', '\x1b[?0u'],
  ['\x1b[c', '\x1b[?62;1;6c'],
  ['\x1b[>c', '\x1b[>0;276;0c'],
];
const spawned = new Set(); // every client, so a mid-suite ERROR still reaps them all
function startHeadless(base, name, args = []) {
  const p = spawn(BIN, ['--headless', ...args, '--name', name, base], {
    env: { ...process.env, WATCHPARTY_MPV: MPV_ARGS }, stdio: ['pipe', 'pipe', 'pipe'],
  });
  spawned.add(p);
  p.text = '';
  p.stdout.on('data', (d) => (p.text += d));
  p.stderr.on('data', (d) => (p.text += d));
  return p;
}
function startTUI(name, args = []) {
  const cmd = `stty rows 50 cols 200; stty -echo; exec ${BIN} --name ${name} ${args.join(' ')} ${BASE}`;
  const p = spawn('script', ['-qec', cmd, '/dev/null'], {
    env: { ...process.env, WATCHPARTY_MPV: MPV_ARGS }, stdio: ['pipe', 'pipe', 'pipe'],
  });
  p.text = ''; p.answered = new Set();
  spawned.add(p);
  p.stdout.on('data', (d) => {
    p.text += d.toString('utf8');
    appendFileSync(ptyLog, `--- ${name} ---\n${d}`);
    for (const [q, a] of QUERIES) {
      let i = p.text.indexOf(q);
      while (i >= 0) {
        if (!p.answered.has(i + q)) { p.answered.add(i + q); try { p.stdin.write(a); } catch {} }
        i = p.text.indexOf(q, i + 1);
      }
    }
  });
  p.stderr.on('data', (d) => (p.text += d.toString('utf8')));
  return p;
}
async function stopClient(p, tag, tui = false) {
  // headless speaks `quit`; the TUI's input-line command is `/quit`
  try { p.stdin.write(tui ? '/quit\r' : 'quit\n'); } catch {}
  const ok = await waitUntil(() => p.exitCode !== null || p.signalCode !== null, 8000, `${tag} exit`);
  if (!ok) { p.kill('SIGKILL'); console.error(`subs_e2e: ${tag} ignored quit — SIGKILL`); }
  await sleep(200);
}

// ------------------------------------------------------------- mpv socket
function mpvSocket(parentPid) {
  let pids = [];
  try { pids = execSync(`pgrep -P ${parentPid}`).toString().trim().split('\n').filter(Boolean); } catch { return null; }
  for (const pid of pids) {
    let cmdline;
    try { cmdline = readFileSync(`/proc/${pid}/cmdline`, 'utf8').split('\0'); } catch { continue; }
    const arg = cmdline.find((a) => a.startsWith('--input-ipc-server='));
    if (arg) return arg.slice('--input-ipc-server='.length);
    const nested = mpvSocket(pid); // script -> client -> mpv
    if (nested) return nested;
  }
  return null;
}
function mpvCall(sockPath, command) {
  return new Promise((resolve, reject) => {
    const s = createConnection(sockPath, () => s.write(JSON.stringify({ command, request_id: 42 }) + '\n'));
    let buf = '';
    const to = setTimeout(() => { s.end(); reject(new Error('ipc timeout')); }, 6000);
    s.on('data', (d) => {
      buf += d;
      let i;
      while ((i = buf.indexOf('\n')) >= 0) {
        const line = buf.slice(0, i); buf = buf.slice(i + 1);
        if (!line.trim()) continue;
        let m; try { m = JSON.parse(line); } catch { continue; }
        if (m.request_id === 42) {
          clearTimeout(to); s.end();
          if (m.error === 'success') resolve(m.data); else reject(new Error(m.error));
          return;
        }
      }
    });
    s.on('error', reject);
  });
}
async function waitUntil(fn, ms, what) {
  const t0 = Date.now(); let last = null;
  for (;;) {
    let v; try { v = await fn(); } catch (e) { last = e; v = null; }
    if (v) return v;
    if (Date.now() - t0 > ms) throw new Error(`timeout: ${what}${last ? ` (${last.message})` : ''}`);
    await sleep(150);
  }
}
// THE pin: the client's mpv holds a SELECTED external sub for <subFile>,
// within `ms`, and its text at the current position matches <expect>
// (seek there first when given).
async function assertSubtitleLanded(p, tag, subFile, expect, { seekTo = null, ms = JOIN_BUDGET } = {}) {
  const t0 = Date.now();
  const sock = await waitUntil(() => mpvSocket(p.pid), 15000, `${tag}: mpv socket`);
  const tl = await waitUntil(async () => {
    const t = await mpvCall(sock, ['get_property', 'track-list']);
    return t.some((x) => x.type === 'sub' && x.selected && x['external-filename']?.endsWith(`/sub/${subFile}`)) ? t : null;
  }, ms, `${tag}: selected external sub ${subFile}`);
  if (seekTo != null) await mpvCall(sock, ['seek', seekTo, 'absolute+exact']);
  await sleep(700);
  const text = await mpvCall(sock, ['get_property', 'sub-text']);
  const selected = tl.filter((t) => t.type === 'sub' && t.selected).map((t) => t['external-filename'] || t.id);
  check(true, `${tag}: sub track selected in ${Date.now() - t0}ms = ${JSON.stringify(selected)}`);
  check(String(text).includes(expect), `${tag}: sub-text at ${seekTo ?? 'current'} includes ${JSON.stringify(expect)} (got ${JSON.stringify(text)})`);
}
// start a master and take it LIVE: send `play <file>`, wait until its mpv
// has the file open and seekable; returns the mpv socket.
async function waitMasterLive(p, tag, file) {
  await waitUntil(() => p.text.includes('invite:'), 10000, `${tag} invite`);
  p.stdin.write(`play ${file}\n`);
  const sock = await waitUntil(() => mpvSocket(p.pid), 15000, `${tag}: mpv socket`);
  await waitUntil(async () => {
    if ((await mpvCall(sock, ['get_property', 'path']).catch(() => null)) === null) return false;
    return (await mpvCall(sock, ['get_property', 'seekable']).catch(() => null)) === true;
  }, 10000, `${tag} film live`);
  return sock;
}

// ------------------------------------------------------------------ flows
let A = null;
try {
  await waitUntil(async () => { try { return (await fetch(`${BASE}/subs`)).ok; } catch { return false; } }, 8000, 'server ready');

  // (a) headless play
  {
    const h = startHeadless(BASE, 'pin-a', ['--master']);
    await waitUntil(() => h.text.includes('invite:'), 10000, 'pin-a invite');
    h.stdin.write('play movie.mp4\n');
    await assertSubtitleLanded(h, 'a-headless-play', 'movie.srt', 'EN cue', { seekTo: 3.0 });
    await stopClient(h, 'pin-a');
  }

  // seed an IDLE PAUSED room at a few seconds in (the production shape)
  {
    const s = startHeadless(BASE, 'seeder', ['--master']);
    await waitMasterLive(s, 'seeder', 'movie.mp4');
    await fetch(`${BASE}/cmd`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ type: 'pause', from: 'seeder', nick: 'seeder' }) });
    await sleep(300);
    await stopClient(s, 'seeder');
    await sleep(400);
  }

  // (b) lobby Enter-resume (pty) + (d) /sub named attach in the same session
  {
    A = startTUI('pin-b', ['--master']);
    await waitUntil(() => /last watched:/.test(A.text), 20000, 'b: lobby card');
    A.stdin.write('\r'); // Enter on the card
    await assertSubtitleLanded(A, 'b-enter-resume', 'movie.srt', 'EN cue', { seekTo: 3.0 });
    // (d) /sub: named attach switches the track (TR sidecar, family add)
    A.stdin.write('/sub movie.tr.srt\r');
    await assertSubtitleLanded(A, 'd-sub-attach', 'movie.tr.srt', 'TR cue', { seekTo: 3.0 });
    await stopClient(A, 'pin-b', true);
  }

  // (c) follower auto-join (pty): follower parked on the card, master goes
  // live with the SAME file — the lobby must hand over and attach the subs
  {
    const F = startTUI('pin-c');
    await waitUntil(() => /last watched:/.test(F.text), 20000, 'c: lobby card');
    const m = startHeadless(BASE, 'pin-c-master', ['--master']);
    await waitUntil(() => m.text.includes('invite:'), 10000, 'c master invite');
    m.stdin.write('play movie.mp4\n');
    await assertSubtitleLanded(F, 'c-follower-autojoin', 'movie.srt', 'EN cue', { seekTo: 3.0 });
    await stopClient(F, 'pin-c', true); await stopClient(m, 'pin-c-master');
  }

  // (e) follower JOINS A LIVE room — the #86b class: hello live path ->
  // startLoad -> continueLoad -> AttachSubs. PLAYING variant first.
  {
    const m = startHeadless(BASE, 'pin-e-master', ['--master']);
    await waitMasterLive(m, 'e master', 'movie.mp4');
    const F = startHeadless(BASE, 'pin-e-follower');
    await assertSubtitleLanded(F, 'e-join-live-playing', 'movie.srt', 'EN cue', { ms: JOIN_BUDGET });
    await stopClient(F, 'pin-e-follower');
    await stopClient(m, 'pin-e-master');
  }
  // PAUSED variant: the joiner must adopt the room's pause AND its position
  {
    const m = startHeadless(BASE, 'pin-e2-master', ['--master']);
    const sock = await waitMasterLive(m, 'e2 master', 'movie.mp4');
    await mpvCall(sock, ['set_property', 'pause', true]);
    await mpvCall(sock, ['seek', 3.0, 'absolute+exact']);
    await mpvCall(sock, ['set_property', 'pause', true]);
    await fetch(`${BASE}/cmd`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ type: 'pause', from: 'pin-e2-master', nick: 'pin-e2-master' }) });
    await sleep(400);
    const F = startHeadless(BASE, 'pin-e2-follower');
    await assertSubtitleLanded(F, 'e-join-live-paused', 'movie.srt', 'EN cue', { ms: JOIN_BUDGET });
    await stopClient(F, 'pin-e2-follower');
    await stopClient(m, 'pin-e2-master');
  }

  // (f) slow link: the /v/ response head is held SLOW_V_DELAY ms. The film
  // must PLAY and the sidecar must be SELECTED within 15s — the engine's
  // live-poll backstop (F1) must attach the sidecar even when the film
  // goes live only after WaitLive's 5s budget has expired.
  {
    const proxy = await startSlowProxy(SLOW_V_DELAY);
    try {
      const h = startHeadless(`http://127.0.0.1:${PROXY_PORT}`, 'pin-f', ['--master']);
      await waitUntil(() => h.text.includes('invite:'), 10000, 'f invite');
      const t0 = Date.now();
      h.stdin.write('play movie.mp4\n');
      const sock = await waitUntil(() => mpvSocket(h.pid), 15000, 'f: mpv socket');
      // the film must play — but a film that never starts must yield the
      // self-explaining FAIL line below, NOT the suite's ERROR path: a
      // non-throwing bounded wait (a dead film proves nothing either way)
      let pos = null;
      let played = false;
      while (Date.now() - t0 < 14000) {
        pos = await mpvCall(sock, ['get_property', 'time-pos']).catch(() => null);
        if (pos != null && pos > 0) { played = true; break; }
        await sleep(250);
      }
      // the sidecar must be selected within 15s of the play
      let tl = null, sid = null;
      let selected = false;
      while (Date.now() - t0 <= SLOW_BUDGET && !selected) {
        try {
          tl = await mpvCall(sock, ['get_property', 'track-list']);
          sid = await mpvCall(sock, ['get_property', 'sid']).catch(() => null);
          selected = tl.some((x) => x.type === 'sub' && x.selected && x.external);
        } catch { /* mpv busy mid-load */ }
        if (!selected) await sleep(250);
      }
      const summary = (tl || []).map((t) => `${t.type}:${t.id}${t.selected ? '*' : ''}:${t.codec}${t.external ? ':ext' : ''}`).join(' ');
      check(played && selected, `f-slow-link: film plays AND sidecar selected within 15s (pos=${JSON.stringify(pos)}, sid=${JSON.stringify(sid)}, tracks=[${summary}])`);
      if (!selected) console.log(`RED f-slow-link: film ${played ? 'plays' : 'DOES NOT play'} (time-pos=${JSON.stringify(pos)}); mpv side: sid=${JSON.stringify(sid)} track-list=[${summary}] — neither WaitLive nor the engine's live-poll backstop attached it`);
      await stopClient(h, 'pin-f');
    } finally {
      await stopSlowProxy(proxy);
    }
  }

  console.log(failures.length === 0 ? 'subs_e2e: ALL PASS' : `subs_e2e: ${failures.length} FAIL(S): ${failures.join(' | ')}`);
  process.exitCode = failures.length === 0 ? 0 : 1;
} catch (e) {
  console.log(`subs_e2e ERROR: ${e.stack || e}`);
  console.log('--- server tail ---\n' + serverOut.slice(-800));
  process.exitCode = 1;
} finally {
  for (const p of spawned) { try { p.kill('SIGKILL'); } catch {} }
  await stopServer(server, dir);
  rmWithRetry(dir);
}
