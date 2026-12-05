# Verified release and acceptance

## Single-command post-land promote (clean HEAD, headless)

Promote the CLI bundle (`~/.local/bin/session-pressure`), LaunchAgent resident
helper, and signed `/Applications/NDev Pressure.app` together from a clean clone
of committed `HEAD` without stealing desktop focus:

```sh
# Preview authorities and plan without changing installed artifacts
make release-promote-dry-run

# Promote from a pre-built Hetzner darwin/arm64 bundle + clean HEAD signed app (preferred on Mac)
make release-promote RELEASE_BUNDLE=/absolute/export

# Or build and promote everything directly from a clean temporary clone of HEAD
make release-promote
```

`session-pressure-release promote` captures both `--expected-current` (CLI
revision) and `--expected-app` (app bundle digest) before building, clones
committed `HEAD` into a clean temporary directory outside the checkout so dirty
parallel edits never contaminate a release, installs the CLI and resident
helper under their kernel locks, builds and installs the signed macOS app
headlessly (no `open`, no focus steal), rebuilds the recorded front door
(below), and verifies `session-pressure --json doctor` reports zero revision
mismatch and zero commit lag. A promotion of `HEAD` reads `HEAD` once at the
start and again at the end. When a commit lands in the checkout at any point
of the promotion, including the front-door rebuild, and the installed CLI
links exactly the promoted revision, the lag is that new commit: the
receipt's `head_moved_to` names it, and the command names what it installed
at the promoted revision and asks for another promotion instead of failing.

### Front door

A host wrapper that execs the CLI and also links this module in-process (a
"front door", on the primary Mac `ndev`) has its own build. Promotion
rebuilds it too:

1. The wrapper names itself on every call it forwards
   (`SESSION_PRESSURE_FRONT_DOOR`, package `frontdoor`): the argv that reaches
   the CLI through it and the argv that rebuilds it from committed source.
   The CLI records that in `front-door.json` in its state directory, and
   `doctor` reports it as `front_door`.
2. The doctor check runs the installed CLI directly, without the wrapper
   variables it may have inherited. An inherited front-door revision names
   whatever wrapped the promotion, not what is installed.
3. When `doctor` reports a front door, promotion runs its rebuild with the
   promoted commit in `SESSION_PRESSURE_FRONT_DOOR_PIN`, then runs `doctor`
   through it and requires that it links the promoted revision and that the
   CLI, front door and helper agree. The receipt's `front_door` records the
   result. The pin keeps a commit that lands during the rebuild out of the
   front door. A rebuild must link the pinned commit or fail; one that links
   another revision fails the promotion.

A front door whose executable is gone, an unreadable record, or a `--ref`
other than `HEAD` is reported in `front_door.status` and does not fail the
promotion. A front door builds its own `HEAD`, which need not compile
against an older session-pressure, and a rebuild command that predates the
pin links the checkout's `HEAD`.
`--skip-front-door` leaves the front door alone. `--skip-doctor` also skips
it, because doctor is what names it. A host with no front door is
unaffected. To forget a removed front door, delete `front-door.json`.

Pass `--verify-lifecycle` (`RELEASE_EXTRA_FLAGS="--verify-lifecycle"`) to also
run `scripts/verify-installed-lifecycle.py` in isolated private state after
promotion. `session-pressure doctor` checks the installed revision against the
local `session-pressure` git `HEAD` (override with `SESSION_PRESSURE_SOURCE_REPO`,
or disable with `SESSION_PRESSURE_SOURCE_REPO=off`) and stays silent on packaged
or non-git hosts.

### Check and repair the active release

Promotion first verifies the active release against its `release.json`. If a
file there was changed by hand (for example a binary copied over
`~/.local/bin/session-pressure`, which writes through the link into the
release), promotion stops with `release digest mismatch: <file>` and names
these commands:

```sh
# List each active release file that differs from release.json (read-only)
go run ./scripts/release repair --check --prefix ~/.local/bin

# Rebuild the recorded revision and restore the recorded bytes
go run ./scripts/release repair --prefix ~/.local/bin
```

`--check` reports each file as `changed`, `missing`, `not_regular`,
`not_executable` or `unreadable`, and exits 1 when any file differs.

`repair` holds the install lock for the whole run. It clones the recorded
revision from `--repo` (default: the checkout it runs in) into a clean
temporary directory and runs that revision's own
`go run ./scripts/release build`, so the build arguments are the ones that
made the release. It restores a file only when the rebuilt file has the
digest that `release.json` records. It never writes `release.json` and has
no force option. Each replaced file is kept under
`.session-pressure-releases/repair-<time>/` (a hard link, so the release name
is replaced in one rename), and `repair-<time>.json` records what changed.

If a file that differs does not rebuild to its recorded digest, repair
refuses with `rebuild_mismatch`, names the files and the Go versions it
found, and changes nothing. That happens after a Go, Xcode or SDK update, or
for a release built on the gate runner. Rebuild there and pass the bundle
with `--bundle DIR`: the same digest rule applies. Other refusals are
`no_active_release`, `store_busy` (an install or repair holds the lock),
`invalid_manifest`, `revision_not_in_repo` (fetch it first),
`rebuild_failed` and `bundle_unreadable`. Each check and repair records the
`session.pressure.release_repair` product event: mode, outcome, reason code,
file counts by state, rebuild source and match count, and whether the Go
versions agree. It holds no paths, file names or digests.

## Manual runner build and guarded install details

Build Go binaries on the inventory-selected active runner (currently
runner-3; runner-2 is retired) from a clean committed checkout. Keep runner-1 as explicit
reserve; use the canonical remote verification wrapper to bind one host:

```text
go run ./scripts/release build --platform darwin/arm64 --out /absolute/export
```

For a native Darwin cross-build from a Linux runner, compile the release driver
for the runner first with `CGO_ENABLED=0 GOFLAGS= go build -o /absolute/release-builder
./scripts/release`. Then run that driver from the clean source checkout with
`CC=/srv/build/opt/pressure-darwin-clang` and
`GOFLAGS="'-ldflags=-s -w -linkmode=external'"`. The inner quotes keep all linker
options in one Go flag token; quoting only the value after `-ldflags=` splits
`-linkmode` into an invalid Go command flag. Keep the driver and release output
outside the source checkout so its clean-source check remains meaningful.

Before admitting a sealed bundle to the runner, run `git bundle verify BUNDLE`
and `git bundle list-heads BUNDLE`. Clone its named ref explicitly with
`git clone --branch main BUNDLE DESTINATION`, then check that `git rev-parse HEAD`
matches the intended revision and that the clone is clean. A bundle with only
`refs/heads/main` does not define the remote's default HEAD.

Before the remote build, read `.session-pressure-releases/current` under the
install prefix. Retain that observed revision with the job. On first install,
use `none`. Copy the bundle to the Mac, then run its installer:

```text
session-pressure-release install --out /absolute/export --prefix /Users/user/.local/bin --expected-current OBSERVED_REVISION
```

The installer verifies all six binaries against their SHA-256 values, platform,
module and clean Git revision. Under its kernel lock, it requires the current
revision to match `--expected-current`. A stale job cannot overwrite a later
promotion. It also rejects an older build timestamp unless `--allow-rollback`
is explicit. Build time is a downgrade fence; it does not establish Git ancestry.
If the authority changed, review the newer release before preparing a new intent.

The installer probes the candidate before it changes the shared `current` link.
A failed promotion restores the prior link and first-install files. Receipts
record the expected authority and rollback flag. Preserved prior files remain in
`.session-pressure-releases` under the prefix. For an intended rollback, run the
current installer against the preserved bundle with the actual current revision
and `--allow-rollback`. Do not rewrite a running executable. Old preserved
installer executables predate this guard; always use the current installer.

The native Makefile uses `install-app` to stage and verify a signed app before
promotion. It preserves the prior app in private history under
`~/.nicos-dev/session-pressure/app-installs/<destination-sha256>/rollbacks`.
Installation receipts are committed to owner-only `history.sqlite` in that
directory. Concurrent app and CLI installations use kernel locks.
Before building an app, capture `session-pressure-release app-status --app
"/Applications/NDev Pressure.app" --digest-only`. Pass that digest to
`install-app --expected-current DIGEST`. First installation uses `none`.
The digest binds the full bundle, including the privileged helper and resources.
The installer checks it under the app lock and again before promotion. It also
rejects a lower SemVer version or, at the same version, a lower numeric build.
An intentional rollback needs the actual current digest and `--allow-rollback`.
Both native install targets capture the authority before their build. A signed
older app alone is not authority to overwrite the current installation.

By default, `install-app` and `session-pressure-release app-maintain` import
legacy receipts without changing their bytes, move any legacy rollback bundles
into `~/.nicos-dev/session-pressure/app-installs/<destination-sha256>/rollbacks`,
verify and index every retained rollback in `history.sqlite`, and run
`PRAGMA integrity_check` so host offsite backups (such as Backblaze B2) carry
the verified history automatically without requiring an external archive disk.

Optionally, configure a separate archive directory once with
`session-pressure-release app-maintain --archive-root "/path/to/app-history"`
to move older rollbacks there while keeping the newest one locally and writing
a verified SQLite snapshot. Subsequent app installs reuse that setting until
cleared with `session-pressure-release app-maintain --clear-archive-root`. If
a configured archive directory is unavailable or verification fails,
installation retains all local copies and reports the exact maintenance error
so you can fix the path or clear the setting and rerun
`session-pressure-release app-maintain`. It never deletes history on failure. A
legacy empty `.install.lock` beside the app is intentionally retained for
older-installer coordination.

Run installed integration checks with `PRESSURE_CONTRACT_BIN` set to the
absolute installed CLI, then `swift test --filter InstalledContractTests` from
`apps/SessionPressure`. This exercises real identity and SMART payloads and a
temporary owner-only Unix API server. It does not require elevated privileges.

Run the installed release helper's `observe --binary /absolute/session-pressure
--out /absolute/evidence.json --duration 72h`. Keep it under a user launch agent
for a durable run. The JSON records 100 warm reads for status, board and rich
board; p95 budgets are 250, 500 and 1,000 ms. It then checks identity and status
each minute (allowed interval: 10 seconds to 5 minutes). The monitoring
window and its deadline start after warm-up; warm-up time does not count toward
the soak. The collector binds the CLI SHA-256 and the whole app bundle identity
at startup, checks both each cycle, and checks the process executable path.
Any observed artifact change remains a health failure for this run. Set `--app`
when the bundle is outside `/Applications/NDev Pressure.app`.
A successful JSON read alone does not pass health: the resident
must be installed, loaded, verified, healthy, fresh and within its resource
budget, with persisted policy. Resident PID changes count as failures.
`health_passed` requires continuous sampling and zero failures.
App CPU and peak RSS use the same PID over at least 30 minutes;
the budget is 1% CPU and 128 MiB RSS. An app restart or failed process sample starts a new app window. CPU counters
that decrease invalidate the sample and start a fresh window on recovery.
`app_restarts` preserves observed PID changes.
`app_sample_ok` distinguishes a current sample from a missing one.
`app_sample_failures`, `last_app_sample_error` and `last_app_sample_failure`
preserve diagnostic history after recovery. Missing samples clear current CPU,
RSS and elapsed values; they cannot pass the idle gate. Process discovery must
find exactly one app PID. CPU parsing accepts long-running BSD process times.
Use a parked app for the idle budget. Interactive use is an activity sample.
The 24/72-hour flags require actual elapsed time and continuous sampling, with
no gap greater than twice the sample interval plus 30 seconds. These flags
describe elapsed observation. Use `accepted_24h` and `accepted_72h` for the
combined verdict: the full monitored interval, all three read gates, healthy
resident, bound artifacts, app budget, and zero health/sample failures or
resident/app restarts must all pass. A recovered 30-minute app window alone
cannot erase an earlier failure from the combined verdict.
Failures remain counted. Each run requires an unused output path. A launch
agent restart refuses to overwrite an interrupted run's evidence. Review that
run and choose a new dated path to begin a new continuous window.
The output has constant size; collection ends at the requested deadline.

Automatic shedding stays off. Calibration promotion still requires its replay
gate. A passing test does not establish an installed release or elapsed soak.

Darwin bundles require CGO for the native NVMe SMART reader. Cross builds must
set `CC` to a Darwin target compiler and provide its SDK. Explicit
`CGO_ENABLED=0` fails before building. Promotion checks this requirement in
both the manifest and each binary's Go build information. A runnable portable
binary does not qualify as a complete Darwin release.

The runner can compile `go build -o /outside/checkout/release-cc ./scripts/release-cc`
and use that adapter as `CC`, with `PRESSURE_TARGET_CC` naming the real compiler.
It isolates compiler invocations in temporary directories and preserves relative
input, include and explicit output paths. Implicit stdin compile-probe output
goes to `/dev/null`. This prevents Zig's `-.o` probe artifact from making
later binaries report modified source. Build checks source cleanliness after
each target and stops before producing a promotable bundle if it changes.
The preferred Darwin profile is LLVM clang 18 with external linking:
`CC=/srv/build/opt/pressure-darwin-clang` and
`GOFLAGS="'-ldflags=-s -w -linkmode=external'"`. The inner quotes enclose the
complete Go flag token, including `-ldflags=`. Quotes around only its value do
not work. Check the exact environment with `go list -m` before remote admission;
this parses the flags without compiling. Record the actual compiler, linker
and SDK identity in the build evidence. The older Zig/internal profile was
tested for the small standalone product, but it broke SQLite parameter binding
in the factory binary despite passing a version probe. Do not use that profile
for `ndev` or a delivery producer. Native acceptance must exercise filtered
SQLite queries and ingestion when a binary includes that dependency.

Compile the release driver for the Linux host before applying the target
compiler environment. For example, use `CGO_ENABLED=0 GOFLAGS= go build -o
/absolute/release-builder ./scripts/release`, then run that driver with the
Darwin `CC` and `GOFLAGS` above. Applying the Darwin compiler to `go run`
can make the host build select Linux C sources with a macOS SDK. The same
separation applies to the factory export driver.


The factory compatibility target uses the same installer contract. After building
the native product bundle on the gate runner, invoke it with the current revision
captured before that build:

```sh
make -C ~/dev/nicos-tools/nicos-dev promote-session-pressure \
  SESSION_PRESSURE_RELEASE_DIR=/absolute/export \
  SESSION_PRESSURE_EXPECTED_CURRENT=OBSERVED_REVISION
```

This target installs the complete product bundle and restarts the resident.
The factory `ndev` front door still needs its own committed native export and
atomic publish; its embedded product stamp is checked by `artifact status`.
Do not use an older factory target that replaces individual product artifacts.
`SESSION_PRESSURE_INSTALL_PREFIX` defaults to `~/.local/bin`, the authoritative
standalone location. The target does not run a heavy Go build on the Mac.
