# Known follow-ups

Deferred items from the full-codebase review of 2026-07-29 (merged as `edb6285`).
Each was reviewed and consciously judged **safe to defer** — none is a known
correctness bug. They are recorded here rather than in git-ignored scratch so
they survive a fresh clone.

Items #1-#6 from the original review pass (the `SkipSet` dir-equals-own-path
invariant, the unsorted-map comment in two-way move detection, the `--dry-run`
state-dir decision, the `ScanTree` root-`ReadDir`-failure test, the
signature-collision symmetric test, and the watch-loop cadence assertion)
were resolved on 2026-07-30 — see the git history for that date. What
remains below are the items deliberately judged not worth doing unless they
actually bite.

## Deliberate, revisit only if it bites

### 7. Dry-run preview scans sequentially

`internal/app/sync_once.go` — the dry-run preview scans left and right in
sequence rather than concurrently like `fs.ScanPair`. Intentional: the preview is
not the hot path. Revisit only if previewing a large tree over SMB feels slow.

### 8. Dry-run cannot distinguish "not created yet" from "mount vanished"

`internal/app/sync_once.go` — the preview's "missing root → treat as empty"
fallback can't tell a destination that was never created from an SMB mount that
disappeared. It now applies only to jobs with no baseline: once two-way
`job_state` or `--hash` manifest rows exist, `validateRoots` refuses a missing
root for the preview and the real run alike (WIL-5), so the fallback can no
longer preview deletes. Without a baseline an empty side only produces copies.

### 9. Scan-issue logging is one `Warn` per side per cycle, forever

`internal/app/sync_loop.go` — per-path detail goes to the log file at `Info`, and
one aggregated `Warn` per side per cycle goes to stderr. For a tree with a
permanently unreadable path, that is one stderr line per side every
`--remote-poll` (30s default), indefinitely. Bounded (O(1) per cycle, not O(N)),
but not silent. Full cross-cycle `(path, reason)` dedup was considered and not
built.

### 10. `ScanPaths` does not populate `SkippedDirs`

`internal/fs/scan_paths.go` — by design. `ScanPaths` only ever processes explicit
paths from fsnotify events and never discovers descendants, so a file made
unreachable by a newly-unreadable ancestor fails its own `Lstat` and gets an
exact `Skipped` entry directly. The unreadable-directory case is caught by the
next full `RunRobustOnce` cycle. Worth a comment if anyone ever gives `ScanPaths`
directory-recursion. (As of 2026-11-13 the scoped cycle expands directory
paths via `fs.ScanSubtree`, which shares `ScanTree`'s walk and so does
populate `SkippedDirs` for an unreadable directory inside the subtree;
`ScanPaths` itself is unchanged.)

Items #15, #16, #18, #19 and #21 from the second pass (debounce max-latency
cap, `RunActions` ctx error on a completed batch, `cobra.CheckErr` in
`initSyncConfig`, the unbounded conflict-name loop, `Logger.Close` locking)
were resolved on 2026-11-13 alongside the third review pass's fixes - see
the git history for that date.

Items #11-#23 below are from a second full-codebase review pass (2026-07-31,
Codex + Gemini 3.6, consolidated together). #1 and #2 from that pass (the
`watch` command's missing root-overlap check, and `FastCompare` emitting
move tasks that fail when the "from" side no longer has the file) were real
correctness bugs and were fixed directly rather than deferred — see git
history around that date. What follows are the remaining items, judged safe
to defer.

### 11. `runConflict` leaves an orphaned local conflict file when the final remote-side upload fails

`internal/execute/conflict.go` — the local canonical is renamed aside, the
remote version is downloaded into the canonical slot, and *that* download
failure already rolls back (see the comment at the call site — a prior review
fix). But the final step, uploading the preserved local copy to
`remoteConflictPath`, has no equivalent rollback: on failure this returns an
error with no `Updates`, leaving `localConflictPath` (the preserved local
original) present but with no manifest row recording it as a conflict copy.
The next scan reads it as a brand-new local file and uploads it as a regular
action — the outcome is eventually correct, just via an unintended path
rather than the deliberate conflict-copy path. Deferred because it
self-heals and the eventual on-disk state is the same either way; revisit if
a user ever reports a `_conflict_` marker file "reappearing" as a plain
upload.

### 12. Watcher drops the in-flight `pending` batch on `Close()`

`internal/watch/watcher.go` — `Close()` makes `run()` take the `case
<-w.done` branch and return immediately, before the debounce timer would
have flushed `pending`. Any paths accumulated since the last flush (up to one
`debounce` window, 500ms by default) are silently dropped on graceful
shutdown. Not a correctness bug: the next deep scan or remote poll always
catches whatever was missed. Worth fixing only if fast-and-clean shutdown
(SIGTERM immediately followed by expecting the change to be synced) ever
becomes a real workflow.

### 13. Unbuffered `w.batches` can block the watcher's event-reader goroutine

`internal/watch/watcher.go` + `internal/watch/loop.go` — `w.batches` is
unbuffered, and `watch.Run`'s single-consumer `select` holds a mutex across a
full reconcile cycle before it goes back to receiving. A long reconcile (many
seconds over SMB) means the next `w.batches <-` send blocks `run()`, so
fsnotify events stop being read for that whole window and the OS event queue
can overflow. The deep scan is the backstop for anything dropped this way.
Deferred: bounding this needs either a buffered channel with an explicit
overflow policy or a separate drain goroutine, and it's only been a
theoretical gap so far — revisit if inotify/kqueue overflow ever shows up in
the logs (see the existing fsnotify-errors-dropped gotcha above, which is the
same class of "we'd only find out from the logs" problem). As of 2026-11-13
fsnotify errors are logged and an `ErrEventOverflow` triggers an immediate
full rescan (`watch.Run`), so an overflow caused by this is now both visible
and self-correcting.

### 14. `AtomicCopyFile` does not fsync the destination directory after rename

`internal/fs/atomic_copy.go` — the temp file's data is fsync'd before
`os.Rename`, which is correct for file content, but the parent directory
entry itself is never fsync'd after the rename. On a crash immediately after
`AtomicCopyFile` returns, the rename may not be durable even though the
file's bytes are (the classic fsync-rename gap, notably on ext4). Deferred:
the real target here is SMB (see "Running/verifying against SMB" above),
where the server-side filesystem's durability semantics are out of syncd's
control anyway, and a crash in that exact window is a narrow target. Revisit
if syncd ever writes to a local ext4 destination where this matters more.

### 17. Negating a directory under an ignored tree doesn't re-include its contents

`internal/fs/ignore.go` — a `dirOnly` negation rule is skipped for file
paths, so `build/` + `!build/keep/` still ignores `build/keep/x.txt` (gitignore
would re-include it). Deferred: no current `.syncdignore` in the wild
requires this pattern, and matching full gitignore precedence semantics for
directory re-inclusion is nontrivially more code for a case nobody's hit yet.

### 20. `ScanPaths` / `FileBLAKE3` ignore context cancellation mid-read

`internal/fs/scan_paths.go` (no `ctx` parameter at all) and
`internal/fs/hash.go` (`io.Copy` inside `FileBLAKE3` takes no `ctx`) — hashing
a large file can't be interrupted by cancelling the sync cycle; a cancelled
scoped reconcile can stall for the full read time of a multi-GB file already
in flight. Bounded by the file's read speed, not unbounded, and reconciles
are scoped (fsnotify-triggered) or already run to completion by design
elsewhere — revisit if large-file cancellation latency ever becomes a
complaint.

### 23. `ResolvePaths`' default db/lock naming doesn't canonicalize roots

`internal/runtime/paths.go` — `defaultManifestDBName`/`defaultLockName`/`defaultLogName` hash
`localRoot + "\x00" + remoteRoot` as given, without `filepath.Clean`. The CLI
always passes `filepath.Abs`-resolved roots first, so this isn't reachable
through `syncd sync`/`syncd watch` today, but a direct library caller passing
a trailing slash or relative form would silently get a different db/lock/log
path for what is really the same root pair. `jobStateKey`
(`internal/cli/sync_cmd.go`) already does the `filepath.Abs` canonicalization
this needs — same fix, if the library contract ever gets a caller other than
the CLI.

The third review pass (2026-11-13) fixed its defects directly and then
resolved the six items it had recorded (#24-#29: `update` overwriting a
newer destination, two-way conflicts keeping no copy of the losing edit,
the scoped cycle not expanding directories, the shared default log, the
watcher's startup-fixed ignore rules, and directory operations missing
from the `--hash` summary), along with #22 from the second pass (summaries enumerating a
fixed list of types). See the git history for that date.

Item #30 (test-only fsnotify channel races on macOS) was resolved in the
2026-11-15 safety fixes: tests inject errors through an owned channel rather
than sending on the backend's channel.

Items #31-#35 are the findings from the automated reviews of PR #6 (Codex
and Sourcery, 2026-11-14) that were judged valid but not worth fixing in that
PR. The rest of those reviews' findings were fixed there.

Item #31 (cross-device trash copies following a substituted symlink) was
addressed in the 2026-11-15 safety fixes: trash copies now open sources
through root-confined descriptors, reject leaf symlinks with `O_NOFOLLOW`,
and verify the opened source is a regular file.

### 32. A sync root that contains the state directory syncs syncd's own files

`internal/app/watch_run.go`, `internal/cli/sync_cmd.go` — if a root contains
`~/.local/state/syncd` (e.g. syncing the whole home directory), the trash -
like the manifest and logs already did before the trash existed - is scanned
and copied to the other side. Done = `RunWatch`/`SyncOnce` refuse to start
when the state directory lies inside either root (or the scanner ignores it).

### 33. A failed reinstall on macOS leaves the previous service stopped

`internal/service/service.go` — `Install` overwrites the plist and boots the
old instance out before bootstrapping the new one; if that bootstrap fails
for good, nothing is running and the old definition is gone. Done = keep the
previous plist, and restore and reload it when the new one fails to load.

### 34. `ConsumeDeleteApproval` can lose a token replaced while it is being read

`internal/runtime/approval.go` — stat, read and remove are separate steps, so
an approval rewritten in the microseconds between them could be removed
unread. It needs two approvals racing a daemon cycle; the cost is running
`approve-deletes` again. Done = claim the token by renaming it to a unique
name before reading it.

### 35. `--wait-for-remote` waits forever on a permanent error

`internal/app/watch_run.go` — by design: on a network mount a permission or
I/O error is often temporary, so every canary failure is waited out, with the
reason written to stderr each time it changes. A truly permanent error
(wrong credentials) therefore leaves the service "running" but idle. Revisit
if that turns out to be confusing in practice - e.g. surface the wait reason
in `syncd service status`.

### 36. Claiming an accented name on APFS reads its directory each time

`internal/fs/rooted.go` (`storedSpelling`) — APFS matches names regardless of
Unicode normalization, so a claim cannot learn the stored spelling from a
lookup and lists the directory instead, once per claimed file whose name has
a decomposable character. Replacing or deleting thousands of such files in
one directory is therefore quadratic there. Byte-exact filesystems (Linux,
Samba) skip the listing. Two narrow cases are accepted too: if the listing
fails, the claim proceeds under the NFC key (the pre-fix behavior: the file
keeps its content but may be renamed to NFC), and an entry swapped for
another spelling between the listing and the claim is restored under the
listed one. Done = read the stored name with `getattrlistat(ATTR_CMN_NAME)`
(not exported by `x/sys/unix`), or cache one listing per directory per cycle.

### 37. Root overlap misses a root under a bind mount of the other's subdirectory

`internal/app/roots_overlap.go` (`rootContains`) — containment is found by
walking up from one root's directory looking for the other's by identity. A
Linux bind mount that exposes a directory *inside* root A at another path,
with root B beneath that mount, is not caught: the walk up from B follows the
mount's own path and never reaches A. A bind mount of A itself, or the same
directory under two names, is caught. Rare for a sync pair and not caught by
the string comparison this replaced either. Done = also compare each
directory on B's walk against A's mount table entries (`/proc/self/mountinfo`
root field), or reject a root that is itself under a bind mount. Also
accepted: two concurrent processes creating roots during the check, which
any validate-then-create sequence shares.

### 38. Go 1.26 stamps the wrong revision in a linked git worktree

`syncd version` reports what `go build` stamps unless the build overrides
it. With Go 1.26.11, a linked worktree nested inside its main checkout (as
`.claude/worktrees/*` are) gets the **main checkout's** commit, and one
outside any checkout gets none; an ordinary checkout is correct, and so is
Go 1.27.4 in all three. `deploy/deploy.sh` sets the revision from git, so
only a plain `go build` in a worktree is affected. Done = `go.mod` requires
a toolchain that stamps worktrees correctly (re-run the three builds above
to confirm), and the override in `deploy.sh` can go.
