// TCP proxy with a shared bandwidth cap, used to simulate a slow WAN link.
// - classifies connections by request path (/events, /v/ + /sub/, /cmd)
// - video responses are paced to a shared byte budget (round-robin between
//   open connections, backpressure to the upstream so nothing piles up)
// - killEvents() drops the live SSE connections (network blip simulation)
import { createServer, connect } from 'node:net';

export class Proxy {
  constructor(port, upstreamPort, capBytesPerSec, label = '') {
    this.port = port; this.upstreamPort = upstreamPort; this.cap = capBytesPerSec; this.label = label;
    this.events = [];
    this.log = [];
    this.videoConns = [];
    this.conns = new Set();
    this.closed = false;
    this.timer = null;
    this.bucket = { credit: 0, last: Date.now(), rr: 0 };
    if (this.cap > 0) this.tick();
    this.server = createServer((client) => this.handle(client));
  }
  prune(entry) {
    this.conns.delete(entry);
    const vi = this.videoConns.indexOf(entry);
    if (vi >= 0) this.videoConns.splice(vi, 1);
    const ei = this.events.indexOf(entry);
    if (ei >= 0) this.events.splice(ei, 1);
  }
  tick() {
    if (this.closed) return;
    const b = this.bucket;
    const now = Date.now();
    b.credit = Math.min(b.credit + ((now - b.last) / 1000) * this.cap, this.cap);
    b.last = now;
    let guard = 0;
    let emptyRun = 0;
    while (b.credit >= 1 && this.videoConns.length && guard++ < 2000) {
      const c = this.videoConns[b.rr % this.videoConns.length];
      b.rr++;
      if (!c.queue.length) {
        if (++emptyRun >= this.videoConns.length) break;
        continue;
      }
      emptyRun = 0;
      const chunk = c.queue[0];
      const take = Math.min(chunk.length, Math.floor(b.credit));
      if (take <= 0) break;
      if (take === chunk.length) {
        c.queue.shift();
        c.queued -= take;
        b.credit -= take;
        if (!c.client.destroyed) c.client.write(chunk);
      } else {
        const slice = chunk.subarray(0, take);
        c.queue[0] = chunk.subarray(take);
        c.queued -= take;
        b.credit -= take;
        if (!c.client.destroyed) c.client.write(slice);
      }
      if (c.upClosed && !c.queue.length) {
        try { c.client.end(); } catch {}
        this.prune(c);
      }
    }
    for (const c of [...this.videoConns]) {
      if (c.upClosed && !c.queue.length) {
        try { c.client.end(); } catch {}
        this.prune(c);
        continue;
      }
      if (c.queued < 256 * 1024 && !c.up.destroyed && c.up.isPaused()) c.up.resume();
    }
    if (!this.closed) {
      this.timer = setTimeout(() => this.tick(), 20);
      this.timer.unref?.();
    }
  }
  handle(client) {
    if (this.closed) { try { client.destroy(); } catch {} return; }
    const up = connect(this.upstreamPort, '127.0.0.1');
    let head = Buffer.alloc(0), classified = false, kind = 'other';
    const entry = { client, up, kind, queue: [], queued: 0 };
    this.conns.add(entry);
    const pending = [];
    client.on('data', (d) => {
      if (!classified) {
        head = Buffer.concat([head, d]);
        const idx = head.indexOf('\r\n\r\n');
        if (idx < 0) return;
        const reqHead = head.subarray(0, idx).toString('latin1');
        const first = reqHead.split('\r\n')[0] || '';
        kind = first.includes('/events') ? 'events' : (/\/v\/|\/sub\//.test(first) ? 'video' : (first.includes('/cmd') ? 'cmd' : 'other'));
        entry.kind = kind;
        this.log.push(`${this.label} ${kind}: ${first} | ${reqHead.split('\r\n').find((l) => l.toLowerCase().startsWith('range')) || 'no-range'}`);
        if (kind === 'events') this.events.push(entry);
        classified = true;
        up.write(head.subarray(0, idx + 4));
        const rest = head.subarray(idx + 4);
        if (rest.length) up.write(rest);
        for (const c of pending) this.deliver(entry, c);
        pending.length = 0;
        return;
      }
      up.write(d);
    });
    up.on('data', (d) => {
      if (!classified) { pending.push(d); return; }
      this.deliver(entry, d);
    });
    const drop = () => { try { client.destroy(); } catch {} try { up.destroy(); } catch {} };
    client.on('error', drop); up.on('error', drop);
    client.on('close', () => { up.destroy(); this.prune(entry); });
    up.on('close', () => {
      entry.upClosed = true;
      if (!entry.queue.length) {
        client.destroy();
        this.prune(entry);
      }
    });
  }
  deliver(entry, data) {
    if (this.closed || entry.client.destroyed) return;
    // C-prep silence mode (see silenceEvents): black-hole server->client SSE
    // data instead of writing it
    if (this.eventsSilent && entry.kind === 'events') return;
    // F2b drop mode (see dropEvents): kill the connection so the client's
    // reconnect path fires — SSE and cmd alike (a dead network drops both)
    if (this.eventsDropped && (entry.kind === 'events' || entry.kind === 'cmd')) {
      try { entry.client.destroy(); } catch {}
      try { entry.up.destroy(); } catch {}
      this.prune(entry);
      return;
    }
    if (entry.kind !== 'video' || this.cap <= 0) { entry.client.write(data); return; }
    entry.queue.push(data); entry.queued += data.length;
    if (!this.videoConns.includes(entry)) this.videoConns.push(entry);
    if (entry.queued > 1024 * 1024) entry.up.pause(); // backpressure: do not buffer the whole file
  }
  killEvents() {
    const n = this.events.length;
    for (const e of [...this.events]) { try { e.client.destroy(); } catch {} try { e.up.destroy(); } catch {} }
    this.events = [];
    return n;
  }
  // C-prep "silence mode" knob: black-hole server->client data on /events
  // connections WITHOUT destroying the sockets — unlike killEvents()' RST
  // blip, the TCP links stay healthy, so the client's reconnect/backoff
  // logic never fires and a master can be held silent (no heartbeats, no
  // pings) for N seconds while the room stays connected. Harness for the
  // Batch-C stall-family silent-master tests; dropped events are lost, not
  // delayed.
  silenceEvents(on) { this.eventsSilent = !!on; }
  // F2b "drop mode" knob: while enabled, /events and /cmd connections are
  // DESTROYED as soon as data flows (and the live SSE links die right away)
  // — the client's sockets actually die, so its reconnect/hello path fires.
  // This is the sleep/resume shape the m2-501 pin needs; silenceEvents() is
  // the other half-open shape (links stay healthy, data is black-holed).
  dropEvents(on) {
    this.eventsDropped = !!on;
    if (on) this.killEvents(); // the live SSE links die now; deliver() drops the rest
  }
  listen() { return new Promise((res) => this.server.listen(this.port, '127.0.0.1', res)); }
  close() {
    this.closed = true;
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = null;
    }
    for (const e of [...this.conns]) {
      try { e.client.destroy(); } catch {}
      try { e.up.destroy(); } catch {}
    }
    this.conns.clear();
    this.videoConns = [];
    this.events = [];
    try { this.server.close(); } catch {}
  }
}
