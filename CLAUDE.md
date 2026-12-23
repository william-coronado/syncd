# syncd

One cross-platform Go binary that merges two directory-sync tools:

- **`syncd sync`** — fast, on-demand ad-hoc sync (was `file_sync_util`). Decides
  what to copy from **size + mtime only** — never reads file contents, so it's
  fast. Modes: `mirror`, `update`, `two-way` (with move detection). Interactive
  confirm; batch jobs from `~/.syncd.yaml`.
- **`syncd watch`** — always-on continuous sync against a mounted **SMB** share
  (was `drivesync`), OneDrive-style. Content-**hash** (BLAKE3) three-way
  reconciliation with a SQLite manifest — correct over an unreliable link.
  Event-driven: fsnotify watches the local tree and reconciles only changed
  paths; a periodic remote poll catches other machines' writes; a deep scan is
  the safety net.
- **`syncd init`** — bootstrap local/remote roots + the remote `.synclock` canary.
- **`syncd service install|uninstall|status|stop|start`** — run `watch` as a per-user
  launchd agent (macOS) or systemd user unit (Linux).
- **`syncd sync --json`** — one JSON document on stdout for the whole batch
  (`app.JobReport` per job, filled by `SyncOnce` via `SyncOptions.Report`);
  summaries, prompts and pterm output go to stderr. Keep stdout clean in
  that mode: route new human output through `SyncOptions.Out`.
- **`syncd sync --events`** (`internal/cli/sync_events.go`) — one job, one JSON
  event per line (`plan`, `progress`, `result`), the answer to `plan` read
  from stdin: what the menu bar app drives. The plan is emitted from the
  confirm callback, so what is approved is what runs, under the lock. SIGPIPE
  is handled, and `watchReader` polls stdout, so a vanished reader cancels the
  run instead of killing it or leaving it holding the lock.
- **`syncd jobs list|add|remove`** — edit the batch config through its YAML
  tree (`internal/cli/config_edit.go`): comments survive, the result is parsed
  back and compared before the file is replaced. Edits hold
  `config-edit.lock` in the default state dir.
- **`syncd verify`** — read-only BLAKE3 comparison of two trees
  (`app.Verify`): no writes, no db, no lock, no trash. Exits 0 identical,
  4 differences, 5 unreadable, 1 could not run.
- **`syncd status`** — read-only health of a watched pair (`app.Status`):
  no lock, creates nothing. The daemon records `runtime.Health` in
  `<pair>.status.json` beside its lock at the start and end of every
  cycle (`watch.healthRecorder`); exits 0 healthy, 6 otherwise. `--all`
  (`internal/cli/status_all.go`) finds the pairs from the installed services
  (`service.Manager.List` parses back the definitions `Install` writes: keep
  the two in step) and the recorded health files.
- **`syncd sync-now`** (`app.SyncNow`) — ask a running watch daemon for a full
  cycle: a request file beside the lock (`runtime.WriteSyncRequest`; a symlink
  whose target is the ID, removed only by the daemon), taken by
  the watch loop (`watchRequests`), its outcome in `Health.Requests`. A file,
  not a signal: an older daemon ignores a file but dies of an unhandled signal.
- **`syncd approve-deletes`** — let a watch daemon run one cycle it refused
  for exceeding `--max-delete`. `--fingerprint` approves only the refusal
  the caller was shown.
- **`syncd restore`** — list (`app.ListTrash`) and copy back
  (`app.Restore`) trashed versions; the trash keeps its copy, and an
  existing destination is replaced only with `--force`, after
  `Trash.PreserveFrom` keeps it (`fs.CopyChecked`).
- **`syncd version`** (and `--version`) — the VCS revision, dirty flag, Go
  version and platform from `debug.ReadBuildInfo`; release builds may override
  the name with `-ldflags "-X syncd/internal/cli.version=..."`.
  `deploy/deploy.sh` also sets `cli.revision`/`cli.modified` from git, since
  Go 1.26 stamps a nested worktree build with the main checkout's commit.

The fast/slow split is fundamentally **when you hash**: `sync` never hashes
(fast, can't see content-only changes); `watch` hashes (robust over SMB). One
scanner exposes this as a policy knob.

Design rationale and the full build plan: [docs/design.md](docs/design.md),
[docs/plan.md](docs/plan.md).

## Commands

```bash
go build -o syncd ./cmd/syncd      # build the binary
go build ./... && go vet ./...     # compile + vet everything
go test ./...                      # full suite
go test ./... -race                # race detector (watch/executor are concurrent)
GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/syncd   # cross-compile check
GOOS=linux  GOARCH=amd64 go build -o /dev/null ./cmd/syncd
go run golang.org/x/vuln/cmd/govulncheck@latest ./...       # known-CVE scan (stdlib + modules)
```

Run:
```bash
./syncd init  --local /path/to/local --remote /Volumes/share
./syncd sync  --left /path/to/local --right /Volumes/share --mode mirror   # add --yes to skip confirm
./syncd watch --local /path/to/local --remote /Volumes/share --remote-poll 30s --deep-scan 1h
```

**Always** run `go build ./... && go vet ./... && go test ./...` (and `-race`
for anything touching `internal/watch` or `internal/execute`) green before
committing. This project was built test-first; keep that.

CI (`.github/workflows/ci.yml`) runs gofmt, build, vet, `go test` and
`go test -race` on native ubuntu and macOS runners, cross-builds
darwin/linux × amd64/arm64, tests the menu bar app on macOS, and runs
`govulncheck`, on every pull request and push to `main`. Tests must use temporary directories only: CI has no NAS,
credentials or deploy access.

## Architecture

Import graph is a clean DAG: `cmd/syncd → cli → {app, watch, service}`; those →
`{fs, db, reconcile, execute, runtime}`. `db`, `runtime` and `service` are leaves.

| Package | Responsibility |
|---|---|
| `cmd/syncd` | thin entrypoint → `cli.Execute()` |
| `internal/cli` | cobra commands (`root`/`sync`/`watch`/`init`), `~/.syncd.yaml` loader, pterm UI |
| `internal/app` | orchestration: `SyncOnce` (fast + `--hash`), `RunRobustOnce` (full-tree robust cycle), `RunRobustScoped` (scoped cycle), `RunWatch`, `RunInit` |
| `internal/watch` | fsnotify `Watcher` (debounce/coalesce), the watch `Run` loop, scoped `ReconcilePaths` |
| `internal/fs` | one scanner with a **hash policy** (`ScanTree`/`ScanPair`), scoped `ScanPaths`/`ScanSubtree`, `.syncdignore` matcher, NFC normalization, atomic copy, BLAKE3 hash |
| `internal/reconcile` | `fast.go` = size+mtime `FastCompare` (mirror/update/two-way + moves); `engine.go` = three-way hash `BuildPlan` |
| `internal/execute` | `worker_pool.go` = robust action executor; `fast_exec.go` = fast executor (`RunFastTasks` + `ProgressSink`) |
| `internal/db` | SQLite: `file_manifest` (hash/three-way) + `job_state` (fast two-way, keyed `(job,path)`) |
| `internal/service` | leaf: renders the launchd plist / systemd user unit and drives `launchctl`/`systemctl` through an injectable `Runner` (both platforms' code compiles and is tested everywhere) |
| `internal/runtime` | lockfile, remote canary, JSON logging + rotation, path resolution, `Config` |

**Two reconcilers, one of everything else.** The fast (size+mtime) and robust
(hash three-way) comparison algorithms are separate on purpose — different
guarantees. They share the scanner, ignore rules, normalization, executor, and
state store.

**Scanner hash policy** (`internal/fs/scanner.go`): `HashNever` (fast/ad-hoc),
`HashIfChanged` (hash only when size+mtime differ from manifest — watch/default),
`HashAlways` (deep verify / `--hash`).

**Watch loop** (`internal/watch/loop.go`): a single-consumer `select` serializes
all cycles (no overlap). Local fsnotify batches → **scoped** `RunRobustScoped`
(stat/hash only the changed paths — no full-tree walk, the SMB speedup; a
path that is a directory on either side is expanded to just that subtree, so
directory renames and recursive deletes propagate in one cycle) — **except
at startup**: while the pair has no baseline (empty manifest at startup, and
no whole-tree cycle has succeeded yet), a local batch runs a full
`RunRobustOnce` instead, giving up the scoped speedup until then, because a
scoped cycle would record a partial baseline and make every later cycle
skip `--first-sync` for the rest of the tree. Editing `.syncdignore`
rebuilds the watcher with the new rules and rescans.
`--remote-poll` and `--deep-scan` tickers → full `RunRobustOnce`. Each cycle
re-checks the canary and skips (does not exit) if the mount vanished. Clean
shutdown on ctx cancel / SIGINT / SIGTERM. Batches are debounced but capped
at 10× the debounce window so sustained activity still flushes.

**Executor pre-checks** (`internal/execute/worker_pool.go`): every robust
upload/download/delete re-stats its destination and defers
(`ErrDestinationChanged`, no manifest update) unless it is exactly what the
scan saw. Keep this — it is what stops a slow SMB cycle from clobbering an
edit made mid-cycle. The fast executor does the same when given the scan
(`execute.RunFastTasksChecked` with a `FastScan`, which `sync` always
passes): a deferred task is reported as an error after the others finish,
and two-way keeps the previous baseline for its paths.

**Verified copies** (`fs.CopyVerified`): robust uploads, downloads and
both conflict copies hash the bytes as they stream into the staging file
and publish only if they are the scanned size and hash; otherwise the staged
copy is discarded (`fs.ErrSourceChanged`, a failed action, no manifest
update) and the next cycle rescans. Keep it — a manifest row must describe
the bytes actually published, or a later revert reads as "unchanged". The
watch daemon's `app.RehashSet` makes the next cycle that scans such a path
hash it afresh, since an edit that kept size and mtime would otherwise hit
the `HashIfChanged` cache.

**Manifest remote stat**: `file_manifest.remote_size/remote_mtime` (NULL =
same as local) key the remote side's `HashIfChanged` cache; scanners get the
remote view via `db.RemoteStatView`.

**Menu bar app** (`macos/`, its own SwiftPM package): `SyncdKit` runs the
installed `syncd` and holds all the logic and tests; `SyncdBar` is views only.
No sync logic in Swift: if the app needs to know or do something new, add it
to the CLI's JSON first. Test with
`cd macos && SYNCD_BIN=/path/to/syncd swift test` (without `SYNCD_BIN` the
tests against the real binary are skipped). It must build with the Command
Line Tools alone, which lack SwiftUI's macro plugin: no `@State`, no
`#Preview`; keep view state in an `ObservableObject`. An interactive sync is
not covered by `--max-delete`, so `DeletionRisk` asks a second time instead:
keep it.

## Invariants & conventions (do not break)

- Module path `syncd`; imports `syncd/internal/...`. Go **1.26.12** (1.26.4
  had 25 standard-library advisories, 1.26.11 had GO-2026-7052; keep
  `govulncheck` clean when bumping — CI fails on a reachable advisory). Must build
  darwin **and** linux.
- **Canary filename is `.synclock`** — a wire-protocol name already deployed on
  remote shares. Never rename it.
- Ignore file: `.syncdignore` (gitignore-style; lives in the **local** root).
  Batch config: `~/.syncd.yaml`. State dir: `~/.local/state/syncd/`
  (watch: `manifest-<pair>.db`, `sync-<pair>.lock`, `sync-<pair>.log`, named
  per root pair; `sync`: `jobs.db`/`hash-<id>.db`).
- **Two-way (fast) conflicts keep both edits**: newer mtime wins via
  `ConflictL2R`/`ConflictR2L`, which rename the loser to `_conflict_<ts>`
  first. `update` mode never overwrites a newer destination (rsync `-u`).
- **Data-loss guard**: `mirror`/`update` and `--hash` require the **source** to
  exist (`app.prepareRoots`); only the destination is auto-created. `two-way`
  may create both. Never let an auto-created empty source drive deletions
  (mirror would wipe the destination). Once a job has a baseline (two-way
  `job_state`, or `--hash` file/dir manifest rows) **both** roots must exist
  (`app.hasPriorSyncState`): a vanished root recreated empty would read as
  "everything deleted here" and delete the other side; with a baseline
  `createRoots` creates nothing. Every `sync` also refuses a root on a mount
  point with nothing mounted (`app.requireMounted`, the check `init` uses).
  There are regression tests for each — keep them.
- **Delete limit** (`reconcile.DeleteLimit`, `--max-delete`, default `50%`):
  enforced for unattended runs only — `watch` cycles and `sync --yes` — and
  always *before* anything is executed or the manifest is touched, so a
  refused cycle is re-planned identically next time. Interactive `sync` is
  gated by its confirm prompt instead. A zero `DeleteLimit` means unlimited
  (what tests and library callers get). In `watch` the limit is a **rolling
  total** (`app.DeleteWindow`, 10 min, one instance for the daemon's life):
  each cycle is judged as planned + recently executed deletes against
  tracked + recently deleted files. Do not make it per-cycle again — a wipe
  split across fsnotify batches then passes piece by piece. The scoped cycle
  takes its denominator from `ManifestRepo.Count`, not its batch-sized
  manifest.
- **Delete approval is bound to the refused plan**: a refusal is recorded
  (`runtime.DeleteRefusal`, `<pair>.refused-deletes`) with a fingerprint of
  its deletions; `approve-deletes` writes that fingerprint as the token, and
  `ConsumeDeleteApproval` honors it only for a cycle with the same
  fingerprint, only if unexpired, and only if the token file could be
  removed. A non-matching token is left for the cycle it belongs to.
- **Trash** (`fs.Trash`): every sync-driven file delete goes through
  `Trash.Remove`. Files on a local disk move to
  `<state-dir>/trash/<day>/<root name>-<hash>/`; files on a network
  filesystem (`isNetworkFilesystem`, per-OS statfs, judged by the file's own
  directory) are removed outright. A nil `*Trash` is valid and removes. It
  must never fall back to deleting when the move to trash fails. The trash
  is shared by every syncd process, so destinations are claimed with
  `O_EXCL` (`Trash.reserve`) before a file is moved onto them — never
  check-then-rename — and directories are created `0700`.
- **First sync** (`app.FirstSyncPolicy`, `watch --first-sync`, default
  `newer`): applies only while the manifest is empty, and only to files
  present on both sides with different content. It rewrites those
  baseline-less conflicts into an upload/download with `PreserveDest`, which
  makes the executor copy the version about to be overwritten into the trash
  first (`Trash.Preserve`, network side included). `newer` without a trash,
  or with equal mtimes, must fall back to keep-both rather than overwrite a
  version it cannot keep. `sync --hash` leaves it at the zero value
  (keep-both).
- **State never syncs** (`app.ReservedStatePaths`, `fs.ReservedPath`): the
  default state dir, `watch`'s `--state-dir`, and every state file
  (db + SQLite sidecars, log + `.old`, locks, approval/refusal/status/request files) that
  lies inside either root is reserved: `IgnoreMatcher.Reserve` excludes it
  before any rule (no `!` can re-include it), on both sides, in every scan
  and in the watcher. Keep new matcher call sites going through
  `RobustParams.ignoreMatcher`/`LoadIgnoreMatcher` or `opts.reserved`. A
  root inside the state dir is refused.
- `watch --wait-for-remote` waits *before* roots are resolved or the lock is
  taken; `syncd service install` always passes it. The generated service
  definitions carry no mount dependency on purpose.
- `RunRobustOnce`'s `app.Run`-era error-path behavior is gone with `app.Run`;
  the live error contract lives in `SyncOnce`/`RunRobust*`.
- Two import cycles were deliberately broken and must stay broken: CLI config
  lives in `runtime.Config` (not `cli`); `app.RunWatch(ctx, cfg, runLoop
  WatchLoopFunc)` takes the loop as an injected callback so `cli` wires
  `watch.Run` (keeps `RunWatch`'s lifecycle defers alive across the loop).

## Running/verifying against SMB

The real target is a Synology NAS over `smbfs` (e.g. `/Volumes/dev`). The link
is fast (~76 MB/s in testing). When verifying by hand, use an **isolated probe
directory** on the share and clean it up — never point `mirror` at a real tree
without checking the source path first (see the data-loss guard).

## Gotchas / known follow-ups

- **fsnotify errors** are forwarded on `Watcher.Errors()` (best-effort, small
  buffer) and logged by `watch.Run`; `fsnotify.ErrEventOverflow` triggers an
  immediate full `RunRobustOnce` rescan, since the kernel dropped events.
- **SMB xattr writes are rejected** on the test NAS (a mount permission quirk).
  syncd doesn't copy extended attributes, so it's unaffected — but plain `cp`
  will hit `Permission denied` on xattrs there.
- Deferred minor items (test-coverage gaps, unstated invariants worth pinning,
  deliberate tradeoffs) live in [docs/follow-ups.md](docs/follow-ups.md) — each
  with why it was deferred and what "done" looks like. Checked in on purpose:
  the previous list lived in git-ignored scratch and did not survive cleanup.
- The originals (`../macOS/file_sync_util`, `../drivesync`) were intentionally
  **kept**, not deleted — syncd supersedes both.

## Deploy

`deploy/deploy.sh` builds once per target platform and installs to each machine
listed in the hosts file (`~/.config/syncd/deploy-hosts`, or
`SYNCD_DEPLOY_HOSTS` / `--hosts-file`; format in `deploy/deploy-hosts.example`:
`DEST [OS/ARCH|auto] [BIN_DIR]`, `DEST` = `local` or an ssh destination;
`--host DEST` overrides the file). Machine names stay out of the repo. On each
target it restarts any running `syncd watch` service (launchd or systemd) whose
binary is the one installed, so it picks up the new binary (no service
reinstall needed). It then waits, all targets in parallel, for each restarted
daemon to log `watch.FirstFullCycleMessage` (`watch: first full cycle
complete`; logged once, after the first whole-tree cycle with no error and
no failed operation) and exits non-zero if one logs an error first or times out (its
`--remote-poll` plus `SYNCD_WAIT_TIMEOUT`, default 300s). The script greps for
that exact text, so keep the message stable, along with the service names
`com.syncd.watch*` / `syncd-watch*`. The script runs under macOS's stock bash
3.2, so no associative arrays and no `"${arr[@]}"` on a possibly empty array.
Run it from a clean `main`: `deploy/deploy.sh --test`. Options: `--list`,
`--local-only`, `--remote-only`, `--no-restart`, `--no-wait`.

## Issue tracking

Track all work in the [syncd Linear project](https://linear.app/william-overdrive/project/syncd-b9100999a1c3/)
(team `WIL`). Check for an existing issue before filing a new one; if a
duplicate slips through, keep the older one and mark the newer as its
duplicate.

- Use `Bug` for incorrect behaviour. Include the command, `syncd version`
  output if available, OS, storage type, steps to reproduce, and expected
  and actual results. Remove sensitive paths and credentials.
- Use `Improvement` for changes to existing behaviour and `Feature` for new
  capabilities. Describe the use case, current limitation, and how to verify
  the change.
- Apply `Performance`, `Technical Debt`, or `Documentation` where relevant.

Link the PR and record test results on the issue before marking it done.

## Git

**`main`** is the only long-lived branch and the default; it tracks `origin`
(`github.com/william-coronado/syncd`). Work goes on a short-lived branch off
`main` and lands through a GitHub PR merged with a **merge commit** ("Merge pull
request #N"), not squash. Once merged, delete the branch locally and on
`origin` (GitHub does not delete it automatically). End commit messages with
`Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
