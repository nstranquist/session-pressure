# Changelog

## Unreleased

- **Telemetry history readers see archived days and the SQLite store.**
  Telemetry events live in three places: `telemetry.sqlite`, the older
  `snapshots-YYYYMMDD.jsonl` day files, and the gzip archives that retention
  moves aged day files into. One reader now covers all three. It returns a
  row found in more than one place once, keyed by timestamp and event, and
  it opens only the day files that can hold rows in the window.
  `telemetry --since`, `work evaluate --since` and the `work stats`
  swap-thrash episodes use it, so a window longer than the retention period
  no longer drops the archived days. `scripts/swap-lag-history` used to read
  only the uncompressed day files, so it missed the archived days and every
  row written after the SQLite cutover. It now uses the same reader and also
  prints the history span, the count of heartbeats with `swap_lag_released`,
  and the swap high-water mark.
- **The audit checks the SQLite ledgers.** Snapshots, actions, work events
  and cleanup actions moved from JSONL files to SQLite, so the audit's
  integrity scan had no new rows to check. It now also reads
  `telemetry.sqlite`, `work-events.sqlite` and
  `resource-cleanup-actions.sqlite` read-only. It reports
  `sessionpressure_sqlite` (files, rows, parse errors, validation errors,
  files other users can read) and fails `pressure_sqlite_integrity` on any
  fault. A row whose timestamp or event column does not match its payload,
  or that its reader would reject, is a validation error.
- **SQLite WAL files are private from the start.** SQLite gives a new
  `-wal`, `-shm` or journal file the mode of its database file. Most stores
  set the database to 0600 only after they opened it, so under umask 022 the
  side files of a new store were readable by other users. Every SQLite
  writer now creates its database file as 0600 before SQLite opens it, and
  tightens older `-wal` and `-shm` files: the resident and work stores, the
  gate runner capacity store and its monthly archive, the storage-watch
  alert log, the Go build cache index, the CLI product event spool and the
  release install history. A writer refuses a database or side file that is
  a symlink or not a regular file. It never opens an existing store file to
  do this, because closing that descriptor would release the SQLite locks of
  a connection to the same store in the same process and let another process
  write during a live read. The release history snapshot is written
  into an owner-only file, so the copy is never readable by others, even
  briefly.

- **Repair a hand-changed file in the active release.** A binary copied over
  an installed CLI changes the active release, and promotion then stops with
  `release digest mismatch`. That error now names
  `session-pressure-release repair`. `repair --check` lists each active
  release file that differs from `release.json`. `repair` clones the recorded
  revision, runs that revision's own release build, and restores a file only
  when the rebuilt bytes have the recorded digest. It keeps each replaced
  file under `repair-<time>/` in the release store, never rewrites
  `release.json`, and refuses with `rebuild_mismatch` (changing nothing) when
  a file does not rebuild to its digest, for example after a toolchain
  update. `--bundle` restores from a rebuild made elsewhere under the same
  rule. Each run records `session.pressure.release_repair`.
- **Work runs restore the guard helper's modes.** A copy or restore that
  does not keep file modes could leave the installed helper writable, and
  then every `work run` was refused. Before it trusts the helper, `work run`
  now sets the helper back to read/execute-only and its directory back to
  private, but only while the helper's bytes still match the installed
  digest. A changed helper is still refused. Each restore prints one line
  and records `session.pressure.artifact_repair` with the modes it found.
  Installing the helper also makes an existing artifact directory private
  again.
- **Test runs get TMPDIR on their own volume.** On macOS, `work run` for the
  `test` and `express-test` classes sets the command's `TMPDIR` to a
  directory of its own on an APFS RAM disk (mount point in `/private/tmp`,
  lease paths shorter than the system `TMPDIR` so Unix socket paths still
  fit). Test temp files then no longer share file system commits with the
  agent stores. This is for the fsync stalls that the
  `mac-resource-headroom-v4` rule could only hold new work against.
  The run also removes a `GOTMPDIR` that is empty or names a system temp
  directory, so Go test temp directories and the go command's build files go
  to the lease directory too. (The first version set `GOTMPDIR` to the
  caller's temp directory, which kept Go test temp files off the RAM disk.)
  A `GOTMPDIR` that the caller chose keeps the caller's temp directories, as
  a caller `TMPDIR` does, with the reason `caller_gotmpdir`. The directory is
  removed when the run ends. APFS on a RAM disk does not give back the memory
  of deleted files, so churn grows its memory toward its full size. The last
  run out removes lease directories that killed runs left behind and detaches
  the RAM disk past the reclaim size, or at any size while the swap thrash
  latch is set; the next test run creates a new one. While runs overlap, a
  run that leaves a RAM disk past the reclaim size retires its generation:
  new runs start the next generation on a new RAM disk, the last run out of a
  retired generation detaches it at any size, a reclaim also detaches retired
  generations that no run holds, and at most two are mounted at once, each
  with half of the size cap. While
  the latch is set, new test runs keep the caller's `TMPDIR`. Leases hold
  their generation's lock shared, create and reclaim take it exclusive, and a
  mount check makes sure no temp file lands on a bare mount point
  directory. A caller `TMPDIR` that is not the system default is kept,
  `SESSION_PRESSURE_TEST_TMPDIR=inherit` keeps it for one run, and
  `work_limits.test_tmpdir: "inherit"` turns the RAM disk off for the host.
  A RAM disk that cannot be used never blocks a run: the run keeps the
  caller's `TMPDIR` and says so on stderr. Started work events carry
  `tmpdir_placement` and `tmpdir_reason`, and product telemetry records
  `session.pressure.test_tmpdir` for each placement, each reclaim check and
  each rotation, with the generation number.
- **Fsync stalls: the resident measures fsync latency, and resource
  admission holds new work during a stall.** A probe on its own goroutine
  rewrites 4 KiB of a private file in the data directory and calls fsync(2)
  every 2 s, the call SQLite makes, and keeps the last 60 s. A stall
  latches when two syncs in the window are slow and the slowest reaches
  `thresholds.fsync_stall_ms` (default 500); it releases when a full window
  stays under `thresholds.fsync_release_ms` (default 250). A slow sync wakes
  the resident at once, and it samples at least every 15 s while latched.
  `latest.json` and state transitions carry the `fsync_*` fields, `doctor`
  names the stall and its effect, and telemetry records `fsync_stall`
  transitions and an hourly latency summary. Under resource admission (rule
  `mac-resource-headroom-v4`) a stall queues new work, or sends portable
  work remote, while other leases run; a lone start runs. Work events
  carry the `io` pressure dimension for these holds, and `work stats`
  counts them as `io_deferrals`. In replays, about
  28 concurrent test processes that each create, sync and delete fresh
  SQLite files stalled the file system's commits for 1 to 8 s, so every
  fsync on the volume waited, also from processes at background disk I/O
  priority; 14 such processes ran 10 minutes without a stall. The rule
  therefore limits how many processes run, not their I/O priority. The
  probe writes about 190 MB a day.
- **Remote Go route: `GOFLAGS` from the go env file is read like Go.**
  `remoteProfileReason`, eligibility checks and the build-output probe now
  read `GOFLAGS` from the go env file (`go env -w`, `GOENV`, or `go/env`
  under the user config directory) when the `GOFLAGS` environment variable
  is empty, honoring `GOENV=off` and empty values. A remote Go command with
  `GOFLAGS` set only in the go env file is refused before upload with the
  same reason as the environment variable, and `go list` in the build-output
  probe resolves a relative `GOENV` from the caller's working directory.
- **Remote Go builds: a build without `-o` returns the binary Go writes.**
  Without `-o`, `go build` writes a binary into the working directory when
  its arguments are exactly one main package, also through a pattern such as
  `./cmd/tool/...`. The remote route ran every pattern build as a check and
  dropped that binary, and it refused a package build without `-o`. It now
  asks `go list` which binary the build writes (a walk of the pattern
  directories answers first when it finds two packages), names it with `-o`
  on the runner and returns it to the same path, with mode 0644 for
  `-buildmode=plugin`. Builds of several packages or of libraries still
  return nothing. Before upload, a build now fails as Go does when its
  output is an existing directory or a file that is not an object file, an
  `-o` that names an existing directory is refused with local-placement
  advice, and a `-n` build is no longer rewritten. The module hint names
  the same binary. The local-input flags (`-modfile`, `-overlay`, `-exec`
  and the others) are now refused in their double-dash spellings too.
  Control events record `build_output`, `build_output_probe` and the
  `output_probe_ms` stage.
- **Work events: concurrent appends no longer fail on the host identity
  lock.** Every work event append read the host identity under a file lock
  with a 1 s deadline. On a CPU-saturated host, concurrent appends queued on
  that lock, ran out of time, and failed the append and its `work run`
  (`persist queued work event`). The identity is written once, by an atomic
  rename, so it is now read without a lock. Only its creation takes the lock,
  and callers in the same process wait for that creation together. A timeout
  there now names the host identity lock.
- **Express reuse: a changed Go `-overlay` no longer replays a stale pass.**
  The express source digest now hashes the replacement file that the
  overlay names instead of the file on disk at the same path, binds the
  overlay JSON and the go env file, and finds the overlay on the command
  line, in `GOFLAGS` or in the go env file, in the go command's own order.
  A file that exists only in the overlay no longer fails the snapshot.
  `--overlay=` and `--tags=` now reach `go list`, and flags after `-args` do
  not.
- **Public repository hygiene.** Working papers (design notes, audits and
  reviews) moved to a private repository, and public files no longer link to
  them. `make publish-ready`, `make release-promote` and CI run
  `scripts/public-hygiene-scan`, which fails on a private name in the tree or
  in the commits since the last release. The capture hook also refuses new
  files under `corpus/`, `docs/active/`, `docs/audits/` and `docs/reviews/`.
- **Release: the front door links the promoted revision.** Promotion now
  passes the promoted commit to the front-door rebuild in
  `SESSION_PRESSURE_FRONT_DOOR_PIN` (package `frontdoor`), so a commit that
  lands in the checkout during the rebuild no longer leaves the front door on
  a different revision than the CLI and helper. A rebuild that links another
  revision still fails the promotion and now names the pin. When HEAD moves
  during a promotion and the installed CLI links exactly the promoted
  revision, promotion succeeds and reports the new HEAD in `head_moved_to`
  instead of failing as "behind HEAD".
- **Remote placement: explicit `--placement remote` refusals name the actual
  cause.** When `--placement remote` cannot route a command, the refusal now
  distinguishes non-darwin hosts, disabled remote routing, disabled Node
  routing, ineligible Node checks (preserving the exact Node planner reason in
  a single control event), and unsupported commands, removes the duplicated
  `local fallback is disabled` suffix and unrelated compiler-profile advice,
  and records `placement_decline_kind` and `command_bin` in
  `remote_work_declined` events. Local fallback remains disabled.
- **Remote Go: missing `go.mod` `replace` targets fail as command errors with
  exact diagnostics.** When a local `replace` target directory or its `go.mod`
  is missing (direct or transitive), remote Go preparation now names the
  owning `go.mod`, the `replace` directive and the missing directory path,
  exits with code 1 and omits the coordinator refusal marker and
  `remote Go work blocked:` prefix so delivery workers attribute the source
  error directly instead of holding it as a retryable environment fault. Local
  fallback remains disabled.
- **Remote Go: the route follows `-C` and refuses outputs it cannot return.**
  A leading `-C dir` is now followed the way `go` follows it: the module is
  found, the command runs and a relative `-o` is placed from that directory.
  `go test` flags that write files (`-c`, `-o`, the profiles, `-trace`,
  `-artifacts`, `-fuzz`) and `go build -buildmode=c-archive` or `c-shared`,
  which also write a C header, are refused before upload instead of leaving
  their files on the runner; the refusal says to run them with `--placement
  local`, which keeps the files. A remote `go build` uses the last `-o`,
  treats an empty `-o` as missing, keeps `-o /dev/null` as written, and counts
  `...` only in package arguments. The "requires a module" hint now decides
  with `go/build` (build constraints, `-tags`, `_` files) whether `go build`
  writes a binary, and quotes values that start with `=`.
- **Remote Go: the "requires a module" refusal names the module to run
  from.** A direct `go build`, `go test` or `go vet` from a directory with no
  `go.mod` above it is still refused with the same exit code, marker and
  prefix. When the named files or packages belong to a nested module, the
  refusal now names that `go.mod` and gives the same command run from it,
  for example `(cd scripts && go build -o ../tmp/bin/tool tool/main.go)`,
  instead of the compiler-profile advice. `go build -C dir` gets the same
  help. The express lane reads the one Go flag table, so the value of a flag
  such as `-shuffle on` is no longer counted as a package.
- **Remote Go: the suggested module command does what the original does.**
  A `go build` with no `-o` gets `-o ../<name>`, so the binary lands where
  the original build writes it, and `go test -c` gets `-o ../`. Relative
  patterns in `-coverpkg` and `-gcflags`-style flags are rewritten, test
  binary arguments after the `go test` package list stay as written, and a
  symlink that would move an output gives the earlier text. A remote build
  now accepts `--o` and `--o=` like `-o`. The express lane reads `--o`,
  `--C`, `-test.coverprofile` and the other spellings of a Go flag the way
  `cmd/go` does.
- **File lock: zombie owners and one reclaim rule with nicos-tools.**
  An owner that exits inside the lock and is not yet reaped
  is a zombie; it no longer counts as live. Stale reclaim now also holds the
  judged sidecar's inode lock and checks that the path still names it, the
  protocol nicos-tools breakers use, so the two repositories exclude each
  other on shared files such as the notify inbox. A new crash stress test
  (holders die inside the lock) pins the dead-owner path.
- **File lock: a reused PID no longer keeps a dead owner's lock.**
  A writer killed inside the lock, or a host restart, left a
  sidecar whose PID a later process could reuse. That kept the lock "live"
  and blocked every waiter, including the JSONL ledgers, until the new
  process exited. The owner now counts only if its process started before
  the sidecar was written (10 s slack). The guarded stale path also removes
  temp ownership records of dead processes.
- **File lock: cheaper uncontended acquire.** The lock sidecar
  is published with an exclusive rename (`renameat2` RENAME_NOREPLACE on
  Linux, `renamex_np` RENAME_EXCL on Darwin), with the hard link as the
  fallback, and the directory is created only when missing. Uncontended
  acquire on the Mac went from about 0.78 ms to 0.36 ms; on Linux JSONL
  append went from 95 us to 89 us.
- **JSONL appends: no overlap between processes.**
  `internal/jsonl` took its lock from `internal/lockfile`, which removed a
  sidecar it judged stale without a second check, preempted live owners
  older than 30 s, and treated a sidecar still being written as stale. Two
  processes could append to the same ledger at once (465 overlaps in 48,000
  appends in a Linux stress run). `internal/lockfile` is deleted and
  `internal/jsonl` now uses `internal/filelock`. The sidecar format is
  unchanged, so n-1 binaries still exclude each other. A lock wait that runs
  out now matches `filelock.ErrTimeout`.
- **File lock: no overlap after a release.** A waiter that lost
  the create could judge a just-released sidecar stale and then delete the
  successor's live sidecar, so two processes held the lock together. A
  missing sidecar now means "retry", and a dead-owner sidecar is removed only
  under a non-blocking `flock` reclaim guard after a second judgement.
- **Commit-delivery lane.** The repository is enrolled in
  commit-delivery. Linux `go vet` and `go test` run on the gate runner. The
  Darwin-only Go packages and the Swift app run on the Mac, scoped by path.
  A repo-owned capture hook (`.ndev/hooks/pre-commit`) refuses private host
  names, private paths and secrets in added lines, because the repository is
  public.
- **Per-process `phys_footprint`.** The native inventory keeps the kernel's
  physical footprint from the `proc_pid_rusage` call it already makes (no
  extra syscall). Agent trees, the agent total, latest.json and heartbeats
  carry footprint next to the RSS sums (`footprint_mb`, `agent_footprint_mb`,
  `top_tree_footprint_mb`). `memory-levels.json` anchors may set
  `tree_footprint_mb` and `agent_total_footprint_mb`; where a sample measured
  footprint, those bands judge the tree and agent-total rungs in place of
  RSS. RSS bands remain the fallback (Linux, no readings).
- **Footprint bands calibrated and on.** Both shipped anchors now judge the
  tree and agent-total rungs by footprint, from collected history on the
  16 GiB and 48 GiB Macs (free memory tracks footprint, r -0.78 on the 48 GiB
  host, and runs against the RSS sum). The 48 GiB anchor also takes the
  2026-11-17 limit raise as its RSS fallback (tree 28672/36864/45056 MB,
  hold at 25% free). Anchors with footprint bands need `footprint_evidence`.

## 0.7.3 — 2026-11-17

### Memory levels per host, fleet probe under load, resource-headroom shadow

- **Fleet probe reports transport apart from health.** Each
  `gaterunner-fleet` observation has `transport`: `ok`, `slow` or
  `unreachable`, beside `probe_ms`. A late answer (5 s or more, or only on
  the retry) keeps the scheduler's own health answer and reports `slow`; it
  is not marked unhealthy. A probe with no answer (budget spent, ssh exit
  255 on every attempt, or ssh did not start) reports `unreachable`, and
  `select` refuses that host with `transport unreachable after Nms`. A
  remote command failure is the host's answer, not unreachable. The probe
  budget is unchanged.

- **Resource-headroom admission, shadow only.** Work events now record
  what admission from live headroom and
  measured cost would decide: `shadow_resource_decision` as
  `step:dimension:reason`, with the predicted busy cores, the CPU headroom
  and the throttle it would ask for. The ladder is admit, throttle, remote,
  relieve, queue. It reads memory, swap activity, CPU and disk-write
  headroom, all scaled by the host's memory and logical CPUs, and no session
  count, slot count or weighted capacity. Nothing admits, refuses or
  throttles from it: the live queue is unchanged, and there is no policy
  field to turn it on. The rule is `mac-resource-headroom-v2`: level red is
  not an input by itself (work that fits measured headroom runs at red), and
  a CPU shortage slows work to one core and never queues it. Only memory and
  swap activity can queue work.
- **`work evaluate` scores the resource candidate against host samples.**
  `replay.resource_headroom` joins resident samples to each lease start. It
  reports, per class, the share of starts the candidate would delay or
  throttle beside the live p95 wait, and how many starts that a swap-thrash
  latch or a critical level followed the candidate would still start
  unthrottled. It estimates the candidate's wait per class
  (`candidate_wait_p95_ms`): the live wait plus the hold until a later host
  sample would release the work. It does not change `promotion_ready`.
- **Resident RSS budget test no longer depends on test order.** It measures
  in a fresh copy of the test binary.
- **Opt-in work throttle.** `NDEV_WORK_THROTTLE_CORES=N` limits a leased
  command's parallelism through `GOMAXPROCS`, `GOFLAGS -p`, `MAKEFLAGS -j`
  and the cmake, cargo, rayon, OpenMP, uv and node-gyp job variables. It
  never raises a limit the caller set. `NDEV_WORK_THROTTLE_IO=1` lowers disk
  I/O priority (`taskpolicy -d throttle` on macOS, `ionice -c 3` on Linux).
  Admission never sets either. Throttled runs carry `throttle_cores` on
  their events and stay out of the busy-core history.

- **Probe history explains slow runner logins.** Each fleet health probe now
  reports `probe_ms` (SSH wall time, retries included) and `probe_attempts`.
  `gaterunner-fleet status` and `select` store every probe in a new
  `probe_samples` table in `runner-capacity.sqlite` (35-day retention, as
  for `net_samples`). Join it with the runner's `host_samples` pressure
  columns to see whether a slow login was CPU, IO, memory or network. A
  failed history write only warns and never changes a selection.

- **Memory levels come from `memory-levels.json`.** The free, swap, tree and
  agent-total rungs and the resident's self-RSS budget are calibrated per host
  shape in a JSON config (embedded default, or a replacement in the data
  directory) with measured anchors for the 16 GiB laptop and the 48 GiB
  workstation, interpolation on `hw.memsize`, and per-host overrides. Large
  hosts hold the RSS-sum rungs at warning while kernel free memory is above
  `rss_escalation_free_percent`, so a 48 GiB Mac at 90% free is no longer red.
  The 16 GiB ladder is unchanged. `policy.json` opts in with
  `memory_levels: calibrated`; new verbs `policy memory-levels
  show|check|calibrated|manual`.

- **Fleet health probe survives a loaded runner.** `gaterunner-fleet` no
  longer caps the SSH health probe at 12 seconds. It uses the caller's
  remaining time minus a 2-second margin (about 25 seconds under the
  selector's new 27-second limit, inside the delivery worker's 30 seconds).
  It retries once after a fast ssh transport failure (exit 255) and never
  after a remote command failure. `ObservedAt` now marks the answer. Errors
  name the attempts and elapsed time instead of a bare `signal: killed`.

## 0.7.2 — 2026-11-15

### Memory attribution, swap lag release, tree rung without LSPs

- **`memory_families`.** latest.json, state transitions and heartbeats
  attribute resident memory to closed families (`lsp`, `agent_host`,
  `build_test`, `browser`, `other`) with process count, RSS, reclaimable MB
  and a relief hint. Each agent tree carries `lsp_process_count` and
  `lsp_rss_sum_mb`. No PID, path or argument is projected.
- **Swap lag release** (`thresholds.swap_lag_release_minutes`, 0 = off, else
  at least 5; `thresholds.swap_lag_max_growth_mb`, default 256). Sticky swap
  use no longer escalates a live warning to red after a calm swap-out window
  with no thrash latch, bounded swap growth and free memory above warning.
  Snapshots report `swap_calm_seconds` and `swap_lag_released`.
- **The tree rung excludes language servers.** It judges each agent tree
  without its LSP share and picks the largest such tree. Free memory, the
  agent total and swap still count LSPs; relief still chooses by raw RSS.


### Guard - per-repository storage floor

- **`storage_policy.repository_overrides`.** A typed, persisted override keyed
  by canonical repository root gives one repository its own storage admission
  floor (`critical_free_bytes`, at least 1 GiB, optional one-line `reason`).
  Disk-growing work for that repository is held only below its floor; every
  other repository keeps the machine-wide bands and hysteresis. The repository
  is the checkout that owns the Git object store of the work's directory, so
  linked worktrees and commit-delivery candidate slots resolve to their real
  repository. Set and clear with `storage policy repository set PATH
  --critical-free SIZE [--reason TEXT]` and `storage policy repository clear
  PATH`; `storage status` reports each floor with `repository_admission`.
  An unreadable persisted policy now holds disk-growing work instead of
  failing open. Memory, CPU and thermal admission are unchanged.

### Fixes

- End the ndev compatibility wrapper's recursion marker at the admitted work
  child boundary. Normal and inline nested workloads can start a new ndev
  invocation without inheriting a false recursion refusal. Live lease and
  process-group checks, resource limits, and pinned CLI paths remain intact.

### Desktop 1.6.0 — Settings

- **NDev Pressure Settings now surfaces the important app settings.** Launch
  pane, launch at login (off by default, live Login Items status), Dock badge
  mode, opt-in Red/Critical notifications (rising transitions only, 10-minute
  per-level cooldown), refresh profile with effective intervals, sidebar pane
  visibility, and saved control-plane overrides (binaries, API socket/URL,
  token file path, timeout) with the resolved path, source and API transport.
  A read-only guard configuration summary links to Policy and Monitor.
  Diagnostics can reveal the state folder, copy a summary and reset app
  preferences. The ⌘, window is now tabbed and gets the store it needs (it
  previously had no environment object). Every pane builds its client through
  one factory, so saved overrides apply everywhere, including to apps opened
  from Finder, which never see shell environment variables.

### Guard - work override beyond capacity

- **`work_limits.allow_override_beyond_capacity` policy toggle.** With the
  toggle on, an explicit `work override` admits its waiter past the weighted
  `work_limits.capacity` ceiling (decision reason
  `priority_override_beyond_capacity`); host-pressure gates - red pressure in
  any dimension and the shared admission latch - still block the waiter
  before selection. Default off: an override then changes queue order only.
  Set it with `session-pressure policy override-beyond-capacity on|off` or
  the NDev Pressure Settings -> Guard configuration toggle. Motivated by the
  2026-11-10 incident where an overridden waiter starved at a full pool and
  died at its wait bound.

### Fixed

- **Remote Go work uploads only changed source files.** Before, every job
  sent a gzip tar of its whole closure (100 to 400 MB); on 2026-11-09 that
  took 58 minutes a day, as long as all runner time (p50 11 s, p90 41 s).
  The box now keeps a pristine base per closure in
  `/srv/build/cache/pressure-base` (8 newest kept). The Mac sends the files
  whose hash or mode differ (stat-cached hashes, 2 s racy window), a removal
  list and the full manifest. The box checks incoming files, applies them
  under the transfer lock without writing any base file in place, snapshots
  the stage by hard link, and verifies every stage byte after the lock. A
  stale base (exit 45) diffs against the box manifest; a damaged one (exit
  46) is dropped and reseeded. A warm 333 MB nicos-dev upload takes 4.8 to
  5.3 s. `remote_work_finished` records `source_upload_mode`,
  `source_files_sent`, `source_collect_ms`, `source_hash_ms` and
  `source_send_ms`. `SESSION_PRESSURE_REMOTE_DELTA=off` restores the full
  tar upload.
- **Remote Go builds send only the module closure, gzip-compressed.** Every
  remote job used to upload an uncompressed tar of the whole repository
  (nicos-tools: ~28k files, ~300 MiB with docs and apps). At the measured
  ~1.5 MB/s Mac-to-box link that cost ~2 min per catalog provider build under
  the host-wide upload lock, plus ~90 s of runner ingest, and the retained
  copies filled the runner's 1M-file input budget (2026-11-09: every remote
  job refused). `go build` now sends files inside closure modules only (the
  toolchain cannot read outside them; the runner sets `GOWORK=off`). Tests
  and vet keep repository fixtures. All uploads are gzip streams
  (`tar -xzf`).

### Added

- **`delivery-go-build-cache` storage provider (report-only).** Storage
  inventory now shows the commit-delivery lane's own Go build cache
  (`~/.nicos-dev/commit-delivery/v1/go-build-cache`, or under
  `NDEV_COMMIT_DELIVERY_HOME`), with a measured size and hotness evidence on
  `plan`. Candidate, verify and hook builds use it instead of
  `~/Library/Caches/go-build`, so the `go-build-cache` provider never saw it
  (34 GB on 2026-11-08). It has no mutation, because the delivery worker owns
  and caps it.

- **Lease CPU: measured cores against the cores a weight reserves.** When a
  leased command exits, its terminal event records its own `wait4` rusage:
  CPU time of the command and every descendant it waited for
  (`command_cpu_ms`), the largest RSS among them (`command_peak_rss_mb`), and
  the cores its weight reserves at nominal capacity (`lease_reserved_cores` =
  weight / capacity x logical CPUs). It needs no sampling. The work report adds
  `lease_cpu`, per class: average, p50, and p90 cores, reserved cores, and
  utilization. The idle-host retune hint names each class with 10 or more runs
  that used under half of its reserved cores. The `acquired` event also records
  `queue_coordinated_inventory_age_seconds`, because the resident's leased-work
  figure can predate the queue block by a full sample interval.

- **Queue waits carry host CPU evidence.** A `work run` that queues behind
  weighted capacity records the host CPU and the leased-work CPU of its first
  block on its `acquired` event (`queue_host_cpu_*`,
  `queue_coordinated_cpu_*`). The work report counts queue waits of 30 s or
  more with that evidence (`queue_waits_with_cpu_evidence`) and the ones that
  ran while the host was under 50% CPU (`queue_waits_idle_host`). From three
  idle-host waits, the retune hint says that reserved weight, not CPU, held
  agents back, and names class weights and work capacity as the levers.

- **External-storm release for the swap-thrash derate.** Holding new heavy
  work only helps when agents are part of the memory demand. The resident now
  attributes each latched episode with `swap_thrash_cause`: `agents` (leased
  work RSS at or above `work_limits.swap_thrash_agent_share_percent` of RAM,
  default 25), `unattributed` (leased work is small, but not yet for the
  window), or `external`. When leased work stays small for
  `work_limits.swap_thrash_external_release_seconds` (default 300; negative is
  strict, never release) while the storm goes on, the episode is external and
  the derate stops deferring until the latch releases. Leased work that grows
  past the share re-engages it; the proof is sticky for the episode and for
  one window after release, so an ongoing outside storm is not charged twice.
  Missing inventory or memory size counts as small leased work. Work let
  through is labelled `swap_thrash_external`. Before, a browser- or
  editor-driven storm held every queued build for the whole storm.
- **Swap-thrash history.** The resident appends a `swap_thrash_transition`
  telemetry row on latch entry, release (with `episode_seconds` and
  `external_seconds`), and each derate release or resume, with swap-out,
  swap use, and leased-work RSS. Heartbeats carry `swap_thrash_latched` and
  `swap_thrash_cause`. Storm length was not reconstructable before.
- **Measured derate cost.** `work stats` has a `swap_derate` block: deferred
  operations, external bypasses, wait (total, p95, maximum, per day), resident
  episodes (count, latched and external time, longest, interrupted), and a
  `verdict` of `unexercised`, `within_budget`, or `over_budget` (more than 30
  minutes per day, or one wait over 15 minutes), with loosening advice.
  `doctor` explains a live storm, names the largest non-agent memory users
  when it is external, and warns when the last 24 hours are over budget. The
  doctor reads history only when the latch is set or held in the window.
  Text `doctor` now prints its warnings as `warn:` lines; before, only JSON
  showed them. JSON also has a top-level `swap_derate`.

- **Wait attribution.** `work stats` has a `wait_attribution` block. It splits
  all pre-start wait by cause: `queue_capacity`, `queue_fairness`,
  `queue_reservation`, `pressure_cpu`, `pressure_memory`, `pressure_storage`,
  `pressure_swap`, `singleflight`, and `other`. It gives each share, the
  dominant cause, `swap_share`, and up to five `long_wait_bursts` (waits of 2
  minutes or more within 15 minutes of each other). `swap_derate` adds
  `all_wait_total_ms`, `share_of_all_wait`, and a `note` when long waits had
  another cause. On 2026-11-02, builds waited up to 9 minutes while the
  derate held nothing: 98% of 2 h 18 m of wait in 3 hours was queue capacity,
  in two bursts during a 12-session spike. Loosening the derate for that
  wait would keep the wait and drop the protection.

### Changed

- **`work override --clear` reports `cleared: true`.** The JSON key was a
  count, while every other clear action in ndev reports a boolean. Read the
  count from `len(overrides)`. The nicos-tools operation contract declares
  `cleared` as a boolean, so the old count failed contract validation.

### Fixed

- **Doctor JSON no longer emits `null`.** `fixes` and `warnings` are `[]` when
  empty, and `swap_derate` is absent until a cost is loaded. A null failed the
  closed nicos-tools output contract for these keys.

- **`storage apply` skipped providers are typed.** The JSON keys stay
  `provider_id` and `reason`; the text line now lists provider IDs instead of
  Go map syntax.

- **`monitor install` waits for the new resident to report.** It returned as
  soon as launchd had a PID, so a resident that crashed on start, or had not
  sampled yet, still printed `installed`, and a following `artifact status`
  read the helper revision as unknown. Install now waits up to 30 s, after it
  releases the policy lock, for a report from that PID and the installed
  artifact. The text output adds `resident reporting after <time> (source
  <revision>)` or a warning; the JSON output adds `resident_report`. A slow
  first report warns and does not fail the install.

- **Leased-work CPU stays known during builds.** Leased-work CPU
  (`coordinated_work.cpu_percent`) was unknown whenever a leased process had
  started since the previous inventory. Compile, link, and test steps start all
  the time, so the figure was missing under exactly the load it measures. A
  process that started after the previous inventory used all of its CPU time
  inside the interval, so its delta from zero is exact; leased-work attribution
  now counts it. Agent-tree CPU, idle detection, and relief selection do not
  change: they still read a new process as activity with unknown CPU.

- **Swap deferrals were counted as memory deferrals.** The review now counts
  them as `swap_deferrals`, and `swap_thrash_external_bypasses` counts work
  admitted through an external storm.
- **Work that gave up at a pressure gate lost the gate.** An operation whose
  `--wait` ran out before its lease wrote no `acquired` event, and its
  terminal event had no `pressure_level`, `pressure_dimension`, or
  `pressure_reason`. Terminal events now carry the first deferral, so the
  review counts these operations by dimension. The swap derate cost also
  counts pre-lease admission wait; before, a 12 s derate hold read as 0 s.

## 0.6.0 — 2026-11-02

### Added

- **Nested work runs execute inline under the parent lease.** A leased
  command's children inherit `SESSION_PRESSURE_WORK_OPERATION`. A nested
  `work run` whose parent lease is live, whose lease leader is alive, and
  whose process group is the leased group replaces itself with the command
  and takes no second lease. Before, a build inside a build waited for
  capacity that only its own parent could free (5 + 5 on a capacity of 8).
  A process that left the group or outlived the lease uses normal admission.
  The variable is excluded from the express reuse fingerprint.

- **Source-revision check across executing binaries.** Each binary records
  the session-pressure revision it was built from: a link-time stamp
  (`-X github.com/nstranquist/session-pressure/sessionpressure.sourceRevision=<sha>`),
  or Go's VCS stamp for a standalone build. `artifact status` (JSON
  `drift.source_revisions`) and `doctor` compare the CLI, the installed
  resident helper, and a wrapper's front door
  (`SESSION_PRESSURE_FRONT_DOOR_REVISION`). A mismatch is a doctor warning
  with a fix, not a failure. A partial promotion could leave a CLI built
  hours earlier serving reports and policy commands over a current helper,
  and the sha-only drift check could not see it. A wrapper can name its full
  promotion command in `SESSION_PRESSURE_PROMOTE_COMMAND` for these hints.

- **Live swap-out pressure.** The resident reads cumulative kernel swap
  counters (`host_statistics64`, no subprocess) and reports
  `swap_in_mb_per_s` / `swap_out_mb_per_s` on every snapshot, compact status,
  and telemetry row. Swap-out is a throughput signal, not a memory level: at
  or above `swap_out_warning_mb_per_s` (default 8) it raises a `swap`
  dimension warning. It caps at warning, stays out of the memory-only ladder
  used for agent launches and automatic relief, and never corroborates sticky
  swap use. Existing policies default-fill all swap thresholds.
- **Swap-thrash latch and heavy-work derate.** The resident latches thrash
  after two consecutive samples at or above `swap_out_thrash_mb_per_s`
  (default 32) and releases after two at or below `swap_out_release_mb_per_s`
  (default 16); rates between the two hold the verdict. Snapshots, admission
  samplers (`swap_thrash_latched`), and the controller (`swap_thrash`) project
  it. Under an enforcing profile, new heavy work is then admitted only up to
  `work_limits.swap_thrash_capacity` (default: one full build). A lone
  operation always runs, an unknown coordinator status fails open, and other
  gates still apply. Observe profiles stay report-only. Work events record
  `swap_thrash_admitted` / `swap_thrash_deferred`, and the work review counts
  both.
- **Idle-lease parking.** The `work run` wrapper samples its own leased
  process group's CPU (own plus reaped-child rusage, every 15 s). After
  `work_limits.idle_park_seconds` (default 120; negative disables) under 1%
  of one core, the lease is parked: it stays held, but it is charged zero
  weight, so queued work can start. At 5% of one core or more it is
  re-charged at once, even past the ceiling. Nothing is preempted, and only
  new admissions wait. Group page-ins count as activity: more than 4/s blocks
  parking, and 64/s or more re-charges the lease. Thus a process stalled on
  swap thrash is never parked, and parking cannot admit more work into the
  thrash. Light activity between the thresholds holds the current verdict. Missing evidence and failed writes never leave weight released.
  Parking applies to test, build, express, and heavy classes, and never to
  benchmarks, emulators, browsers, install, or reclaim. Work status adds
  `parked`, `parked_at`, and `parked_weight`. Terminal events add
  `idle_parked_ms` and `idle_park_count`, and the work review counts
  `idle_parked_operations` and `idle_parked_ms`. An n-1 helper ignores the
  field and charges full weight.
- **`state_lock` wait blocker.** A coordinator state-lock timeout inside a
  `--wait` budget now retries (250 ms) instead of failing the command; nothing
  was mutated, so the retry is safe. `filelock.ErrTimeout` types both the file
  and in-process queue timeouts. An exhausted budget still returns
  `context.DeadlineExceeded` with the lock cause attached.
- **Kernel swap attribution for disk writes.** Swap-out bytes have no owning
  process counter, so the disk-write plane now reports them as the synthetic
  `kernel_swap` writer (`category: system`, `owner_kind: kernel`), clamped to
  the device delta. Summaries add `swap_out_bytes_15m` and `swap_share_15m`;
  hourly history adds `swap_out_bytes`. The Disk Writes pane shows a Kernel
  swap tile when swap is present.

### Changed

- **Native free-memory read.** The sampler reads `kern.memorystatus_level`
  (the value `memory_pressure -Q` prints) through sysctl instead of forking
  `memory_pressure` on every resident sample and admission poll; under swap
  thrash that fork was most of the sample wall time. The subprocess remains
  the fallback.
- **Quieter wait progress.** Human and JSONL wait lines key only on stage,
  blocker, queue position, and pressure. Used capacity and running-duration
  reasons no longer defeat deduplication, and an unchanged wait repeats at
  30 s, doubling to a 2 min cap. Any change still prints at once.
- **`policy profile apply --multi-agent`.** Any profile can take the earlier
  multi-agent soft-launch warnings. Before, the only route to them was the
  observe-only `multi-agent-soft` profile, so many-agent hosts had to choose
  between protection and early warnings.

### Fixed

- **Revision checks survive `-trimpath` builds.** Go omits `-ldflags` from
  build info when `-trimpath` is set (golang/go#52372), so the installed
  helper's stamp became unreadable from the file. The resident now reports
  its own revision as `guard_source_revision` in `latest.json`, and artifact
  status uses that report when the file carries no stamp and the resident
  runs the exact installed binary.
- **`monitor install` finds the helper beside a symlinked CLI.** When a
  publisher installs the CLI as a stable symlink into a revision store
  (`bin/cli -> bin/.cli.revisions/current -> sha256-…`), the resolved path
  has no helper beside it. The helper lookup now walks the symlink chain
  from the invoked path and uses the first hop with a published helper.
- **The work report no longer advises an enforcing host to drop its
  protection.** On queue pressure, an enforcing host was told to apply
  `multi-agent-soft`, which turns off launch blocking, the CPU latch, memory
  floors, and the swap-thrash derate. The suggestion now keeps the live
  profile and adds `--multi-agent` (JSON `suggested_policy_profile_flags`).
  It goes away when those warnings are already live. Observe-only hosts get
  the old suggestion. The desktop app shows the additive command.

- **Per-process CPU on Apple Silicon.** libproc rusage CPU totals are mach
  absolute-time ticks, not nanoseconds. The native sampler now converts them
  with `mach_timebase_info` (125/3 on Apple Silicon). Before this fix,
  per-process, agent-tree, host-consumer, and coordinated-work CPU percentages
  read about 41.7x low on Apple Silicon. Relief and resource-cleanup idle
  checks could treat a tree that used a full core as idle, and the fast-lane
  coordinated-CPU ceiling could not engage. Host CPU and the resident's
  self-budget use other counters and were not affected. Intel hosts (timebase
  1/1) are unchanged. Telemetry rows from before this release keep the low
  values.
- `pressure_dimension` validation accepts `thermal` (already emitted by the
  controller) and the new `swap`.
- **The quiet baseline no longer learns memory thrash as normal.** Windows
  where kernel swap is at least half of device writes are reported with
  `swap_dominant` and `baseline_excluded_swap` and never train the baseline,
  including during learning. Previously a sustained swap storm trained p99 up
  to the 64 GiB/15m bucket, so the model labeled roughly 1 TB/hour as
  `normal`.
- Learned baselines move to epoch 2. Restore drops epoch-1 context and
  executable histograms but keeps their hourly traffic, rolling totals, and
  device rebase point, so history stays visible while the model relearns.

## 0.5.2 — 2026-11-02

### Fixed

- `storage plan` and `storage apply` now fail closed. The headline
  `estimated_reclaimable_bytes` counts only measured reclaim (`exact_gc`,
  `docker_system_df`); inventories and upper bounds stay visible per provider
  but no longer inflate the total. Go build cache cold bytes no longer satisfy
  a shortfall, because the only supported Go action is a full wipe.
- Simulator devices/runtimes and the retained Nico archives are now
  report-only. Bulk `simctl delete all` and whole-archive deletion are
  disabled until individual selection and recovery review exist.
- `storage apply` reports an `outcome` (`completed` or `no_action`) and records
  a `skipped_providers` reason when the free-space target is already met.
- The `brew-cache` summary now states that `brew cleanup --prune=all -s` also
  removes old installed formula versions.

### Documentation

- Added [Storage reclaim](docs/storage-reclaim.md) covering plan limits,
  provider effects, and archive checks.

## 0.5.1 — 2026-11-02

### Fixed

- `io health` on a Mac with no SMART-capable NVMe device (VMs, CI runners,
  external boot) now reports `available: false` with
  `reason: nvme_smart_not_found` instead of failing with
  `IOReturn 0xe00002f0`.

## 0.5.0 — 2026-11-02

### Added

- **Work inspect.** `work inspect --operation-id ID` returns a live brief for a
  lease: process tree, origin (agent, schedule, or manual), stall class,
  runtime against the class p95, recent output, and suggested actions. Live
  argv and output are read for inspection only and are never persisted to
  work events.
- **Confirmed work actions.** `work cancel --confirm` signals the live lease
  process tree and releases the lease. `work reschedule --confirm` cancels a
  scheduled lease and asks the scheduler to run the job again; it refuses,
  leaving the lease running, when the scheduler integration is not installed. `work handoff`
  writes an operator brief that an interactive agent can pick up. Destructive
  actions require `--confirm` on the CLI. The opt-in local control API exposes
  the same actions as `work.inspect`, `work.cancel`, `work.reschedule`, and
  `work.handoff`.
- **Schedule origin on leases.** Leases started by a scheduler carry the
  schedule ID, run ID, and trigger so `inspect` and `reschedule` can attribute
  them.
- **Optional Scratchpad capture.** `work handoff` also tries to capture the
  brief into an external Scratchpad "Agents" note. When that integration is not
  installed, the brief is still returned and the capture error is reported in
  `scratchpad_error`. See [OPEN-CORE.md](OPEN-CORE.md).
- **Bounded work output tee.** `work run` keeps the last 32 KiB of a lease's
  output in an owner-only file under the state directory so `inspect` can show
  it. Tee files older than one hour are pruned on the next run.
- **Monitor self-test scope.** `self-test --scope monitor` verifies a healthy
  observe-only resident, a proven baseline, the immutable artifact, and the
  weighted-work path. The strict `operator` scope remains the default.
- **NVMe SMART health.** `io health` reads NVMe SMART lifetime wear (percent
  used, host data written) through Apple's NVMeSMARTLib and appends
  deduplicated samples to `nvme-smart-health.jsonl`. Builds without cgo, and
  non-macOS builds, report the reader as unavailable instead of failing.
- **Full disk-write history.** `io history --full` returns the bounded
  per-hour executable list already stored in `disk-writes-*.jsonl`. The
  compact default stays small.
- **Xcode developer data in storage plans.** Storage plans report Xcode device
  symbols, simulator state, documentation, and derived data. The provider is
  read-only and never grants deletion.
- **`gocache-lru`.** A new `cmd/gocache-lru` binary implements the Go
  `GOCACHEPROG` protocol over a size-capped, least-recently-used on-disk cache
  (default 16 GiB) to bound Go build-cache growth.
- **GPUI desktop client (preview).** `apps/pressure-ui` adds a keyboard-first
  desktop client built on GPUI. Like the Swift client, it is a thin shell over
  `session-pressure --json` and does not sample the host. The Swift client
  also gains a work inspector view.

### Changed

- Package-scoped `go -C <dir>` and absolute `pnpm --dir <dir>` commands receive
  the express work class without a manual override.
- Agent identity treats installed but idle agents as inventory. Only live
  agent-shaped processes without a projected tree are reported as identity
  misses.
- The resident monitor reads work status from an atomic snapshot instead of
  waiting on the diagnostic ledger lock. Sample-phase average, p95, and max
  timings are reported, and budget reasons name the dominant phase.

### Fixed

- Storage cache hotness scans run on a bounded worker pool (8 workers) with a
  90-second timeout, so a very large cache can no longer stall a storage plan.
- `CGO_ENABLED=0 go build ./cmd/session-pressure` succeeds on macOS.
- `session-pressure api` finds the `session-pressure-api` binary that
  `make build` produces and honors `SESSION_PRESSURE_API_BIN`. The
  `ndev-pressure-api` names remain accepted as aliases.

### Build and CI

- `make test`, `make vet`, `make build`, and CI cover `sessionpressure/gocachelru`
  and `cmd/gocache-lru`. CI also builds the CLI with cgo disabled.

## 0.1.0 — 2026-08-18

- Public source: https://github.com/nstranquist/session-pressure
- `storage apply --force` skips reclaim cooldown on a named `--provider` only.
  `--auto-safe --force` is rejected. Ownership, report_only, and `--apply`
  still fail closed.
- Initial extract of engine, CLI, helper, local API, and desktop client.
