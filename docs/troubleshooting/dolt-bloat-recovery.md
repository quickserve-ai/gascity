---
title: Recover from Dolt Bloat
description: Recover a Gas City beads store whose Dolt noms directory has grown out of proportion.
---

## Overview

Gas City stores beads in a managed Dolt server. Dolt records every write as
immutable chunks under `.beads/dolt/<database>/.dolt/noms/`. Chunks are
only reclaimed by garbage collection. Dolt's auto-GC fires when ~125 MB of
new chunks have accumulated since the last GC, which means a database that
bloated once during an agent storm and then went quiet will not auto-GC on
its own — it sits at its peak size indefinitely.

This runbook walks an operator through recovering such a database: stopping
writers, taking a safety backup, running a full GC with archive compression,
and verifying the result.

## Symptoms

1. `gc doctor` reports `dolt-noms-size` as **Warning** or **Error**.
2. `du -sh <cityPath>/.beads/dolt/<database>/.dolt/noms/` returns more than
   20 GB. Measure `noms/`, **not** the whole `.dolt/` — see
   [git-remote-cache](#git-remote-cache) below for why the parent total is
   usually the wrong number to act on.
3. `bd` writes feel slower than usual, or `bd ready` takes noticeable time.
4. Agents fail with Dolt connection or timeout errors, especially shortly
   after start.

## git-remote-cache

**Before running any recovery below, confirm which subtree is actually
large.** A `.dolt` directory holds two unrelated things that grow for
different reasons, and only one of them is what this runbook can fix:

```bash
du -sh <cityPath>/.beads/dolt/<database>/.dolt/noms
du -sh <cityPath>/.beads/dolt/<database>/.dolt/git-remote-cache
```

- `noms/` is versioned history. Everything in this runbook applies to it.
- `git-remote-cache/` is the Dolt git-remote transport's local chunk cache,
  present only for `git+https://` remotes. **It is a cache, not history.
  Nothing in this runbook reclaims it — not `DOLT_GC`, not
  `gc dolt compact`, not a flatten.**

In practice the cache is usually the larger half. Measured on this city
2026-08-11:

| database | `.dolt` total | `noms/` | `git-remote-cache/` |
| -------- | ------------- | ------- | ------------------- |
| hq       | 13.25 GB      | 5.42 GB | 7.82 GB             |
| qcore    | 10.27 GB      | 1.15 GB | 9.09 GB             |
| as       | 141 MB        | 141 MB  | — (no remote)       |

Note that the cache is **larger on `qcore`, whose mirror is healthy**, than on
`hq`, whose mirror is broken. Cache size on its own is not a fault signal and
is not evidence of a failed push.

### Why this matters enough to have its own section

Reading the `.dolt` total as history and reaching for compaction is not a
harmless mistake. `gc dolt compact` flattens history, which rewrites lineage,
which makes every subsequent push to a configured origin mirror fail as
non-fast-forward — permanently, with no retry, timeout raise, or credential
fix able to clear it.

That is the recorded cause of a 121-hour loss of off-box durability for `hq`
(`ga-npnoeo`, `ga-2wvmj9`), triggered while acting on a
`dolt-noms-size` figure that was 60% transport cache. If your bytes are in
`git-remote-cache/`, compaction pays none of that cost back.

### Reclaiming it

**Not an established procedure yet.** As of 2026-08-11 `gc` has no code path
that measures, prunes, or documents this directory beyond the doctor
breakdown, and no safe-prune sequence has been validated against a live
server. Do not improvise one on a running city: treat the cache as
load-bearing for the mirror transport until that work is done.

If disk pressure is genuinely driven by the cache, escalate to the platform
coordinator (Woodhouse) rather than deleting it. Tracked as `ga-p8kao1`.

## Preconditions

- **Stop all agents.** Run `gc stop` in the affected city so no session is
  writing to Dolt.
- **Ensure no external writers are connected.** If you have opened a
  `dolt sql` shell against the managed port, quit it.
- **Free disk space.** Dolt GC rewrites chunks into a new store before
  swapping; budget at least **2× the current `.dolt/` size** in free space
  on the same filesystem.
- **Final Dolt 2.1.0 or newer.** This matches the floor enforced by Gas
  City's managed Dolt tooling. Releases before 1.86.2 also have the upstream
  GC/writer deadlock fixed in dolthub/dolt commit `ccf7bde206`, which can hang
  `dolt_backup sync` under heavy write load. Check with
  `dolt version`. If your binary rejects `--archive-level=1` (rare on
  modern releases), drop the flag and run plain
  `dolt gc` — archive compression is default-on in 1.75+ so the flag is
  an optimization, not a requirement.

## Recovery Procedure

```bash
# 1. Stop the supervisor (and with it, all agents and the managed Dolt server).
gc stop <cityPath>

# 2. Capture a safety backup before touching the store.
cd <cityPath>/.beads/dolt/<database>
cp -a .dolt .dolt.bak-$(date +%Y%m%d-%H%M%S)

# 3. Run a full GC with archive compression. This is the step that actually
#    reclaims space. On a 120 GB store expect this to take tens of minutes.
dolt gc --archive-level=1

# 4. Restart the city and verify.
cd <cityPath>
gc start
gc doctor          # dolt-noms-size should now be OK
du -sh .beads/dolt/<database>/.dolt
```

If `gc doctor` reports a clean `dolt-noms-size` and agents come back up
cleanly, the recovery is complete. You may delete the `.dolt.bak-*`
directory at your leisure once you are confident in the new store.

## Reclaiming a database stranded below the compaction threshold

`gc dolt compact` skips any database with fewer commits than the threshold
(default 2000, `GC_DOLT_COMPACT_THRESHOLD_COMMITS`). A database can fall *below*
that threshold yet still carry orphaned chunks — most commonly after a prior
flatten squashed its history but the post-flatten full GC was deferred (a
concurrent writer raced the flatten), quarantined and later cleared, or
otherwise never completed. Scheduled compaction then skips the database forever
and the space is never reclaimed. The skip is visible in the compactor log as:

```
compact: db=<database> commits=<n> below_threshold=<t> oldgen_archives=present pending_gc=absent — skip ...
```

Use the operator-invoked reclaim path to recover such a database without waiting
for its commit count to climb back over the threshold:

```bash
# Reclaim one stranded database. Runs CALL DOLT_GC('--full') with no flatten,
# bypassing the commit-count threshold.
gc dolt compact --gc-only --only-db <database>

# Preview first, mutating nothing.
gc dolt compact --gc-only --only-db <database> --dry-run
```

`--gc-only` refuses any database under an integrity-quarantine marker; resolve
the underlying reason (see **Compact Quarantine Reasons** below) before
reclaiming. It also refuses while a pending-GC marker stands: that flatten must
be proven again first, which `gc dolt compact --only-db <database>` does. When it
does run, it removes the database's incident pins (see **Incident pins** below)
before the full GC, because your call is the authorization to reclaim what they
hold. Unlike the offline `dolt gc --archive-level=1` procedure above,
`--gc-only` runs against the live managed server and does not require stopping
the city — though quiescing writers still makes the GC faster and more
thorough.

### A full GC canceled at the read timeout

Running against the live managed server has one ceiling of its own. The
listener's `read_timeout_millis` bounds any statement that produces no rows for
that long, and `CALL DOLT_GC('--full')` produces none until it finishes, so a
reclaim that outruns the ceiling is killed by the server and reported as:

```
compact: db=<database> ... DOLT_GC failed rc=1 duration=21s
compact: db=<database> error on line 1 for query CALL DOLT_GC('--full'): Error 1105 (HY000): Error in SaveHashes call: SaveHashes, error calling getManyCompressed: context canceled
compact: db=<database> the managed sql-server ended DOLT_GC after 15s at its listener.read_timeout_millis=15000 ceiling in <runtime>/packs/dolt/dolt-config.yaml — ...
```

The same kill can also read `connection was closed` or `row read wait bigger
than connection timeout`. Nothing is wrong with the store. The compactor blames
the ceiling only when the GC itself ran that long. A GC canceled sooner gets a
line saying the timeout did not end it; look in the server log for a stop or
restart instead. Without a readable server config the compactor cannot compare
the two, so it names the ceiling as the most likely cause. Only the full GC gets
this line; a failed bare `CALL DOLT_GC()` prints the server error without it.

A failed post-flatten GC leaves a pending-GC marker that retries
`DOLT_GC('--full')` on every later run. When the compactor blamed the ceiling,
every retry hits the same ceiling until the ceiling moves; when it said the
timeout did not end the GC, the marker still retries, but moving
`read_timeout_millis` is not the remedy. `--gc-only` writes no marker, so rerun
it after raising the ceiling. Raise the value in `city.toml` past the longest GC
you have seen; the GC's run time in the compactor's line is the floor. Releases
through v1.4.2 ship `15000`, the value in the example above; v1.5.0 and later
default to `120000`, so `120000` is the right first value for a city still on
`15000`. A city already at `120000` needs a larger number.

```toml
[dolt]
read_timeout_millis = 120000
```

then `gc dolt restart` and retry. Every connection shares this ceiling, and it
is also the server's only idle-connection reaper, so keep it under half of
`write_timeout_millis` (default `300000`). To go past `150000`, raise
`write_timeout_millis` with it, or raise it only for the reclaim and put it
back afterward. The compactor also caps each call at
`GC_DOLT_COMPACT_CALL_TIMEOUT_SECS` (default `1800`); a GC that outruns that
fails with `rc=124` and no server error. A reclaim that needs longer than the
live server can give it belongs offline: follow the **Recovery Procedure** above
with `dolt gc --full --archive-level=1` as step 3, which no listener timeout
bounds and which also rewrites `oldgen`.

The tell that you are looking at this and not a real disconnect is the server
log: the `client connection went away` line that precedes the failure carries
`i/o timeout`, not `EOF`, and lands exactly `read_timeout_millis` after the
connection opened.

## Compacting a city whose Dolt remote is uncredentialed

Before flattening (and again before pushing) the compactor runs
`CALL DOLT_FETCH('<remote>')` to reconcile against the remote. Against an
**uncredentialed git+https remote**, that call does not merely return an error —
it **crashes the managed Dolt sql-server process**. The shell tolerates a
non-zero return code ("proceeding from local source of truth") but cannot catch
a server-process death across the process boundary: the supervisor restarts the
server seconds later, but by then every remaining database's probe hits
`connection refused`, so one misconfigured remote takes down compaction for the
whole city.

If a city's remote is not (yet) credentialed, opt out of the fetch so
compaction runs entirely from the local source of truth. The post-compaction
remote push is deferred via a pending-push marker and resumes automatically on a
later run once the fetch path is healthy:

```bash
# Skip the fetch for every database this run.
gc dolt compact --skip-fetch

# Equivalent environment opt-out (e.g. set in a wrapper or on the city).
GC_DOLT_COMPACT_SKIP_FETCH=1 gc dolt compact

# Skip the fetch only for specific, known-uncredentialed databases (CSV);
# credentialed databases in the same city still fetch and push normally.
GC_DOLT_COMPACT_SKIP_FETCH_DBS=<database>[,<database>...] gc dolt compact
```

Prefer the per-database `GC_DOLT_COMPACT_SKIP_FETCH_DBS` form over the global
opt-out when only some databases are uncredentialed — the global form disables
remote sync for every database, including ones whose push would otherwise
succeed. Do **not** set the global opt-out in the shared `mol-dog-compactor`
order for the same reason; set the per-database env on the affected city
instead.

## Compacting a database that must never reach a remote

Some databases are deliberately local — a privacy boundary, or a store whose
remote was configured by accident. Mark those `.no-sync` and compaction skips
its remote phase entirely: no fetch, no push, and no deferred push recorded.
The database still flattens and GCs, so it keeps the disk benefit:

```bash
# Exclude one database from all remote sync, compaction included.
touch <cityPath>/.beads/dolt/<database>/.no-sync
```

`gc dolt sync` and `gc dolt pull` honor the same marker, so one file covers
every remote path.

Choose `.no-sync` over `--skip-fetch` when a database must never reach a
remote. `--skip-fetch` defers the push and waits for the remote to become
usable later; `.no-sync` states that it never will.

## History protection

`gc dolt compact` only squashes history that this city grew. Two rules
enforce this.

### Databases with remotes

A database with **any** configured Dolt remote is never flattened by the
scheduled compactor. The remote can be a team remote you cloned from, bd's
`refs/dolt/data` sync remote, a federated city, or a DoltHub mirror.
Flattening rewrites history, so the result would have to be force-pushed over
every other clone. Instead, compact logs:

```
compact: db=<database> remote=<remote> remotes=<n> — history may be shared with other clones; skipping flatten and remote push ...
```

It then runs a bare `CALL DOLT_GC()`, which reclaims journal and working-set
garbage without touching history. `.no-sync`, `--skip-fetch`, and `--dry-run`
do not bypass this guard.

Markers left by runs from before this guard existed:

- **`compact-pending-gc/<database>`**: the local full GC still runs, but only
  once the flatten is proven again from the marker (see **Incident pins**
  below); a marker that records no proof is quarantined instead. Before
  it runs, the log records the marker's `compacted_from_head`, which is the
  HEAD from before the flatten. The deferred push is dropped, and the log
  warns that the remote still holds the full history. `gc dolt sync` then
  reports the database as diverged until you reconcile it. Either re-clone
  from the remote, or push the flattened history during an announced window
  (see below).
- **`compact-pending-push/<database>`**: the marker is held untouched, and
  nothing is force-pushed. Compact reports it on stderr, emits a
  `dolt.compact.quarantine` event of type `compact-pending-push-held`, and
  mails the compactor alert recipient (`GC_DOLT_COMPACT_ALERT_TO`, default
  `mayor`). Reminders follow the same cadence as quarantine alerts. Reconcile
  it the same way as a pending-GC marker.

> **Warning:** re-cloning from the remote discards every commit made to the
> local database since the flatten. Those writes exist only locally. Before
> you re-clone, take a copy of `.dolt`. Then export the local changes with
> `dolt diff <flatten-commit> HEAD`, where `<flatten-commit>` is the latest
> `compaction: flatten history` commit, and re-apply them after the re-clone.
> The `compacted_from_head` commit itself is gone after the full GC.

To flatten a database that has a remote, first announce a compaction window to
every clone of that history. Then run:

```bash
GC_DOLT_COMPACT_ALLOW_FEDERATED=1 gc dolt compact --only-db <database>
```

With this opt-in, compact flattens the database and **force-pushes** the
rewritten branch, plus any `file://` backup remotes. Every other clone must
then re-clone or hard-reset to the remote. Do not set the opt-in on the
scheduled `mol-dog-compactor` order.

### The `gc-compact-base` watermark

The first time compact sees a database, it creates the Dolt tag
`gc-compact-base` in it. The tag lives inside the database, so it survives
runtime-state wipes and travels with `dolt backup`. Branch pushes do not carry
it. Where the tag goes:

- **Root commit**: when the commit after root is a
  `compaction: flatten history` commit, meaning compact already manages the
  database. Flattening continues to squash all history, as before.
- **Root commit**: when the operator created
  `<cityPath>/.beads/dolt/<database>/.compact-full-history` before compact
  first saw the database.
- **HEAD**: in every other case, such as `gc rig add --adopt` of an existing
  `.beads/`, a `bd bootstrap` or `dolt clone`, or a database that was never
  compacted before the upgrade. Everything up to that point is kept as it is.
  HEAD also wins over both root cases above when more than one parentless
  commit is reachable from HEAD (unrelated histories merged), because no
  single root can then be trusted.

A flatten soft-resets to the tag, not to root, so it squashes only the
commits after the tag. The threshold counts only those commits too; the log
shows them as `commits_since_base=`. An adopted database with 4,000 commits
therefore keeps all 4,000 and gains one flatten commit each time it grows past
the threshold.

Inspect the tag with:

```bash
gc dolt sql -q "USE <database>; SELECT * FROM dolt_tags"
```

If the history is rolled back or restored to a point before the tag, the tag
is no longer an ancestor of HEAD. Compact then refuses to flatten that
database and fails the run until you act:

```
compact: db=<database> REFUSING flatten: gc-compact-base=<hash> is not an ancestor of HEAD=<hash> ...
```

- Delete the tag. The next run sets it again by the first-sight rule: at HEAD
  (keeping the current history as it is), or at root if the commit after root
  is a flatten commit or `.compact-full-history` exists:

  ```bash
  gc dolt sql -q "USE <database>; CALL DOLT_TAG('-d', 'gc-compact-base')"
  ```

- If the whole history was grown by this city and should be fully compactable,
  run `touch <cityPath>/.beads/dolt/<database>/.compact-full-history` before
  deleting the tag. The next run then sets the tag at root.

A database adopted from **another** Gas City city whose compactor already
flattened it has a flatten commit right after root. Compact treats that
history as its own and squashes it on the next flatten. That history is
limited to what the source city's compactor would have squashed anyway. To
keep it, create the tag at HEAD before the first compact run:
`CALL DOLT_TAG('gc-compact-base', 'HEAD')`.

## Expected Outcome

DoltHub's archive format typically delivers ~30% compression on top of
normal GC ([DoltHub blog, archive storage](https://www.dolthub.com/blog/)).
Combined with reclamation of orphan chunks from agent churn, a 120 GB
pre-GC store typically drops to somewhere between **5 GB and 20 GB** —
depending on how much of the pre-GC size was live data versus orphan
chunks.

If GC finishes but the size barely moves, the chunks are nearly all live
(no garbage to collect). See **When to Escalate** below.

## Prevention

- **Keep Dolt at a final 2.1.0 or newer.** This matches Gas City's
  managed-Dolt floor; newer releases ship improved auto-GC heuristics and
  default archive compression.
- **Let the dolt pack's `mol-dog-compactor` order run continuously.**
  It ships embedded in the dolt pack and runs `gc dolt compact` every two
  hours. A database without remotes is flattened once the commits after its
  `gc-compact-base` watermark cross the threshold, and then gets
  `CALL DOLT_GC('--full')`. A database with remotes gets a bare
  `CALL DOLT_GC()` and is never flattened (see **History protection** above).
  Under the `GC_DOLT_COMPACT_ALLOW_FEDERATED=1` opt-in, compaction fetches the
  remote, flattens, and force-pushes the rewritten branch. Dolt does not
  support an atomic `DOLT_PUSH('--force-with-lease', ...)`, so the script
  fetches again and compares the remote head immediately before its force
  push. That check catches known drift, but a remote write can still land in
  the short window between fetch and push.
- **Mind `orders.max_timeout` if you set one.** The compactor order asks
  for a 24-hour timeout to accommodate serialized full-GC runs on large
  stores. A city-level `orders.max_timeout` below 24h will cap the
  compactor and may kill an in-progress GC; raise the cap or leave it
  unset if you want unattended recovery on big databases.
- **Run `gc doctor` regularly.** A daily cron or CI job is enough. The
  `dolt-noms-size` check gives early warning well before users notice.
- **Avoid long-lived `dolt sql` sessions from outside Gas City.** External
  clients hold open transactions that can block GC.

## Compact Quarantine Reasons

`gc dolt compact` writes exact reason strings into
`.gc/runtime/packs/dolt/compact-quarantine/<database>` when it detects
possible writer interference before full GC. Operator dashboards and runbooks
should treat these strings as the current vocabulary:

Since ga-xluyfg.2 the flatten is judged by two proofs, not by comparison with
the pre-flight snapshot. The flatten call first commits a checkpoint of the
whole working set; `dolt_reflog` must then show the branch going from the
pre-flight head through the checkpoint (and any writer commits after it; the
last of these is the pre-reset head) to the watermark and the flatten commit,
each a direct child of the one before; and `DOLT_DIFF_STAT(pre-reset head,
flatten commit)` must show no change (certified, full GC) or rows added only
(full GC deferred to the next run, which makes the same comparison again before
it reclaims anything). A run writes one of these reasons:

| Reason | Meaning |
|--------|---------|
| `post-flatten sequence unproven` | The reflog does not prove the sequence: the commit hashes could not be read from the flatten call, the pre-flight head has left Dolt's in-memory reflog ring (the newest 5,000 root updates; a server restart empties it), the branch came back to the pre-flight head after preflight read it, an entry is not a direct child of the one before, or the entry taken as the checkpoint or the flatten commit does not carry this run's own message. `flatten_sequence_check` says which. |
| `post-flatten content differs from the pre-reset head` | The flatten commit deleted or modified rows of the pre-reset head, or a table committed at the pre-flight head is gone. `flatten_content_check` names the tables. |
| `post-flatten content proof failed` | A diff or hash probe of the content proof failed, or the table names it returned could not be decoded. |
| `flatten failed after its checkpoint and the branch could not be restored` | The flatten call failed after the checkpoint (for example the statement after the flatten commit), and the branch was neither at the pre-flight head nor at the base, so it was left where it was. Nothing proved what it holds; read `dolt_log` and `dolt_reflog('main')` before clearing. |
| `post-flatten final fence unproven` | Before full GC (or a deferral of it), a fresh reflog read did not prove the branch still on the flatten commit: it moved to something that is not a descendant (a merge that keeps the commit before it as a parent counts as one), even if it came back, or the read failed. `flatten_fence_check` says which. |
| `pending-GC retry not re-proven` | A deferred full GC was refused: the pending-GC marker records no usable proof (it predates the recorded evidence, is incomplete, or is of a version this compactor does not read), the recorded flatten commit is no longer on the branch, another branch is active, or one of those reads failed. `flatten_retry_check` says which. A retry whose content comparison fails writes one of the two content reasons above instead, with its own `flatten_retry_check`. |

The markers carry `flatten_checkpoint`, `flatten_pre_reset_head_proven`,
`flatten_sequence_check`, `flatten_content_check` and `flatten_fence_check`,
and since ga-xluyfg.3 the v2 evidence: `marker_version=2`, `proof_version`,
`run_token`, `flatten_branch`, `flatten_base`, `flatten_content_target` (the
commit the content proof compared with the pre-reset head),
`flatten_content_tables` and `flatten_descendants_after`. A pending-GC marker
written by a deferral or a failed full GC carries the same fields. Since
ga-xluyfg.3.1 they also carry the incident pin (`pin_commit`, `pin_basis`,
`pin_tags`).

One of these reasons can clear itself: `post-flatten content proof failed`, when
the marker records a proven sequence. Nothing was found wrong there; the
comparison could not be read. The next scheduled run makes it again between the
two recorded commits (`flatten_pre_reset_head_proven` and
`flatten_content_target`, never the current head). If it passes, the marker
becomes a pending-GC marker, an alert and a `compact-quarantine-autoclear` event
go out, and the pending-GC retry proves the flatten once more before full GC. No
other reason in this table auto-clears. Markers written before ga-xluyfg.2 can carry the
reasons below, which current runs no longer write:

| Reason | Meaning |
|--------|---------|
| `post-flatten HEAD probe failed` | The compactor could not read the database HEAD after flatten. |
| `post-flatten integrity check failed` | A post-flatten integrity check failed before recording a more specific reason. |
| `post-flatten row count decreased` | A table lost rows after flatten. |
| `post-flatten row count probe failed` | The post-flatten row-count query failed or returned a non-number. |
| `post-flatten table value hash probe failed` | A post-flatten table hash query failed or returned empty. |
| `post-flatten table value hash changed with row-count increase` | A table gained rows and its value hash changed. *(auto-clearable — see below)* |
| `post-flatten table value hash changed without row-count increase` | A table's value hash changed without a row-count gain. *(auto-clearable — see below)* |
| `post-flatten table list changed` | A table appeared or an invalid table name was observed after preflight. |
| `post-flatten table list probe failed` | The post-flatten `information_schema.tables` query failed. |
| `post-flatten value hash probe failed` | The database hash query failed after flatten. |
| `post-flatten value hash probe returned empty value` | The database hash query returned an empty value after flatten. |
| `post-flatten value hash changed with row-count increase` | The database hash changed after at least one stable-table row-count gain. *(auto-clearable — see below)* |
| `post-flatten value hash changed without row-count increase` | The database hash changed without a row-count gain. *(auto-clearable — see below)* |

Four of these reasons are known writer-race false positives and are
**auto-clearable**. On its next scheduled run, `gc dolt compact`'s flatten
path re-proves content preservation with a fresh
`DOLT_DIFF_STAT(<marker flatten_preflight_head>, <current HEAD>)`: every
drifted table must report `rows_deleted=0` and `rows_modified=0`, and the
drift must stay confined to that proved set. On success compact removes the
marker, emits the usual alert and event, and continues through flatten and
full GC in the same cycle. Any probe failure, deleted or modified row, drift
outside the proved set, or any other reason keeps the marker and blocks GC.
You do not need to clear these by hand — check the compactor log first.

### Incident pins

The flatten's reset leaves the old history reachable from no branch, so any full
GC would reclaim it, whoever ran it. Until a proof allows that, the compactor
holds it with local Dolt tags named
`gc-compact-pin-<database>-<pid>-<epoch>-<k|p|h>`:

- `k` is made inside the flatten call, right after the checkpoint, and holds the
  checkpoint (or a writer's commit already on top of it).
- `p` holds the pre-reset head when that is a later commit.
- `h` holds only the pre-flight head, when the `k` tag could not be read back.

The markers say which commit is held (`pin_commit`), by which tags (`pin_tags`)
and what that commit is (`pin_basis`: `P`, the proven pre-reset head; `R`, the last
commit the reflog shows before the reset, when no proof could name it; `K`, what the
checkpoint tag took; `H`, the pre-flight head; `none`; `unknown`, the tags could not
be read). To read the
pre-flatten rows of a quarantined database, query
`SELECT ... FROM <table> AS OF '<pin_commit>'`.

A pin survives a full GC and a server restart. Branch pushes and the backup-remote
push do not carry it; a `dolt backup` copy does. The compactor removes a run's own
pins, and reads back that they are gone, only right before a full GC that a passing
proof allows. `--gc-only` removes every pin of the database. While a pin stands, the
store keeps the whole flattened history, so a quarantine that is left standing
costs disk. If a run finds a pin another run left behind, it names it on stderr and
leaves it in place.

What a quarantine or a deferral says about its pins is read from the server when the
marker is written, and the pre-reset head is pinned then if no tag holds it. The same
happens when full GC fails after the pins were removed. If the head is already gone,
the marker says `pin_basis=none`.

Before it removes the pins, the run writes a pending-GC marker with
`full_gc_authorized`, the time a passing proof allowed this full GC, and the marker
stays until the full GC and the push are done or handed on. A run that dies in
between is therefore finished by the next one. If that next run finds the pre-reset
head gone and `full_gc_authorized` set, the full GC did run: it checks that the
flatten commit is still on the branch and goes on. If the head is gone and the line
is empty, it quarantines. The branch is read once more right before the pins go; if
the flatten commit is no longer on it, the pins and the marker stay and the next run
quarantines.

### A flatten in progress, or a run that ended without a verdict

Before the flatten call that holds its reset, a run writes and reads back
`.gc/runtime/packs/dolt/compact-in-progress/<database>` (reason
`flatten in progress: the run that wrote this marker has not reached its
verdict`, with `run_token`, `pid`, `flatten_branch`, `flatten_base`,
`flatten_preflight_head` and `flatten_checkpoint_message`). The same run
removes it once its outcome is on record: a pending-GC marker for a certified
proof (just before full GC) or for a deferral, or a quarantine marker. The
replacing marker must read back complete at its exact path first; if it
cannot be installed, the in-progress marker stays. It also stays when the
flatten call itself fails, even after the branch is restored: a failed call
does not show that the server has finished the statements it was sent. The
run then appends an `outcome=` line saying what it saw. A `pin_held=` line names
the commit and tags that hold the flattened history, and `flatten_pin_tag` the tag
the flatten call was to make, so a run killed inside the call can still be read.

A run killed after it wrote its pending-GC marker but before it removed this one did
record its verdict. The next run sees that both carry the same `run_token` and that
no `outcome=` line was added, removes the in-progress marker and goes on.

While it stands, the scheduled flatten, `--gc-only` and the bare GC all refuse
the database, and each refusal raises a `dolt.compact.quarantine` event of
type `compact-in-progress` (mail on first sight and after the reminder
backstop, like a quarantine). A state or marker directory the run cannot
read also refuses, with an event and a mail on every refused run. `gc dolt
health` lists a marker whose `pid` is no longer running, and flags one older
than 6 hours for investigation. Such a marker means the run was killed, timed
out, lost its host, could not install the marker that records its verdict, or
had its flatten call fail (its stderr, the `outcome=` line and
`compact-decisions.jsonl` say which), and its flatten may be unproven.

To clear it, first make sure the run and every statement it sent are over.
Killing the compactor does not kill the `dolt` SQL client it started, so a
gone `pid` is not enough: no compactor-started `dolt sql` client process may
still be running (`pgrep -fl 'dolt .* sql'` lists clients; the server is
`dolt sql-server`), and `SHOW FULL PROCESSLIST` must show no session connected
to that database by the compactor's user other than your own, whenever it
started: the flatten opens its connection after the marker is written, and
the server can keep running a statement after its client has gone. If a
session remains, `KILL` it (or wait for it to end) before going on. Then read
`dolt_reflog('<flatten_branch>')` oldest first. Order by the reflog itself,
which uses the server's clock; never by the marker's `created_at`, which
uses the compactor's.

1. **The reflog holds this run's checkpoint entry (its message is
   `flatten_checkpoint_message`), and no entry after it is at
   `flatten_base` or carries the message
   `compaction: flatten history (<run_token>)`**: the reset never took
   effect and nothing was flattened. Remove the marker. If the reflog holds
   no checkpoint entry, you cannot tell a run that stopped before its
   checkpoint from a reflog that has dropped it (it keeps only the newest
   5,000 root updates and is emptied by a server restart): keep the marker
   and escalate. An entry at `flatten_preflight_head` is not a substitute (a
   restore after the reset returns there), and neither is ancestry (a merge
   can bring the pre-flight head back into a history that holds a flatten).
   This step assumes nobody has moved the branch onto a compactor commit by
   hand since the run (such a move would add a later entry with the same
   message); if anyone may have, keep the marker and escalate.
2. **The branch moved to `flatten_base` after it**: find the pre-reset tip P,
   the last reflog entry before that move (the checkpoint, whose message is
   `flatten_checkpoint_message`, or a writer commit on top of it), and the
   state that took the reset working set: the child of `flatten_base` on the
   branch (the flatten commit, or a writer's commit that got there first); if
   the run restored the branch to `flatten_preflight_head` afterwards (its
   `outcome=` line says so) or died between the reset and the flatten commit,
   the working set (`'WORKING'`). `DOLT_DIFF_STAT(P, <that state>)` must show
   no deleted or modified rows and no table of P missing, and a commit you
   compared must still be on the branch (`dolt_log`). Otherwise keep the
   marker and escalate.
3. Remove the marker and rerun `gc dolt compact --only-db <database>`. The dead
   run's incident pin stays, and keeps the history it holds; once you no longer
   need those rows, `gc dolt compact --gc-only --only-db <database>` removes it
   and reclaims the space.

Quarantine markers also carry structured evidence. New markers include the
database name, the preflight/flatten/post-verify HEADs, preflight and
postflight database value hashes when available, `integrity_table_drift` for
table-level row/hash mismatches, `database_value_hash_drift` for aggregate hash
drift, and `decision=preserve_marker_manual_review_required`.

Alert-cadence bookkeeping is deliberately separate from that evidence. The
compactor stores `seen_count`, `notify_count`, and last-notified fields under
`.gc/runtime/packs/dolt/compact-notify-state/<marker-kind>/<database>`; repeated
checks must not rewrite the quarantine marker. The sidecar is operational
state, not integrity evidence. A changed reason or a replacement marker alerts
immediately, while an unchanged marker follows the bounded reminder cadence.

Safe marker-clear procedure:

1. Require a clean application worktree: `git status --short` should show no
   product/config/test changes you have not accounted for.
2. Confirm the Dolt server is reachable with `gc dolt status` and a live query
   such as `gc dolt sql --db <database> -q "SELECT COUNT(*) FROM issues"`.
3. Confirm bead queries are healthy for the affected store, for example
   `bd list --limit 1` in that rig or `gc bd list --rig <rig> --limit 1`.
4. Read the marker and retain it if the HEAD/hash/table evidence is incomplete
   or points at row loss. For table drift, compare the recorded HEADs with
   `DOLT_DIFF` / `DOLT_DIFF_STAT`; only clear when the diff proves preflight
   rows are still reachable and no unexpected table disappeared.
5. When the evidence proves no data loss, remove only that database's marker:
   `rm .gc/runtime/packs/dolt/compact-quarantine/<database>`.
6. Retry reclaim with `gc dolt compact --gc-only --only-db <database>`. This
   removes the incident pins: the pre-flatten rows cannot be read afterwards. If the
   marker returns or health checks fail, preserve the marker and escalate with
   the marker contents and command output.

`gc dolt compact --gc-only` and the bare-GC path refuse databases with
quarantine or in-progress markers unconditionally, and `--gc-only` also refuses a
pending-GC marker. The scheduled `gc dolt compact` flatten path also refuses,
except for the auto-clearable reasons above (the four older ones, and
`post-flatten content proof failed` with a proven sequence), which it may clear on
its own after proving content preservation. The refusal output
repeats the marker path, reason, key evidence fields, and the clear/retry
command so operators have the next action without opening this runbook first.

## When to Escalate

If a recovery GC reduces the store by less than ~10% and `gc doctor` still
flags `dolt-noms-size`:

1. All remaining chunks are probably live — the database legitimately
   contains this much history. Squashing Dolt history is not a supported
   self-service operation today; escalate instead.
2. File a `bd` issue with:
   - `dolt version` output
   - `du -sh` of the `.dolt/` directory
   - `dolt log --oneline | wc -l`
   - a sample of `dolt log --stat` from the busiest day

Attach the `gc doctor --verbose` output as well. Do not delete the
`.dolt.bak-*` directory while the issue is open.
