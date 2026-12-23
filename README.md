# syncd

`syncd` is a cross-platform Go CLI that synchronizes files between a local
directory and a remote directory (typically a mounted SMB/network share). It
is one tool with two complementary modes:

- **`syncd sync`** — a fast, ad-hoc or batch-scheduled sync: point it at two
  folders (or a config file of jobs) and it reconciles them once and exits.
- **`syncd watch`** — an always-on daemon: it reacts to local filesystem
  events almost instantly, polls the remote periodically to catch changes
  made by other machines, and runs a periodic full deep scan as a safety
  net.

Both modes share the same underlying pieces: ignore rules (`.syncdignore`),
path normalization, the atomic-write/conflict executor, and (for the robust
hash-based path) the same SQLite manifest and three-way reconciliation
engine. `syncd sync` additionally has its own fast, size+mtime-based
reconciler for day-to-day ad-hoc use, ported from the old `file_sync_util`
tool, whose functionality now lives entirely inside `syncd sync`.

It is designed for macOS and Ubuntu environments where direct SMB writes can
cause lock or write instability.

## Commands

### `syncd version`

Prints which build you are running. Include it in bug reports. `syncd
--version` prints the same thing.

```console
$ syncd version
syncd v0.0.0-20261126000850-e9f2b0396be4
revision: e9f2b0396be4d549d98a457aa0ef49b95aea3e07 (clean)
go: go1.26.11
platform: darwin/arm64
```

`revision` is the commit the binary was built from; `(dirty)` means the
checkout had uncommitted or untracked files. `go build` records it
automatically when building from a git checkout; `go run` and builds from
a source archive report `unknown`. `deploy/deploy.sh` reads the commit from
git itself and names the build with its `git describe` label (the first
line becomes e.g. `syncd 06fd219`), so a deployed binary is right from any
checkout or worktree. A plain `go build` in a linked `git worktree` is not:
Go 1.26 reports `unknown`, or the enclosing checkout's commit if the
worktree sits inside one (Go 1.27.4 gets worktrees right). To name a
release, override the first line:

```bash
go build -ldflags "-X syncd/internal/cli.version=v1.2.3" -o syncd ./cmd/syncd
```

This reports the binary you invoke. A `syncd watch` service that has not been
restarted since an upgrade is still running the previous build.

### `syncd init`

Bootstraps a local/remote pair before the first real sync: creates `--local`
and `--remote` if they don't exist, and writes the remote canary file
(`.synclock`) if it isn't already there. Performs no reconciliation. Safe to
run again later — it's a no-op if everything is already in place.

```bash
syncd init --local /path/to/local --remote /path/to/mounted/smb
```

Run this once per local/remote pair before your first `syncd watch` or
`syncd sync --hash` run.

### `syncd sync` — fast ad-hoc / batch sync

Runs a fast, size+mtime-based sync job (`mirror`, `update`, or `two-way`),
either as a single one-off job or as a batch of named jobs from a config
file.

```bash
# One-off job
syncd sync --left /path/a --right /path/b --mode mirror

# Every job in ~/.syncd.yaml
syncd sync

# Just one named job from the config file
syncd sync --job photos
```

Flags:

- `--left`, `--right` — one-off job paths (must be given together; skips the
  config file entirely when set)
- `--mode` — `mirror` (default), `update`, or `two-way`
- `--job` — run only this named job from the config file
- `--config` — config file path (default `~/.syncd.yaml`)
- `--hash` — use the robust, hash-based engine (same three-way reconciler as
  `syncd watch`) instead of the fast size+mtime reconciler for this run.
  Two-way only: see "The `--hash` bridge" below
- `--yes` — skip the interactive confirmation prompt (needed for unattended/
  scripted runs)
- `--dry-run` — print the summary and exit without changing anything; see
  "Previewing with `--dry-run`" below

- `--json` — print one JSON document describing every job on stdout; see
  "Machine-readable output" below
- `--events` — for a program driving one job: see "Driving a sync from another
  program" below
- `--max-delete`, `--no-trash`, `--trash-days` — see "Delete safety" below

Exit status: 0 on success, 1 on failure, 3 when a `two-way` run completed
but left unresolved conflicts (see "Conflict strategy").

#### Machine-readable output (`--json`)

`syncd sync --json` writes exactly one JSON document to stdout once every
job has finished, failed jobs included. Everything meant for people goes to
stderr instead: the summaries, the confirmation prompt, warnings and
errors. No progress bar is drawn and no colors are used. The exit status is
the same as without `--json`. Without `--json` the output is unchanged.

The confirmation still applies. Without `--yes` (and without `--dry-run`)
each job's summary and the question go to stderr, and the answer is read
as a line from stdin: `y` or `yes` proceeds, and anything else, or end of
input, declines that job. `--max-delete` still refuses an unattended run.

```json
{
  "version": 1,
  "dry_run": false,
  "jobs": [
    {
      "name": "photos",
      "left": "/Users/me/Pictures",
      "right": "/Volumes/nas/Pictures",
      "mode": "mirror",
      "engine": "fast",
      "status": "completed",
      "dry_run": false,
      "executed": true,
      "counts": {"copy_left_to_right": 2, "delete_right": 1},
      "actions": [
        {"action": "copy_left_to_right", "type": "CopyL2R", "path": "2026/a.jpg"},
        {"action": "move_right", "type": "MoveR", "path": "b.jpg", "from": "old/b.jpg"}
      ],
      "conflicts": [],
      "unresolved": [],
      "failures": [],
      "deferred": [],
      "failed_operations": 0
    }
  ],
  "summary": {"completed": 1}
}
```

- `status` is one of `dry_run`, `no_changes`, `completed`, `unresolved`
  (completed, with `unresolved` conflicts; exit 3), `declined` (answered no
  at the prompt), `refused` (over `--max-delete`; `delete_refusal` gives
  `side`, `deletes`, `total` and `limit`; nothing changed) and `failed`
  (`error` says why). `summary` counts jobs per status.
- `actions` is the whole plan, never truncated (the text summary lists 20
  paths per group). Each entry has an engine-neutral `action`:
  `copy_left_to_right`, `copy_right_to_left`, `delete_left`,
  `delete_right`, `move_left`, `move_right` (with `from`),
  `conflict_left_wins` and `conflict_right_wins` (fast two-way: the loser
  is kept as a conflict copy), `conflict_keep_both` (`--hash`), and
  `mkdir_left`, `mkdir_right`, `rmdir_left`, `rmdir_right` (`--hash`,
  empty directories). It also carries the engine's own `type`.
- `executed` reports that execution of a non-empty plan began (false for
  a preview, an empty plan, or a run declined, refused or cancelled
  first). `failures` lists the actions that failed, each with its
  `error`, including any a cancellation stopped before they ran. `deferred` lists actions
  skipped because their destination changed after the scan.
  Failed directory operations (`mkdir_*`, `rmdir_*`) are listed there too.
- Paths are root-relative, `/`-separated and sorted. Every list is present
  (`[]` when empty). `version` changes only if a field is removed or
  changes meaning.
- `files` is how many files the scan found on each side (`left`, `right`).

#### Driving a sync from another program (`--events`)

`syncd sync --events` runs exactly one job (`--left`/`--right`, or `--job`)
for a program such as the menu bar app. stdout carries one JSON object per
line, each with a `version` and an `event`:

- `plan` — `job` is the planned job, in the format above, with status
  `planned`. The run then waits, holding the job's lock, for one line on
  stdin: `y` or `yes` runs exactly that plan; anything else, or end of
  input, declines it. Not sent with `--yes` or `--dry-run`, or when there is
  nothing to do.
- `progress` — `progress` has the actions `done` out of `total`, and the
  `bytes` transferred so far; at most about five a second. Not sent by the
  `--hash` engine.
- `result` — `job` is the finished job. Always the last line.

If the reading program closes its end of stdout or dies, a waiting plan is declined, and a running
sync is cancelled as if interrupted. An interrupt (SIGINT) does the same. The
exit status is the same as with `--json`; as there, a confirmed run is not
subject to `--max-delete`, so the program must show the deletions.

#### Batch config file (`~/.syncd.yaml`)

```yaml
jobs:
  - name: photos
    left: /Users/me/Pictures
    right: /Volumes/nas/Pictures
    mode: mirror
  - name: docs
    left: /Users/me/Documents
    right: /Volumes/nas/Documents
    mode: two-way
```

Running `syncd sync` with no `--left`/`--right` runs every job listed here
(or just the one named by `--job`).

#### Sync modes

- **`mirror`** — left is authoritative: right is made to match left exactly
  (copies left→right, deletes anything on right that isn't on left).
- **`update`** — left is authoritative but right is never deleted from: only
  copies left→right for new/changed/newer files.
- **`two-way`** — both sides can change between runs; persisted per-job state
  (keyed by job name) is used to detect which side changed, propagate that
  change to the other side, detect moves/renames, and apply "newer wins" if
  both sides changed the same file since the last run.

#### The `--hash` bridge

By default `syncd sync` uses the fast reconciler (size+mtime comparison,
no hashing — quick, but it can't detect a same-size/same-mtime edit or
reliably reconcile drift after external changes). Passing `--hash` runs the
same run through the robust, BLAKE3-hash-based three-way engine that
`syncd watch` uses instead, backed by the SQLite manifest rather than the
fast reconciler's own job-state table. Use it for an occasional, more
thorough verification pass, or when you don't trust size+mtime alone (e.g.
after an interrupted run, a restore, or clock skew between machines).

That engine always reconciles **both ways**, so `--hash` runs two-way jobs
only. A standalone `syncd sync --left … --right … --hash` with no `--mode`
means two-way. An explicit `--mode mirror` or `--mode update` with `--hash`,
or a batch run with `--hash` that includes a mirror or update job, is
refused before anything is read or changed: it would otherwise download
right-only files and propagate deletions from either side, which a one-way
job must never do. Drop `--hash` for a one-way sync.

### `syncd verify` — read-only content check

Compares two trees by content and reports the differences, without
changing anything. Use it to check a NAS backup, or that a sync left both
sides the same.

```bash
syncd verify --left ~/Pictures --right /Volumes/nas/Pictures
syncd verify --left ~/Pictures --right /Volumes/nas/Pictures --json > report.json
```

Every file on both sides is hashed with BLAKE3, even when its size and
modification time match, so an edit that kept both (which the fast `sync`
cannot see) is still found. Modification times themselves are not
compared: same content is identical. The left root's `.syncdignore` and
the built-in ignores apply to both sides, as in a sync, and syncd's state
directory is left out (add `--state-dir DIR`, repeatable, for a `watch`
daemon's custom one).

Unlike `sync --hash` (or its `--dry-run`), `verify` is read-only: it writes,
moves and deletes nothing, opens no sync database (no baseline changes),
takes no lock and never touches the trash. It can run next to a `watch`
daemon; a file the daemon is copying at that moment may show up as a
difference. The result is not a point-in-time snapshot: each file is read
once while the trees may be changing, so verify trees that are at rest.

Paths are reported in five groups: **different content**, **only on left**,
**only on right**, **unreadable** (an entry that could not be listed,
stat'ed or hashed, or a `.syncd-hold-...` entry left by an operation in
flight; a file beneath an unreadable directory is not reported as
missing), and **skipped** (symlinks and special files, which syncd never
syncs). The text report lists up to `--limit` paths per group (default 50,
`0` for all; a name holding a newline or other control character is
shown quoted and escaped); `--json` prints the whole report as one JSON document on
stdout (`status` is `identical`, `different` or `unreadable`), with
progress and errors on stderr.

Exit status: `0` identical; `4` a file is missing from one side or differs
in content; `5` no difference found but some paths could not be read; `1`
verify could not run (a missing or unmounted root, overlapping roots, a
tree that could not be read at all).

### `syncd jobs` — manage the config file's jobs

```bash
syncd jobs list            # add --json for one JSON document
syncd jobs add --name photos --left ~/Pictures --right /Volumes/nas/Pictures --mode update
syncd jobs remove --name photos
```

Edits `~/.syncd.yaml` (or `--config`), creating it if needed. Comments are kept;
blank lines and indentation may be normalized. A file it could not edit without
changing something else (not YAML, several documents, anchors on the job list)
is refused and left alone. `--mode` is required because
`mirror` deletes. Removing a job touches no synced file.

### `syncd watch` — always-on daemon

Runs `syncd` as a long-lived daemon combining three triggers, so that local
changes propagate almost instantly while remote-side and structural changes
are still eventually caught:

```bash
syncd watch --local /path/to/local --remote /path/to/mounted/smb
```

- **fsnotify watcher** — local filesystem events under `--local` are
  debounced/coalesced (500ms) and reconciled via a **scoped** reconcile:
  only the changed relative paths are scanned and planned, not the whole
  tree. This is what makes local edits propagate almost instantly even on a
  large tree. A changed path that is a directory on either side (a
  directory created with contents, renamed, or deleted recursively) is
  expanded to that subtree alone, files and directories both, so the whole
  move or delete propagates in the same cycle. Until the pair has a
  baseline, a local batch runs a whole-tree cycle instead (see
  `--first-sync`).
- **`--remote-poll`** (default `30s`) — a full, whole-tree reconcile cycle
  (`HashIfChanged` policy) against both sides. This is the only way to catch
  writes made directly on the remote by another machine, since a network
  mount generally can't be watched by fsnotify.
- **`--deep-scan`** (default `1h`) — a whole-tree reconcile that rehashes
  every file (`HashAlways`), run periodically as a safety net: it catches
  a content change that kept size and mtime, and anything the watcher
  missed. Empty directories created outside a watched batch's subtree are
  picked up by the next whole-tree cycle, the remote poll or the deep
  scan, whichever comes first.

All three triggers are serialized so cycles never overlap, and each cycle
re-checks the remote canary file first; if the canary is missing (e.g. the
network mount vanished), that cycle is logged and skipped rather than
crashing the daemon — the next tick or event batch retries.

Other flags: `--silent` (structured JSON logs only, no stdout), `--workers`,
`--state-dir`/`--db-path`/`--log-path`/`--lock-path` overrides (see
"State directory" below).

- `--wait-for-remote` — if the remote root or its canary is missing at
  startup, wait for it (checking every 10s) instead of exiting. This is what
  lets the daemon be started at login, before the share is mounted;
  `syncd service install` always sets it.
- `--max-delete`, `--no-trash`, `--trash-days` — see "Delete safety" below.
- `--first-sync` — see "First sync" below.

#### First sync

The first time `watch` runs for a pair it has no history, so for a file that
exists on both sides with different content it cannot tell which side
changed. `--first-sync` decides what happens to those files, on that first
cycle only:

- `newer` (default) — the version with the later modification time takes
  the file's name on both sides; the other version is saved to the trash
  (see "Delete safety"), so nothing is lost and no extra files appear in
  either tree. Files whose times are equal fall back to `keep-both`, as does
  everything when `--no-trash` is set.
- `local` / `remote` — that side's version wins for every such file; the
  other version goes to the trash (or is overwritten with `--no-trash`).
- `keep-both` — the remote version takes the name and the local version is
  kept next to it as `name_conflict_<timestamp>.ext`, on both sides.

Files that exist on only one side are simply copied across, and identical
files are left alone, whatever the setting. Once the pair has history, a
file changed on both sides is always handled as a conflict (see "Conflict
strategy").

### `syncd status` — is a watched pair in sync?

```bash
syncd status --local ~/dev --remote /Volumes/dev
syncd status --local ~/dev --remote /Volumes/dev --json
```

Shows the health of the pair a `watch` daemon keeps in sync: whether the
daemon is running, when both trees were last known to be in sync (the last
whole-tree cycle with no error, no failed operation and no unreadable
path; kept across daemon restarts), the last cycle's
result and any failed operations, how many files are tracked, whether the
remote and its `.synclock` canary can be read now, conflicts (none are
ever left unresolved: watch keeps both versions; the count resolved since
the daemon started is shown), and any delete plan it refused. Pass the
daemon's `--state-dir`/`--db-path`/`--lock-path` if it was given them.

It is read-only: it takes no lock, so it works while the daemon runs, and
it creates nothing (not even the state directory) and changes no tree or
history, and it reads the manifest named by its own flags, never a path
taken from the health file. The daemon records its health in `sync-roots-<pair>.status.json`
beside its lock at the start and end of every cycle; `status` reads that
file, the manifest (read-only) and any refusal record.

The state is the first of these that applies:

| State | Meaning |
|---|---|
| `never_synced` | no manifest and no recorded daemon status |
| `unknown` | a manifest but no recorded status (a daemon from before `status` existed, or other state locations), no whole-tree cycle has succeeded yet, or the refusal record is unreadable |
| `not_running` | the daemon stopped, or its process is gone without a clean stop (a reused pid is recognised by its start time) |
| `remote_unavailable` | the remote or its canary cannot be read now, or could not at the last cycle |
| `refused_deletes` | cycles are refused for exceeding `--max-delete`, and no whole-tree cycle has succeeded since; see `approve-deletes` |
| `failing` | the last cycle failed, had failed operations, or could not read some paths (details in the log) |
| `stale` | the daemon is running but idle and silent for over 3 remote polls + 1 min |
| `healthy` | the last cycle succeeded |

`syncd status --all` finds the pairs itself: those of the installed watch
services, plus any whose daemon recorded a status in the default state
directory. With `--json` it prints `{"version", "pairs", "problems"}`; each pair
is the report above plus `service` (`name`, `loaded`, and `state`: `loaded`,
`stopped`, or `unknown` if the service manager did not say) and any `state_dir` or
`lock_path` its daemon runs with. A pair whose share does not answer within 5
seconds is reported `unknown` rather than holding up the others.

Exit status: `0` healthy (with `--all`, every pair), `6` any other state, `1`
could not run.

### `syncd sync-now` — sync a watched pair immediately

```bash
syncd sync-now --local ~/dev --remote /Volumes/dev --wait
```

Asks the running `syncd watch` daemon to run a whole-tree cycle now instead of
at its next remote poll. (`syncd sync` is refused on a watched pair, because the
daemon holds its lock.) A cycle already running finishes first. The canary check
and `--max-delete` apply as in any other cycle.

Without `--wait` it returns once the request is left; with it, it reports how
that cycle went (`--json` for one JSON document, `--timeout` to stop waiting; the
daemon still runs the cycle). Exit status: 0 requested or succeeded, 6 the
cycle did not succeed, 1 no running daemon, or it stopped waiting. A daemon
started before this command existed must be restarted first.

### `syncd service` — run `watch` in the background

```bash
syncd init --local ~/dev --remote /Volumes/dev        # once per pair
syncd service install --local ~/dev --remote /Volumes/dev
syncd service status
syncd service stop                                     # until 'start' or the next login
syncd service start
syncd service uninstall
```

`service install` runs `syncd watch` as a per-user background service that
starts at login and is restarted if it exits — a launchd agent on macOS
(`~/Library/LaunchAgents/com.syncd.watch.plist`), a systemd user unit on
Linux (`~/.config/systemd/user/syncd-watch.service`). No root is needed.

- It accepts every `syncd watch` flag and passes the ones you give through
  to the daemon; `--silent` and `--wait-for-remote` are always on.
- Running it again replaces the settings and restarts the service.
- `--name NAME` (on every subcommand) runs an additional, separately
  named service — one per local/remote pair.
- `--bin PATH` selects the executable the service runs (default: the `syncd`
  that ran `service install`, so install from wherever the binary lives
  permanently).
- It refuses to install against a mounted share that has no `.synclock`
  (run `syncd init`); a share that simply isn't mounted right now is fine.

On macOS the service's stdout/stderr go to
`~/.local/state/syncd/service.{out,err}.log`; on Linux they go to the user
journal (`journalctl --user -u syncd-watch -f`). On Linux the service only
runs while you are logged in unless lingering is enabled
(`sudo loginctl enable-linger $USER`); `service install` says so when it
isn't. The first time the macOS service touches a network volume, macOS may
ask whether to allow it.

### Syncd.app — the macOS menu bar app

A menu bar app over the commands above, for macOS 15 and later. It contains no
sync logic: it runs the `syncd` installed on the Mac and reads its JSON, so
every safety rule described below still applies.

```bash
macos/build-app.sh --install   # needs only the Command Line Tools
open ~/Applications/Syncd.app
```

- **Watched pairs** (from `syncd status --all`): state, last sync, **Sync now**,
  compare both sides, open the log, stop or start the service. You get a
  notification when a pair starts to need attention.
- **Jobs** from `~/.syncd.yaml`: **Sync…** shows the plan with deletions first.
  Nothing changes until you confirm, and what runs is the plan you saw. A plan
  that deletes more than 50% of a side, or more than 100 files, asks twice.
- **Refused deletions**: review and approve exactly the refusal shown.
- **Restore**: search the trash of a watched, job or other folder and copy a
  version back, here or elsewhere.
- **Settings**: add and remove jobs, open at login, and the path of `syncd` if
  it is not in `~/.local/bin`, `/opt/homebrew/bin` or `/usr/local/bin`.

The app is signed ad hoc, so build it on the Mac that will use it; macOS may
ask again for access to network volumes after a rebuild. `deploy/deploy.sh`
installs only the `syncd` binary, which must be at least as new as the app.

### Choosing a mode

Run `syncd watch` as your primary, continuous sync (via systemd/launchd —
see "Deployment" below). Use `syncd sync` for one-off jobs, folders you only
want synced occasionally or on demand, or as a periodic `--hash` integrity
verification pass alongside a running `syncd watch` daemon.

## Hash policies

The robust engine (used by `syncd watch` and `syncd sync --hash`) controls
when it computes a BLAKE3 content hash per scanned file:

- **`HashIfChanged`** (used for the watch daemon's remote poll and deep
  scan) — hashes only when a file's size+mtime differ from what's recorded
  in the manifest; unchanged files reuse the cached hash. This is the normal
  steady-state policy.
- **`HashAlways`** — hashes every scanned file regardless of manifest state.
  Used for a full-trust verification pass.
- **`HashNever`** — skips hashing entirely (`Hash` is left empty). Not used
  by the robust engine's normal paths; the fast reconciler doesn't hash at
  all regardless of policy, since it only compares size+mtime.

## `.syncdignore`

`syncd` always excludes a small set of built-in defaults, regardless of
configuration:

```text
.synclock                  # the remote canary file itself
*.tmp                      # atomic-write staging files
#recycle                   # Synology recycle bin
.venv                      # Python virtualenvs
.DS_Store, ._*, .fseventsd,
.DocumentRevisions-V100,
.Spotlight-V100, .TemporaryItems,
.Trashes, @eaDir           # macOS/Synology junk
```

To exclude anything else, add a `.syncdignore` file to the **local** root,
one pattern per line, using gitignore syntax:

- Blank lines and lines starting with `#` are comments (escape a literal
  leading `#` or `!` with a backslash: `\#weird-folder`).
- A pattern with no `/` (other than an optional trailing one) matches by
  name at any depth: `.venv` excludes every `.venv` directory anywhere in
  the tree, not just at the root.
- A pattern containing `/` is anchored to the root: `/only-at-root` matches
  only a top-level entry, never a nested one.
- A trailing `/` restricts the pattern to directories: `build/` won't match
  a plain file named `build`.
- `*` matches any run of characters within one path segment; `**` matches
  across segments (`cache/**/*.bin`); `?` matches one character.
- A line starting with `!` re-includes a path an earlier pattern (including
  a built-in default) would otherwise exclude.

Matching is symmetric: the same ruleset is applied to both the local and
remote scan, using paths relative to the local root, so an ignored path is
skipped no matter which side it happens to exist on. Ignored directories are
pruned outright — files inside them are never scanned or hashed. Files that
were already synced before being added to `.syncdignore` are left alone on
both sides; ignoring only stops *future* syncing, it doesn't retroactively
delete existing copies.

`.syncdignore` is itself an ordinary file — like `.gitignore` in a repo, it
syncs like anything else, so once it's synced once, both machines share the
same rules. On a brand-new local root with nothing synced yet, only the
built-in defaults apply until the first run pulls the file down.

## Delete safety

Two independent protections apply to deletions syncd makes on your behalf.

**Trash.** A file syncd deletes from a **local disk** is moved to
`~/.local/state/syncd/trash/<YYYY-MM-DD>/<root folder name>-<id>/<relative path>`
instead of being removed, so a delete propagated from the other side (or by
a `mirror`) can be undone by copying the file back. (`<id>` is a short hash
of the root's full path, so two roots with the same folder name stay
apart.) Trash older than `--trash-days` (default 30; 0 keeps it forever) is
pruned at startup, and daily by `watch`. A file deleted from a **network**
filesystem (SMB/NFS) is removed outright — trashing it would mean
downloading everything that gets deleted — so the recovery path there is
the server's own recycle bin (e.g. Synology's `#recycle`). If a file can't
be moved to the trash, the delete fails and is retried next run rather than
made unrecoverable. The trash is readable only by you. `--no-trash` turns
it off.

**Restoring from the trash** (`syncd restore`):

```bash
syncd restore --list --root ~/dev                      # every trashed version from ~/dev
syncd restore --list --root ~/dev --path notes         # just notes/ (or one file)
syncd restore --root ~/dev --path notes/a.md           # restore the only version
syncd restore --root ~/dev --path notes/a.md --version 2026-12-14/dev-1a2b3c4d/notes/a.md.101530
syncd restore --root ~/dev --path notes/a.md --to /tmp/a.md   # restore elsewhere
```

`--list` shows each version's day (and time of day, when the same path was
trashed more than once that day: later ones carry a `.HHMMSS` suffix),
root, path, size, last-modified time and ID. Restoring copies the version
back and leaves it in the trash, creating missing parent directories. With
several versions it asks you to pick one with `--version` (an ID, or a day
holding only one). An existing file at the destination is never touched:
use `--to` to restore elsewhere, or `--force` to replace it, which first
keeps a copy of it in the trash. A file that appears there while restoring
is left alone too, on any filesystem with exclusive rename or hard links
(every local disk); on one without, such as some SMB shares, syncd can
only check just before publishing. A version whose name only looks like a
same-day repeat (`build.123456`) can also be restored by that name.
`--path` is relative to `--root`. A path deleted on a network share was never trashed, and
`restore` says so when the root is on one. Pass `--state-dir` if the
deleting command used one; `--json` prints the result, or the listing as
`{"versions": [...]}` (with a `network_note` for a root on a network
filesystem), as JSON.

**`--max-delete`.** An unattended run that plans to delete more files from
one side than the limit allows stops before changing anything. The value is
a count (`100`; `0` forbids deleting), a percentage of the files on that
side (`50%`, the default — a percentage never trips on 10 or fewer
deletions), or `off`. A sudden mass delete is what a wiped local tree, or
the wrong share behind the mount point, looks like.

- `syncd sync --yes` fails the job with an error. Rerun without `--yes` to
  review the deletions, or raise the limit. Without `--yes` the limit does
  not apply: the confirmation prompt, which lists deletions first, is the
  gate.
- `syncd watch` applies the limit as a **rolling total over the last 10
  minutes**, not per cycle, so a large delete that reaches it in several
  small batches is still caught. A cycle that would go over is skipped and
  logged, and keeps being skipped (the rest of that cycle's changes wait
  too). If the deletions are intended, approve them:

  ```bash
  syncd approve-deletes --local ~/dev --remote /Volumes/dev
  ```

  It lists the deletions the daemon refused and approves exactly those. The
  daemon then carries them out on its next cycle. If the trees change in
  the meantime so that it plans something different, the approval is not
  used and you approve again. An approval is single-use and expires after
  an hour. Pass the daemon's `--state-dir`/`--lock-path` too if it was
  given them.

## Conflict strategy

A **conflict** is a file changed on both sides since the last baseline.
The two engines resolve it differently; neither loses an edit.

**Robust engine** (`watch`, `sync --hash`): content is compared by hash,
so identical edits are not a conflict at all. A real conflict keeps both
versions, whatever their mtimes:

1. Rename the local file to `*_conflict_YYYYMMDD_HHMMSS.ext` (truncating the
   basename if needed to stay under filesystem name-length limits).
2. Download the remote canonical file to the local canonical path.
3. Upload the local conflict copy to the remote conflict path.
4. Update the manifest for both the canonical and the conflict paths.

On a pair's **first** watch cycle there is no baseline, so a file present
on both sides with different content is resolved by `--first-sync` instead
(see "`syncd watch`").

**Fast `two-way`** (`sync` without `--hash`): content is never read, so
the newer mtime wins, and the loser is **kept**: before the winner is
copied over it, the losing file is renamed to `name_conflict_<timestamp>.ext`
on its own side (the next two-way run copies it across like any new file).
The summary lists these as "both changed, left newer: copy left -> right,
right's version kept as a conflict copy" (and the reverse);
`conflict_left_wins`/`conflict_right_wins` in `--json`. Mtimes are compared to the precision both filesystems can
hold (100 ns on SMB/NTFS, 10 ms on exFAT, whole seconds on HFS+, 2 s on FAT),
so a copy whose time was rounded is not mistaken for an edit. Ties:

- **Equal mtimes and equal sizes**: treated as the same file. Nothing is
  copied and the baseline is updated. (A same-size, same-mtime edit is
  invisible to the fast engine; `--hash` or `verify` will see it.)
- **Equal mtimes, different sizes**: size+mtime cannot tell which edit is
  newer, so the fast reconciler leaves both files untouched and records no
  baseline for them. The run lists every one of them under `UNRESOLVED` -
  in the confirm prompt, the `--dry-run` summary, and the output of `--yes`
  and batch runs - and exits with status **3** (other failures exit 1)
  after completing its other work. They are reported on every run until you
  resolve them: keep the version you want on both sides, or run with
  `--hash`, which compares content and keeps both versions as a conflict
  copy.

`mirror` and `update` have no conflicts: `mirror` makes the destination
match the source, and `update` never overwrites a newer destination.

## Directory sync

**Robust engine** (`watch`, `sync --hash`). Directories have their own
baseline, the `dir_manifest` table beside the file manifest: every directory
present on both sides as of the last cycle. Each whole-tree cycle compares
both trees' directories with it:

- A directory on one side only, **not** in the baseline, is new: it is
  created on the other side (so an empty folder made ahead of its files
  syncs).
- A directory on one side only that **is** in the baseline was deleted on
  the other side: it is removed here too, but only if it is empty (removal
  is never recursive; Finder metadata - `.DS_Store` and AppleDouble `._*`
  files - is cleared first, and a directory still holding other ignored
  files is kept). The files inside
  are deleted by their own file actions first, through the trash.
- A directory on both sides is added to the baseline; one gone from both is
  dropped from it.
- A directory that could not be read is left alone that cycle.

After file deletions, parent directories that a deletion just emptied are
removed as well; a directory that was already empty is never swept away as
a side effect.

In `watch`, a scoped cycle applies the same rules to the subtrees in its
batch (see the fsnotify watcher above); directories elsewhere wait for the
next whole-tree cycle (remote poll or deep scan).

**Fast engine** (`sync` without `--hash`) has no directory baseline: it
syncs files, creating parent directories as copies need them, and leaves
empty directories alone in both directions.

### Previewing with `--dry-run`

`syncd sync --dry-run` prints the same summary the confirm prompt shows,
then exits without changing either tree or any sync history:

- **Fast jobs**: every planned file action (copies, deletes, moves,
  conflicts) and any `UNRESOLVED` ties. There are no directory actions to
  show.
- **`--hash` jobs**: every planned file action and the directory operations
  that change a tree (`MKDIR`/`RMDIR` on either side). Baseline-only updates
  are not shown. Cleanup of directories a deletion would empty is not
  planned in advance, so it is not shown either.

A dry run does not create a missing root (a missing source fails exactly
as a real run would). It does take the job's lock and opens its state
database, creating `~/.local/state/syncd/jobs.db` (fast jobs) or
`hash-<id>.db` (`--hash`) if it does not exist yet, but it writes no
baseline to it. With `--json` the plan is printed as JSON (`"dry_run":
true`). `syncd watch` has no preview (a `sync --hash` dry run on the same
roots would plan against its own baseline, not the daemon's): `syncd
status` shows what its cycles did, and `syncd verify` compares the trees
read-only.

## Filesystem safety

Symlinks and their descendants are excluded from reconciliation. File reads,
transfers, moves, deletions, and directory operations are confined to the
configured roots even if a parent is replaced by a symlink during a cycle.
Robust overwrites and deletes first rename the current entry to a private
`.syncd-hold-...` name beside it, then check its identity, size and full
modification timestamp, and its content hash once. Later re-checks of that
held entry compare metadata only. Transfers publish without replacing any
new entry at the destination name. A process that already has the old file
open can still write to that file after the check.

`.syncd-hold-...` entries are never reconciled. One that exists only
briefly is another syncd's operation in flight on a shared remote. One that
persists (after a crash or a concurrent recreation) is a retained original:
every scan reports it as a scan issue in the log. Inspect and recover it,
then remove it. If the share
supports neither exclusive rename nor hard links, publication falls back to
check-then-rename, so a name created by another writer in that brief window
can still be replaced.

Names that differ only by case, including directory components, stop the
cycle before any transfers or deletions. This applies on all filesystems so
pairs remain safe on case-insensitive APFS and SMB destinations. One case is
handled: `watch` (and `sync --hash`) propagate a case-only rename of a
tracked, unchanged file made on one side. On a case-insensitive destination
this can take two cycles. Otherwise, resolve the reported names by giving
them distinct names, or the same spelling on both sides, before retrying.
A directory case rename needs the same rename made on the other side.

## State directory

By default, state artifacts (SQLite manifest, lock file, JSON log) are
written under:

```text
~/.local/state/syncd/
```

- `manifest-<pair>.db` — `syncd watch`'s manifest for this ordered root pair
- `jobs.db` — `syncd sync`'s own job state for fast (mirror/update/two-way)
  jobs, kept separate from the watch daemon's manifest
- `hash-<id>.db` — one file per `--hash` job, where `<id>` is a sanitized
  form of the job's name (or, for an ad-hoc `--left`/`--right --hash` run,
  the same short hash used as its job name). Each `--hash` job gets its own
  manifest db rather than sharing `jobs.db`, because its `file_manifest`
  table is keyed by relative path only (no job column) — sharing one db
  across jobs would let two jobs whose trees contain the same relative path
  corrupt each other's three-way baseline. The fast path doesn't need this:
  its `job_state` table is already namespaced per job.

An ad-hoc `--left`/`--right` run is identified by its roots made absolute
and cleaned, so `--left docs`, `--left ./docs/` and `--left "$PWD/docs"`
(from the same directory) share one history. State that an older syncd
saved under a different spelling of the same roots is moved to that
identity on the next real run (`--dry-run` reads it but moves nothing);
if several such spellings have state, none is adopted and the run starts a
fresh baseline, which never deletes. Once a run's own identity has a
baseline, state left under older spellings is superseded, and a real run
removes it. Named jobs from `~/.syncd.yaml` keep their own state, separate
from any ad-hoc run on the same roots. Names of the form
`cli-<12 hex digits>` are reserved for ad-hoc runs, and a config job using
one is refused.
- `sync-roots-<pair>.lock` — shared by `sync` and `watch` for the same roots
- `sync-<pair>.log` — the watch log for this root pair
- `sync-roots-<pair>.status.json` — the watch daemon's health, for `syncd status`
  (beside the lock, so it follows `--lock-path`)
- `trash/` — files deleted from local disks (see "Delete safety")
- `service.out.log`, `service.err.log` — the macOS background service's
  stdout/stderr

`sync.log` is capped at 20MB; once it hits that size, the existing log is
rotated to `sync.log.old` (overwriting any previous one) before the next
run's log lines are written.

**State inside a sync root is never synced.** If a root contains the state
directory - say you sync your whole home directory, which holds
`~/.local/state/syncd` - syncd leaves that directory out of the sync on both
sides, whatever `.syncdignore` says (a `!` pattern cannot re-include it).
The same goes for `watch`'s `--state-dir` and for a `--db-path`,
`--log-path` or `--lock-path` file (and the database's `-wal`/`-shm`/
`-journal` files) that lies inside a root. Its live database, logs, locks
and trash are therefore never copied to the other side, and a copy an older
syncd already made there is left alone: it is neither updated, nor deleted,
nor brought back. Only those exact locations are excluded; a neighbour such
as `.local/state/syncd-notes` still syncs. `watch` logs the excluded paths
at startup. A root that *is* the state directory, or lies inside it, is
refused.

`syncd watch` accepts `--state-dir`, `--db-path`, `--log-path`, and
`--lock-path` to override any of the above. **`syncd sync` has no such
flags** — its db paths under `~/.local/state/syncd/` (`jobs.db`, and each
`--hash` job's own `hash-<id>.db`) are currently fixed and not
user-overridable.

`sync` and `watch` share a lock for each resolved root pair, regardless of
root order, casing, or job name. Compatibility locks cover the former names
for the configured roots during upgrades. Stop older processes before
upgrading if they use different path spellings or custom watch state
locations. Watch still honors its explicit lock path in addition to the
shared lock.

The robust engine validates a remote canary
file (`.synclock`) before touching the remote — `syncd init` bootstraps it,
and every sync/watch cycle re-checks it before making changes, so a network
mount that vanished mid-run is caught rather than silently writing nowhere
(or somewhere unexpected, if the mount point got reused by something else).

## Cross-compiling

Build for the current platform:

```bash
go build -o syncd ./cmd/syncd
```

Cross-compile binaries for other targets from macOS:

```bash
GOOS=darwin GOARCH=arm64 go build -o dist/syncd-darwin-arm64 ./cmd/syncd
GOOS=linux  GOARCH=amd64 go build -o dist/syncd-linux-amd64  ./cmd/syncd
```

(swap `GOARCH=amd64` for `arm64` if the Linux target is ARM).

## Deployment

Use `syncd service install` (see above) — it writes and loads the right
service definition for the machine it runs on.

`deploy/` holds hand-editable templates for setups it doesn't cover:

- `deploy/systemd/syncd.service` — a **system-wide** systemd unit for
  `syncd watch` (`service install` creates a per-user unit instead).
- `deploy/systemd/syncd.timer` + `deploy/systemd/syncd-verify.service` —
  **optional**, install both together: a periodic `syncd sync --hash`
  verification pass, independent of the watch daemon's own deep scan.
  Like any `--hash` run it is two-way only: keep it on `--left`/`--right`
  (as shipped), or point it at a two-way config job with `--job NAME`.
- `deploy/launchd/com.user.syncd.plist` — a launchd agent template.

### Updating installed machines: `deploy/deploy.sh`

`deploy/deploy.sh` builds syncd from this checkout and installs it on every
machine you list, over ssh. It then restarts each `syncd watch` service there
(launchd on macOS, systemd on Linux) so it runs the new binary, and waits for
each one to log its first full cycle. It builds once per platform, one
platform after another; installing, restarting and waiting then run on all
targets at once. Only per-user services are restarted: those from
`syncd service install`, and the `deploy/launchd` template. The system-wide
`deploy/systemd/syncd.service` is left to you.

List the targets in `~/.config/syncd/deploy-hosts`, one per line (start from
[`deploy/deploy-hosts.example`](deploy/deploy-hosts.example)):

```
local                                       # this machine
me@linux-box.lan                            # platform detected with uname
me@raspberrypi  linux/arm64  ~/.local/bin   # or given explicitly
```

```bash
deploy/deploy.sh --list          # show the targets
deploy/deploy.sh --test          # go vet + go test, then deploy everywhere
deploy/deploy.sh --host me@box   # just this host, ignoring the file
```

Other options: `--hosts-file`, `--local-only`, `--remote-only`,
`--no-restart`, `--no-wait`; see `deploy/deploy.sh --help`. With no hosts
file it deploys to `local` only. Remote targets need ssh access and bash.
The script only restarts a service whose binary is the one it just
installed. It never runs `service install`; do that once on each machine.

## Build

```bash
go build ./cmd/syncd
macos/build-app.sh      # the menu bar app, on macOS
```

## Continuous integration

Every pull request and push to `main` runs
[`.github/workflows/ci.yml`](.github/workflows/ci.yml): `gofmt`, `go build`,
`go vet`, `go test` and `go test -race` on native Linux and macOS runners,
cross-builds for darwin and linux (amd64 and arm64), the menu bar app's build
and tests on macOS, and `govulncheck`. The Go version comes from `go.mod`. A failing check fails the pull request.
