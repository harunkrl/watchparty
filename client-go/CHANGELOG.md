# Changelog

## v1.11.0 — hardened rooms, toggleable panes, and clearer UI

- server (security & stability): hardened URL/Range/FD lifecycle, strict
  canonical wire type gates, browser Origin/Content-Type checks, DNS-rebinding
  `Host` guard (`ALLOWED_HOSTS` / `INVITE_HOST`), servable-only media/subtitle
  listings, windowed two-masters notices, atomic/validated persistence, and
  configurable `MAX_QUEUE` (default 500) and `MAX_LISTENERS` (default 64) caps
- server (invite): `INVITE_HOST` now overrides the advertised `hello` invite
  address in addition to permitting that `Host` header
- client (sync & mpv): bounded 8 MiB `bufio.Reader` SSE loop that skips
  oversized lines without dropping the stream, `ResponseHeaderTimeout` and
  clean-EOF handling, remote-seek snapshot clamping, unified load/retry state,
  bounded IPC `AttachSub` and startup stderr capture, `Engine.Close()`, and
  Windows `last-server.txt` rename retries
- client (ui): toggleable TUI panes via `F2` and `/panel`, scrollable `F1`
  keys sheet with strict visible-pane ownership, reserved lobby action row
  with `unknown` missing position and deduplicated invite, shared health/play
  status hierarchy across dashboard/stacked/movie modes (suppressing stale drift),
  explicit picker loading/empty/error-retry states with `/` filter and `/sub`
  Tab completion, lossless chat word wrapping, and honest async action feedback

## v1.10.3 — clearer chat for two

- client (ui): in a two-person room, your messages sit on the right and
  incoming messages on the left. Each group has a separate time and sender
  header, with a fixed outer rail that stays aligned as messages wrap
- client (sync): includes the v1.10.1 subtitle improvements, so external
  subtitles attach and retry even when a video takes longer to open
- release: the Windows bundle downloads the pinned mpv archive directly
  and verifies its repository-pinned SHA-256 before extraction

## v1.10.2 — a reliable lobby release check

- release: the lobby test now verifies that `/invite` adds a visible invite
  entry instead of counting terminal repaints; the previous check could
  fail even when the command worked
- client: this release includes the v1.10.1 subtitle fixes, including
  automatic attachment and retries for videos that are slow to open

## v1.10.1 — a film that keeps its subtitles

- client (sync): a film that takes longer to open still gets its
  subtitles — the client attaches them as soon as the file is live,
  instead of giving up after five seconds and playing the whole film
  without them
- client (sync): an attach that fails now says so in the system pane
  (with the film and the reason) and keeps retrying, so a temporary
  server hiccup no longer costs the film its subtitles for good
- client (mpv): the subtitle listing and the attach report their
  failures instead of swallowing them — a rejected attach is visible
- client (ui): the bare /sub says when it could not reach the server
  instead of claiming the film has no subtitles
- client (ui): the F1 keys sheet names the `j` cycle: on a file with an
  embedded subtitle track the sidecar is the last track, so one press
  turns the subtitles off

## v1.10.0 — a room that waits for you

- client (ui): an IDLE room no longer auto-loads the last film on launch.
  When you are the only one in the room, the client shows a "last
  watched" card — the file, the position, whether it was paused —
  instead of starting playback behind your back. A room with somebody
  else in it keeps loading straight away, exactly as before
- client (ui): press Enter on an empty input to resume that card: the
  film starts where it was left, in the state it was left. With nothing
  to resume, the key says so instead of doing nothing
- client (ui): every hello prints the room's invite address, and
  /invite prints it again on demand — the address a host needs to share
  used to live only in the empty-chat placeholder
- client (ui): a master that opens a brand-new room gets the file picker
  once, automatically — picking the first film is the only thing a host
  does at that point
- client (sync): a resumed room hands the remembered position to the
  room, so the next person joins at the right spot instead of at 0:00
- client (sync): a follower that joins a PAUSED room now lands on the
  room's position instead of 0:00 — the room's paused position and its
  pause state are adopted at join time, so the film waits where it was
  left for the person who comes in next

## v1.9.3 — a retry that means it

- client (sync): a pause/play whose POST never reached the room now
  STAMPS the failed direction, and the next press re-posts exactly that —
  v1.9.2 restored only the post bookkeeping and left the direction
  mirrors standing, so the "try again" retry posted the OPPOSITE
  direction (press pause twice, the film resumes). Nothing is restored
  or re-actuated on failure (an earlier draft of that restore was
  itself a new echo source and clobbered concurrent room pauses); the
  local player keeps the pressed state until the room's truth converges
  it, and the retry derives from the stamp on every role (proven: lone
  follower, snapshot follower, master). While the stamp lives every
  press re-posts the same direction — the deliberate "try again"
  semantics
- client (sync): a file change plays the new file LOCALLY — v1.9.2
  carried the old film's pause into the new file for the ~4-6 seconds
  its self-heal needed to expire the grace window; the load now resets
  the local pause itself (local-only: the room is never told — the
  server already reset its own pause)
- client (sync): the machinery-gate guard is now a completion signal,
  not a clock — v1.9.2 skipped the reconciliation only while the
  actuation was "recent" (3s from ENQUEUE), and two wedged player
  writes outlast that box, re-opening the play-to-a-paused-room race
  the gate exists to prevent; the reconcile now skips until the tell
  worker reports the actuation DONE, whatever the delay
- client (ui): a /sub attach announces itself only when it SUCCEEDED —
  v1.9.2 painted "sub X" at enqueue and buried a failing attach in the
  system pane; the OSD now rides the attach tell (the same treatment
  the volume keys got in v1.9.2)
- client (sync): the postQueue overflow log no longer runs under the
  queue lock — a blocking logger (the headless build's stdout) could
  stall the whole engine while the drop note was written; the note is
  now delivered after the lock is released
- server: the server's wire types and the client's event struct are
  pinned by a contract test — a field added to one side only now fails
  CI instead of silently dropping the client's event; the pin is loud
  (an unknown Go type or an untagged field is a failure, not a skip)
- server: the command trace is rate-limited per type — a client that
  floods chat no longer writes one line per message into the server
  log (the suppressed count surfaces in one summary line; the per-type
  map is capped)
- ci: the CI package install has its own 5-minute budget — a stalled
  mirror can no longer eat the release gate's shared 20 minutes and
  cancel the run before a single test (#79a)

## v1.9.2 — a room that hears every pause

- client (sync): a pause pressed in the mpv window during the first
  seconds after a load now reaches the room — v1.9.1's flat 5-second
  machinery gate swallowed it silently, and a master joining later
  resumed the film over the user's head; the gate now HOLDS the claim
  and lets the next poll prove it against the player's real state (a
  genuine pause posts, loadfile noise is discarded), and the same gate
  no longer lets mpv's delayed start-up "play" un-pause a paused room
- client (sync): a pause/play whose POST never reached the room (a dead
  link) no longer sticks — the engine rolls its mirrors back and the
  system pane says "try again"; v1.9.1 left you locally paused against
  a playing room with no self-heal
- client (sync): a load that mpv refuses no longer keeps a poisoned
  memory of "what we are playing" — a reconnect with the same file
  retries the load now instead of promising a heal that could not happen
- client (sync): a master that joins a paused room adopts the room's
  direction as its own toggle baseline — pressing play now posts play
  (v1.9.1 posted "pause", visible in the room as the wrong-direction
  "> pause by M" line)
- client (ui): the /sub attach rides the engine's tell lane — a wedged
  mpv can no longer freeze the whole TUI for the 2-second write deadline
  while attaching a subtitle
- client (ui): the volume OSD rides the volume change itself — a dropped
  keypress can no longer leave an on-screen "vol +5%" for a change that
  never happened
- client (ui): a queue advance clears the old film's clock — the bar
  shows the honest "no position yet" instead of the previous film's
  position painted under the new file's name
- client (sync): a postQueue overflow during an outage now LOGS every
  dropped event instead of discarding silently, and its comment states
  the real semantics (the in-flight post survives, a queued position
  collapses to the tail — discrete events are the casualties)
- client (sync): a scrub landing in the load window says so in the log
  instead of vanishing without a word
- server: a seek from a stale or wrong-file client can no longer steer
  the room — seek was the only steering command with no gates
- server: typed garbage on a known wire field (p, dur, file, from,
  name…) is dropped with a log line instead of committing garbage state
  AND broadcasting it — the Go client used to drop the whole event on
  the type error, so the room moved on without its listeners
- server: a paused room stays paused across a restart, even when it
  has no position yet (a lone follower's pause used to vanish), and a
  hand-corrupted paused:"false" no longer reads as a pause
- server: a follower's seek now lands in the room state — a late
  joiner starts at the seek target instead of the pre-seek position
- server: a newly loaded file starts playing — the old film's pause no
  longer rides into the next one for the first heartbeat's window
- server: PORT=0 picks an ephemeral port instead of silently becoming
  8090
- ci: the retry-log artifacts now upload on cancelled runs too — the
  windows-flake forensics used to vanish exactly when a timeout
  cancelled the job

## v1.9.1 — a room that answers to anyone in it

- client (sync): a lone follower's pause now reaches the room —
  PauseToggle used to return silently when no room snapshot existed
  (no master connected), so ctrl+space was a dead key until the
  master showed up; the toggle now derives its state from the local
  player (a localPause kept beside polledPos), posts through the
  same tail as every other pause, and an empty room gets a VISIBLE
  refusal instead of silence. The mpv window's pause behaves the
  same — behind a machinery gate: mpv's observer registration emits
  an initial pause=false that a naive path relays as "play" at
  startup (it raced the hello and could un-pause a room the joiner
  just adopted — found by an instrumented 10-run flip hunt), so
  pause events from an unloaded or freshly-loading player update
  the local mirror silently and never post
- server: hello now always carries the room's actual paused flag —
  it used to travel only with a position, so a room paused by a lone
  follower was silently un-paused by the first heartbeat of a
  joining master, resuming the follower's player out from under
  them; the client honors the flag without a position (additive
  wire: the field already existed, old clients ignore it)
- client (ui): unknown key sequences are no longer swallowed
  silently — bubbletea hands them over as an internal message we
  cannot type-switch (unexported upstream), so the update loop
  recognizes them by name and prints a rate-limited system-pane
  line with the raw sequence: the next "my key does nothing" report
  names the terminal for us. shift+←/→ and alt+shift+←/→ join as
  ±30s seek aliases for terminals that collapse or eat ctrl+shift
- client (ui): the dashboard tells the truth about being alone — a
  new Room flag on the UI state kills the fabricated "+0.0s" drift
  chip a snapshot-less follower used to show, lets the
  stale-heartbeat warning fire when the master dies mid-film (it
  structurally could not before), and adds an "alone — no room"
  indicator; seeking with nothing loaded is refused with a reason
  instead of osd-ing a nudge that never happened
- tests: the room's pause protocol is pinned end-to-end by a new pty
  suite (room_pause.mjs): a lone follower's ctrl+space pauses the
  room, a paused room STAYS paused when a master joins later, and
  an unknown key sequence leaves a visible trace — each captured
  red on v1.9.0 first; the server side gains four hello-shape pins
  (red-first) and the client eight engine/ui pins including the
  startup-phantom shape

## v1.9.0 — a keyboard that never waits for the player

- client (sync): every hotkey is off the mpv pipe — tells ride a
  single-writer bounded queue (pause/seek/speed coalesce to the latest
  and are never dropped; volume/mute/subdelay/OSD are personal,
  drop-oldest at cap 8, drops logged at most once a second), so a slow
  or wedged mpv can no longer stall the TUI: the scrub-hold freeze
  (measured 5114ms — the seek settle + Pos() round trip under the
  engine lock) and the full-pipe key press (4018ms) now return in
  0.0ms, and a HELD key on a hung player — which used to queue ~10
  minutes of 2s writes after release — cannot wedge the UI at all
  (StartLoad keeps its sanctioned blocking step; the stall
  "buffering" OSD rides the queue too)
- client (sync): the seek-event settle and applySnapshot make no IPC
  round trips under the engine lock anymore (postScrub runs off-lock;
  applySnapshot reads the local position) — join and reconnect no
  longer inherit a ~10s lock hold from a slow mpv
- client (sync): a follower without a room snapshot still gets an
  honest status — when a position exists but no snapshot does, the UI
  state is emitted from the LOCAL player (pause flag + position, no
  drift fields); before, every queue advance showed a stale "⏸ paused"
  for the heartbeat gap and a master dying at a film boundary left the
  follower playing the next film with "⏸ paused" forever — the field
  report
- client (mpv): --force-window is gone — the TUI paints at startup
  and the video window opens at first playback (--idle stays;
  WATCHPARTY_MPV extras still win as the later arguments)
- release: the Windows bundle no longer ships mpv's self-updater
  (updater.bat + installer/updater.ps1) — its 9s auto-default could
  replace the digest-vetted mpv.exe (dropping ffmpeg/yt-dlp/7zr
  beside it) with no watchparty-side warning; the assembly asserts
  the file set now (the three must-haves present, no *updat* file,
  count 10..20)
- tests: the TUI render path has its first end-to-end pin —
  status_render.mjs drives the real binary under a pty (terminal
  capability queries answered, a SIGWINCH nudge forces full repaints)
  through the dead-master queue-advance scenario and asserts the
  rendered "▶ playing" chip; it was red on v1.8.1 with the field
  symptom verbatim. Eight new engine pins beside it (hotkey latency
  vs a wedged player, the coalescing laws, the mpv argv, the local
  emit), all demonstrated red on the old wiring
- tests: master_restart's teardown tells the truth again — kill now
  WAITS for the three processes to exit (bounded 5s + SIGKILL) before
  rmWithRetry walks the tree; the server's exit-time state flush used
  to race the walk and exit 1 after the PASS line (deterministic,
  reproduced 3x)
- CI: client-go.yml's test and build jobs get the timeout-minutes
  every other job already had (20/10); README documents /library as
  the human diagnostic endpoint it is

## v1.8.1 — the client does not swallow its own verdicts

- client: the quit-time "post lost" verdict now reaches the human — after
  the TUI has ended, tea drops post-Run sends (measured 481ns), so the
  notice printed into the log pump never appeared; every exit path that
  drains the post queue now prints "> post lost — the room did not
  answer" to stderr, where the user still is (the log line stays for
  diagnostics; headless prints it through its own logger)
- client (ui): /sub while a probe for the SAME video+name is still
  answering is refused with a local notice instead of creating a
  duplicate subtitle track in mpv (sub-add is not idempotent — probed:
  two adds, two tracks); a different video or name stays allowed, and
  the answer clears the guard
- client (tests): the wall-clock budgets that could flake on loaded
  2-core CI runners got headroom — the post-queue settle window
  20ms→100ms (a mid-burst deschedule truncated event lists), the
  off-lock assert 500ms→2s, the freeze pty budget 2s→3s; each still
  catches exactly what it pinned (the failure classes are 5s+ or
  forever — the budgets stay far below them)
- client (ui): /help's reference line lists ctrl+p (the file browser)
  like the F1 sheet and the README already do
- server: the exit no longer waits for a stuck state flush — a 2s
  drain race skips the exit write (loudly) and hard-kills a server
  whose fsync is hung (Node's libuv threadpool makes process.exit()
  impossible mid-write), so a suite or a deploy can never hang on a
  stuck disk; the normal exit path is unchanged
- server: a failed state write no longer latches persistence off for
  the process lifetime — it stays loud and retries every 5s,
  recovering when the disk comes back
- server: every room event's nick is normalized through the roster's
  clean() (a client-supplied ANSI escape could ride a position event
  to every TUI — position was the last uncleaned type)
- server: the stale-client gate map gets an absolute cap (1024), the
  same shape the impostor set already had
- tests/CI: the suite helpers bound every server stop (5s → SIGKILL)
  and log every rm retry; the suites now prove the server they reached
  is theirs (alive + serving their fixture) and print the server's own
  output on failure; the retry-log upload finally sits AFTER the gate
  steps it exists for (in every job, including the linux go-test job
  that had none), the changelog gate accepts a bare "## <tag>" heading,
  the Windows bundle's mpv digest is vetted IN the repo (not re-vouched
  by the same api response that hands out the url), and CI runs on
  node 22 (20 went EOL 2026-04-30)

## v1.8.0 — subtitles you can actually align

- client (ui): alt+↑/↓ nudge your subtitle timing ±0.5s and /subdelay
  <±sec> pins it precisely ("/subdelay 0" resets) — LOCAL surfaces on the
  F5 volume law: timing is personal, the room is never told. The mpv
  window shows the REAL delay on every change: the hint is a template
  mpv itself expands (the dedicated expand-properties tell — the IPC
  array API expands nothing by default; the shared chat OSD stays
  expansion-free so a chat ${...} can never be expanded) and renders in
  mpv's own milliseconds format, so even z/Z pressed in the player
  window cannot make the hint lie. The nudge rides mpv's relative add —
  the read-add-set happens inside mpv as one step, no client copy of the
  value to go stale and no IPC round trip to hold the engine lock
- client (ui): /sub <name> attaches one sidecar subtitle to the CURRENT
  film without reloading it, and bare /sub lists the candidates — the
  same probe and family ordering AttachSubs uses (extracted as one rule
  so the two surfaces cannot disagree). The /subs probe rides a
  background command (the playFile rule): a slow server can freeze the
  room's heartbeat, never the TUI. Honest refusals: nothing playing, a
  name that is not a sidecar of this file, or a probe that outlived the
  file. A subtitle choice is personal: local notice only, never a room
  post
- client (ui): the drift chip carries the number in one shared format
  everywhere ("▸ +2.3s", signed, one decimal — movie-mode strip,
  dashboard stat row and the classic footer alike); the band color stays
  driftColor's, unchanged; pinned at the band boundaries
- docs: the v1.7.0 section loses a stray blank line that split it in two

## v1.7.1 — the race the CI runner saw first

- client (sync): setSpeed mutated the engine's tempo cache without the
  engine lock — harmless everywhere except the new F6 load continuation,
  which calls it from its own goroutine; the CI race detector caught
  it (2-core scheduling), local runs mostly did not. setSpeed is now
  goroutine-safe; the under-lock callers use setSpeedLocked. The
  postQueue's dead wake() helper is gone
- client (tests): the settle pins synchronized with the continuation
  (the fake's counters and the log sink shared a mutex with the test
  reads); TestMasterPausePlayTransitions now asserts the honest
  contract — the pause never repeats, the latest position wins, and at
  most one in-flight position can precede the coalesced one (the
  deterministic collapse pin stays, wedge-based, in
  TestPostQueueCoalescesAndBounds)

## v1.7.0 — a room that says when it goes quiet (UX + release hygiene)

- client (sync): loading a new file no longer freezes the TUI — the
  old Load held the engine lock across the whole chain (loadfile
  wait + terminal Gets + subtitle HTTP, up to ~25-35s on a wedged
  mpv); now only the loadfile tell runs under the lock and the wait
  rides the player's own re-poll (the mpv events channel DROPS under
  stall, so it can never be the trigger), with subtitles/speed/OSD
  deferred to a lock-free continuation
- client (sync): the wire queue is bounded (64) and position floods
  collapse to the single latest position while discrete events keep
  their order — a wedged server can no longer pile up a stale
  position storm that all fires on reconnect
- client: seeking jumps to the LAST POLLED position ± the step — the
  old code did a fresh position round trip under the engine lock (up
  to 5s on a wedged mpv); both viewers land on the same absolute
  target, the aim is now approximate (± the 2s poll cadence)
- client (ui): resize storms debounce — the first resize applies, a
  burst only updates the dimensions and one re-layout lands after
  the 100ms settle
- client: when the room's heartbeat stops, the status row says "no room
  heartbeat — waiting for the master" — and an ENDED film no longer
  looks like a missing master (the master's heartbeats stop with the
  file, so the flag stays off at EOF)
- client: the local actions leave a hint in the mpv window (the movie
  window is often hidden behind the TUI): "vol +5%", "-5s", "muted" —
  local only, the room never hears a volume or a mute
- docs: the README's shortcut table lists the F5 keys (ctrl+shift+←/→,
  ctrl+↑/↓, alt+p, alt+←/→, alt+m, F1) and the conhost paragraph is
  corrected — the alt+ aliases reach the app where ctrl+space does not
- docs: the friend bundle's README mentions F1 (the passive key sheet)
- server: a slow or half-open SSE client is cut off at a write
  backlog cap (SSE_MAX_BUFFER, default 4MB) — the one unbounded
  memory path on the server is gone; dead peers drop off the roster
  via keepalive
- server: the wrong-file gate now covers ALL steering — a client that
  posted a position for another file has its load/play/pause dropped
  too (TTL-bounded set, no clearing exception; skip stays open to
  everyone)
- server: state flushes serialize (write→fsync→rename chain; the
  exit write JOINS the chain instead of racing it on the same tmp
  file) and a corrupt state.json falls back to state.json.bak loudly
  instead of booting an empty room
- server: the exit-time write failure — the only silent catch — logs
  now (a killed server's last flush is visible, never swallowed)
- ci: every gate step's retry writes its logs to the step summary and
  failed runs upload them as artifacts — the flake hunt has eyes at
  last; the release gate refuses a tag without a changelog section
  and the release notes quote only that tag's section
- ci: a release now REQUIRES a "## <tag>" section in this changelog —
  the gate fails the release instead of shipping a tag nobody can read
  about (v1.6.3 shipped without one)
- ci: the release notes are this tag's section only (not the whole
  history) and they state the bundle size and the pinned mpv tag

## v1.6.2 — a release pipeline that re-runs its own flakes

- ci: every gate step in both workflows (go test/test-race/audit3,
  windows go test, all 12 node suites) now gets the team's documented
  flake protocol as code: one automatic re-run via tests/ci_retry.sh
  — a deterministic failure still fails twice, a timing flake on the
  2-core shared runners passes the second try. This is what kept
  killing the releases: windows go test flaked 3 of 7 runs and a node
  suite tripped 2 more, while the same commits were green locally
  and on other runs. No product change — the binaries equal v1.6.1's

## v1.6.1 — a release the windows runner can pass

- client (tests): the two freeze pins asserted sub-second UI returns
  with a 1s budget — a loaded windows CI runner can pause mid-assert
  and trip them (the v1.6.0 release run flaked exactly there while
  the same commit passed the tag CI). The budgets move to 2s: still
  far under the 5s-class hang and the forever-deadlock they pin,
  immune to runner pauses. No behavior change — this is a re-release
  of v1.6.0's keys

## v1.6.0 — keys for a whole movie

- client (ui): ctrl+shift+←/→ seek ±30s — the second cadence: ctrl+←/→
  stays the ±5s nudge, the shift pair jumps whole scenes
- client (ui): alt+p play/pause and alt+←/→ ±5s — conhost-proof aliases
  for the ctrl keys Windows terminals mangle (bubbletea parses them as
  alt+…, ESC[1;3D); they drive the exact same room actions
- client (ui): ctrl+↑/↓ volume ±5 and alt+m mute — LOCAL audio keys: the
  room is never told (audio belongs to the viewer's ears; syncing it
  would fight every other viewer's volume). ctrl+m is impossible by
  physics — terminals send CR for it (== enter) — so alt carries the
  mute key
- client (ui): F1 toggles a passive keys overlay — while it is up every
  other key keeps working and only F1/esc close it. Plain "?" is banned
  on purpose: the chat input would eat it ("?merhaba" must stay
  typeable). F1 works in the picker too; the hotbar grew [ctrl+shift+←/→]
  and [F1 keys] and shed [tab]/[ctrl+z]/[ctrl+g] to fit the 100-column
  dashboard (they live in the overlay and /help)
- client (mpv): volume/mute ride mpv's own add/cycle property commands
  over the fire-and-forget tell path — no read-first round trip; the 2s
  poll names the real value in the stats bar while the log line confirms
  the key instantly

## v1.5.3 — the UI can no longer deadlock on its own logs

- client: ctrl+space/seek could freeze the dashboard forever: a log
  line sent from inside the key handler (Update → PauseToggle → log)
  called p.Send on a full program buffer, and the event loop waited
  for the very Send it had to consume (FREEZE-2, reproduced with a
  goroutine dump). All engine and mpv logs now ride a pump with its
  own drainer goroutine: a full pump drops diagnostic lines instead
  of blocking, and a real-tea.Program pin breaks in 5s on the old
  wiring (pre-fix binary freezes on the first ctrl+space in the pty
  harness; post-fix the event loop stays idle-alive)
- client: a frozen client still exits on ctrl+c — the signal path
  never needed the event loop (measured: exit within 10s incl. the
  ≤2s post drain)

## v1.5.2 — a picker for the queue, a UI that never freezes

- client: bare /queue and /play open the file picker in the matching
  mode (enter enqueues/plays, q queues in both, esc backs — the
  picker footer says what the keys do). /queue with no argument used
  to print the queue: it opens the picker now (the queue lives in the
  QUEUE box and the footer)
- client: the dashboard hotbar and the band hint stop advertising
  shortcuts that are dead while the picker owns the keys — they show
  the picker's own controls instead
- client: a hung server (connects, never answers) used to freeze the
  TUI for exactly 5s on ctrl+space/seek/any wire action — the post
  now rides a single ordered worker and the UI returns in
  microseconds (measured 5.004s → 36µs); a failed post reports back
  and the stall-pause re-arm rides the same path
- client: quitting drains pending posts (≤2s) so the last
  pause/play/seek still reaches the room; a network that never
  answers logs how many events were lost instead of hanging the exit
- docs: the ctrl-shortcut reality — every advertised shortcut works
  in the input modes (41-cell matrix, effect-tested); legacy conhost
  delivers ctrl+space without the ctrl bit (unfixable at the app
  layer — use Windows Terminal; the mpv window's space toggles your
  OWN player, not the room); tmux eats ctrl+z as suspend

## v1.5.1 — the room cannot be steered from the wrong file

- server: position heartbeats carry the file they belong to (additive
  wire field); a post from a different file than the room is playing
  is dropped entirely — it no longer overwrites the room position nor
  refreshes the clock claim — and the old master's human sees a
  rate-limited "the room moved on" notice (sanitized; the client
  renders it but never auto-reloads)
- server: the impostor notice set is bounded (clears at 64 ids — the
  65th second master still gets its notice and can self-demote)
- server: room state persists are atomic AND durable (fsync before
  rename, including the exit-time write)
- client: the reconnect backoff gets ±20% jitter (spread within the
  curve, capped at 30s; non-monotonic on purpose)
- tests: the remaining IPC logic pins run on every platform (unix-only
  IPC tests went from 7 to 1 — only the real-socket transport test
  stays unix-only); f2 grows the wrong-file gate pins

## v1.5.0 — the room outlives its master

- client (sync): the master keeps heartbeating while parked at EOF —
  the clock claim survives an end-of-film idle park and followers no
  longer show a false "master heartbeat stale" chip after the film
  ends (and a second master can no longer silently steal the clock
  from a parked one)
- client (sync): a follower whose file ended advances the room when
  the master is really dead: the client posts "ended" while its master
  snapshot is stale, the server accepts it once the claim is stale
  (~45 s after the last heartbeat) — the queue moves instead of
  freezing until someone skips. A live master is never second-guessed
  (double gate: local snapshot age + server-side ownerless check)
- client (sync): a resume is a resume even across a reconnect: the
  settle window survives hello, follows the cache instead of a fixed
  30 s clock, and is bounded by an absolute 120 s deadline that
  reconnect storms cannot extend — sleep/resume no longer pauses the
  room, while a genuinely starving link still does (bounded, honest)
- client (sync): a failed stall-pause post is re-armed and retried —
  the starving link that caused the stall used to also swallow the
  room pause, leaving the follower desynced forever
- server: "ended" treats a stale clock claim as ownerless (a dead
  master's room can advance; a returning master is never demoted by
  it); hello stops extrapolating a dead or gone master's clock — late
  joiners land where the film actually stopped, in the room's own
  paused state, instead of being dragged to EOF
- tests: dead-master aftermath, ownerless/stale frozen hello,
  reconnect-resume e2e over a real connection drop (wanlink drop
  mode), reconnect-storm deadline pins, failed-stall-post re-arm,
  idle-heartbeat freshness, and the claim-freeze baselines — all
  failing-first

## v1.4.1 — quiet exits, honest dashboards

- client: a clean quit exits 0 again — a signal goroutine raced the
  clean shutdown and usually won (4 of 5 runs exited 1), which could
  also swallow the friend-flow "mpv exited — press Enter" notice; the
  signal path still exits 1 and a second ctrl+c always wins
- client: mpv is never left behind on a double-close — Close waits for
  the reap (pinned on unix and as a platform-neutral test)
- client: a mechanical stall pause is labeled "(stall)" in the system
  log too — the chip and the log no longer disagree about who paused
- client: the dashboard bar click maps to the cell you clicked (was
  one column off); the stale-heartbeat chip says "no room heartbeat"
  instead of blaming the master; NOW PLAYING shows the ROOM's state at
  a stall (no 2s "playing" lie)
- client: last-server.txt is written atomically and a UTF-16 copy
  (old Notepad) is decoded instead of read as garbage
- client (tests): the named-pipe IPC layer gets platform-neutral pins
  (batch round-trip, timeouts, dead-IPC, event drop) that also run in
  the windows CI job
- server: an unreadable videos dir at startup no longer wipes the
  restored room — same "cannot read ≠ empty" rule as runtime listings
- server: CLAIM_FRESH_MS=0 is expressible ("always stale" for tests);
  whitespace/garbage values fall back to the default
- ci: the release gate runs the windows tests before a tag ships, has
  per-job timeouts, validates itself on PRs, and the go test jobs
  install mpv so the exit-code contract is measured in CI; the
  linux/macOS zips carry a one-line usage note instead of the Windows
  README
- docs: README catches up with v1.4.0 semantics (mechanical stall,
  claim freshness, the current test list) and notes the unix terminal
  background-color query

## v1.4.0 — the room does not blame the innocent

- client (sync): a follower may only pause the room when the master is
  really heartbeating. A silent master (net flap, a dead SSE, a laptop
  that slept) no longer gets the room paused by the follower that
  happened to notice first — the follower waits for the clock instead
- client (sync): a big jump (>30s) is treated as a RESUME, not as
  starvation: the follower re-seeks once, gives the cache time to refill
  and never pauses the room for it (sleep/resume/outage no longer stop
  the film for both sides)
- client (sync): the resume settle window can delay a real starvation by
  ~30s — nothing is lost (the drift shows it and the stall self-corrects
  once the window closes)
- client (sync): the stall pause is marked MECHANICAL on the wire — the
  chip says "paused (stall)" instead of blaming a human who never
  touched anything
- client: the stall family gets an end-to-end test (the room must stay
  unpaused while a master is silent, and must re-converge afterwards)
- server: a master that dies silently (socket open, nothing posted)
  releases the clock after ~45s (CLAIM_FRESH_MS) instead of freezing
  sync until the TCP stack gives up minutes later — a restarted master
  takes the room back cleanly

## v1.3.3 — windows works, honest controls

- client (windows): ctrl+space play/pause actually works on Windows
  (unix-only key mapping) and no longer leaks a NUL into the chat input;
  the console switches itself to UTF-8, so the dashboard and Turkish
  nicknames survive legacy consoles
- client: closing the mpv window shows "mpv exited" and waits for Enter
  in the friend flow — the console no longer vanishes mid-sentence
- client: clicking the dashboard progress bar seeks YOUR player too
  (your own click used to do nothing locally, and a master's click made
  followers jump twice)
- client: the bundled mpv always wins over an mpv found in PATH; the
  last server is remembered only after a successful join; a bare start
  holds the usage hints on screen
- client: mpv's own error output reaches the system pane (bounded), so
  "why did this not open" has an answer on the friend's machine
- client: reconnect backoff resets only when the server re-admits you
  (hello), not on any HTTP reply, and a dead stream is noticed at 25s
  instead of 45s
- client: invite address labels tell the truth — only tailscale and
  real private ranges say so; the docker range and public IPs stay
  unlabeled
- client: the mpv IPC pipe name gets a random suffix (PID-reuse could
  collide it with a leftover player)
- server: a vanished or unreadable videos folder returns empty lists
  instead of crashing the whole room (and recovers when the folder
  returns); a transient read error keeps the queue instead of wiping it
- server: reaching the end of the queue broadcasts it — no more ghost
  queue entries or silently dead /skip
- server: impostor notices are sanitized (raw client-supplied names
  could inject terminal escape sequences into every client)
- server: room state also persists on Ctrl-C, not just SIGTERM
- ci: releases gate on the full battery (race, adversarial audit pins,
  node e2e) before anything ships; Windows gets a native test job — the
  named-pipe IPC code executes in CI for the first time; the mpv-less
  Windows zip is gone (only the bundle ships), closing the "mpv not
  found" trap for friends who picked the wrong zip
- docs: README windows claims match reality (supported, bundle-first)

## v1.3.2 — friendlier start

- client (windows friend flow): errors no longer vanish with the console
  (the window waits for Enter); a missing mpv says where it looked, and
  the client now finds mpv both beside the exe and in an mpv*/ subfolder
  — a fresh extraction of the release bundle starts as-is
- client: the startup prompt asks for the bare address
  ("192.168.1.181:8090" — no scheme, the port defaults to 8090, a full
  http:// URL still works) and remembers the last server + nick: the
  next launch is Enter, Enter
- ci: the Windows bundle flattens the mpv archive when it extracts into
  a subfolder (mpv.exe belongs beside watchparty.exe)

## v1.3.1 — named actors, honest meters

- client + server: every room action names its actor — system lines read
  "pause by bo", the NOW PLAYING stat row says "⏸ paused by bo", and your
  own pause never inherits the previous pauser's name
- server: hello carries the invite address only the server can know —
  tailscale first, then the LAN (a labeled second address when both
  exist) — so the empty-room chat shows a URL the far side can dial
- server: skip and EOF auto-advance broadcast the queue, so a client
  never shows the playing file as queued
- server: relays stamp the actor nick from the connection roster only —
  a client-supplied nick can no longer spoof attribution
- client: the QUEUE box can no longer overflow the dashboard (a long
  queue truncates with "+N more"); its title counts the items and hints
  "/skip next"
- client: sparse conversations sit at the bottom of the chat pane, next
  to the input, in every layout; zen mode fades messages older than
  15 minutes into the background
- client: the dashboard's progress bar is clickable (the stacked one
  already was); the band tells you so
- client: the Tab menu opens on an empty input too (browse every command
  without knowing the slash), grows up to 16 rows, and never pushes the
  dashboard past the terminal
- client: NOW PLAYING carries an explicit "▶ playing" / "⏸ paused" chip,
  a personal subtitle chip ("⊞ you: sub tr [j in mpv]", never synced)
  and the system tail grows to 30 lines with an "n-line tail" label
- client: the equalizer is state-honest — frozen and amber while paused
  (a decaying bar claimed playback), labeled with the real volume and
  channel layout, and its border follows playback state
- docs: the known-limits and test sections match reality again

## v1.3.0 — honest signals, quiet sync

- client: movie mode (ctrl+z) grows a sync strip in the header — the file,
  the time left in it and a drift chip colored by state (green/amber/red).
  One number, colored, instead of a second value to interpret
- client: a file's duration is remembered — reloading it paints the
  progress bar instantly instead of probing the player again
- client: the stat row says "♪ muted" when the local player is muted, and
  the flag survives every pause transition (it used to blink off for a
  tick when the room paused)
- client: the system pane reports "reconnected after 42s" after an outage
- client: a follower whose master heartbeat went quiet shows an amber
  "⚠ master heartbeat stale" hint instead of a confident drift number
- client: the player is polled in ONE IPC round trip (was seven) — a tick
  costs a single write instead of seven request/response pairs
- client + server: `t` and `p` are always on the wire — a seek to 0 and a
  paused=false heartbeat used to vanish, and the room self-healed ~2 s
  later
- client: headless mode speaks the TUI's language — bare text goes to the
  room as chat (a line that starts with a reserved word is still that
  command)
- server: file and subtitle listings sort naturally ("movie2" before
  "movie10")
- server: skipping or ending with nothing playing explains itself instead
  of silently doing nothing
- server: the master reports the media duration with its heartbeat, so a
  joiner returning after a long downtime lands before the end of the film
- server: `GET /library` lists the videos with their subtitle siblings
- server: `GET /health` reports `{now, queueLen, listeners}` for watchdog
  and manual checks

Room quality (P2):

- TUI dashboard: terminals of 100+ columns get a two-column layout —
  now-playing (bar, drift, pause state), watchers (join/leave list with
  offline tags), queue and the system log on the left; the conversation
  and a boxed input on the right; a hotkey hint bar at the bottom.
  Narrower terminals keep the stacked layout. New room-wide hotkeys:
  ctrl+space toggles play/pause, ctrl+arrows nudge ±5 s — both apply
  locally and post, because the server never echoes a poster's own
  events back
- TUI overhaul: chat lines carry a timestamp gutter and group under one
  nickname while consecutive; the system pane sits behind a thin left
  gutter so conversation pops; join/left/notice lines are color-coded;
  the seek bar gains a position head plus elapsed/total labels; the
  connecting screen got a spinner and an empty room shows the invite
  address to send. New keys: Tab completes commands and file names,
  ctrl+z is movie mode (one status line + chat + input), ctrl+g toggles
  the system pane, and a mouse click on the seek bar seeks the room
  (mouse is now enabled — hold shift to select terminal text)
- releases: the bundled mpv is pinned to a dated shinchiro build
  (MPV_TAG in the release workflow) and the download is verified against
  the GitHub asset digest — a repackaged/tampered archive fails the
  build; every release zip ships with a SHA256SUMS file (PowerShell:
  Get-FileHash) and the release title names the mpv build inside
- subtitles: all language siblings (`Movie.tr.srt`, `Movie.es.srt`, ...)
  load as selectable mpv tracks (new server `/subs` listing); each person
  switches with `j`/`J` in the player window — the plain `Movie.srt`
  stays the default selection, and subtitle choice never enters the sync
  layer
- chat history: the last 50 messages replay once to each NEW connection
  (late joiners see what they missed; same-id SSE reconnects do not
  re-receive them; in-memory only — a server restart clears it)

WAN livability (P0):

- follower: starvation-aware sync (F2 fix, live-measured) — a follower
  that stays behind the live position across two heartbeats (2 s apart)
  is starving: after one catch-up seek it stops seeking (a seek would
  flush the filling cache and re-stall every tick — the old seek-storm),
  the backlog shows in the drift chip, and the room is paused once so the
  cache can refill ("buffering - room paused" OSD; press play when ready —
  no auto-resume, a deliberate pause must never be fought). mpv's
  paused-for-cache counts as an instant stall signal
- client: an SSE blip no longer reloads the file on either side — hello only
  (re)loads when the room's file differs from what mpv already plays, and
  the hello seek is skipped when already within 1 s of the live position
  (mid-film download restarts and sub-second rewind flashes are gone)
- README: new "Watching over a WAN" section — uplink budget table,
  direct-vs-DERP check, faststart/MKV note
- CI: node test job (smoke + real-mpv integration/pause_sync/soak),
  `go test -race`, gofmt check; push paths now cover server.js and tests/
- server: room state persists across restarts (STATE_FILE, default
  state.json next to server.js; the systemd unit uses /var/lib/watchparty)
  — a mid-film server restart no longer empties the room; queue entries
  and now are dropped if the file vanished from disk meanwhile
- server: mid-body stream aborts are logged (`aborted <file> bytes ...`)
  — the first diagnostic for the rare both-streams-ended-early outlier
  seen once in live WAN runs
- follower: resume no longer jumps forward — the play event re-anchors
  the master snapshot, so the pause's duration cannot age into expected
  (spurious 1–3 s catch-up seek right after resuming)
- follower: paused-for-cache feeds the same stall runway as behind-live,
  ending the rare 2 s duplicate stall pause right after a resume
- server: single-master election — the first client to post a heartbeat
  owns the clock; a second --master's heartbeats (and EOF auto-advance)
  are dropped with a one-time room notice rendered in the TUI and on the
  video OSD. The claim dies with the master's connection, so restarts and
  failures succeed cleanly — the two-master seek duel is gone
- client: a notice naming our id demotes a running second --master to a
  follower (log + OSD); notices pass the client's own-echo filter so the
  named client actually receives them
- client: mpv's head-of-file seek event after a load is never posted to
  the room (5 s post-load quiet window) — closes the late-join rewind
  race and a demoted impostor's spurious rewind; real scrubs inside the
  window self-heal via the master heartbeat

## v1.2.0 — slash commands, split panes

- commands now require the slash prefix (`/play`, `/queue`, `/pick`,
  `/list`, `/skip`, `/chat`, `/quit`, `/help`); plain text is ALWAYS chat —
  a sentence that merely starts with a reserved word can no longer fire a
  command. `//text` chats a literal leading slash; a lone `/` shows the
  command reference. The headless test harness keeps bare-verb parsing
  (cmd package unchanged, wire protocol unchanged)
- the chat pane is separated from machine output: chat is its own
  viewport, events and engine lines move to a 2-line dim "system" strip
  under a divider (run-collapse kept); command errors flash red on the
  input row (cleared by the next keystroke) instead of scrolling away

## v1.1.1 — chat-first input

- bare text at the prompt is sent to the room as chat — no "chat" prefix
  needed; the reserved verbs (list, pick, play, queue, skip, chat, quit,
  help) keep their command meaning and their parse errors ("play" without
  an argument errors instead of chatting the word). A line that merely
  STARTS with a verb still runs the command ("skip it" skips) — prefix
  "chat ..." for sentences that begin with a reserved word; headless
  harness parsing unchanged

## v1.1.0 — UI redesign

- A+ layout: two-line header (identity/connection with up-time and retry
  backoff, now playing + clock), full-width progress bar with elapsed/
  total (duration via bounded mpv retry), chat-first viewport, footer with
  queue preview and drift chip (green/amber/red), input on its own line
- engine log lines stay in the flow but dimmed and collapsed (+N marker);
  speed-nudge lines move to the drift chip instead of the chat flow
- long chat lines word-wrap aligned under the nick (truncate stays as the
  pathological-token fallback); 80x24 safe, single render path
- master's own play now reflects in the UI immediately (loadedMsg) — the
  server never echoes our own load back, so "now" used to stick at "-"
- pick overlay on ctrl+p in addition to the command; headless parity kept

Hardening and sync fixes after a two-agent review; wire protocol stays
backward compatible (hello gained optional `pos`/`p` fields).

- server: malformed percent-encoding in /v and /sub paths answers 400
  instead of crashing the whole process (a single `GET /v/%` killed it)
- server: suffix Range requests (`bytes=-N`) serve the last N bytes per
  RFC 9110 (previously wrong end offset or a spurious 416)
- server + clients: hello carries the live room position (age-adjusted)
  and paused flag; late joiners and reconnecting followers seek straight
  to it — also while the master is paused
- go: bundled Windows mpv.exe next to watchparty.exe starts again
  (Go 1.19+ ErrDot refused the cwd lookup the friend bundle relies on)
- go: subtitle probe uses a 5s timeout (a hung probe no longer stalls
  the sync engine)
- go: SSE stream has a keepalive-aware idle watchdog (45s) so silently
  dead connections reconnect instead of hanging forever
- tests: smoke covers bad encodings/ranges and hello pos; go covers the
  watchdog and the hello snapshot
- clients: dual control everywhere — the python follower now honors (and
  posts) pause/play/seek instead of having them reverted by the master's
  heartbeat; the go follower's own pause mirrors into its snapshot so a
  quick opposite-direction move is no longer swallowed
- clients: smooth-sync band — drift between 0.15 s and 1 s converges via a
  ±5 % tempo nudge (mpv audio-pitch-correction keeps it inaudible) instead
  of a visible re-seek; hard seeks stay beyond 1 s
- tests: pause_sync covers both directions (follower pauses/seeks, master
  follows) across the full interop matrix
- removed the python client — the Go binary is the only client (one engine
  to fix, not two; the interop matrix collapses to go x go). Guests get
  the release zips; the Windows one bundles mpv. Server no longer serves
  /client.py

## v1.0.0

First release of the Go TUI client. Server and wire protocol unchanged;
the Python client stays as v1 / master console / test driver.

- M0 toolchain + three-leg CI artifacts (windows/linux/darwin amd64)
- M1 room view: SSE connect, join/bye/chat, command parser, `list`
- M2 mpv playback: spawn + JSON IPC (unix socket / windows named pipe),
  `play`/`queue`/`skip`, hardened shutdown (TERM -> 2s -> Kill)
- M3 sync engine: master/follower parity with client.py, Clock DI,
  `--master`, `--headless`; interop matrix {python,go} x {master,follower}
- M4 polish: reconnect backoff (3..30s), drift status bar, cursor picker,
  chat OSD in mpv, colors
- M5 release: 5-platform artifacts, Windows bundle with portable mpv,
  README-friend.txt, tag-triggered release workflow

Server fix during development: 0-byte video files no longer crash the
streaming path (serveFile guard); protocol unchanged.
