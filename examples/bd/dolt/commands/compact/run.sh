#!/bin/sh
# gc dolt compact — flatten Dolt commit history on managed databases.
#
# Why this exists: every bead mutation creates a Dolt commit. Over time
# this builds an enormous commit graph (thousands of commits/day on busy
# cities). The commit graph IS the storage cost — DOLT_GC alone cannot
# reclaim space when all commits are live history. Flattening squashes
# the graph into a single commit and lets the next DOLT_GC reclaim
# orphaned chunks.
#
# This command replaces the formula-based mol-dog-compactor that was
# routed to the dog pool. Per the formula's own ZFC-exemption notice,
# compaction requires SQL access (database/sql) that agents don't have.
# Running as an exec order gives us direct SQL access via the dolt CLI.
#
# Algorithm (flatten mode):
#   0. Version a dirty dolt_ignore in its own commit, so the flatten's -Am
#      cannot first-commit it (gc's read-only health probe registers its probe
#      table there and leaves the row uncommitted).
#   1. Pre-flight: record the user tables and require HEAD (H) to remain
#      stable across a bounded retry loop; read the server's clock just before
#      the final HEAD check.
#   1a. Pin the stable pre-flight HEAD to a Dolt branch
#      (__gc_compact_preflight_<db>) BEFORE the mutating reset. Flatten
#      orphans that commit (the flatten commit's parent becomes the
#      gc-compact-base watermark, not the previous HEAD), and managed
#      auto-GC then collects it. Without the pin, DOLT_DIFF_STAT/DOLT_DIFF
#      against the recorded preflight hash fail with "target commit not
#      found" and operators cannot prove row preservation (hq 2026-09-17 /
#      ga-f5n). The pin is dropped only once post-flatten integrity passes,
#      just before full GC so GC can reclaim the orphaned graph; quarantine
#      and a deferred full GC keep it.
#   2. One invocation: a checkpoint commit K of the whole working set
#      ("compaction: checkpoint <db> <run>"), a soft reset to the
#      history-provenance watermark (the gc-compact-base tag; see "History
#      protection" below), and the flatten commit F ("compaction: flatten
#      history"). K and F are read from their own DOLT_COMMIT results.
#   3. Prove the sequence (ga-xluyfg.2): dolt_reflog must show the branch
#      going H, writer commits, K, writer commits (the last one is P, the head
#      at the reset), one move to the watermark, F, then only F's descendants,
#      each a direct child of the one before. The reflog is Dolt's in-memory
#      ring of its newest 5,000 root updates, so a run whose pre-flight head
#      has left the ring, or a server restart, leaves the sequence unproven.
#   4. Prove the content: dolt_diff_stat(P, F). No difference certifies; rows
#      added only (rows written after P that the flatten took) defers full GC
#      to the next run; any deleted or modified row, or a table at P (or at H) missing,
#      quarantines. Unproven also quarantines, on the first occurrence: a
#      deferral authorizes a later full GC without replaying the proof.
#      Nothing here trusts HEAD movement or a sampled head (ga-xluyfg).
#   4a. A writer whose -Am lands between the reset and F commits the reset
#      working set itself (W); F, committed with --allow-empty, lands on top
#      of W. Content is proven on W and F as its descendant; neither is
#      restored over.
#   4b. Before any outcome that leads to full GC (certified, or deferred with
#      rows added), the sequence is proven again on a fresh reflog read: only
#      F's descendants may follow it (they defer GC to a quieter run); a
#      branch that left F, even one that came back, quarantines.
#   Every certify, defer, quarantine and restore writes one decision record,
#   best-effort (an event, then a ledger line; a failure to write either is a
#   warning and never changes the decision: slice 2's contract).
#   5. Run CALL DOLT_GC('--full', '--archive-level=0') to reclaim chunks orphaned
#      by the flatten.
#
# Remote push failures are recorded in compact-pending-push markers and do not
# fail local compaction. Later runs retry those markers before threshold skips,
# and unverified remote heads must become ancestry-verifiable before push.
# A database marked .no-sync (same marker the sync and pull commands honor) has
# no remote phase at all: it is never fetched or pushed, never gets a
# pending-push marker, and an existing one is cleared so it cannot block flatten.
#
# History protection (#5958). The compactor protects history that may be
# shared through a Dolt remote and history from before it first saw the
# database. The watermark is a position, not an author: every commit after it
# is squashed, whichever city wrote it, so a database several cities write to
# is flattened for all of them when this city's managed runtime holds it or
# this city reaches it over loopback. An external endpoint on a non-loopback
# host is skipped before connecting (no flatten, no GC, no watermark); the
# managed runtime is compacted whatever GC_DOLT_HOST names it. See #7896.
#   * Shared-history guard: a database with ANY configured Dolt remote may share
#     its history with other clones (a team remote, bd's refs/dolt/data, a
#     federated city), so it is never flattened or force-pushed. It gets a bare
#     working-set CALL DOLT_GC('--archive-level=0') instead. .no-sync and
#     --skip-fetch do not bypass this; GC_DOLT_COMPACT_ALLOW_FEDERATED=1 does
#     (announced windows only). A pending-GC retry still runs its local
#     DOLT_GC --full but drops the deferred push; a pending-push marker is held
#     for operator review.
#   * Provenance watermark: the Dolt tag gc-compact-base, stamped the first time
#     the compactor sees a database (never under --dry-run). It goes on the root
#     commit when root's child is a "compaction: flatten history" commit (a
#     database this compactor already manages) or when the operator created
#     <data_dir>/<db>/.compact-full-history; otherwise on HEAD, so adopted or
#     pre-existing history is frozen. The flatten soft-resets to the tag, and
#     the threshold counts commits since the tag. A tag that is not an ancestor
#     of HEAD (rollback/restore to before the watermark) refuses the flatten
#     until an operator re-stamps or deletes it.
#
# Surgical mode (preserve recent N commits via interactive rebase) is
# intentionally not implemented; flatten is sufficient for bloat recovery
# and avoids the rebase-vs-concurrent-write hazards.
#
# Runs from the dolt pack's mol-dog-compactor order.
#
# Environment:
#   GC_CITY_PATH                          (required) — city root
#   GC_DOLT_PORT                          (required) — managed dolt port
#   GC_DOLT_HOST                          (default: 127.0.0.1)
#   GC_DOLT_USER                          (default: root)
#   GC_DOLT_PASSWORD                      (optional)
#   GC_DOLT_COMPACT_THRESHOLD_COMMITS
#     (default: 2000) — skip databases with fewer commits than this since
#                     the gc-compact-base watermark.
#   GC_DOLT_COMPACT_ALLOW_FEDERATED       (optional) — truthy (1, true, yes)
#                                         lifts the shared-history guard:
#                                         databases with configured remotes
#                                         are flattened and the rewritten
#                                         branch is FORCE-PUSHED to the
#                                         remote. Use only during a
#                                         compaction window announced to
#                                         every clone of that history.
#   GC_DOLT_COMPACT_CALL_TIMEOUT_SECS
#     (default: 1800) — wall-clock bound for each SQL CALL.
#   GC_DOLT_COMPACT_PUSH_TIMEOUT_SECS
#     (default: 120) — wall-clock bound for remote compare-and-push
#                     after local compaction. Push failures are recorded for
#                     repair but do not fail local compaction.
#   GC_DOLT_COMPACT_LIVE_PROBE_ATTEMPTS
#     (default: 3) — how many times the live-database gate asks the server
#                   for a rewritten database's HEAD before quarantining it.
#   GC_DOLT_COMPACT_LIVE_PROBE_DELAY_SECS
#     (default: 2) — seconds the live-database gate waits between those
#                   attempts.
#   GC_DOLT_RIG_LIST_TIMEOUT_SECS
#     (default: 30) — wall-clock bound for `gc rig list --json` rig
#                     discovery. Shared with the health command; the
#                     default lives in runtime.sh.
#   GC_DOLT_COMPACT_PENDING_PUSH_MAX_AGE_SECS
#     (default: 172800) — maximum age for automatic pending remote-push retry.
#                       Older markers require manual review before push.
#   GC_DOLT_COMPACT_RENOTIFY_BACKSTOP_SECS
#     (default: 86400) — once a quarantine, pending-push, or pending-gc
#                       marker has mailed an alert for an unchanged reason,
#                       suppress repeat mail until this many seconds have
#                       elapsed since the last notification, then send
#                       exactly one more. Set to 0 to restore
#                       notify-once-per-reason-forever (the marker never
#                       re-mails on its own once a given reason has been
#                       reported, even if left unresolved indefinitely).
#   GC_DOLT_REMOTE_USER_<DB>_<REMOTE>    (optional) — username this database
#                                         presents to that remote for its
#                                         fetch and push; see
#                                         remote_identity_sql_args in runtime.sh.
#   GC_DOLT_COMPACT_REMOTE               (optional) — remote to fetch/push.
#                                         Defaults to origin when present;
#                                         ambiguous multi-remote stores fail.
#   GC_DOLT_COMPACT_DRY_RUN              (optional) — when set, prints
#                                         what would happen but does not
#                                         execute any DOLT_RESET / COMMIT.
#   GC_DOLT_COMPACT_ONLY_DBS              (optional) — comma-separated list of
#                                         database names to compact. When set,
#                                         all other databases are skipped.
#   GC_DOLT_MANAGED_LOCAL                 (optional) — 1 for gc-managed local
#                                         runtime validation; 0 allows explicit
#                                         loopback host/port targets and skips
#                                         non-local external targets.
#   GC_DOLT_REFSPEC_<DB_UPPER>            (optional) — compact remote push
#                                         refspec in <local>:<remote> form.
#                                         DB name is uppercased with '-'
#                                         replaced by '_' to derive the env
#                                         key; DB names that differ only by
#                                         '-' vs '_' share that key.
#   GC_DOLT_COMPACT_BARE_GC               (optional) — when set to a truthy
#                                         value (1, true, yes — matching
#                                         the GC_DOLT_MANAGED_LOCAL style),
#                                         skip the commit-count threshold
#                                         AND the flatten/full-GC path
#                                         entirely, and run a bare
#                                         CALL DOLT_GC('--archive-level=0')
#                                         on each discovered database.
#                                         Decouples
#                                         the working-set GC pass (which
#                                         resets the NBS journal range
#                                         index that grows with write
#                                         churn) from the threshold-gated
#                                         flatten, so a memory-pressure
#                                         caller can run a short-cadence
#                                         GC without rewriting history.
#                                         Honors GC_DOLT_COMPACT_ONLY_DBS,
#                                         GC_DOLT_COMPACT_DRY_RUN, and the
#                                         per-db quarantine marker; does
#                                         NOT write pending-GC /
#                                         pending-push markers (those are
#                                         flatten-remediation state).
set -eu

: "${GC_CITY_PATH:?GC_CITY_PATH must be set}"

# CLI flags. The discovered-command bridge forwards `gc dolt compact` argv here
# with flag-parsing disabled, so this script owns its option parsing. Flags map
# onto the GC_DOLT_COMPACT_* environment defaults (and the gc_only mode) read
# below, giving operators a discoverable, sanctioned reclaim path without
# exporting environment variables. --help is intercepted by the bridge.
#   --gc-only          reclaim orphaned chunks via
#                      CALL DOLT_GC('--full', '--archive-level=0') on
#                      each database, bypassing the commit-count threshold and
#                      the flatten path — recovery for a database stranded below
#                      the threshold with orphaned oldgen archives.
#   --only-db <name>   restrict to the named database (repeatable, a repeat is
#                      ignored; augments GC_DOLT_COMPACT_ONLY_DBS).
#   --dry-run          print intended actions without mutating Dolt.
#   --force            run CALL DOLT_GC even on a database with live sessions
#                      connected, or when the live-session probe fails (see
#                      gc_live_session_gate). Deliberate operator use only.
#   --skip-fetch       bypass CALL DOLT_FETCH for every database (sets
#                      GC_DOLT_COMPACT_SKIP_FETCH=1) — opt-out for cities whose
#                      remote is uncredentialed, where the fetch would crash the
#                      managed dolt server. Compaction proceeds from the local
#                      source of truth and any remote push is deferred.

# disk_preflight grants pending-GC recovery under critical disk only to a
# selection made entirely with --only-db, so keep the scope the environment (or
# an order override) set before the flags below augment it.
only_dbs_env_input="${GC_DOLT_COMPACT_ONLY_DBS:-}"

# select_only_db NAME appends one --only-db name to GC_DOLT_COMPACT_ONLY_DBS. A
# repeated name is ignored, so one database selected twice is still a
# single-database selection.
select_only_db() {
  if [ -z "$1" ]; then
    printf 'compact: --only-db requires a database name\n' >&2
    exit 2
  fi
  case ",${GC_DOLT_COMPACT_ONLY_DBS:-}," in
    *,"$1",*)
      ;;
    ,,)
      GC_DOLT_COMPACT_ONLY_DBS="$1"
      ;;
    *)
      GC_DOLT_COMPACT_ONLY_DBS="${GC_DOLT_COMPACT_ONLY_DBS},$1"
      ;;
  esac
}

gc_only=0
force_gc=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --force)
      force_gc=1
      shift
      ;;
    --gc-only)
      gc_only=1
      shift
      ;;
    --only-db)
      if [ "$#" -lt 2 ]; then
        printf 'compact: --only-db requires a database name\n' >&2
        exit 2
      fi
      select_only_db "$2"
      shift 2
      ;;
    --only-db=*)
      select_only_db "${1#--only-db=}"
      shift
      ;;
    --dry-run)
      GC_DOLT_COMPACT_DRY_RUN=1
      shift
      ;;
    --skip-fetch)
      GC_DOLT_COMPACT_SKIP_FETCH=1
      shift
      ;;
    --)
      shift
      break
      ;;
    -*)
      printf 'compact: unknown flag %s (supported: --gc-only, --only-db <name>, --dry-run, --skip-fetch, --force)\n' "$1" >&2
      exit 2
      ;;
    *)
      printf 'compact: unexpected argument %s\n' "$1" >&2
      exit 2
      ;;
  esac
done

: "${GC_DOLT_PORT:=}"
gc_dolt_port_input="$GC_DOLT_PORT"
gc_dolt_host_input="${GC_DOLT_HOST:-}"

compact_dolt_host_is_local() (
  compact_host=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')
  case "$compact_host" in
    ''|localhost|0.0.0.0|::1|::|'[::1]'|'[::]')
      return 0
      ;;
    127.*.*.*)
      IFS=.
      set -- $compact_host
      [ "$#" -eq 4 ] || return 1
      [ "$1" = "127" ] || return 1
      for compact_octet in "$2" "$3" "$4"; do
        case "$compact_octet" in
          ''|*[!0-9]*)
            return 1
            ;;
        esac
        [ "$compact_octet" -le 255 ] 2>/dev/null || return 1
      done
      return 0
      ;;
  esac
  return 1
)

explicit_external_local_dolt=0
case "${GC_DOLT_MANAGED_LOCAL:-}" in
  0|false|FALSE|no|NO)
    if [ -z "$gc_dolt_port_input" ]; then
      printf 'compact: managed local Dolt runtime is not applicable and GC_DOLT_PORT is empty — skip\n'
      exit 0
    fi
    if compact_dolt_host_is_local "$gc_dolt_host_input"; then
      GC_DOLT_PORT="$gc_dolt_port_input"
      explicit_external_local_dolt=1
    else
      printf 'compact: GC_DOLT_HOST=%s is not a local Dolt compaction target — skip\n' \
        "$gc_dolt_host_input"
      exit 0
    fi
    ;;
esac

PACK_DIR="${GC_PACK_DIR:-$(unset CDPATH; cd -- "$(dirname "$0")/.." && pwd)}"
# shellcheck disable=SC1091
. "$PACK_DIR/assets/scripts/runtime.sh"
# shellcheck disable=SC1091
. "$PACK_DIR/assets/scripts/compact-gain-drift-proof.sh"

if [ "${GC_DOLT_MANAGED_LOCAL:-}" = "1" ]; then
  managed_port=$(managed_runtime_port "$DOLT_STATE_FILE" "$DOLT_DATA_DIR" || true)
  if [ -n "$managed_port" ]; then
    if [ -n "$gc_dolt_port_input" ] && [ "$gc_dolt_port_input" != "$managed_port" ]; then
      printf 'compact: GC_DOLT_PORT=%s does not match managed runtime port=%s for data_dir=%s — skip\n' \
        "$gc_dolt_port_input" "$managed_port" "$DOLT_DATA_DIR"
      exit 0
    fi
    GC_DOLT_PORT="$managed_port"
  elif [ -z "$gc_dolt_port_input" ]; then
    printf 'compact: managed local Dolt runtime is not active for data_dir=%s — skip\n' \
      "$DOLT_DATA_DIR"
    exit 0
  else
    GC_DOLT_PORT="$gc_dolt_port_input"
  fi
elif [ "$explicit_external_local_dolt" = "1" ]; then
  :
elif [ -n "$gc_dolt_port_input" ]; then
  if ! compact_dolt_host_is_local "$gc_dolt_host_input"; then
    printf 'compact: GC_DOLT_HOST=%s is not a local managed Dolt host — skip\n' \
      "$gc_dolt_host_input"
    exit 0
  fi
  managed_port=$(managed_runtime_port "$DOLT_STATE_FILE" "$DOLT_DATA_DIR" || true)
  if [ -z "$managed_port" ] || [ "$gc_dolt_port_input" != "$managed_port" ]; then
    printf 'compact: GC_DOLT_PORT=%s does not match managed runtime port=%s for data_dir=%s — skip\n' \
      "$gc_dolt_port_input" "${managed_port:-<inactive>}" "$DOLT_DATA_DIR"
    exit 0
  fi
  GC_DOLT_PORT="$managed_port"
elif [ -z "$gc_dolt_port_input" ]; then
  managed_port=$(managed_runtime_port "$DOLT_STATE_FILE" "$DOLT_DATA_DIR" || true)
  if [ -z "$managed_port" ]; then
    printf 'compact: managed local Dolt runtime is not active for data_dir=%s — skip\n' \
      "$DOLT_DATA_DIR"
    exit 0
  fi
  GC_DOLT_PORT="$managed_port"
fi

: "${GC_DOLT_PORT:?GC_DOLT_PORT must be set}"
: "${GC_DOLT_USER:=root}"

host="${GC_DOLT_HOST:-127.0.0.1}"
threshold_commits="${GC_DOLT_COMPACT_THRESHOLD_COMMITS:-2000}"
call_timeout="${GC_DOLT_COMPACT_CALL_TIMEOUT_SECS:-1800}"
# Caps the live-session probe before CALL DOLT_GC; matches
# cleanupLiveSessionProbeTimeout in cmd/gc/dolt_cleanup_drop.go.
live_session_probe_timeout=2
push_timeout="${GC_DOLT_COMPACT_PUSH_TIMEOUT_SECS:-120}"
live_probe_attempts="${GC_DOLT_COMPACT_LIVE_PROBE_ATTEMPTS:-3}"
live_probe_delay="${GC_DOLT_COMPACT_LIVE_PROBE_DELAY_SECS:-2}"
pending_push_max_age_secs="${GC_DOLT_COMPACT_PENDING_PUSH_MAX_AGE_SECS:-172800}"
compact_renotify_backstop_secs="${GC_DOLT_COMPACT_RENOTIFY_BACKSTOP_SECS:-86400}"
compact_remote="${GC_DOLT_COMPACT_REMOTE:-}"
dry_run="${GC_DOLT_COMPACT_DRY_RUN:-}"
only_dbs="${GC_DOLT_COMPACT_ONLY_DBS:-}"
pending_gc_recovery_only=0
disk_critical=0
disk_critical_reason=""
disk_held_scopes=""
compact_gc_ran=0
recovery_marker_gone_hold="pending-GC marker disappeared, recovery-only run held other work"
bare_gc_input="${GC_DOLT_COMPACT_BARE_GC:-}"
skip_fetch_input="${GC_DOLT_COMPACT_SKIP_FETCH:-}"
allow_federated_input="${GC_DOLT_COMPACT_ALLOW_FEDERATED:-}"
skip_fetch_dbs="${GC_DOLT_COMPACT_SKIP_FETCH_DBS:-}"
compact_alert_to="${GC_DOLT_COMPACT_ALERT_TO:-mayor}"
case "$bare_gc_input" in
  ''|0|false|FALSE|no|NO)
    bare_gc=0
    ;;
  1|true|TRUE|yes|YES)
    bare_gc=1
    ;;
  *)
    printf 'compact: invalid GC_DOLT_COMPACT_BARE_GC=%s (must be 1/true/yes or 0/false/no)\n' \
      "$bare_gc_input" >&2
    exit 2
    ;;
esac

case "$skip_fetch_input" in
  ''|0|false|FALSE|no|NO)
    skip_fetch=0
    ;;
  1|true|TRUE|yes|YES)
    skip_fetch=1
    ;;
  *)
    printf 'compact: invalid GC_DOLT_COMPACT_SKIP_FETCH=%s (must be 1/true/yes or 0/false/no)\n' \
      "$skip_fetch_input" >&2
    exit 2
    ;;
esac

case "$allow_federated_input" in
  ''|0|false|FALSE|no|NO)
    allow_federated=0
    ;;
  1|true|TRUE|yes|YES)
    allow_federated=1
    ;;
  *)
    printf 'compact: invalid GC_DOLT_COMPACT_ALLOW_FEDERATED=%s (must be 1/true/yes or 0/false/no)\n' \
      "$allow_federated_input" >&2
    exit 2
    ;;
esac

if [ "$gc_only" = "1" ] && [ "$bare_gc" = "1" ]; then
  printf 'compact: --gc-only cannot be combined with bare GC (GC_DOLT_COMPACT_BARE_GC) — choose one reclaim mode\n' >&2
  exit 2
fi

case "$threshold_commits" in
  ''|*[!0-9]*)
    printf 'compact: invalid GC_DOLT_COMPACT_THRESHOLD_COMMITS=%s (must be a non-negative integer)\n' \
      "$threshold_commits" >&2
    exit 2
    ;;
esac

case "$call_timeout" in
  ''|*[!0-9]*|0)
    printf 'compact: invalid GC_DOLT_COMPACT_CALL_TIMEOUT_SECS=%s (must be a positive integer)\n' \
      "$call_timeout" >&2
    exit 2
    ;;
esac

case "$push_timeout" in
  ''|*[!0-9]*|0)
    printf 'compact: invalid GC_DOLT_COMPACT_PUSH_TIMEOUT_SECS=%s (must be a positive integer)\n' \
      "$push_timeout" >&2
    exit 2
    ;;
esac

# live_probe_setting NAME VALUE MIN RULE validates a live-probe setting and
# leaves it in live_probe_setting_value without leading zeros, so 08 reads as
# decimal. A value with more than nine digits is refused so the retry
# arithmetic cannot overflow.
live_probe_setting() {
  live_probe_setting_value=$(printf '%s' "$2" | sed 's/^0*//')
  case "$2" in
    ''|*[!0-9]*) live_probe_setting_value=invalid ;;
  esac
  [ -n "$live_probe_setting_value" ] || live_probe_setting_value=0
  if [ "$live_probe_setting_value" = invalid ] || [ "${#live_probe_setting_value}" -gt 9 ] ||
    [ "$live_probe_setting_value" -lt "$3" ]; then
    printf 'compact: invalid %s=%s (%s)\n' "$1" "$2" "$4" >&2
    exit 2
  fi
}

live_probe_setting GC_DOLT_COMPACT_LIVE_PROBE_ATTEMPTS "$live_probe_attempts" 1 "must be a positive integer"
live_probe_attempts="$live_probe_setting_value"
live_probe_setting GC_DOLT_COMPACT_LIVE_PROBE_DELAY_SECS "$live_probe_delay" 0 "must be a non-negative integer"
live_probe_delay="$live_probe_setting_value"

# The live-database probe is a single cheap SELECT, so it gets at most 30s even
# when the per-call ceiling is the GC-sized default. The comparison runs on the
# value without leading zeros and only when it has at most two digits, so a long
# call timeout can never overflow the shell's arithmetic.
live_probe_timeout=30
_live_probe_call_timeout=$(printf '%s' "$call_timeout" | sed 's/^0*//')
if [ -n "$_live_probe_call_timeout" ] && [ "${#_live_probe_call_timeout}" -le 2 ] &&
  [ "$_live_probe_call_timeout" -lt 30 ]; then
  live_probe_timeout="$_live_probe_call_timeout"
fi

case "$GC_DOLT_RIG_LIST_TIMEOUT_SECS" in
  ''|*[!0-9]*|0)
    printf 'compact: invalid GC_DOLT_RIG_LIST_TIMEOUT_SECS=%s (must be a positive integer)\n' \
      "$GC_DOLT_RIG_LIST_TIMEOUT_SECS" >&2
    exit 2
    ;;
esac

case "$pending_push_max_age_secs" in
  ''|*[!0-9]*)
    printf 'compact: invalid GC_DOLT_COMPACT_PENDING_PUSH_MAX_AGE_SECS=%s (must be a non-negative integer)\n' \
      "$pending_push_max_age_secs" >&2
    exit 2
    ;;
esac

case "$compact_renotify_backstop_secs" in
  ''|*[!0-9]*)
    printf 'compact: invalid GC_DOLT_COMPACT_RENOTIFY_BACKSTOP_SECS=%s (must be a non-negative integer)\n' \
      "$compact_renotify_backstop_secs" >&2
    exit 2
    ;;
esac

case "$compact_remote" in
  ''|[A-Za-z0-9_.-]*)
    case "$compact_remote" in
      *[!A-Za-z0-9_.-]*)
        printf 'compact: invalid GC_DOLT_COMPACT_REMOTE=%s\n' "$compact_remote" >&2
        exit 2
        ;;
    esac
    ;;
  *)
    printf 'compact: invalid GC_DOLT_COMPACT_REMOTE=%s\n' "$compact_remote" >&2
    exit 2
    ;;
esac

# Cross-city flock keyed on host:port so concurrent compactions on the
# same Dolt server don't interleave. Compaction holds open transactions
# and a second compactor running concurrently would race on the
# graph-rewrite step.
lock_host=$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]' | sed 's/^\[\(.*\)\]$/\1/')
if compact_dolt_host_is_local "$lock_host"; then
  # Deliberately collapse loopback aliases; over-serializing local endpoints is
  # safer than allowing two compaction jobs to interleave on one local runtime.
  lock_host="127.0.0.1"
fi
lock_key=$(printf '%s-%s' "$lock_host" "$GC_DOLT_PORT" | tr -c 'A-Za-z0-9_.-' '-')
lock_root="/tmp/gc-dolt-compact"
old_umask=$(umask)
umask 077
mkdir -p "$lock_root" || {
  umask "$old_umask"
  printf 'compact: unable to create lock directory %s\n' "$lock_root" >&2
  exit 1
}
umask "$old_umask"
chmod 700 "$lock_root" 2>/dev/null || {
  printf 'compact: unable to secure lock directory %s\n' "$lock_root" >&2
  exit 1
}
lock_path="$lock_root/${lock_key}.lock"
lock_dir="$lock_root/${lock_key}.dir"
lock_pid_path="$lock_dir/pid"
lock_cmd_path="$lock_dir/cmd"
pending_gc_dir="$PACK_STATE_DIR/compact-pending-gc"
pending_push_dir="$PACK_STATE_DIR/compact-pending-push"
pending_push_backup_dir="$PACK_STATE_DIR/compact-pending-push-backup"
quarantine_dir="$PACK_STATE_DIR/compact-quarantine"
# The in-progress marker (ga-xluyfg.3): written and read back before the
# flatten's reset, removed only by the run that wrote it once that run has a
# verdict on record. Its own directory: gc dolt health reads every file in
# compact-quarantine as a quarantine.
in_progress_dir="$PACK_STATE_DIR/compact-in-progress"
compact_in_progress_reason="flatten in progress: the run that wrote this marker has not reached its verdict"
# Version of the flatten proof whose evidence a v2 marker records: 1 is the
# checkpoint, reflog sequence and content proof of ga-xluyfg.2.
compact_proof_version=1
# One JSON line per writer-race defer and per restore after a failed flatten
# (record_compact_decision); the oldest lines go past compact_decisions_max.
compact_decisions_file="$PACK_STATE_DIR/compact-decisions.jsonl"
compact_decisions_max=2000
notify_state_root="$PACK_STATE_DIR/compact-notify-state"

# DB discovery uses rig metadata.json files first (authoritative), with a
# filesystem-scan fallback when gc itself is unavailable.
#
# The rig-list bound must absorb a slow-but-healthy gc on a busy host
# (~16s observed): the fallback scan only sees the city directory, so a
# premature timeout silently drops every external rig database from
# compaction (gascity#2740). The default lives in runtime.sh, shared with
# the health command.
rig_list_timeout="$GC_DOLT_RIG_LIST_TIMEOUT_SECS"
metadata_files() {
  printf '%s\n' "$GC_CITY_PATH/.beads/metadata.json"
  if command -v gc >/dev/null 2>&1; then
    if rig_json=$(run_bounded "$rig_list_timeout" gc rig list --json 2>/dev/null); then
      rig_paths=$(printf '%s\n' "$rig_json" \
        | if command -v jq >/dev/null 2>&1; then
            jq -r '.rigs[].path' 2>/dev/null
          else
            grep '"path"' | sed 's/.*"path": *"//;s/".*//'
          fi) || true
      if [ -n "$rig_paths" ]; then
        printf '%s\n' "$rig_paths" | while IFS= read -r p; do
          [ -n "$p" ] && printf '%s\n' "$p/.beads/metadata.json"
        done
        return
      fi
    else
      rig_status=$?
      if [ "$rig_status" -eq 124 ]; then
        printf 'compact: gc rig list timed out after %ss; falling back to local filesystem metadata scan\n' "$rig_list_timeout" >&2
      else
        printf 'compact: gc rig list failed rc=%s; falling back to local filesystem metadata scan\n' "$rig_status" >&2
      fi
    fi
  fi
  find "$GC_CITY_PATH" \
    \( -path "$GC_CITY_PATH/.gc" -o -path "$GC_CITY_PATH/.git" \) -prune -o \
    -path '*/.beads/metadata.json' -print 2>/dev/null || true
}

metadata_db() {
  meta="$1"
  db=""
  if [ ! -f "$meta" ]; then
    printf '%s\n' "beads"
    return 0
  fi
  if command -v jq >/dev/null 2>&1; then
    db=$(jq -r '.dolt_database // empty' "$meta" 2>/dev/null || true)
  else
    db=$(grep -o '"dolt_database"[[:space:]]*:[[:space:]]*"[^"]*"' "$meta" 2>/dev/null \
      | sed 's/.*: *"//;s/"$//' || true)
  fi
  if [ -z "$db" ]; then
    db="beads"
  fi
  printf '%s\n' "$db"
}

valid_database_name() {
  name="$1"
  case "$name" in
    [A-Za-z0-9_]*)
      case "$name" in
        *[!A-Za-z0-9_-]*) return 1 ;;
        *) return 0 ;;
      esac
      ;;
    *) return 1 ;;
  esac
}

valid_table_name() {
  valid_database_name "$1"
}

valid_remote_name() {
  remote_candidate="$1"
  case "$remote_candidate" in
    [A-Za-z0-9_.-]*)
      case "$remote_candidate" in
        *[!A-Za-z0-9_.-]*) return 1 ;;
        *) return 0 ;;
      esac
      ;;
    *) return 1 ;;
  esac
}

valid_branch_name() {
  branch_candidate="$1"
  case "$branch_candidate" in
    -*|.*|*..*|*@{*) return 1 ;;
    [A-Za-z0-9_.-]*)
      case "$branch_candidate" in
        *[!A-Za-z0-9_./-]*) return 1 ;;
        *) return 0 ;;
      esac
      ;;
    *) return 1 ;;
  esac
}

# preflight_evidence_ref DB — Dolt branch that keeps the pre-flight HEAD
# reachable across flatten + auto-GC. Name is ASCII-safe: valid_database_name
# already rejects anything outside [A-Za-z0-9_-].
preflight_evidence_ref() {
  _pe_db="$1"
  valid_database_name "$_pe_db" || return 1
  printf '__gc_compact_preflight_%s' "$_pe_db"
}

# pin_preflight_evidence DB HEAD — force-create the evidence branch at HEAD
# before flatten. Fail closed: flattening without a pin is how the preflight
# commit becomes unreviewable.
pin_preflight_evidence() {
  _pe_db="$1"
  _pe_head="$2"
  case "$_pe_head" in
    ''|*[!A-Za-z0-9]*)
      printf 'compact: db=%s preflight HEAD %s is not a pin-able commit id — aborting before flatten\n' \
        "$_pe_db" "${_pe_head:-<empty>}" >&2
      return 1
      ;;
  esac
  flatten_preflight_ref=$(preflight_evidence_ref "$_pe_db") || {
    printf 'compact: db=%s cannot derive preflight evidence branch name — aborting before flatten\n' \
      "$_pe_db" >&2
    return 1
  }
  valid_branch_name "$flatten_preflight_ref" || {
    printf 'compact: db=%s preflight evidence branch %s is not a valid branch name — aborting before flatten\n' \
      "$_pe_db" "$flatten_preflight_ref" >&2
    flatten_preflight_ref=""
    return 1
  }
  _pe_err=$(mktemp)
  if ! dolt_query "$_pe_db" \
    "CALL DOLT_BRANCH('-f', '$flatten_preflight_ref', '$_pe_head')" \
    >/dev/null 2>"$_pe_err"; then
    printf 'compact: db=%s failed to pin preflight HEAD=%s at branch %s — aborting before flatten so evidence stays reachable\n' \
      "$_pe_db" "$_pe_head" "$flatten_preflight_ref" >&2
    emit_error_file "$_pe_db" "$_pe_err"
    rm -f "$_pe_err"
    flatten_preflight_ref=""
    return 1
  fi
  rm -f "$_pe_err"
  printf 'compact: db=%s pinned preflight HEAD=%s at branch %s so flatten cannot GC the evidence commit\n' \
    "$_pe_db" "$_pe_head" "$flatten_preflight_ref"
  return 0
}

# unpin_preflight_evidence DB — drop the evidence branch once preservation is
# proven (post-flatten integrity passed, or a quarantine auto-clear proved it),
# ahead of full GC so GC can reclaim the orphaned graph. Best-effort: a missing
# branch must not fail the compact run.
unpin_preflight_evidence() {
  _ue_db="$1"
  _ue_ref=$(preflight_evidence_ref "$_ue_db") || return 0
  valid_branch_name "$_ue_ref" || return 0
  _ue_err=$(mktemp)
  dolt_query "$_ue_db" "CALL DOLT_BRANCH('-D', '$_ue_ref')" \
    >/dev/null 2>"$_ue_err" || true
  rm -f "$_ue_err"
  return 0
}

refspec_env_value() {
  db="$1"
  valid_database_name "$db" || return 1
  key=$(printf '%s' "$db" | tr 'a-z-' 'A-Z_')
  case "$key" in
    *[!A-Z0-9_]*) return 0 ;;
  esac
  eval "printf '%s' \"\${GC_DOLT_REFSPEC_$key:-}\""
}

refspec_parts() {
  rs="$1"
  case "$rs" in
    *:*)
      local_branch=${rs%%:*}
      remote_branch=${rs#*:}
      ;;
    *)
      local_branch="$rs"
      remote_branch="$rs"
      ;;
  esac
  [ -z "$local_branch" ] && return 1
  [ -z "$remote_branch" ] && return 1
  valid_branch_name "$local_branch" || return 1
  valid_branch_name "$remote_branch" || return 1
  printf '%s\n%s\n' "$local_branch" "$remote_branch"
}

warn_refspec_fallback() {
  printf 'compact: db=%s WARN: active branch unresolved; falling back to main\n' "$1" >&2
}

is_system_database() {
  system_candidate=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')
  case "$system_candidate" in
    information_schema|mysql|dolt_cluster|performance_schema|sys|__gc_probe) return 0 ;;
    *) return 1 ;;
  esac
}

emit_database_name() {
  db="$1"
  if ! valid_database_name "$db"; then
    printf 'compact: db=%s invalid database name — skip\n' "$db" >&2
    return 0
  fi
  if is_system_database "$db"; then
    printf 'compact: db=%s system database — skip\n' "$db" >&2
    return 0
  fi
  printf '%s\n' "$db"
}

# Scope endpoints. Discovery collects a database name from every scope's
# metadata.json, but this run compacts exactly one server: $host:$GC_DOLT_PORT.
# A rig pinned to another Dolt endpoint (`gc rig set-endpoint --external` or
# --self, [[rigs]] dolt_host/dolt_port, or bd's own binding to a remote host)
# keeps its database there, not here. Asking this server for it fails with
# Error 1049, and a same-named database this server does hold is not that
# rig's store. Such scopes are skipped, as a non-local GC_DOLT_HOST skips the
# whole run: gc never compacts a server it does not manage. The test below is
# compact's own approximation of the endpoint policy that `gc dolt cleanup`
# (rigSharesResolvedDoltServer in cmd/gc) and
# contract.ResolveDoltConnectionTarget apply, not the same rule;
# scope_pinned_endpoint lists where it differs. See gascity#7994.

# compact_unknown_endpoint stands in for the endpoint of a scope whose
# config.yaml cannot be read.
compact_unknown_endpoint='<unknown>'

# compact_same_dolt_host A B — succeed when A and B name the same Dolt host:
# both loopback or unspecified spellings, or equal ignoring case.
compact_same_dolt_host() {
  if compact_dolt_host_is_local "$1" && compact_dolt_host_is_local "$2"; then
    return 0
  fi
  [ "$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')" = "$(printf '%s' "$2" | tr '[:upper:]' '[:lower:]')" ]
}

# scope_pinned_endpoint META — print the endpoint of the Dolt server that the
# scope owning META is pinned to, when that server is not this run's target.
# Print nothing when the scope follows the city endpoint. The evidence:
#   1. gc's pin, gc.endpoint_origin=explicit in config.yaml: its dolt.socket,
#      or dolt.host (default 127.0.0.1) and dolt.port. The pin names this
#      target only when the port matches and the host is the same.
#   2. No gc.endpoint_origin, so gc never claimed the scope: a legacy
#      config.yaml dolt.socket or dolt.host, else bd's dolt_server_host
#      binding in metadata.json. A loopback host follows the city on any port,
#      since it may be a stale copy of gc's own server. Any other host counts
#      unless it is the target's host with the target's port or no port.
# A socket always counts: this run reaches its target over TCP and cannot
# tell which server owns a socket. Every other origin follows the city
# endpoint, and so does the city's scope.
# A config.yaml that cannot be read leaves the endpoint unknown: warn and
# print $compact_unknown_endpoint, so the scope is skipped like a pinned one
# rather than risk compacting a same-named copy, and set -e does not end the
# whole run on one rig's file.
#
# The Go side draws these lines differently. `gc dolt cleanup` compares only
# the resolved port, where this also compares hosts. The resolver treats a
# loopback legacy host on another port as an explicit pin and honors bd's
# binding to one, where this lets both follow. It lets a legacy socket that
# mirrors a city_canonical city's own socket follow the city, where this
# skips every socket. It also reads dolt_mode and sends a proxied-server
# scope to the server bd's sidecar names; compact reads neither, so such a
# scope follows the city here unless it carries a pin (help.md lists it among
# the shapes compact does not yet recognize). bindingNamesForeignServer
# ignores a bd binding's port, where this also skips the target's host on
# another port.
scope_pinned_endpoint() {
  _spe_scope=$(dirname "$(dirname "$1")")
  [ "$_spe_scope" = "$GC_CITY_PATH" ] && return 0
  _spe_cfg="$(dirname "$1")/config.yaml"
  if ! _spe_origin=$(beads_config_value "$_spe_cfg" gc.endpoint_origin); then
    printf 'compact: scope=%s WARN: cannot read %s, so its Dolt endpoint is unknown\n' \
      "$_spe_scope" "$_spe_cfg" >&2
    printf '%s\n' "$compact_unknown_endpoint"
    return 0
  fi
  case "$_spe_origin" in
    explicit|'') ;;
    *) return 0 ;;
  esac
  _spe_socket=$(beads_config_value "$_spe_cfg" dolt.socket)
  if [ -n "$_spe_socket" ]; then
    printf 'unix:%s\n' "$_spe_socket"
    return 0
  fi
  _spe_host=$(beads_config_value "$_spe_cfg" dolt.host)
  _spe_port=$(beads_config_value "$_spe_cfg" dolt.port)
  if [ "$_spe_origin" = explicit ]; then
    [ -n "$_spe_host" ] || _spe_host="127.0.0.1"
    if [ "$_spe_port" = "$GC_DOLT_PORT" ] && compact_same_dolt_host "$_spe_host" "$host"; then
      return 0
    fi
  else
    if [ -z "$_spe_host" ]; then
      _spe_host=$(read_runtime_state_string "$1" dolt_server_host)
      _spe_port=$(read_runtime_state_number "$1" dolt_server_port)
    fi
    [ -n "$_spe_host" ] || return 0
    compact_dolt_host_is_local "$_spe_host" && return 0
    if compact_same_dolt_host "$_spe_host" "$host"; then
      case "$_spe_port" in
        ''|"$GC_DOLT_PORT") return 0 ;;
      esac
    fi
  fi
  printf '%s:%s\n' "$_spe_host" "${_spe_port:-<unset>}"
  return 0
}

# compact_endpoint_doubt ENDPOINT — print why ENDPOINT, a pinned endpoint as
# scope_pinned_endpoint prints it, may still lead to this run's target: a
# socket may be this server's, and another port on this run's host may be a
# stale record of it. Print nothing when ENDPOINT names another host.
compact_endpoint_doubt() {
  case "$1" in
    unix:*)
      printf 'a Unix socket that may belong to this server\n'
      return 0
      ;;
  esac
  if compact_same_dolt_host "${1%:*}" "$host"; then
    printf 'another port on this host and may be stale\n'
  fi
  return 0
}

# emit_scope_database_name META DB — emit DB unless the scope owning META is
# pinned to another Dolt endpoint or its endpoint is unknown. Such a scope is
# logged and its claim on the name recorded, so the server-side passes can
# tell its same-named copy apart from a database this server owns.
emit_scope_database_name() {
  _esd_endpoint=$(scope_pinned_endpoint "$1")
  if [ -z "$_esd_endpoint" ]; then
    if valid_database_name "$2"; then
      case "$compact_target_dbs" in
        *" $2 "*) ;;
        *) compact_target_dbs="$compact_target_dbs$2 " ;;
      esac
    fi
    emit_database_name "$2"
    return 0
  fi
  _esd_scope=$(dirname "$(dirname "$1")")
  if [ "$_esd_endpoint" = "$compact_unknown_endpoint" ]; then
    printf 'compact: db=%s scope=%s has an unknown Dolt endpoint, which may not be this compaction target %s:%s — skip\n' \
      "$2" "$_esd_scope" "$host" "$GC_DOLT_PORT" >&2
  else
    printf 'compact: db=%s scope=%s is pinned to Dolt endpoint %s, not this compaction target %s:%s — skip\n' \
      "$2" "$_esd_scope" "$_esd_endpoint" "$host" "$GC_DOLT_PORT" >&2
  fi
  valid_database_name "$2" || return 0
  compact_pinned_dbs="$compact_pinned_dbs$2$compact_tab$_esd_scope$compact_tab$_esd_endpoint
"
}

# emit_server_database_name DB [PATH] — emit a database this server holds (a
# data-dir entry at PATH) or one named by --only-db, unless only pinned or
# unknown-endpoint scopes claim its name. Then it is not, or may not be, their
# store: warn and skip it. A scope pinned to a socket, or to another port on
# this host, may still keep its live store here: the socket may be this
# server's, and the port may be stale, as bd's binding is once gc's server
# restarts on a new one. Then the warning says to check before dropping the
# database rather than calling it a copy.
emit_server_database_name() {
  case "$compact_target_dbs" in
    *" $1 "*)
      emit_database_name "$1"
      return 0
      ;;
  esac
  _esn_claim=$(printf '%s' "$compact_pinned_dbs" | awk -F '\t' -v db="$1" '$1 == db { print $2 "\t" $3; exit }')
  if [ -z "$_esn_claim" ]; then
    emit_database_name "$1"
    return 0
  fi
  _esn_scope=${_esn_claim%%"$compact_tab"*}
  _esn_endpoint=${_esn_claim#*"$compact_tab"}
  if [ "$_esn_endpoint" = "$compact_unknown_endpoint" ]; then
    if [ -n "${2:-}" ]; then
      printf 'compact: db=%s WARN: %s on this server may not be the store of scope=%s, whose Dolt endpoint is unknown — skip until its config.yaml can be read\n' \
        "$1" "$2" "$_esn_scope" >&2
    else
      printf 'compact: db=%s WARN: requested by name, but it is the database of scope=%s, whose Dolt endpoint is unknown — skip until its config.yaml can be read\n' \
        "$1" "$_esn_scope" >&2
    fi
    return 0
  fi
  _esn_doubt=$(compact_endpoint_doubt "$_esn_endpoint")
  if [ -n "$_esn_doubt" ]; then
    if [ -n "${2:-}" ]; then
      printf 'compact: db=%s WARN: %s on this server may still be the live store of scope=%s, whose Dolt endpoint %s is %s — skip; check which server the scope uses before you drop it\n' \
        "$1" "$2" "$_esn_scope" "$_esn_endpoint" "$_esn_doubt" >&2
    else
      printf 'compact: db=%s WARN: requested by name, but it is the database of scope=%s, whose Dolt endpoint %s is %s; this server, %s:%s, may still hold its live store — skip; check which server the scope uses first\n' \
        "$1" "$_esn_scope" "$_esn_endpoint" "$_esn_doubt" "$host" "$GC_DOLT_PORT" >&2
    fi
    return 0
  fi
  if [ -n "${2:-}" ]; then
    printf 'compact: db=%s WARN: %s on this server is not the store of scope=%s, which is pinned to Dolt endpoint %s — skip; drop or archive the copy if it is stale\n' \
      "$1" "$2" "$_esn_scope" "$_esn_endpoint" >&2
  else
    printf 'compact: db=%s WARN: requested by name, but it is the database of scope=%s, which is pinned to Dolt endpoint %s; gc compacts only %s:%s — skip\n' \
      "$1" "$_esn_scope" "$_esn_endpoint" "$host" "$GC_DOLT_PORT" >&2
  fi
}

discover_database_names() {
  compact_target_dbs=" "
  compact_pinned_dbs=""
  compact_tab=$(printf '\t')
  while IFS= read -r meta; do
    [ -n "$meta" ] || continue
    db=$(metadata_db "$meta")
    emit_scope_database_name "$meta" "$db"
  done < "$_meta_tmp"

  if [ -d "$DOLT_DATA_DIR" ]; then
    for d in "$DOLT_DATA_DIR"/*/; do
      [ -d "$d/.dolt" ] || continue
      db=${d%/}
      db=${db##*/}
      is_system_database "$db" && continue
      emit_server_database_name "$db" "${d%/}"
    done
  fi

  if [ -n "$only_dbs" ]; then
    printf '%s\n' "$only_dbs" | tr ',' '\n' | while IFS= read -r db; do
      db=$(printf '%s' "$db" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
      [ -n "$db" ] || continue
      emit_server_database_name "$db"
    done
  fi
}

# dolt_query — wrapper that runs a single SQL statement against the
# managed server with the configured port/host/user. Honors the
# per-call timeout. Output is the raw -r result-format-tsv body.
dolt_query() {
  db="$1"
  query="$2"
  dolt_query_bounded "$call_timeout" "$db" "$query"
}

# dolt_query_bounded TIMEOUT DB QUERY runs QUERY like dolt_query under its own
# per-call TIMEOUT, without touching the caller's db/query globals.
dolt_query_bounded() {
  export DOLT_CLI_PASSWORD="${GC_DOLT_PASSWORD:-}"
  run_bounded "$1" \
    dolt --host "$host" --port "$GC_DOLT_PORT" \
    --user "$GC_DOLT_USER" --no-tls \
    --use-db "$2" \
    sql -r tabular -q "$3"
}

emit_error_file() {
  db="$1"
  err_file="$2"
  [ -s "$err_file" ] || return 0
  while IFS= read -r err_line; do
    printf 'compact: db=%s %s\n' "$db" "$err_line" >&2
  done < "$err_file"
}

query_single_cell() {
  db="$1"
  failure_message="$2"
  query="$3"
  out_tmp=$(mktemp)
  err_tmp=$(mktemp)
  if ! dolt_query "$db" "$query" > "$out_tmp" 2>"$err_tmp"; then
    printf 'compact: db=%s %s\n' "$db" "$failure_message" >&2
    emit_error_file "$db" "$err_tmp"
    rm -f "$out_tmp" "$err_tmp"
    return 1
  fi
  awk 'NR==4 {gsub(/[| ]/, ""); print; exit}' "$out_tmp"
  rm -f "$out_tmp" "$err_tmp"
}

resolve_refspec_sql() {
  db="$1"
  if ! valid_database_name "$db"; then
    printf 'compact: db=%s invalid database name — fail\n' "$db" >&2
    return 1
  fi

  active=$(query_single_cell "$db" "active branch probe failed" "SELECT active_branch()" 2>/dev/null || true)
  active_resolved=0
  if [ -n "$active" ] && valid_branch_name "$active"; then
    active_resolved=1
  fi

  override=$(refspec_env_value "$db") || return 1
  if [ -n "$override" ]; then
    parts=$(refspec_parts "$override") || {
      printf 'compact: db=%s invalid refspec override=%s\n' "$db" "$override" >&2
      return 1
    }
    local_branch=$(printf '%s\n' "$parts" | sed -n '1p')
    if [ "$active_resolved" != "1" ]; then
      printf 'compact: db=%s refspec override requires resolved active branch — fail\n' "$db" >&2
      return 1
    fi
    if [ "$local_branch" != "$active" ]; then
      printf 'compact: db=%s refspec override local branch=%s does not match active branch=%s — fail\n' \
        "$db" "$local_branch" "$active" >&2
      return 1
    fi
    printf '%s\n' "$parts"
    return 0
  fi

  if [ "$active_resolved" = "1" ]; then
    printf '%s\n%s\n' "$active" "$active"
    return 0
  fi

  warn_refspec_fallback "$db"
  printf 'main\nmain\n'
}

# commit_count — count of commits reachable from the current branch. Bounded scan
# (LIMIT 200000) so a runaway DB doesn't tie up the connection.
commit_count() {
  db="$1"
  query_single_cell "$db" "commit count probe failed" \
    "SELECT COUNT(*) FROM (SELECT 1 FROM dolt_log LIMIT 200000) AS t"
}

# root_commit — the parentless commit reachable from the current branch. Chosen
# by ancestry, never by commit date: dates are author-supplied and can be
# skewed (#5958), so the date-earliest commit need not be the root. With
# several parentless ancestors (unrelated histories merged in), the
# date-earliest of them is returned, but resolve_compact_base (root_count)
# never stamps the watermark at root in that case — it stamps HEAD.
root_commit() {
  db="$1"
  query_single_cell "$db" "root commit probe failed" \
    "SELECT l.commit_hash FROM dolt_log l JOIN dolt_commit_ancestors a ON a.commit_hash = l.commit_hash WHERE a.parent_hash IS NULL ORDER BY l.date ASC LIMIT 1"
}

# root_count — number of parentless commits reachable from the current branch.
# More than one means unrelated histories were merged in; resolve_compact_base
# then stamps the watermark at HEAD rather than trusting any single root.
root_count() {
  db="$1"
  query_single_cell "$db" "root count probe failed" \
    "SELECT COUNT(*) FROM dolt_log l JOIN dolt_commit_ancestors a ON a.commit_hash = l.commit_hash WHERE a.parent_hash IS NULL"
}

# head_commit — the current branch HEAD. Resolved by ref, never by commit date:
# a future-dated commit (clock skew) would otherwise masquerade as HEAD and
# misplace the gc-compact-base watermark and the HEAD-stability checks (#5958).
head_commit() {
  db="$1"
  query_single_cell "$db" "HEAD commit probe failed" \
    "SELECT HASHOF('HEAD')"
}

# user_tables — emit one user-table name per line (excludes dolt_*
# system tables and information_schema views).
user_tables() {
  db="$1"
  out_tmp=$(mktemp)
  err_tmp=$(mktemp)
  if ! dolt_query "$db" \
    "SELECT table_name FROM information_schema.tables WHERE table_schema = '$db' AND table_type = 'BASE TABLE' AND table_name NOT LIKE 'dolt\\_%' ESCAPE '\\\\' ORDER BY table_name" \
    > "$out_tmp" 2>"$err_tmp"; then
    printf 'compact: db=%s table list probe failed\n' "$db" >&2
    emit_error_file "$db" "$err_tmp"
    rm -f "$out_tmp" "$err_tmp"
    return 1
  fi
  awk 'NR>=4 && /^\|/ {gsub(/^\| | \|$/, ""); gsub(/ /, ""); if ($0 != "") print}' "$out_tmp"
  rm -f "$out_tmp" "$err_tmp"
}

# committed_tables — emit one table name per line for the tables present in
# the committed root at <at_head>. Tables visible in information_schema but
# absent from the committed root (dolt_ignore'd working-set-only tables such
# as bd's wisp tier, or not-yet-committed new tables) churn freely under
# concurrent writers, and the dolt_ignore'd ones cannot be staged by the
# flatten's -Am at all — so flatten integrity verification must be scoped to
# this set, not to all user tables. A non-ignored table absent from the
# committed root IS first-committed by the -Am; it stays out of the per-table
# checks, and db_root_drift_within_verified_tables accounts for it instead.
committed_tables() {
  db="$1"
  at_head="$2"
  out_tmp=$(mktemp)
  err_tmp=$(mktemp)
  if ! dolt_query "$db" "SHOW TABLES AS OF '$at_head'" \
    > "$out_tmp" 2>"$err_tmp"; then
    printf 'compact: db=%s committed table list probe failed at head=%s\n' "$db" "$at_head" >&2
    emit_error_file "$db" "$err_tmp"
    rm -f "$out_tmp" "$err_tmp"
    return 1
  fi
  awk 'NR>=4 && /^\|/ {gsub(/^\| | \|$/, ""); gsub(/ /, ""); if ($0 != "") print}' "$out_tmp"
  rm -f "$out_tmp" "$err_tmp"
}

# dolt_ignore_patterns — emit one pattern per line from dolt_ignore WHERE ignored=1.
# Fails open (returns 0 with empty output) when dolt_ignore does not exist or the
# query fails: older stores and bare servers may lack this table. The ignored=1
# filter matches only explicit ignore entries; negative entries (ignored=0) that
# un-ignore sub-patterns of a broader glob are deliberately excluded.
dolt_ignore_patterns() {
  db="$1"
  out_tmp=$(mktemp)
  err_tmp=$(mktemp)
  if ! dolt_query "$db" \
    "SELECT pattern FROM dolt_ignore WHERE ignored = 1" \
    > "$out_tmp" 2>"$err_tmp"; then
    rm -f "$out_tmp" "$err_tmp"
    return 0
  fi
  awk 'NR>=4 && /^\|/ {gsub(/^\| | \|$/, ""); gsub(/ /, ""); if ($0 != "") print}' "$out_tmp"
  rm -f "$out_tmp" "$err_tmp"
}

# version_dirty_dolt_ignore — commit a dirty dolt_ignore before the flatten.
# gc's read-only health probe registers its probe table in dolt_ignore, which
# leaves an uncommitted dolt_ignore row on every database it touches. The
# flatten's -Am commits a dirty dolt_ignore like any other tracked table, so
# the committed root drifts on a table no per-table check covers and the run
# hard-quarantines (the daa 2026-08-04 incident class, one table removed).
# Versioning it in its own commit first keeps the flatten's diff confined to
# tables the verification set knows about. Always returns 0: this is an
# optimization pass and must never block the flatten. Callers must run it
# before capturing the pre-flight HEAD, since the commit moves HEAD.
version_dirty_dolt_ignore() {
  db="$1"
  ignore_dirty=$(query_single_cell "$db" "dolt_ignore status probe failed" \
    "SELECT COUNT(*) FROM dolt_status WHERE table_name = 'dolt_ignore'" || true)
  # A failed or non-numeric probe fails safe but not free: dolt_ignore is
  # outside user_tables, so one left dirty for the -Am to first-commit lands in
  # the drift proof's "outside verified set" branch — quarantine, not defer.
  case "$ignore_dirty" in
    ''|*[!0-9]*) return 0 ;;
  esac
  [ "$ignore_dirty" -gt 0 ] || return 0
  ignore_err_tmp=$(mktemp)
  ignore_rc=0
  dolt_query "$db" "CALL DOLT_ADD('dolt_ignore')" >/dev/null 2>"$ignore_err_tmp" || ignore_rc=$?
  if [ "$ignore_rc" -ne 0 ]; then
    printf 'compact: db=%s WARN: staging dirty dolt_ignore failed rc=%s — flattening anyway\n' \
      "$db" "$ignore_rc" >&2
    emit_error_file "$db" "$ignore_err_tmp"
    rm -f "$ignore_err_tmp"
    return 0
  fi
  rm -f "$ignore_err_tmp"
  # DOLT_COMMIT fails with "nothing to commit" when the add staged nothing, so
  # confirm the staged row before issuing the targeted commit.
  ignore_staged=$(query_single_cell "$db" "dolt_ignore staged status probe failed" \
    "SELECT COUNT(*) FROM dolt_status WHERE table_name = 'dolt_ignore' AND staged = 1" || true)
  [ "$ignore_staged" = "1" ] || return 0
  ignore_err_tmp=$(mktemp)
  ignore_rc=0
  dolt_query "$db" "CALL DOLT_COMMIT('-m', 'compaction: version dolt_ignore')" \
    >/dev/null 2>"$ignore_err_tmp" || ignore_rc=$?
  if [ "$ignore_rc" -ne 0 ]; then
    printf 'compact: db=%s WARN: committing dirty dolt_ignore failed rc=%s — flattening anyway\n' \
      "$db" "$ignore_rc" >&2
    emit_error_file "$db" "$ignore_err_tmp"
    rm -f "$ignore_err_tmp"
    return 0
  fi
  rm -f "$ignore_err_tmp"
  printf 'compact: db=%s versioned dirty dolt_ignore before flatten\n' "$db"
  return 0
}

# revision_db DB [COMMIT] — the database name a probe reads: DB itself (the
# live working set), or the read-only revision database DB/COMMIT, whose
# tables and HEAD are that commit's and cannot move under a later writer.
revision_db() {
  if [ -n "${2:-}" ]; then
    printf '%s/%s\n' "$1" "$2"
  else
    printf '%s\n' "$1"
  fi
}

# row_count DB TABLE [COMMIT] — COUNT(*) for one table, live or as of COMMIT.
# Returns "" on error.
row_count() {
  db="$1"
  table="$2"
  query_single_cell "$(revision_db "$db" "${3:-}")" "row count probe failed for table=$table" \
    "SELECT COUNT(*) FROM \`$table\`"
}

# table_value_hash DB TABLE [COMMIT] — DOLT_HASHOF_TABLE, live or as of COMMIT.
table_value_hash() {
  db="$1"
  table="$2"
  query_single_cell "$(revision_db "$db" "${3:-}")" "table value hash probe failed for table=$table" \
    "SELECT DOLT_HASHOF_TABLE('$table')"
}

# db_value_hash DB [COMMIT] — database value hash of HEAD, or of COMMIT (in the
# revision database DB/COMMIT, HEAD is COMMIT).
db_value_hash() {
  db="$1"
  # Pinned to the committed root: the bare working-set hash also covers
  # dolt_ignore'd tables, whose concurrent churn drifts it with no HEAD
  # movement — a guaranteed false quarantine on a busy db. The flatten only
  # rewrites committed history, so the committed root is the surface whose
  # preservation this hash must prove.
  query_single_cell "$(revision_db "$db" "${2:-}")" "database value hash probe failed" \
    "SELECT DOLT_HASHOF_DB('HEAD')"
}

remote_count() {
  db="$1"
  query_single_cell "$db" "remote count probe failed" \
    "SELECT COUNT(*) FROM dolt_remotes"
}

remote_exists() {
  db="$1"
  remote="$2"
  query_single_cell "$db" "remote existence probe failed" \
    "SELECT COUNT(*) FROM dolt_remotes WHERE name = '$remote'"
}

single_remote_name() {
  db="$1"
  query_single_cell "$db" "remote probe failed" \
    "SELECT name FROM dolt_remotes ORDER BY name LIMIT 1"
}

# list_remotes emits one "name<TAB>url" line per configured remote, sorted by
# name. The only current consumer is backup_remotes' scheme filter.
list_remotes() {
  db="$1"
  out_tmp=$(mktemp)
  err_tmp=$(mktemp)
  if ! dolt_query "$db" "SELECT name, url FROM dolt_remotes ORDER BY name" > "$out_tmp" 2>"$err_tmp"; then
    printf 'compact: db=%s remote listing probe failed\n' "$db" >&2
    emit_error_file "$db" "$err_tmp"
    rm -f "$out_tmp" "$err_tmp"
    return 1
  fi
  awk 'NR>2 && /^\|/ {
    line=$0
    gsub(/^\| */, "", line)
    gsub(/ *\|$/, "", line)
    n=split(line, parts, /[ \t]*\|[ \t]*/)
    if (n>=2) print parts[1] "\t" parts[2]
  }' "$out_tmp"
  rm -f "$out_tmp" "$err_tmp"
}

select_remote() {
  db="$1"

  if [ -n "$compact_remote" ]; then
    exists=$(remote_exists "$db" "$compact_remote") || return 1
    if [ "$exists" != "1" ]; then
      printf 'compact: db=%s configured remote=%s not found — fail\n' \
        "$db" "$compact_remote" >&2
      return 1
    fi
    printf '%s\n' "$compact_remote"
    return 0
  fi

  count=$(remote_count "$db") || return 1
  case "$count" in
    ''|*[!0-9]*)
      printf 'compact: db=%s remote count probe returned invalid value=%s\n' \
        "$db" "$count" >&2
      return 1
      ;;
  esac

  if [ "$count" -eq 0 ]; then
    printf '\n'
    return 0
  fi
  if [ "$count" -eq 1 ]; then
    single_remote_name "$db"
    return $?
  fi

  origin_exists=$(remote_exists "$db" "origin") || return 1
  if [ "$origin_exists" = "1" ]; then
    printf 'origin\n'
    return 0
  fi
  printf 'compact: db=%s multiple remotes found without origin; set GC_DOLT_COMPACT_REMOTE — fail\n' \
    "$db" >&2
  return 1
}

# backup_remotes emits the name of every configured remote that is a local
# file:// path other than the authoritative remote — the set that
# reconcile_backup_remotes fetches and pushes alongside the authoritative
# push. Never matches by literal remote name; a remote qualifies purely by
# scheme and by not being the authoritative pick.
backup_remotes() {
  db="$1"
  authoritative="$2"
  remotes_tmp=$(mktemp)
  if ! list_remotes "$db" > "$remotes_tmp"; then
    rm -f "$remotes_tmp"
    return 1
  fi
  while read -r name url; do
    [ -n "$name" ] || continue
    [ "$name" = "$authoritative" ] && continue
    case "$url" in
      file://*)
        printf '%s\n' "$name"
        ;;
    esac
  done < "$remotes_tmp"
  rm -f "$remotes_tmp"
}

fetch_remote() {
  db="$1"
  remote="$2"
  remote_ident=$(remote_identity_sql_args "$db" "$remote") || return 1
  dolt_query "$db" "CALL DOLT_FETCH(${remote_ident}'$remote')"
}

# skip_fetch_for_db reports whether CALL DOLT_FETCH must be bypassed for the
# given database. True when the global GC_DOLT_COMPACT_SKIP_FETCH opt-out is set
# or when <db> appears in the GC_DOLT_COMPACT_SKIP_FETCH_DBS allowlist. The
# fetch crashes the managed dolt server for uncredentialed remotes (issue
# #2361), so this opt-out keeps one misconfigured remote from cascading.
skip_fetch_for_db() {
  db="$1"
  if [ "$skip_fetch" = "1" ]; then
    return 0
  fi
  if [ -n "$skip_fetch_dbs" ]; then
    case ",$skip_fetch_dbs," in
      *,"$db",*)
        return 0
        ;;
    esac
  fi
  return 1
}

remote_branch_head() {
  db="$1"
  remote="$2"
  branch="$3"
  valid_branch_name "$branch" || return 1
  query_single_cell "$db" "remote HEAD probe failed" \
    "SELECT hash FROM dolt_remote_branches WHERE name = 'remotes/$remote/$branch'"
}

commit_exists_in_local_log() {
  db="$1"
  hash="$2"
  query_single_cell "$db" "remote ancestry probe failed" \
    "SELECT COUNT(*) FROM dolt_log WHERE commit_hash = '$hash'"
}

push_remote_refspec() {
  db="$1"
  remote="$2"
  local_branch="$3"
  remote_branch="$4"
  if [ "$local_branch" = "$remote_branch" ]; then
    refspec_arg="$local_branch"
  else
    refspec_arg="$local_branch:$remote_branch"
  fi
  remote_ident=$(remote_identity_sql_args "$db" "$remote") || return 1
  export DOLT_CLI_PASSWORD="${GC_DOLT_PASSWORD:-}"
  run_bounded "$push_timeout" \
    dolt --host "$host" --port "$GC_DOLT_PORT" \
    --user "$GC_DOLT_USER" --no-tls \
    --use-db "$db" \
    sql -r tabular -q "CALL DOLT_PUSH(${remote_ident}'--force', '--set-upstream', '$remote', '$refspec_arg')"
}

# preflight_counts — write "<table> <count> <value-hash>" lines for the user
# tables present in the committed root at <at_head>. Two categories are excluded:
#
# 1. Tables absent from the committed root (dolt_ignore'd working-set-only tables,
#    not-yet-committed new tables): their concurrent churn is indistinguishable
#    from the gain+drift corruption signal, and the Option A DOLT_DIFF
#    preservation probe structurally fails on a table that exists in no commit —
#    a guaranteed false quarantine. The flatten cannot stage a dolt_ignore'd
#    table at all; a non-ignored one it DOES first-commit, which is why the
#    committed-root drift proof re-admits this category with an added-only
#    content diff (db_root_drift_within_verified_tables).
#
# 2. Tables present in the committed root that are dolt_ignore'd (#3541): a
#    force-healed store (dolt#11131) can inline a dolt_ignore'd table into HEAD
#    via DOLT_ADD('--force',...)+commit, so SHOW TABLES AS OF HEAD returns it.
#    But -Am still cannot stage dolt_ignore'd tables, so their live count/hash
#    drifts freely under concurrent writers and would false-quarantine identically
#    to category 1. Querying dolt_ignore and removing matching tables from the
#    committed-root set catches this case before the per-table verification loop.
#
# Excluded names are recorded in preflight_excluded_tables so verify_counts can
# skip them in the post-flatten table-list comparison symmetrically.
preflight_counts() {
  db="$1"
  out="$2"
  at_head="$3"
  tables_tmp=$(mktemp)
  : > "$out"
  preflight_excluded_tables=""
  # Reset unconditionally, not inside the dolt_ignore branch below: compaction
  # walks every database in one shell process, so a database with no
  # dolt_ignore patterns would otherwise inherit the previous database's list.
  # db_root_drift_within_verified_tables reads this to admit drift, so a stale
  # value would admit it for the wrong database.
  preflight_dolt_ignored_tables=""
  if ! user_tables "$db" > "$tables_tmp"; then
    rm -f "$tables_tmp"
    return 1
  fi
  committed_tmp=$(mktemp)
  if ! committed_tables "$db" "$at_head" > "$committed_tmp"; then
    rm -f "$tables_tmp" "$committed_tmp"
    return 1
  fi
  # Remove dolt_ignore'd tables from the committed-root set even if they appear
  # in HEAD (see category 2 in the function comment above for why).
  ignored_patterns_tmp=$(mktemp)
  dolt_ignore_patterns "$db" > "$ignored_patterns_tmp" || true
  if [ -s "$ignored_patterns_tmp" ]; then
    filtered_committed_tmp=$(mktemp)
    while IFS= read -r ct; do
      [ -n "$ct" ] || continue
      ct_matched=0
      while IFS= read -r pat; do
        [ -n "$pat" ] || continue
        case "$ct" in
          $pat) ct_matched=1; break ;;
        esac
      done < "$ignored_patterns_tmp"
      if [ "$ct_matched" = "1" ]; then
        preflight_dolt_ignored_tables="$preflight_dolt_ignored_tables $ct"
      else
        printf '%s\n' "$ct" >> "$filtered_committed_tmp"
      fi
    done < "$committed_tmp"
    rm -f "$committed_tmp"
    committed_tmp="$filtered_committed_tmp"
    if [ -n "$preflight_dolt_ignored_tables" ]; then
      printf 'compact: db=%s excluding dolt_ignored committed table(s) from flatten verification (force-inlined into HEAD but -Am cannot stage them):%s\n' \
        "$db" "$preflight_dolt_ignored_tables"
    fi
  fi
  rm -f "$ignored_patterns_tmp"
  preflight_failed=0
  while IFS= read -r t; do
    [ -n "$t" ] || continue
    if ! valid_table_name "$t"; then
      printf 'compact: db=%s invalid table name from information_schema table=%s — fail\n' \
        "$db" "$t" >&2
      preflight_failed=1
      break
    fi
    if ! grep -Fxq "$t" "$committed_tmp"; then
      preflight_excluded_tables="$preflight_excluded_tables $t"
      continue
    fi
    if ! cnt=$(row_count "$db" "$t"); then
      printf 'compact: db=%s pre-flight row count failed for table=%s\n' "$db" "$t" >&2
      preflight_failed=1
      break
    fi
    case "$cnt" in
      ''|*[!0-9]*)
        printf 'compact: db=%s pre-flight row count failed for table=%s\n' "$db" "$t" >&2
        preflight_failed=1
        break
        ;;
    esac
    if ! table_hash=$(table_value_hash "$db" "$t"); then
      printf 'compact: db=%s pre-flight table value hash failed for table=%s\n' "$db" "$t" >&2
      preflight_failed=1
      break
    fi
    if [ -z "$table_hash" ]; then
      printf 'compact: db=%s pre-flight table value hash returned empty value for table=%s\n' "$db" "$t" >&2
      preflight_failed=1
      break
    fi
    printf '%s %s %s\n' "$t" "$cnt" "$table_hash" >> "$out"
  done < "$tables_tmp"
  rm -f "$tables_tmp" "$committed_tmp"
  if [ "$preflight_failed" -eq 0 ] && [ -n "$preflight_excluded_tables" ]; then
    printf 'compact: db=%s excluding unversioned table(s) from flatten verification (absent from committed root at %s):%s\n' \
      "$db" "$at_head" "$preflight_excluded_tables"
  fi
  return "$preflight_failed"
}

# reset_snapshot_query PREFLIGHT — one SELECT naming every verified table and
# its working-set DOLT_HASHOF_TABLE, under the headers reset_table and
# reset_value, for the flatten invocation to run just before DOLT_RESET.
# Prints nothing when the pre-flight file names no table. Table names were
# checked by valid_table_name when the pre-flight file was written.
reset_snapshot_query() {
  awk '
    NF >= 1 {
      part = "SELECT \047" $1 "\047 AS reset_table, DOLT_HASHOF_TABLE(\047" $1 "\047) AS reset_value"
      q = (q == "") ? part : q " UNION ALL " part
    }
    END { if (q != "") print q ";" }
  ' "$1"
}

# parse_reset_snapshot OUT — "<table> <hash>" lines from the reset_table /
# reset_value result in the flatten invocation's tabular output: the rows
# after that header, up to the blank line that ends the result. Prints
# nothing when the result is absent (the read failed or never ran).
parse_reset_snapshot() {
  awk -F'|' '
    inr && $0 ~ /^[[:space:]]*$/ { exit }
    NF >= 4 {
      a = $2; b = $3
      gsub(/[ \t]/, "", a); gsub(/[ \t]/, "", b)
      if (!inr) { if (a == "reset_table" && b == "reset_value") inr = 1; next }
      if (a != "" && b != "") print a, b
    }
  ' "$1"
}

# diff_stat_names OUT — the table names from a DOLT_DIFF_STAT name query that
# returned CONCAT('<', HEX(table_name), '>'), one per line. Tabular output
# pads cells with spaces and prints a line break inside a name literally, so
# a name read from the cell can alias another (a lost " beads" read as
# "beads"; a name holding a line break read as two lines). Hex carries the
# exact bytes in [0-9A-F] only. Each byte that is not a valid table-name
# character (A-Za-z0-9_-) decodes to "%": the callers' unquoted loops then
# neither split nor expand it, and valid_table_name refuses it, so the table
# counts as unproven. A row whose whole cell is not <hex> prints "%".
diff_stat_names() {
  awk 'BEGIN { h = "0123456789ABCDEF" }
  NR>=4 && /^\|/ {
    if ($0 !~ /^\| *<[0-9A-F]*> *\|$/) { print "%"; next }  # the whole cell, or nothing
    x = $0; sub(/^\| *</, "", x); sub(/> *\|$/, "", x)
    if (x == "" || length(x) % 2) { print "%"; next }
    n = ""
    for (i = 1; i <= length(x); i += 2) {
      b = (index(h, substr(x, i, 1)) - 1) * 16 + (index(h, substr(x, i + 1, 1)) - 1)
      ch = (b >= 32 && b < 127) ? sprintf("%c", b) : ""
      n = n ((ch ~ /^[A-Za-z0-9_-]$/) ? ch : "%")
    }
    print n
  }' "$1"
}

# diff_stat_preserved_tables — emit one table name per line for every table
# DOLT_DIFF_STAT(<from>, <to>) reports as drifted whose content is PROVEN
# preserved: rows_deleted=0 AND rows_modified=0 for that table between the
# two heads, meaning any change is pure row addition, never a mutation or
# removal of an existing row. This is the proof
# db_root_drift_within_verified_tables() requires of its preflight_file
# argument when called from the quarantine auto-clear path, where there is
# no live verify_counts state to reuse (the quarantine marker was written by
# a prior cycle). Table PRESENCE at <to> — e.g. via committed_tables()'s bare
# SHOW TABLES AS OF listing — is not sufficient: a same-row-count UPDATE
# leaves a table present with its committed content silently changed, the
# exact signature of the live production corruption this guards against
# (table `issues`, 19012 rows before and after, hash changed). A table name
# DOLT_DIFF_STAT reports that fails valid_table_name, or any per-table probe
# failure, fails the whole proof closed (no output, non-zero exit) instead
# of silently skipping that table.
diff_stat_preserved_tables() {
  db="$1"
  from="$2"
  to="$3"
  [ -n "$from" ] && [ -n "$to" ] || return 1
  stat_tmp=$(mktemp)
  if ! dolt_query "$db" \
    "SELECT CONCAT('<', HEX(table_name), '>') AS t FROM DOLT_DIFF_STAT('$from', '$to')" \
    > "$stat_tmp" 2>/dev/null; then
    rm -f "$stat_tmp"
    return 1
  fi
  drift_tables=$(diff_stat_names "$stat_tmp")
  rm -f "$stat_tmp"
  [ -n "$drift_tables" ] || return 1
  for stat_t in $drift_tables; do
    if ! valid_table_name "$stat_t"; then
      return 1
    fi
    deleted=$(query_single_cell "$db" "diff stat rows_deleted probe failed for table=$stat_t" \
      "SELECT rows_deleted FROM DOLT_DIFF_STAT('$from', '$to', '$stat_t')") || return 1
    case "$deleted" in
      ''|*[!0-9]*) return 1 ;;
    esac
    modified=$(query_single_cell "$db" "diff stat rows_modified probe failed for table=$stat_t" \
      "SELECT rows_modified FROM DOLT_DIFF_STAT('$from', '$to', '$stat_t')") || return 1
    case "$modified" in
      ''|*[!0-9]*) return 1 ;;
    esac
    if [ "$deleted" -eq 0 ] && [ "$modified" -eq 0 ]; then
      printf '%s\n' "$stat_t"
    fi
  done
}

# db_root_drift_within_verified_tables — prove a committed-root drift benign.
# It answers only for the tables OUTSIDE the list it is given; a table on the
# list is the caller's to vouch for (category 1). The flatten's -Am commits
# the working set by design, so standing uncommitted changes on a tracked
# table (e.g. a writer's cursor cell) move the committed root across the
# flatten with no HEAD movement — indistinguishable from corruption by the
# aggregate hash alone. Two probes between <from> and <to> name the tables to
# account for: DOLT_DIFF_STAT names every table whose rows differ, and
# DOLT_DIFF_SUMMARY's dropped and renamed rows name every table gone from
# <to>, which DOLT_DIFF_STAT misses when the table held no rows (fresh Opus
# on #402). Each named table must be proven benign in one of two ways:
#
# 1. Listed: in the file the caller passes. The flatten callers pass the
#    pre-flight file and vouch for its tables on their own basis: per-table
#    verification PASSED (value equal to the pre-flight snapshot), an
#    added-only content diff or the reset-time snapshot match (content
#    proofs), or, on the HEAD-proven writer-race defers, HEAD movement alone,
#    which is an inference, not a content proof (inherited; ga-xluyfg). The
#    quarantine auto-clear passes the tables diff_stat_preserved_tables
#    proved content-preserved instead.
# 2. Preflight-excluded (preflight_excluded_tables), which holds both of the
#    categories preflight_counts drops: a table absent from the committed root
#    at the pre-flight head, which the -Am first-commits when it is not
#    dolt_ignore'd (gc's own __gc_read_only_probe is exactly this shape); and a
#    dolt_ignore'd table a force-healed store inlined into the committed root
#    (#3541, dolt#11131). For both the load-bearing preservation proof is the
#    added-only content diff: nothing committed at <from> was deleted or
#    rewritten, so a first commit only introduced rows, and an
#    already-committed table keeps every row it held at <from> intact at <to>.
#
#    One shape inside category 2 cannot satisfy that proof, and must not be
#    asked to: a dolt_ignore'd table that a force-healed store inlined into the
#    committed root. -Am cannot stage a dolt_ignore'd table, so the flatten's
#    DOLT_RESET('--soft', root) un-tracks it and the flatten commit DROPS it.
#    The diff is a deletion by construction, on every flatten of an affected
#    database, for as long as the table stays inlined -- so it never self-heals
#    and deferring starves GC exactly as a quarantine does. It is admitted on
#    preflight's own positive identification (preflight_dolt_ignored_tables)
#    rather than on a content diff. The rows are not lost: they remain in the
#    working set, which DOLT_GC keeps reachable, and that is already the steady
#    state for every database whose ignored tables were never force-inlined.
#    What the flatten drops is the table's presence in the committed root --
#    which is the same thing a flatten does to all history by design.
#
# Any other table fails closed: one outside the list (a committed table the
# flatten lost, or a versioned system table such as dolt_ignore or
# dolt_schemas that changed), a first-committed table whose diff is not
# added-only or whose diff probe fails, or an invalid name; so does a
# DIFF_STAT or DIFF_SUMMARY probe or name-decode failure. An empty DOLT_DIFF_STAT passes only
# when the committed roots' value hashes at <from> and <to> are read and
# equal: nothing committed changed, so nothing was lost (an uncommitted
# delete undone before the reset leaves exactly this; ga-1b7c5u). Otherwise
# it fails closed. Exports the full drift-table list in
# db_root_drift_stat_tables for the quarantine marker, the tables it could
# not prove, each with its reason, in db_root_drift_unproven_tables (empty
# when the probe itself failed), and one line saying how it ended in
# db_root_drift_result, which the callers' quarantine markers record.
db_root_drift_within_verified_tables() {
  db="$1"
  from="$2"
  to="$3"
  preflight_file="$4"
  db_root_drift_proven_tables=""
  db_root_drift_first_committed_tables=""
  db_root_drift_dropped_ignored_tables=""
  db_root_drift_stat_tables=""
  db_root_drift_unproven_tables=""
  db_root_drift_result="failed: missing endpoint"
  [ -n "$from" ] && [ -n "$to" ] || return 1
  stat_tmp=$(mktemp)
  stat_err_tmp=$(mktemp)
  if ! dolt_query "$db" \
    "SELECT CONCAT('<', HEX(table_name), '>') AS t FROM DOLT_DIFF_STAT('$from', '$to')" \
    > "$stat_tmp" 2>"$stat_err_tmp"; then
    printf 'compact: db=%s committed-root drift probe (DOLT_DIFF_STAT %s..%s) failed\n' \
      "$db" "$from" "$to" >&2
    emit_error_file "$db" "$stat_err_tmp"
    rm -f "$stat_tmp" "$stat_err_tmp"
    db_root_drift_result="failed: DOLT_DIFF_STAT probe failed"
    return 1
  fi
  rm -f "$stat_err_tmp"
  # Exact names, or "%"-marked invalid ones: see diff_stat_names. A decode
  # that fails must not shorten the list a table could be missing from.
  if ! drift_tables=$(diff_stat_names "$stat_tmp"); then
    rm -f "$stat_tmp"
    db_root_drift_result="failed: DOLT_DIFF_STAT names could not be decoded"
    return 1
  fi
  rm -f "$stat_tmp"
  # Tables gone from <to>: DOLT_DIFF_STAT lists no table that held no rows.
  gone_tmp=$(mktemp)
  gone_err_tmp=$(mktemp)
  if ! dolt_query "$db" \
    "SELECT CONCAT('<', HEX(from_table_name), '>') AS t FROM DOLT_DIFF_SUMMARY('$from', '$to') WHERE diff_type IN ('dropped', 'renamed')" \
    > "$gone_tmp" 2>"$gone_err_tmp"; then
    printf 'compact: db=%s committed-root drop probe (DOLT_DIFF_SUMMARY %s..%s) failed\n' \
      "$db" "$from" "$to" >&2
    emit_error_file "$db" "$gone_err_tmp"
    rm -f "$gone_tmp" "$gone_err_tmp"
    db_root_drift_result="failed: DOLT_DIFF_SUMMARY probe failed"
    return 1
  fi
  rm -f "$gone_err_tmp"
  if ! drift_gone_tables=$(diff_stat_names "$gone_tmp"); then
    rm -f "$gone_tmp"
    db_root_drift_result="failed: DOLT_DIFF_SUMMARY names could not be decoded"
    return 1
  fi
  rm -f "$gone_tmp"
  for drift_g in $drift_gone_tables; do
    case " $(printf '%s ' $drift_tables)" in
      *" $drift_g "*) ;;
      *) drift_tables="$drift_tables
$drift_g" ;;
    esac
  done
  if [ -z "$drift_tables" ]; then
    drift_from_hash=$(db_value_hash "$db" "$from" 2>/dev/null) || drift_from_hash=""
    drift_to_hash=$(db_value_hash "$db" "$to" 2>/dev/null) || drift_to_hash=""
    if [ -n "$drift_from_hash" ] && [ "$drift_from_hash" = "$drift_to_hash" ]; then
      printf 'compact: db=%s committed root unchanged between %s and %s (empty DOLT_DIFF_STAT, equal value hashes)\n' \
        "$db" "$from" "$to" >&2
      db_root_drift_result="proven: committed root unchanged"
      return 0
    fi
    printf 'compact: db=%s committed-root drift probe returned empty DOLT_DIFF_STAT(%s..%s) and the committed roots do not read equal — quarantine\n' \
      "$db" "$from" "$to" >&2
    db_root_drift_result="failed: empty DOLT_DIFF_STAT, committed roots not proven equal"
    return 1
  fi
  drift_verified_tables=""
  drift_first_committed_tables=""
  drift_dropped_ignored_tables=""
  drift_unproven_tables=""
  for drift_t in $drift_tables; do
    db_root_drift_stat_tables="$db_root_drift_stat_tables $drift_t"
    if ! valid_table_name "$drift_t"; then
      drift_unproven_tables="$drift_unproven_tables $drift_t (invalid name)"
      continue
    fi
    # String comparison: awk compares numeric-looking names numerically ("01"
    # would match a verified "1").
    if awk -v t="$drift_t" '("x" $1) == ("x" t) {found=1} END {exit !found}' "$preflight_file"; then
      drift_verified_tables="$drift_verified_tables $drift_t"
      continue
    fi
    case " $preflight_excluded_tables " in
      *" $drift_t "*)
        case " $preflight_dolt_ignored_tables " in
          *" $drift_t "*)
            # Category 2, drop direction. -Am cannot stage a dolt_ignore'd
            # table, so the flatten's DOLT_RESET('--soft') un-tracks it and the
            # flatten commit DROPS it. The diff is a deletion by construction,
            # so diff_is_additive_only can never admit it -- see the comment on
            # this function for why that is not evidence of corruption.
            drift_dropped_ignored_tables="$drift_dropped_ignored_tables $drift_t"
            ;;
          *)
            if diff_is_additive_only "$db" "$from" "$to" "$drift_t"; then
              drift_first_committed_tables="$drift_first_committed_tables $drift_t"
            else
              drift_unproven_tables="$drift_unproven_tables $drift_t (first-commit diff not added-only or diff probe failed)"
            fi
            ;;
        esac
        ;;
      *)
        drift_unproven_tables="$drift_unproven_tables $drift_t (outside verified set)"
        ;;
    esac
  done
  db_root_drift_stat_tables=${db_root_drift_stat_tables# }
  db_root_drift_unproven_tables=${drift_unproven_tables# }
  if [ -n "$drift_unproven_tables" ]; then
    printf 'compact: db=%s committed-root drift includes unproven table(s):%s — quarantine\n' \
      "$db" "$drift_unproven_tables" >&2
    db_root_drift_result="unproven: $db_root_drift_unproven_tables"
    return 1
  fi
  db_root_drift_proven_tables=${drift_verified_tables# }
  db_root_drift_first_committed_tables=${drift_first_committed_tables# }
  db_root_drift_dropped_ignored_tables=${drift_dropped_ignored_tables# }
  db_root_drift_result="proven outside the listed tables"
  return 0
}

# hex_text TEXT — TEXT's bytes as upper-case hex, as Dolt's HEX() prints
# them; fails on empty input.
hex_text() {
  [ -n "$1" ] || return 1
  printf '%s' "$1" | od -An -v -tx1 | tr -d ' \n' | tr 'abcdef' 'ABCDEF'
}

# parse_step_hashes OUT — "<step> <hash>" for each commit the flatten
# invocation names by step. Each of the compactor's own DOLT_COMMIT calls is
# followed in the same invocation by SELECT '<step>' AS gc_compact_step, and
# only the one-column "hash" result IMMEDIATELY before that marker counts:
# a commit another statement makes inside the call (a test splices writer
# commits in) prints a hash that no marker follows, and an unreadable result
# cell is never replaced by a nearby readable one (GPT-6.2 Astra on #411).
# A step whose commit failed prints no marker (the call stops at the error).
# Cells are trimmed at their edges only.
parse_step_hashes() {
  awk -F'|' '
    function trim(s) { sub(/^[ \t]+/, "", s); sub(/[ \t]+$/, "", s); return s }
    /^\+/ { next }
    NF == 3 {
      v = trim($2)
      # Every result but a marker unbinds the hash before it: a hash header
      # with no value row, or any other result between a hash and the
      # marker, leaves the marker with nothing to bind (GPT-6.2 Astra round
      # 3 on #411). A hash result with more than one row is unreadable.
      if (!inres) { inres = 1; hdr = v; rows = 0; if (hdr != "gc_compact_step") last = ""; next }
      if (hdr == "hash") { rows++; last = (rows == 1 && length(v) == 32 && v !~ /[^0-9a-v]/) ? v : "BAD" ; next }
      if (hdr == "gc_compact_step") { if (last != "" && last != "BAD") print v, last; last = ""; next }
      last = ""
      next
    }
    { inres = 0; if (NF > 3) last = "" }
  ' "$1"
}

# prove_flatten_sequence DB H K F BASE T_OBS KMSG FMSG — prove from dolt_reflog
# that the branch went exactly H, writer commits, K, writer commits (the last
# is P), one move to BASE, the first child of BASE (W: F itself, or a
# writer's -Am that committed the reset working set first, E3 on ga-xluyfg,
# with F on top of it), then only descendants. The entries taken as K and F
# must carry KMSG and FMSG, this run's own messages. Every step up to F is a
# direct child of the entry before it, read from dolt_commit_ancestors (it
# still lists the commits the soft reset orphaned until GC runs); after F a
# merge is accepted when the entry before it is one of its parents.
#
# H is anchored at its last entry before K's, and that entry must be no
# newer than T_OBS (the server's clock read just before preflight's final HEAD
# check), with no older entry at or after T_OBS: a branch that moved after
# preflight and came back to H (a rewind that dropped a writer's commit, GPT-
# 6.2 Astra Q3 on ga-xluyfg) fails. The reflog is Dolt's in-memory ring of the
# 5,000 newest root updates (working-set writes included, emptied by a server
# restart), so a run whose pre-flight head has left the ring cannot be
# proven; that fails closed too.
#
# Sets flatten_sequence_result ("proven", or "unproven: <why>"),
# flatten_pre_reset_head (P), flatten_sequence_head (F, or W) and
# flatten_checkpoint_parent (the branch head just before K: the last commit a
# remote could hold, since K and anything after it exist only here). Returns
# 0 only when proven.
prove_flatten_sequence() {
  db="$1"
  ps_h="$2"
  ps_k="$3"
  ps_f="$4"
  ps_base="$5"
  ps_tobs="$6"
  ps_kmsg=$(hex_text "$7") || ps_kmsg=""
  ps_fmsg=$(hex_text "$8") || ps_fmsg=""
  flatten_sequence_result="unproven: missing endpoint"
  flatten_pre_reset_head=""
  flatten_sequence_head=""
  flatten_checkpoint_parent=""
  flatten_sequence_after=""
  flatten_sequence_first=""
  [ -n "$ps_h" ] && [ -n "$ps_k" ] && [ -n "$ps_f" ] && [ -n "$ps_base" ] && \
    [ -n "$ps_kmsg" ] && [ -n "$ps_fmsg" ] || return 1
  case "$ps_tobs" in
    ''|*[!0-9]*) flatten_sequence_result="unproven: no server clock reading from preflight"; return 1 ;;
  esac
  if ! ps_branch=$(query_single_cell "$db" "active branch probe failed" "SELECT active_branch()") || \
     ! valid_branch_name "$ps_branch"; then
    flatten_sequence_result="unproven: active branch could not be read"
    return 1
  fi
  ps_reflog_tmp=$(mktemp)
  ps_err_tmp=$(mktemp)
  if ! dolt_query "$db" \
    "SELECT CONCAT('<', commit_hash, ' ', UNIX_TIMESTAMP(ref_timestamp), ' m', HEX(commit_message), '>') AS e FROM dolt_reflog('$ps_branch')" \
    > "$ps_reflog_tmp" 2>"$ps_err_tmp"; then
    emit_error_file "$db" "$ps_err_tmp"
    rm -f "$ps_reflog_tmp" "$ps_err_tmp"
    flatten_sequence_result="unproven: dolt_reflog read failed"
    return 1
  fi
  # Newest first in the result; reverse to oldest first. A row that is not
  # exactly <32-char hash, epoch seconds, "m" + hex message> fails the read.
  # Every awk step in this proof writes to a file or a checked substitution:
  # a step that prints part of its answer and then fails must fail the proof,
  # never hand on a shorter list (GPT-6.2 Astra round 5 on #411).
  ps_ent_tmp=$(mktemp)
  if ! awk 'NR >= 4 && /^\|/ {
      x = $0; sub(/^\| *</, "", x); sub(/> *\|$/, "", x)
      if (split(x, f, " ") != 3 || length(f[1]) != 32 || f[1] ~ /[^0-9a-v]/ || f[2] !~ /^[0-9]+$/ || f[3] !~ /^m[0-9A-F]*$/) { print "BAD"; next }
      print x
    }' "$ps_reflog_tmp" > "$ps_ent_tmp" || \
     ! ps_entries=$(awk '{ l[NR] = $0 } END { for (i = NR; i >= 1; i--) print l[i] }' "$ps_ent_tmp"); then
    rm -f "$ps_ent_tmp" "$ps_err_tmp" "$ps_reflog_tmp"
    flatten_sequence_result="unproven: the dolt_reflog rows could not be read"
    return 1
  fi
  rm -f "$ps_ent_tmp" "$ps_err_tmp"
  if printf '%s\n' "$ps_entries" | grep -qx BAD; then
    rm -f "$ps_reflog_tmp"
    flatten_sequence_result="unproven: dolt_reflog returned an unreadable row"
    return 1
  fi
  rm -f "$ps_reflog_tmp"
  # Anchor first (oldest first): H at its last entry before K's. That entry must be
  # strictly older than the server-clock second read before preflight's final
  # HEAD check, and no older entry may be at or after it: with one-second
  # timestamps, an anchor inside the clock's own second could be a return to
  # H after preflight whose earlier entries the ring has already evicted
  # (GPT-6.2 Astra on #411), so that boundary is refused as ambiguous.
  # H may be the oldest entry the ring still holds: the ring drops its
  # oldest entries first, so every entry after H is present and the walk
  # from H is complete. The guarantee starts at preflight's final HEAD
  # check: a foreign actor that moved the branch away and back before that
  # check orphaned its own commits, which this run neither caused nor can
  # see (the same class as a foreign move after the final fence, #411).
  # Each awk below reads a file written by a checked redirect, never a pipe:
  # a pipe's producer can stop early with its status lost, and the awk would
  # see an ordinary end of input (GPT-6.2 Astra round 6 on #411).
  ps_in_tmp=$(mktemp)
  if ! printf '%s\n' "$ps_entries" > "$ps_in_tmp"; then
    rm -f "$ps_in_tmp"
    flatten_sequence_result="unproven: the reflog entries could not be staged"
    return 1
  fi
  ps_suffix_rc=0
  ps_suffix=$(awk -v h="$ps_h" -v k="$ps_k" -v tobs="$ps_tobs" '
    NF == 3 { n++; e[n] = $1; ts[n] = $2 + 0; m[n] = $3; next }
    # Any other non-blank line (the BAD sentinel from the decoder, a cut row)
    # fails the read here, in the consumer, whatever the earlier sentinel
    # check saw (GPT-6.2 Astra round 7 on #411). A blank line is what an
    # empty reflog stages, and must still read as "not in the reflog".
    NF { bad = 1 }
    END {
      if (bad) { print "UNPROVEN dolt_reflog returned an unreadable row"; exit }
      a = 0
      # "x" prefixes force string comparison: an all-digit hash must never
      # compare numerically (GPT-6.2 Astra on #411).
      # H is anchored at its last entry before K: a base equal to H puts
      # another H entry after K (the reset this run made), which is not a
      # return to H (GPT-6.2 Astra round 4 on #411).
      ki = n + 1
      for (i = 1; i <= n; i++) if (("x" e[i]) == ("x" k)) { ki = i; break }
      for (i = 1; i < ki; i++) if (("x" e[i]) == ("x" h)) a = i
      if (!a) { print "UNPROVEN pre-flight head " h " is not in the reflog (its ring of root updates no longer reaches it, or the server restarted)"; exit }
      if (ts[a] >= tobs) { print "UNPROVEN the reflog entry for the pre-flight head is not older than the second preflight read it (a return to it cannot be ruled out)"; exit }
      for (i = 1; i < a; i++) if (ts[i] >= tobs) { print "UNPROVEN the branch moved after preflight read its head and came back"; exit }
      for (i = a; i <= n; i++) print e[i], m[i]
    }' "$ps_in_tmp") || ps_suffix_rc=$?
  rm -f "$ps_in_tmp"
  if [ "$ps_suffix_rc" -ne 0 ]; then
    flatten_sequence_result="unproven: the reflog anchor check failed"
    return 1
  fi
  case "$ps_suffix" in
    UNPROVEN*)
      flatten_sequence_result="unproven: ${ps_suffix#UNPROVEN }"
      return 1
      ;;
    "")
      flatten_sequence_result="unproven: dolt_reflog is empty"
      return 1
      ;;
  esac
  # The parents of the entries from the anchor on, in batches, so the SQL
  # stays far below an operating system's single-argument limit (Linux:
  # 128 KiB) however full the ring is.
  ps_parents=""
  ps_in_tmp=$(mktemp)
  if ! printf '%s\n' "$ps_suffix" > "$ps_in_tmp" || \
     ! ps_batches=$(awk '!seen[$1]++ { printf "%s\047%s\047", (n % 400 ? "," : (n ? "\n" : "")), $1; n++ } END { if (n) print "" }' "$ps_in_tmp"); then
    rm -f "$ps_in_tmp"
    flatten_sequence_result="unproven: the parent query batches could not be built"
    return 1
  fi
  rm -f "$ps_in_tmp"
  ps_tmp=$(mktemp)
  while IFS= read -r ps_in; do
    [ -n "$ps_in" ] || continue
    if ! dolt_query "$db" \
      "SELECT CONCAT('<', commit_hash, ' ', parent_index, ' ', parent_hash, '>') AS p FROM dolt_commit_ancestors WHERE commit_hash IN ($ps_in) AND parent_hash IS NOT NULL AND parent_hash <> ''" \
      > "$ps_tmp" 2>/dev/null; then
      rm -f "$ps_tmp" "$ps_reflog_tmp"
      flatten_sequence_result="unproven: dolt_commit_ancestors read failed"
      return 1
    fi
    ps_batch=$(awk 'NR >= 4 && /^\|/ {
        x = $0; sub(/^\| *</, "", x); sub(/> *\|$/, "", x)
        if (split(x, f, " ") != 3 || length(f[1]) != 32 || f[1] ~ /[^0-9a-v]/ || f[2] !~ /^[0-9]+$/ || length(f[3]) != 32 || f[3] ~ /[^0-9a-v]/) { print "BAD"; next }
        print x
      }' "$ps_tmp") || ps_batch=BAD
    ps_parents="$ps_parents
$ps_batch"
  done <<PSEOF
$ps_batches
PSEOF
  rm -f "$ps_tmp" "$ps_reflog_tmp"
  if printf '%s\n' "$ps_parents" | grep -qx BAD; then
    flatten_sequence_result="unproven: dolt_commit_ancestors returned an unreadable row"
    return 1
  fi
  # The walk from the anchor: direct children up to and including K, more
  # direct children (the last is P), one move to the base, the first child of
  # the base (W: our F, or a writer's -Am that committed the reset working
  # set first, E3 on ga-xluyfg), then direct descendants only. A parsed F
  # must be W or one of those descendants (a writer's W, then a pending
  # write, then our F on top of it). Prints "proven P HEAD KPARENT NAFTER":
  # HEAD is F (or W when F was not committed), NAFTER the entries after it.
  ps_in_tmp=$(mktemp)
  if ! { printf '%s\n' "$ps_parents" && printf '%s\n' "--entries--" && printf '%s\n' "$ps_suffix"; } > "$ps_in_tmp"; then
    rm -f "$ps_in_tmp"
    flatten_sequence_result="unproven: the walk's input could not be staged"
    return 1
  fi
  ps_verdict=$(awk \
    -v k="x$ps_k" -v f="x$ps_f" -v base="x$ps_base" -v kmsg="m$ps_kmsg" -v fmsg="m$ps_fmsg" '
    # Every identifier carries an "x" prefix, so == compares strings, never
    # numbers (an all-digit hash). Printed without it.
    !inent && $0 == "--entries--" { inent = 1; next }
    !inent { if (NF == 3) { pc["x" $1]++; if ($2 == 0) par["x" $1] = "x" $3; kids["x" $3] = 1; kids["x" $1, "x" $3] = 1 } else if (NF) { bad = 1 } next }
    NF == 2 { n++; e[n] = "x" $1; em[n] = $2; next }
    NF { bad = 1 }
    function only_parent(c) { return (pc[c] == 1) ? par[c] : "" }
    # A descendant may be a merge: it keeps the commit before it reachable
    # when that commit is one of its parents, so nothing is orphaned (GPT-6.2
    # Astra round 3 on #411).
    function has_parent(c, q) { return (q in kids) && ((c SUBSEP q) in kids) }
    END {
      if (bad) { print "unproven: an ancestors or reflog row was unreadable at the walk"; exit }
      phase = "pre"; prev = e[1]; p = ""; head = ""; first = ""; after = 0
      for (i = 2; i <= n; i++) {
        c = e[i]
        if (phase == "pre" || phase == "post") {
          if (phase == "post" && c == base) { phase = "base"; continue }
          if (only_parent(c) != prev) { print "unproven: reflog entry " substr(c, 2) " is not a child of " substr(prev, 2) " before the reset"; exit }
          if (phase == "pre" && c == k) {
            if (em[i] != kmsg) { print "unproven: the checkpoint " substr(k, 2) " does not carry this run'"'"'s checkpoint message"; exit }
            phase = "post"; kparent = prev
          }
          prev = c; p = c
          continue
        }
        if (phase == "base") {
          if (only_parent(c) != base) { print "unproven: the commit after the reset, " substr(c, 2) ", is not a child of the base"; exit }
          phase = "desc"; prev = c; first = c
          if (c == f) {
            if (em[i] != fmsg) { print "unproven: the flatten commit " substr(f, 2) " does not carry this run'"'"'s flatten message"; exit }
            head = c
          }
          continue
        }
        if (head != "") {
          if (only_parent(c) != prev && !has_parent(c, prev)) { print "unproven: reflog entry " substr(c, 2) " after the flatten commit does not keep the commit before it as a parent"; exit }
        } else if (only_parent(c) != prev) { print "unproven: reflog entry " substr(c, 2) " after the reset is not a descendant of the commit before it"; exit }
        prev = c
        if (head != "") { after++ } else if (c == f) {
          if (em[i] != fmsg) { print "unproven: the flatten commit " substr(f, 2) " does not carry this run'"'"'s flatten message"; exit }
          head = c
        }
      }
      if (phase == "pre") { print "unproven: the checkpoint " substr(k, 2) " is not on the branch after the pre-flight head"; exit }
      if (phase == "post") { print "unproven: no move to the base after the checkpoint"; exit }
      if (phase == "base") { print "unproven: no commit after the move to the base"; exit }
      if (head == "") { print "unproven: the flatten commit " substr(f, 2) " is not on the branch after the reset"; exit }
      print "proven " substr(p, 2) " " substr(head, 2) " " substr(kparent, 2) " " after " " substr(first, 2)
    }' "$ps_in_tmp") || ps_verdict="unproven: the sequence check failed"
  rm -f "$ps_in_tmp"
  case "$ps_verdict" in
    "proven "*)
      # Read once, in the shell, and every field checked before success: a
      # failed or partial extraction must never stand in for a proven
      # endpoint (GPT-6.2 Astra round 6 on #411).
      ps_word="" ps_p="" ps_head="" ps_kp="" ps_after="" ps_first="" ps_extra=""
      read -r ps_word ps_p ps_head ps_kp ps_after ps_first ps_extra <<PSVEOF
$ps_verdict
PSVEOF
      ps_ok=1
      [ -z "$ps_extra" ] || ps_ok=0
      case "$ps_verdict" in
        *"
"*) ps_ok=0 ;;
      esac
      for ps_hash in "$ps_p" "$ps_head" "$ps_kp" "$ps_first"; do
        case "$ps_hash" in
          *[!0-9a-v]*|'') ps_ok=0 ;;
        esac
        [ "${#ps_hash}" -eq 32 ] || ps_ok=0
      done
      case "$ps_after" in
        ''|*[!0-9]*) ps_ok=0 ;;
      esac
      if [ "$ps_ok" != "1" ]; then
        flatten_sequence_result="unproven: the sequence verdict could not be read"
        return 1
      fi
      flatten_pre_reset_head="$ps_p"
      flatten_sequence_head="$ps_head"
      flatten_checkpoint_parent="$ps_kp"
      flatten_sequence_after="$ps_after"
      flatten_sequence_first="$ps_first"
      flatten_sequence_result="proven"
      return 0
      ;;
    "")
      flatten_sequence_result="unproven: sequence check produced no verdict"
      return 1
      ;;
  esac
  flatten_sequence_result="$ps_verdict"
  return 1
}

# flatten_content_proof DB P F — compare the flatten commit F with P, the
# branch head the reflog proved was current just before the reset (the
# checkpoint K, or a writer's commit on top of it). The flatten's -Am commits
# the working set, which a soft reset keeps, so F must hold everything P held,
# plus at most rows written after P that the commit took.
#   certified   — no table differs, and the value hashes of P and F read
#                 equal. No omitted table is excused, dolt_ignore'd or not
#                 (the mayor's ruling of 2026-12-20 on ga-xluyfg).
#   added_only  — every differing table only gained rows (no row
#                 deleted or modified, no table at P missing from F): rows
#                 written after P explain it and nothing in P can be lost.
#   unexplained — any deleted or modified row, a table at P absent from F, or
#                 an invalid table name.
#   failed      — a probe failed or read empty where it must not.
# Sets flatten_content_result to one of those words (with the tables after a
# colon) and flatten_content_tables to the tables that differ. Returns 0 for
# certified and added_only.
flatten_content_proof() {
  db="$1"
  cp_p="$2"
  cp_f="$3"
  flatten_content_result="failed: missing endpoint"
  flatten_content_tables=""
  [ -n "$cp_p" ] && [ -n "$cp_f" ] || return 1
  cp_tmp=$(mktemp)
  if ! dolt_query "$db" \
    "SELECT CONCAT('<', HEX(table_name), '>') AS t FROM DOLT_DIFF_STAT('$cp_p', '$cp_f')" \
    > "$cp_tmp" 2>/dev/null; then
    rm -f "$cp_tmp"
    flatten_content_result="failed: DOLT_DIFF_STAT probe failed"
    return 1
  fi
  # Every decode is checked: an empty list stands for "no tables" only when
  # the decode that made it succeeded (GPT-6.2 Astra round 3 on #411).
  if ! cp_changed=$(diff_stat_names "$cp_tmp"); then
    rm -f "$cp_tmp"
    flatten_content_result="failed: DOLT_DIFF_STAT names could not be decoded"
    return 1
  fi
  if ! dolt_query "$db" \
    "SELECT CONCAT('<', HEX(from_table_name), '>') AS t FROM DOLT_DIFF_SUMMARY('$cp_p', '$cp_f') WHERE diff_type IN ('dropped', 'renamed')" \
    > "$cp_tmp" 2>/dev/null; then
    rm -f "$cp_tmp"
    flatten_content_result="failed: DOLT_DIFF_SUMMARY probe failed"
    return 1
  fi
  if ! cp_gone=$(diff_stat_names "$cp_tmp"); then
    rm -f "$cp_tmp"
    flatten_content_result="failed: DOLT_DIFF_SUMMARY names could not be decoded"
    return 1
  fi
  # A schema change (a lost index, a changed column) moves no row count, so
  # DOLT_DIFF_STAT cannot see it, and a row added elsewhere would let it pass
  # as added-only (GPT-6.2 Astra on #411). Any table whose schema differs
  # between P and F is unexplained, except one dropped as a whole below.
  if ! dolt_query "$db" \
    "SELECT CONCAT('<', HEX(COALESCE(to_table_name, from_table_name)), '>') AS t FROM DOLT_DIFF_SUMMARY('$cp_p', '$cp_f') WHERE schema_change = 1 AND diff_type NOT IN ('dropped')" \
    > "$cp_tmp" 2>/dev/null; then
    rm -f "$cp_tmp"
    flatten_content_result="failed: DOLT_DIFF_SUMMARY schema probe failed"
    return 1
  fi
  if ! cp_schema=$(diff_stat_names "$cp_tmp"); then
    rm -f "$cp_tmp"
    flatten_content_result="failed: DOLT_DIFF_SUMMARY schema names could not be decoded"
    return 1
  fi
  rm -f "$cp_tmp"
  if [ -n "$cp_schema" ]; then
    flatten_content_tables=$(printf '%s ' $cp_schema)
    flatten_content_tables=${flatten_content_tables% }
    flatten_content_result="unexplained: schema changed between the pre-reset head and the flatten commit for:$(printf ' %s' $cp_schema)"
    return 1
  fi
  if [ -z "$cp_changed" ] && [ -z "$cp_gone" ]; then
    cp_ph=$(db_value_hash "$db" "$cp_p" 2>/dev/null) || cp_ph=""
    cp_fh=$(db_value_hash "$db" "$cp_f" 2>/dev/null) || cp_fh=""
    if [ -n "$cp_ph" ] && [ "$cp_ph" = "$cp_fh" ]; then
      flatten_content_result="certified"
      return 0
    fi
    flatten_content_result="failed: empty diff but the value hashes of P and F do not read equal"
    return 1
  fi
  cp_added=""
  cp_bad=""
  # A table at P missing from the target is unexplained, dolt_ignore'd or
  # not: the proof keeps no exception (the mayor's ruling of 2026-12-20 on
  # ga-xluyfg, after review found the exception could hide a real loss and
  # no live store has a table it covers).
  for cp_t in $cp_gone; do
    flatten_content_tables="$flatten_content_tables $cp_t"
    if ! valid_table_name "$cp_t"; then
      cp_bad="$cp_bad $cp_t (invalid name)"
      continue
    fi
    cp_bad="$cp_bad $cp_t (missing from the flatten commit)"
  done
  cp_gone_list=" $(printf '%s ' $cp_gone)"
  for cp_t in $cp_changed; do
    case "$cp_gone_list" in *" $cp_t "*) continue ;; esac
    flatten_content_tables="$flatten_content_tables $cp_t"
    if ! valid_table_name "$cp_t"; then
      cp_bad="$cp_bad $cp_t (invalid name)"
      continue
    fi
    cp_add=$(query_single_cell "$db" "diff stat rows_added probe failed for table=$cp_t" \
      "SELECT rows_added FROM DOLT_DIFF_STAT('$cp_p', '$cp_f', '$cp_t')") || cp_add=""
    cp_del=$(query_single_cell "$db" "diff stat rows_deleted probe failed for table=$cp_t" \
      "SELECT rows_deleted FROM DOLT_DIFF_STAT('$cp_p', '$cp_f', '$cp_t')") || cp_del=""
    cp_mod=$(query_single_cell "$db" "diff stat rows_modified probe failed for table=$cp_t" \
      "SELECT rows_modified FROM DOLT_DIFF_STAT('$cp_p', '$cp_f', '$cp_t')") || cp_mod=""
    for cp_n in "$cp_add" "$cp_del" "$cp_mod"; do
      case "$cp_n" in
        ''|*[!0-9]*)
          flatten_content_result="failed: diff stat probe failed for table=$cp_t"
          flatten_content_tables=${flatten_content_tables# }
          return 1
          ;;
      esac
    done
    # An addition must be observed, not inferred from no deletion: a table
    # DOLT_DIFF_STAT names with no row added, deleted or modified changed in
    # a way it does not count.
    if [ "$cp_add" -gt 0 ] && [ "$cp_del" -eq 0 ] && [ "$cp_mod" -eq 0 ]; then
      cp_added="$cp_added $cp_t"
    else
      cp_bad="$cp_bad $cp_t (rows added=$cp_add deleted=$cp_del modified=$cp_mod)"
    fi
  done
  flatten_content_tables=${flatten_content_tables# }
  if [ -n "$cp_bad" ]; then
    flatten_content_result="unexplained:$cp_bad"
    return 1
  fi
  if [ -n "$cp_added" ]; then
    flatten_content_result="added_only:$cp_added"
    return 0
  fi
  # A listed difference that is neither an addition nor a loss was not
  # classified; it never certifies.
  flatten_content_result="failed: a difference was listed but not classified"
  return 1
}

# tables_gone_between DB FROM TO — the tables present at FROM and dropped (or
# renamed) at TO, one per line, as diff_stat_names decodes them. Returns 1
# when the probe fails or the names cannot be decoded (the decoder's status,
# never rm's: GPT-6.2 Astra round 3 on #411).
tables_gone_between() {
  tg_tmp=$(mktemp)
  if ! dolt_query "$1" \
    "SELECT CONCAT('<', HEX(from_table_name), '>') AS t FROM DOLT_DIFF_SUMMARY('$2', '$3') WHERE diff_type IN ('dropped', 'renamed')" \
    > "$tg_tmp" 2>/dev/null; then
    rm -f "$tg_tmp"
    return 1
  fi
  tg_rc=0
  diff_stat_names "$tg_tmp" || tg_rc=$?
  rm -f "$tg_tmp"
  return "$tg_rc"
}

oldgen_has_files() {
  db="$1"
  oldgen_dir="$DOLT_DATA_DIR/$db/.dolt/noms/oldgen"
  [ -d "$oldgen_dir" ] || return 1
  [ -n "$(find "$oldgen_dir" -mindepth 1 -print -quit 2>/dev/null)" ]
}

# no_sync_database reports whether the operator excluded this database from all
# remote sync with a .no-sync marker — the same contract the sync and pull
# commands honor (commands/sync/run.sh, commands/pull/run.sh). Such a database
# has no push step, so compaction treats it exactly like a database with no
# remotes: flatten and GC locally, never fetch or push, never defer a push.
no_sync_database() {
  db="$1"
  [ -f "$DOLT_DATA_DIR/$db/.no-sync" ]
}

compact_marker_path() {
  dir="$1"
  db="$2"
  printf '%s/%s\n' "$dir" "$db"
}

has_compact_marker() {
  dir="$1"
  db="$2"
  [ -f "$(compact_marker_path "$dir" "$db")" ]
}

# compact_notify_state_dir MARKER_DIR
#   Notification cadence is operational state, not quarantine evidence. Keep
#   it under a parallel tree keyed by marker kind so alert bookkeeping never
#   rewrites the marker an operator must preserve for recovery.
compact_notify_state_dir() {
  _ns_marker_dir="$1"
  _ns_marker_kind=$(basename "$_ns_marker_dir")
  printf '%s/%s\n' "$notify_state_root" "$_ns_marker_kind"
}

# compact_notify_state_value MARKER_DIR DB KEY
#   Read the dedicated sidecar when present. Fall back to legacy bookkeeping
#   embedded in the marker so an upgrade does not immediately re-page every
#   already-deduplicated quarantine.
compact_notify_state_value() {
  _ns_marker_dir="$1"
  _ns_db="$2"
  _ns_key="$3"
  _ns_state_dir=$(compact_notify_state_dir "$_ns_marker_dir")
  _ns_state_path=$(compact_marker_path "$_ns_state_dir" "$_ns_db")
  if [ -f "$_ns_state_path" ]; then
    compact_marker_value "$_ns_state_dir" "$_ns_db" "$_ns_key"
    return
  fi
  compact_marker_value "$_ns_marker_dir" "$_ns_db" "$_ns_key"
}

write_compact_marker() {
  dir="$1"
  db="$2"
  reason="$3"
  shift 3

  marker_path=$(compact_marker_path "$dir" "$db")
  created_at=""
  if [ -f "$marker_path" ]; then
    created_at=$(awk 'index($0, "created_at=") == 1 { print substr($0, 12); exit }' "$marker_path" || true)
    case "$created_at" in
      ''|*[!0-9TZ:.-]*)
        created_at=""
        ;;
    esac
  fi
  if [ -z "$created_at" ]; then
    created_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  fi

  old_umask=$(umask)
  umask 077
  if ! mkdir -p "$dir"; then
    umask "$old_umask"
    printf 'compact: db=%s unable to create marker directory %s\n' "$db" "$dir" >&2
    return 1
  fi
  tmp=$(mktemp "$dir/.$db.tmp.XXXXXX") || {
    umask "$old_umask"
    printf 'compact: db=%s unable to create marker in %s\n' "$db" "$dir" >&2
    return 1
  }
  umask "$old_umask"

  # Every line's write is checked: a field lost mid-file (ENOSPC) must fail
  # the marker, not install it short (GPT-6.2 Astra on #415).
  _wc_ok=1
  {
    printf 'db=%s\n' "$db" || _wc_ok=0
    printf 'reason=%s\n' "$reason" || _wc_ok=0
    printf 'created_at=%s\n' "$created_at" || _wc_ok=0
    while [ "$#" -gt 0 ]; do
      printf '%s\n' "$1" || _wc_ok=0
      shift
    done
  } > "$tmp" || _wc_ok=0
  if [ "$_wc_ok" != "1" ]; then
    rm -f "$tmp"
    printf 'compact: db=%s unable to write marker %s\n' "$db" "$tmp" >&2
    return 1
  fi

  if ! mv -f "$tmp" "$marker_path"; then
    rm -f "$tmp"
    printf 'compact: db=%s unable to install marker in %s\n' "$db" "$dir" >&2
    return 1
  fi
  if [ "$dir" = "$quarantine_dir" ]; then
    emit_compact_quarantine_event "$db" "compact-quarantine" "$marker_path" "$reason" "$created_at"
    if marker_should_notify "$quarantine_dir" "$db" "$reason" "$compact_renotify_backstop_secs"; then
      if mail_compact_quarantine_alert "$db" "compact-quarantine" "$marker_path" "$reason" "$created_at"; then
        record_marker_notify_state "$quarantine_dir" "$db" "$reason" 1
      else
        record_marker_notify_state "$quarantine_dir" "$db" "$reason" 0 "$quarantine_notify_error"
      fi
    else
      record_marker_notify_state "$quarantine_dir" "$db" "$reason" 0
    fi
  fi
  return 0
}

emit_compact_quarantine_event() {
  _ca_db="$1"
  _ca_type="$2"
  _ca_path="$3"
  _ca_reason="$4"
  _ca_created_at="${5:-<unknown>}"
  _ca_msg="db=$_ca_db type=$_ca_type marker=$_ca_path reason=$_ca_reason created_at=$_ca_created_at recipient=$compact_alert_to"
  gc event emit dolt.compact.quarantine --actor controller --message "$_ca_msg" || true
}

# json_text VALUE — VALUE as the inside of a JSON string: backslash and
# double quote escaped, control characters (newlines included) dropped. Two
# steps, each the last stage of its pipeline, so a failure in either is seen.
json_text() {
  _jt_v=$(printf '%s' "$1" | tr -d '\000-\037') || return 1
  printf '%s' "$_jt_v" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

# record_compact_decision DB KIND PATH OUTCOME — one durable record of a
# compactor decision (ga-xluyfg.1): a dolt.compact.<KIND> event and one JSON
# line in compact_decisions_file, both carrying the same fields (the event
# for KIND quarantine is dolt.compact.decision.quarantine, because
# dolt.compact.quarantine is the operator alert). KIND is defer
# (full GC put off; PATH names the branch that decided: content_added_only or
# final_fence), restore (after a failed flatten), quarantine (the flatten
# proof refused; PATH is sequence, content or final_fence) or certify (the
# proof passed and full GC starts; ga-xluyfg.2). It reads the flatten state the caller left: the preflight
# head ($head), the pre-reset head, which is a SAMPLE taken before the
# flatten call and is labelled so, the flatten head and whether DOLT_COMMIT's
# hash was parsed, the committed-root check, and the tables the checks named
# (row-count gain, same-count drift, row-count decrease, and the committed-root
# proof's proven, first-committed and dropped-ignored lists). A field the
# script could not produce is "unknown". Ids and table names only, never row
# data.
#
# The record is evidence, not a gate: nothing here may end the run or change
# a decision or the exit code. The ledger is rewritten whole (its last
# compact_decisions_max - 1 lines plus the new one, into a temp file in the
# same directory, then mv) under a mkdir lock on the ledger path, inside a
# subshell, so a signal or a full disk costs only this record and never leaves
# a partial line. A lock is released only by the writer that took it, never by
# age: a busy lock skips the ledger line, and the event still carries the
# record. Every failure is one stderr warning.
record_compact_decision() {
  _rd_db="$1"
  _rd_kind="$2"
  _rd_path="$3"
  _rd_outcome="$4"
  _rd_root_check="${db_root_drift_result:-not run}"
  _rd_tables=""
  if [ "$_rd_kind" = "restore" ]; then
    # A restore runs before any proof.
    _rd_root_check="not run"
  else
    _rd_sorted=""
    if _rd_sorted=$(printf '%s\n' ${flatten_content_tables:-} | sort -u 2>/dev/null); then
      _rd_tables=$(printf '%s' "$_rd_sorted" | tr '\n' ' ' 2>/dev/null) || _rd_tables="unknown"
      _rd_tables=${_rd_tables% }
    else
      _rd_tables="unknown"
    fi
  fi
  _rd_parsed=false
  if [ -n "${flatten_commit:-}" ]; then
    _rd_parsed=true
  fi
  _rd_attributed=false
  [ "${flatten_commit_attributed:-false}" != "true" ] || _rd_attributed=true
  [ "$_rd_kind" != "restore" ] || _rd_attributed=false
  _rd_ts=$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null) || _rd_ts=""
  [ -n "$_rd_ts" ] || _rd_ts="unknown"
  _rd_preflight="${head:-}"
  [ -n "$_rd_preflight" ] || _rd_preflight="unknown"
  _rd_prereset="${head_before_reset:-}"
  [ -n "$_rd_prereset" ] || _rd_prereset="unknown"
  _rd_fhead="${flatten_head:-}"
  [ -n "$_rd_fhead" ] || _rd_fhead="unknown"
  # Since ga-xluyfg.2: the checkpoint K, the pre-reset head the reflog
  # PROVED (never the sample above), and the two proofs' results. A restore
  # runs before any proof.
  _rd_checkpoint="${checkpoint_commit:-}"
  [ -n "$_rd_checkpoint" ] || _rd_checkpoint="unknown"
  _rd_proven="${flatten_pre_reset_head:-}"
  [ -n "$_rd_proven" ] || _rd_proven="unknown"
  _rd_seq="${flatten_sequence_result:-not run}"
  _rd_content="${flatten_content_result:-not run}"
  _rd_fence="${flatten_fence_result:-not run}"
  # The commit the content proof compared P with (W, the first child of the
  # base: our F, or a writer's commit F sits on), set only when that
  # comparison ran, and the commits the final fence read on top of the
  # flatten head (GPT-6.2 Astra rounds 3 and 4 on #411).
  _rd_target="${flatten_content_target:-}"
  [ -n "$_rd_target" ] || _rd_target="unknown"
  _rd_after="${flatten_descendants_after:-}"
  [ -n "$_rd_after" ] || _rd_after="unknown"
  if [ "$_rd_kind" = "restore" ]; then
    _rd_proven="unknown"
    _rd_seq="not run"
    _rd_content="not run"
    _rd_fence="not run"
    _rd_target="unknown"
    _rd_after="unknown"
  fi

  # The event goes first and carries every field, so the evidence survives
  # even when the ledger line cannot be written.
  _rd_event="emitted"
  # dolt.compact.quarantine is the operator alert's event
  # (emit_compact_quarantine_event); the record of a proof quarantine must not
  # read as a second alert, so it goes out under its own name.
  _rd_event_type="dolt.compact.$_rd_kind"
  [ "$_rd_kind" != "quarantine" ] || _rd_event_type="dolt.compact.decision.quarantine"
  gc event emit "$_rd_event_type" --actor controller \
    --message "db=$_rd_db kind=$_rd_kind path=$_rd_path outcome=$_rd_outcome preflight_head=$_rd_preflight pre_reset_head_sampled=$_rd_prereset flatten_head=$_rd_fhead flatten_commit_parsed=$_rd_parsed flatten_commit_attributed=$_rd_attributed committed_root_check=[$_rd_root_check] drift_tables=[$_rd_tables] checkpoint=$_rd_checkpoint pre_reset_head_proven=$_rd_proven sequence_check=[$_rd_seq] content_check=[$_rd_content] fence_check=[$_rd_fence] content_target=$_rd_target descendants_after=$_rd_after ts=$_rd_ts" \
    >/dev/null 2>&1 || {
    _rd_event="not emitted"
    printf 'compact: db=%s WARN: %s event not emitted (path=%s outcome=%s)\n' "$_rd_db" "$_rd_event_type" "$_rd_path" "$_rd_outcome" >&2 || true
  }

  # Each value is escaped in its own step, so a failed escape is seen, not
  # written as an empty field.
  _rd_fail=""
  _rd_j_db=$(json_text "$_rd_db") || _rd_fail=1
  _rd_j_path=$(json_text "$_rd_path") || _rd_fail=1
  _rd_j_outcome=$(json_text "$_rd_outcome") || _rd_fail=1
  _rd_j_preflight=$(json_text "$_rd_preflight") || _rd_fail=1
  _rd_j_prereset=$(json_text "$_rd_prereset") || _rd_fail=1
  _rd_j_fhead=$(json_text "$_rd_fhead") || _rd_fail=1
  _rd_j_root=$(json_text "$_rd_root_check") || _rd_fail=1
  _rd_j_tables=$(json_text "$_rd_tables") || _rd_fail=1
  _rd_j_checkpoint=$(json_text "$_rd_checkpoint") || _rd_fail=1
  _rd_j_proven=$(json_text "$_rd_proven") || _rd_fail=1
  _rd_j_seq=$(json_text "$_rd_seq") || _rd_fail=1
  _rd_j_content=$(json_text "$_rd_content") || _rd_fail=1
  _rd_j_fence=$(json_text "$_rd_fence") || _rd_fail=1
  _rd_j_target=$(json_text "$_rd_target") || _rd_fail=1
  _rd_j_after=$(json_text "$_rd_after") || _rd_fail=1
  if [ -n "$_rd_fail" ] || [ -z "$_rd_j_db" ] || [ -z "$_rd_j_path" ] || [ -z "$_rd_j_outcome" ]; then
    printf 'compact: db=%s WARN: decision record not written (could not format it; kind=%s path=%s outcome=%s); the decision stands\n' \
      "$_rd_db" "$_rd_kind" "$_rd_path" "$_rd_outcome" >&2 || true
    return 0
  fi
  _rd_line="{\"ts\":\"$_rd_ts\",\"db\":\"$_rd_j_db\",\"kind\":\"$_rd_kind\",\"path\":\"$_rd_j_path\",\"outcome\":\"$_rd_j_outcome\",\"preflight_head\":\"$_rd_j_preflight\",\"pre_reset_head_sampled\":\"$_rd_j_prereset\",\"flatten_head\":\"$_rd_j_fhead\",\"flatten_commit_parsed\":$_rd_parsed,\"flatten_commit_attributed\":$_rd_attributed,\"committed_root_check\":\"$_rd_j_root\",\"drift_tables\":\"$_rd_j_tables\",\"checkpoint\":\"$_rd_j_checkpoint\",\"pre_reset_head_proven\":\"$_rd_j_proven\",\"sequence_check\":\"$_rd_j_seq\",\"content_check\":\"$_rd_j_content\",\"fence_check\":\"$_rd_j_fence\",\"content_target\":\"$_rd_j_target\",\"descendants_after\":\"$_rd_j_after\"}"

  _rd_rc=0
  (
    set +e
    _rd_lock="$compact_decisions_file.lock"
    _rd_tmp=""
    _rd_have_lock=0
    # Installed before the lock is taken: the trap removes the temp file, and
    # the lock only if this writer took it. A catchable signal exits through
    # the same path (an EXIT trap alone does not run when sh dies of a signal).
    trap 'rm -f "$_rd_tmp"; if [ "$_rd_have_lock" = 1 ]; then rm -f "$_rd_lock/pid"; rmdir "$_rd_lock"; fi' EXIT
    trap 'exit 129' HUP
    trap 'exit 130' INT
    trap 'exit 143' TERM
    mkdir -p "$PACK_STATE_DIR" || exit 3
    if [ -e "$compact_decisions_file" ] && [ ! -f "$compact_decisions_file" ]; then
      exit 4
    fi
    # Never broken by age. The lock holds its owner's pid (this compactor
    # run, $$); it is taken over only when that owner is provably not running
    # (no such process), or is this same run, whose records are written one at
    # a time, so a lock it holds now was left by an earlier writer that was
    # killed (SIGKILL, a crash). A lock with no readable pid is never taken.
    _rd_tries=0
    until mkdir "$_rd_lock" 2>/dev/null; do
      _rd_owner=$(cat "$_rd_lock/pid" 2>/dev/null) || _rd_owner=""
      case "$_rd_owner" in
        '' | *[!0-9]*) ;;
        *)
          if [ "$_rd_owner" = "$$" ] || ! kill -0 "$_rd_owner" 2>/dev/null; then
            # Move it aside in one step, then re-read the owner: if another
            # writer replaced the lock between the read and the move, this
            # moved a live lock, so it goes back untouched.
            _rd_stale="$_rd_lock.stale.$$"
            if mv "$_rd_lock" "$_rd_stale" 2>/dev/null; then
              if [ "$(cat "$_rd_stale/pid" 2>/dev/null)" = "$_rd_owner" ]; then
                rm -f "$_rd_stale/pid"
                rmdir "$_rd_stale" 2>/dev/null || true
                printf 'compact: decision ledger lock %s was left by pid %s, which is not running; taken over\n' \
                  "$_rd_lock" "$_rd_owner" >&3 || true
                continue
              fi
              mv "$_rd_stale" "$_rd_lock" 2>/dev/null || true
            fi
          fi
          ;;
      esac
      _rd_tries=$((_rd_tries + 1))
      [ "$_rd_tries" -lt 10 ] || exit 5
      sleep 1
    done
    _rd_have_lock=1
    printf '%s\n' "$$" > "$_rd_lock/pid" 2>/dev/null || true
    _rd_tmp=$(mktemp "$compact_decisions_file.XXXXXX") || exit 6
    if [ -f "$compact_decisions_file" ]; then
      tail -n "$((compact_decisions_max - 1))" "$compact_decisions_file" > "$_rd_tmp" || exit 7
      # A last line without its newline would glue the new record onto it.
      if [ -s "$_rd_tmp" ] && [ -n "$(tail -c 1 "$_rd_tmp")" ]; then
        printf '\n' >> "$_rd_tmp" || exit 7
      fi
    fi
    printf '%s\n' "$_rd_line" >> "$_rd_tmp" || exit 7
    mv -f "$_rd_tmp" "$compact_decisions_file" || exit 8
    _rd_tmp=""
    exit 0
  ) 3>&2 2>/dev/null || _rd_rc=$?
  if [ "$_rd_rc" -ne 0 ]; then
    case "$_rd_rc" in
      3) _rd_why="cannot create $PACK_STATE_DIR" ;;
      4) _rd_why="$compact_decisions_file is not a regular file" ;;
      5) _rd_why="its lock $compact_decisions_file.lock stayed held for 10s by a running owner, or one with no readable pid; remove it if no compactor is running" ;;
      129 | 130 | 143)
        if [ -e "$compact_decisions_file.lock" ]; then
          _rd_why="the writer was stopped by a signal (status $_rd_rc); its lock $compact_decisions_file.lock is still present"
        else
          _rd_why="the writer was stopped by a signal (status $_rd_rc); no lock is left"
        fi
        ;;
      6) _rd_why="cannot create a temp file" ;;
      7) _rd_why="cannot write the temp file" ;;
      8) _rd_why="cannot replace the ledger" ;;
      *) _rd_why="the writer ended with status $_rd_rc" ;;
    esac
    printf 'compact: db=%s WARN: decision record not written to %s (%s; kind=%s path=%s outcome=%s); the decision stands (its dolt.compact.%s event was %s)\n' \
      "$_rd_db" "$compact_decisions_file" "$_rd_why" "$_rd_kind" "$_rd_path" "$_rd_outcome" "$_rd_kind" "$_rd_event" >&2 || true
  fi
  return 0
}

# quarantine_notify_error holds why the last alert did not land, for the
# marker. Empty means delivered; callers reset it before each attempt.
quarantine_notify_error=""

# mail_compact_quarantine_alert DB TYPE MARKER REASON [CREATED_AT]
#   Send the quarantine alert; return 0 on delivery, 1 on a failed send with
#   the reason recorded in quarantine_notify_error. CONTRACT: call this ONLY as
#   a condition (e.g. `if mail_compact_quarantine_alert ...`), never as a bare
#   statement. The internal _ca_err=$(gc mail send ...) capture runs under
#   `set -eu`, so a bare-statement call would abort the whole compaction run on
#   a failed send -- the exact silent mid-cycle failure this alert exists to
#   prevent.
mail_compact_quarantine_alert() {
  _ca_db="$1"
  _ca_type="$2"
  _ca_path="$3"
  _ca_reason="$4"
  _ca_created_at="${5:-<unknown>}"
  _ca_msg="db=$_ca_db type=$_ca_type marker=$_ca_path reason=$_ca_reason created_at=$_ca_created_at recipient=$compact_alert_to"
  quarantine_notify_error=""
  exec 4>&1
  _ca_err=$(gc mail send "$compact_alert_to" --from controller -s "dolt compact quarantine: $_ca_db $_ca_type" -m "$_ca_msg" 2>&1 1>&4)
  _ca_status=$?
  exec 4>&-
  if [ "$_ca_status" -eq 0 ]; then
    return 0
  fi
  # A quarantine nobody is told about is a quarantine nobody clears, so an
  # undelivered alert has to be as loud as the quarantine itself.
  quarantine_notify_error=$(printf '%s' "$_ca_err" | tr '\n' ' ' | cut -c1-200)
  printf 'compact: db=%s quarantine alert did not reach recipient %s: %s\n' \
    "$_ca_db" "$compact_alert_to" "${quarantine_notify_error:-<no error output>}" >&2
  return 1
}

# marker_should_notify DIR DB REASON BACKSTOP_SECS
#   Fail-open dedup+backstop check: EMIT (return 0) unless DIR/DB's notify
#   sidecar already matches REASON and the marker instance exactly AND fewer
#   than BACKSTOP_SECS have elapsed since last_notified_ts. A missing/
#   unreadable marker or sidecar, a marker never notified before, a changed
#   reason or marker instance, or a missing/unparseable last_notified_ts all
#   emit — this must never wrongly suppress a real alert. BACKSTOP_SECS<=0
#   disables the backstop re-notify
#   (dedup holds forever once a reason has been notified, matching the
#   original notify-once-per-distinct-state contract). Shared by quarantine,
#   pending-push, and pending-gc markers — their sidecars carry the same
#   seen_count/notify_count/last_notified_ts/last_notified_reason shape.
#   Mirrors the notify-once-per-distinct-state marker shape in
#   gc-management's packs/maintainer-pr-review/scripts/hold-notice-lib.sh,
#   extended with a time backstop so an unresolved condition cannot go
#   silent forever.
marker_should_notify() {
  _mn_dir="$1"
  _mn_db="$2"
  _mn_reason="$3"
  _mn_backstop_secs="$4"

  _mn_marker=$(compact_marker_path "$_mn_dir" "$_mn_db")
  [ -f "$_mn_marker" ] && [ -r "$_mn_marker" ] || return 0

  _mn_prev_reason=$(compact_notify_state_value "$_mn_dir" "$_mn_db" last_notified_reason || true)
  [ -n "$_mn_prev_reason" ] || return 0
  [ "$_mn_prev_reason" = "$_mn_reason" ] || return 0

  _mn_created_at=$(compact_marker_value "$_mn_dir" "$_mn_db" created_at || true)
  _mn_prev_created_at=$(compact_notify_state_value "$_mn_dir" "$_mn_db" last_notified_created_at || true)
  if [ -n "$_mn_prev_created_at" ] && [ "$_mn_prev_created_at" != "$_mn_created_at" ]; then
    return 0
  fi

  [ "$_mn_backstop_secs" -gt 0 ] 2>/dev/null || return 1

  _mn_last_ts=$(compact_notify_state_value "$_mn_dir" "$_mn_db" last_notified_ts || true)
  _mn_last_epoch=$(parse_compact_timestamp "$_mn_last_ts" || true)
  [ -n "$_mn_last_epoch" ] || return 0

  _mn_now_epoch=$(date -u +%s)
  _mn_age=$(( _mn_now_epoch - _mn_last_epoch ))
  [ "$_mn_age" -lt 0 ] && _mn_age=0
  [ "$_mn_age" -ge "$_mn_backstop_secs" ] && return 0
  return 1
}

# record_marker_notify_state DIR DB REASON EMITTED
#   Writes notify-bookkeeping fields (seen_count, notify_count,
#   last_notified_ts, last_notified_reason, last_notified_created_at,
#   last_notify_error) to a dedicated sidecar. DB's evidence marker in DIR is
#   never rewritten. EMITTED=1 bumps notify_count, stamps the notified state,
#   and clears last_notify_error; EMITTED=0 bumps seen_count and records ERROR,
#   so a marker stuck at notify_count=0 says why instead of leaving the
#   operator to guess. A missing marker or write failure is a silent no-op —
#   bookkeeping must never block or fail compaction.
record_marker_notify_state() {
  _mn_dir="$1"
  _mn_db="$2"
  _mn_reason="$3"
  _mn_emitted="$4"
  _mn_error="${5:-}"

  _mn_marker=$(compact_marker_path "$_mn_dir" "$_mn_db")
  [ -f "$_mn_marker" ] && [ -r "$_mn_marker" ] || return 0
  _mn_state_dir=$(compact_notify_state_dir "$_mn_dir")
  _mn_state=$(compact_marker_path "$_mn_state_dir" "$_mn_db")
  if [ -f "$_mn_state" ] && [ ! -r "$_mn_state" ]; then
    return 0
  fi

  _mn_seen_count=$(compact_notify_state_value "$_mn_dir" "$_mn_db" seen_count || true)
  case "$_mn_seen_count" in ''|*[!0-9]*) _mn_seen_count=0 ;; esac
  _mn_seen_count=$((_mn_seen_count + 1))

  _mn_notify_count=$(compact_notify_state_value "$_mn_dir" "$_mn_db" notify_count || true)
  case "$_mn_notify_count" in ''|*[!0-9]*) _mn_notify_count=0 ;; esac
  _mn_last_ts=$(compact_notify_state_value "$_mn_dir" "$_mn_db" last_notified_ts || true)
  _mn_last_reason=$(compact_notify_state_value "$_mn_dir" "$_mn_db" last_notified_reason || true)
  _mn_last_created_at=$(compact_notify_state_value "$_mn_dir" "$_mn_db" last_notified_created_at || true)
  _mn_current_created_at=$(compact_marker_value "$_mn_dir" "$_mn_db" created_at || true)
  _mn_last_error="$_mn_error"
  if [ "$_mn_emitted" = "1" ]; then
    _mn_notify_count=$((_mn_notify_count + 1))
    _mn_last_ts=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    _mn_last_reason="$_mn_reason"
    _mn_last_created_at="$_mn_current_created_at"
    _mn_last_error=""
  elif [ -z "$_mn_last_created_at" ] && [ -n "$_mn_last_reason" ]; then
    # Migrate legacy in-marker cadence state to the sidecar without paging or
    # touching the evidence marker. Pin it to the marker instance that carried
    # the legacy fields so a later replacement with the same reason still
    # alerts immediately.
    _mn_last_created_at="$_mn_current_created_at"
  fi

  _mn_old_umask=$(umask)
  umask 077
  if ! mkdir -p "$_mn_state_dir"; then
    umask "$_mn_old_umask"
    return 0
  fi
  _mn_tmp=$(mktemp "$_mn_state_dir/$_mn_db.tmp.XXXXXX") || {
    umask "$_mn_old_umask"
    return 0
  }
  umask "$_mn_old_umask"
  if ! {
    printf 'db=%s\n' "$_mn_db"
    printf 'marker_kind=%s\n' "$(basename "$_mn_dir")"
    printf 'seen_count=%s\n' "$_mn_seen_count"
    printf 'notify_count=%s\n' "$_mn_notify_count"
    printf 'last_notified_ts=%s\n' "$_mn_last_ts"
    printf 'last_notified_reason=%s\n' "$_mn_last_reason"
    printf 'last_notified_created_at=%s\n' "$_mn_last_created_at"
    printf 'last_notify_error=%s\n' "$_mn_last_error"
  } > "$_mn_tmp" 2>/dev/null; then
    rm -f "$_mn_tmp"
    return 0
  fi
  if ! grep -q '^db=' "$_mn_tmp" 2>/dev/null; then
    rm -f "$_mn_tmp"
    return 0
  fi
  mv -f "$_mn_tmp" "$_mn_state" || rm -f "$_mn_tmp"
  return 0
}

# report_existing_quarantine DB
#   Diagnostic + alert path for a compact/bare-gc invocation that hit an
#   already-quarantined database. The event still fires every cycle; the
#   mail is gated by marker_should_notify so a stable quarantine reason
#   pages on discovery and then again only after the renotify backstop
#   elapses, instead of once ever or on every single cycle.
report_existing_quarantine() {
  db="$1"
  # One run reports many dbs; a prior db's send failure is not this db's.
  quarantine_notify_error=""
  quarantine_marker=$(compact_marker_path "$quarantine_dir" "$db")
  quarantine_reason=$(compact_marker_value "$quarantine_dir" "$db" reason || true)
  quarantine_created_at=$(compact_marker_value "$quarantine_dir" "$db" created_at || true)
  print_existing_quarantine_marker "$db" "$quarantine_marker" "$quarantine_reason" "$quarantine_created_at"

  emit_compact_quarantine_event "$db" "compact-quarantine" "$quarantine_marker" "${quarantine_reason:-<unknown>}" "${quarantine_created_at:-<unknown>}"

  quarantine_alert_emitted=0
  if marker_should_notify "$quarantine_dir" "$db" "${quarantine_reason:-<unknown>}" "$compact_renotify_backstop_secs"; then
    quarantine_seen_count=$(compact_notify_state_value "$quarantine_dir" "$db" seen_count || true)
    case "$quarantine_seen_count" in ''|*[!0-9]*) quarantine_seen_count=0 ;; esac
    if mail_compact_quarantine_alert "$db" "compact-quarantine" "$quarantine_marker" "${quarantine_reason:-<unknown>} seen=$((quarantine_seen_count + 1))" "${quarantine_created_at:-<unknown>}"; then
      quarantine_alert_emitted=1
    fi
  fi
  record_marker_notify_state "$quarantine_dir" "$db" "${quarantine_reason:-<unknown>}" "$quarantine_alert_emitted" "$quarantine_notify_error"
}

ensure_compact_marker_writable() {
  dir="$1"
  db="$2"

  old_umask=$(umask)
  umask 077
  if ! mkdir -p "$dir"; then
    umask "$old_umask"
    printf 'compact: db=%s unable to create marker directory %s\n' "$db" "$dir" >&2
    return 1
  fi
  probe=$(mktemp "$dir/.$db.probe.XXXXXX") || {
    umask "$old_umask"
    printf 'compact: db=%s unable to create marker in %s\n' "$db" "$dir" >&2
    return 1
  }
  umask "$old_umask"

  if ! printf 'probe\n' > "$probe"; then
    rm -f "$probe"
    printf 'compact: db=%s unable to write marker probe %s\n' "$db" "$probe" >&2
    return 1
  fi
  if ! rm -f "$probe"; then
    printf 'compact: db=%s unable to remove marker probe %s\n' "$db" "$probe" >&2
    return 1
  fi
  return 0
}

ensure_repair_marker_paths_writable() {
  db="$1"
  remote="$2"

  ensure_compact_marker_writable "$quarantine_dir" "$db" || return 1
  ensure_compact_marker_writable "$pending_gc_dir" "$db" || return 1
  ensure_compact_marker_writable "$in_progress_dir" "$db" || return 1
  if [ -n "$remote" ]; then
    ensure_compact_marker_writable "$pending_push_dir" "$db" || return 1
  fi
  return 0
}

write_pending_push_marker() {
  db="$1"
  remote="$2"
  expected_remote_head="${3:-}"
  expected_remote_head_verified="${4:-0}"
  compacted_from_head="${5:-}"
  reason="$6"
  local_branch="${7:-main}"
  remote_branch="${8:-$local_branch}"

  write_compact_marker "${push_marker_dir:-$pending_push_dir}" "${push_marker_key:-$db}" "$reason" \
    "remote=$remote" \
    "expected_remote_head=$expected_remote_head" \
    "expected_remote_head_verified=$expected_remote_head_verified" \
    "compacted_from_head=$compacted_from_head" \
    "local_branch=$local_branch" \
    "remote_branch=$remote_branch"
}

write_pending_gc_marker() {
  _pg_db="$1"
  _pg_reason="$2"
  _pg_remote="${3:-}"
  _pg_expected_remote_head="${4:-}"
  _pg_expected_remote_head_verified="${5:-0}"
  _pg_compacted_from_head="${6:-}"
  _pg_local_branch="${7:-main}"
  _pg_remote_branch="${8:-$_pg_local_branch}"

  compact_v2_evidence_marker "$pending_gc_dir" "$_pg_db" "$_pg_reason" \
    "flatten_preflight_head=${head:-}" \
    "flatten_checkpoint=${checkpoint_commit:-}" \
    "flatten_pre_reset_head_proven=${flatten_pre_reset_head:-}" \
    "flatten_head=${flatten_head:-}" \
    "flatten_sequence_check=${flatten_sequence_result:-not run}" \
    "flatten_content_check=${flatten_content_result:-not run}" \
    "flatten_fence_check=${flatten_fence_result:-not run}" \
    "remote=$_pg_remote" \
    "expected_remote_head=$_pg_expected_remote_head" \
    "expected_remote_head_verified=$_pg_expected_remote_head_verified" \
    "compacted_from_head=$_pg_compacted_from_head" \
    "local_branch=$_pg_local_branch" \
    "remote_branch=$_pg_remote_branch"
}

compact_marker_value() {
  dir="$1"
  db="$2"
  key="$3"
  marker=$(compact_marker_path "$dir" "$db")
  [ -f "$marker" ] || return 1
  awk -v prefix="$key=" 'index($0, prefix) == 1 { print substr($0, length(prefix) + 1); exit }' "$marker"
}

compact_marker_summary_value() {
  dir="$1"
  db="$2"
  key="$3"
  value=$(compact_marker_value "$dir" "$db" "$key" || true)
  if [ -n "$value" ]; then
    printf ' %s=%s' "$key" "$value"
  fi
}

print_existing_quarantine_marker() {
  db="$1"
  marker="$2"
  reason="$3"
  created_at="$4"

  printf 'compact: db=%s integrity quarantine marker exists at %s reason=%s created_at=%s%s%s%s%s%s%s%s%s%s%s%s%s%s — manual intervention required before compaction or GC\n' \
    "$db" "$marker" "${reason:-<unknown>}" "${created_at:-<unknown>}" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" integrity_table_drift)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" database_value_hash_drift)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" flatten_preflight_head)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" flatten_preflight_ref)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" flatten_pre_reset_head)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" flatten_head)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" flatten_post_verify_head)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" live_gate_failed_step)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" live_gate_failure)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" live_gate_probe_failure)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" live_gate_data_dir_entry_after)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" live_gate_pre_compaction_head)" \
    "$(compact_marker_summary_value "$quarantine_dir" "$db" decision)" >&2
  if [ "$reason" = "$live_gate_quarantine_reason" ]; then
    printf 'compact: db=%s quarantine recovery: restore the database from a backup only if %s is gone; if it is still on disk, restart the Dolt server (gc dolt restart) instead. Confirm the server serves it with gc dolt sql -q "USE %s; SELECT HASHOF('"'"'HEAD'"'"')" (compare that HEAD with the pre-compaction HEAD=%s) and gc bd list --rig <rig> --limit 1, then remove %s and any pending-GC or pending-push marker that predates the restore, and rerun gc dolt compact --dry-run --only-db %s; see "Compact Quarantine Reasons" in docs/troubleshooting/dolt-bloat-recovery.md\n' \
      "$db" "$(live_gate_data_dir_entry "$db")" "$db" "$(compact_marker_value "$quarantine_dir" "$db" live_gate_pre_compaction_head || true)" "$marker" "$db" >&2
    return 0
  fi
  printf 'compact: db=%s quarantine recovery: keep marker unless git status is clean, the Dolt server is reachable, live bead queries are healthy, and marker diff/hash evidence proves no data loss (DOLT_DIFF_STAT the flatten_preflight_ref branch against flatten_head when the raw preflight hash is gone); then remove %s and rerun gc dolt compact --gc-only --only-db %s\n' \
    "$db" "$marker" "$db" >&2
}

write_quarantine_marker() {
  db="$1"
  reason="$2"
  shift 2

  compact_v2_evidence_marker "$quarantine_dir" "$db" "$reason" \
    "flatten_preflight_head=${head:-}" \
    "flatten_preflight_ref=${flatten_preflight_ref:-}" \
    "flatten_pre_reset_head=${head_before_reset:-}" \
    "flatten_head=${flatten_head:-}" \
    "flatten_post_verify_head=${post_verify_head:-}" \
    "preflight_db_value_hash=${preflight_hash:-}" \
    "postflight_db_value_hash=${postflight_hash:-}" \
    "decision=preserve_marker_manual_review_required" \
    "clear_decision=clear_only_after_clean_worktree_reachable_server_healthy_bead_queries_and_diff_hash_evidence_proves_no_loss" \
    "$@"
}

# compact_v2_evidence_marker DIR DB REASON [FIELD=VALUE...] — a marker with
# the v2 evidence (ga-xluyfg.3): the proof version, this run's token and
# branch, the base, the checkpoint K, the proven pre-reset head P, the
# flatten head, the content target, and both proofs' results. Each value is
# this run's own observation or empty: flatten_database clears the proof
# state per database before the flatten. Extra fields follow.
compact_v2_evidence_marker() {
  _ev_dir="$1"
  _ev_db="$2"
  _ev_reason="$3"
  shift 3
  write_compact_marker "$_ev_dir" "$_ev_db" "$_ev_reason" \
    "marker_version=2" \
    "proof_version=$compact_proof_version" \
    "run_token=${compact_run_token:-}" \
    "flatten_branch=${flatten_branch:-}" \
    "flatten_base=${flatten_base:-}" \
    "flatten_content_target=${flatten_content_target:-}" \
    "flatten_content_tables=${flatten_content_tables:-}" \
    "flatten_descendants_after=${flatten_descendants_after:-}" \
    "$@" \
    "marker_end=${compact_run_token:-}"
}

# marker_carries_this_run DIR DB — true when DIR/DB is a regular file (not a
# link, not a directory) whose run_token and closing marker_end both name
# this run: the marker installed at its exact final path, complete. Checked
# before the in-progress marker is lifted in favour of it (GPT-6.2 Astra on
# #415: a directory at the marker path takes the rename inside it, and a
# field write that fails mid-file is not seen by the writer).
marker_carries_this_run() {
  _mc_path=$(compact_marker_path "$1" "$2")
  [ -n "${compact_run_token:-}" ] || return 1
  [ -f "$_mc_path" ] && [ ! -L "$_mc_path" ] || return 1
  [ "$(compact_marker_value "$1" "$2" run_token || true)" = "$compact_run_token" ] || return 1
  [ "$(awk 'index($0, "marker_end=") == 1 { v = substr($0, 12) } END { print v }' "$_mc_path" 2>/dev/null || true)" = "$compact_run_token" ]
}

# write_in_progress_marker DB — the durable GC block for the flatten about to
# run (ga-xluyfg.3), written and read back before the invocation that holds
# the reset. Fails (and the flatten must not start) unless the marker reads
# back as version 2 with this run's token.
write_in_progress_marker() {
  _ip_db="$1"
  if ! write_compact_marker "$in_progress_dir" "$_ip_db" "$compact_in_progress_reason" \
    "marker_version=2" \
    "run_token=$compact_run_token" \
    "pid=$$" \
    "flatten_branch=$flatten_branch" \
    "flatten_base=$flatten_base" \
    "flatten_preflight_head=$head" \
    "flatten_checkpoint_message=$compact_checkpoint_message" \
    "decision=preserve_marker_manual_review_required" \
    "clear_decision=see_docs_troubleshooting_dolt-bloat-recovery_a_flatten_in_progress" \
    "marker_end=$compact_run_token"; then
    return 1
  fi
  _ip_token=$(compact_marker_value "$in_progress_dir" "$_ip_db" run_token || true)
  _ip_version=$(compact_marker_value "$in_progress_dir" "$_ip_db" marker_version || true)
  if ! marker_carries_this_run "$in_progress_dir" "$_ip_db" || [ "$_ip_version" != "2" ]; then
    printf 'compact: db=%s in-progress marker did not read back (run_token=%s marker_version=%s)\n' \
      "$_ip_db" "${_ip_token:-<empty>}" "${_ip_version:-<empty>}" >&2
    return 1
  fi
  printf 'compact: db=%s in-progress marker written at %s (run %s)\n' \
    "$_ip_db" "$(compact_marker_path "$in_progress_dir" "$_ip_db")" "$compact_run_token" >&2
  return 0
}

# lift_in_progress_marker DB WHY — removes this run's in-progress marker once
# its outcome is on record: a certified proof, a pending-GC or quarantine
# marker written, or a restore to the pre-flight head. A marker with another
# run's token is left in place. Fails when the marker is not this run's or
# cannot be removed; the marker then stands and the next run reports it.
lift_in_progress_marker() {
  _li_db="$1"
  _li_why="$2"
  _li_marker=$(compact_marker_path "$in_progress_dir" "$_li_db")
  _li_token=$(compact_marker_value "$in_progress_dir" "$_li_db" run_token || true)
  if [ -z "${compact_run_token:-}" ] || [ "$_li_token" != "$compact_run_token" ]; then
    printf 'compact: db=%s in-progress marker at %s does not carry this run (want %s, found %s) — leaving it\n' \
      "$_li_db" "$_li_marker" "${compact_run_token:-<none>}" "${_li_token:-<none>}" >&2
    return 1
  fi
  rm -f "$_li_marker" 2>/dev/null || true
  if [ -e "$_li_marker" ]; then
    printf 'compact: db=%s unable to remove in-progress marker %s — it blocks GC until removed by hand\n' \
      "$_li_db" "$_li_marker" >&2
    return 1
  fi
  printf 'compact: db=%s in-progress marker lifted: %s\n' "$_li_db" "$_li_why" >&2
  return 0
}

# note_in_progress_outcome DB OUTCOME — appends what happened to this run's
# in-progress marker when it must stay although the run did reach an end it
# can describe (a failed flatten call). Best effort: the marker stands either
# way, and the next report prints the line.
note_in_progress_outcome() {
  _no_path=$(compact_marker_path "$in_progress_dir" "$1")
  [ "$(compact_marker_value "$in_progress_dir" "$1" run_token || true)" = "${compact_run_token:-}" ] || return 0
  printf 'outcome=%s\n' "$2" >> "$_no_path" 2>/dev/null || true
}

# in_progress_marker_blocks DB — true (0) when an in-progress marker stands
# for DB, after reporting it. The compactor's lock admits one run at a time,
# so a marker found here belongs to a run that died after writing it and
# before its verdict: its flatten may be unproven. Reported through the
# quarantine alert path (an event every run, mail on first sight and again
# after the renotify backstop); never cleared automatically.
in_progress_marker_blocks() {
  _ib_db="$1"
  _ib_marker=$(compact_marker_path "$in_progress_dir" "$_ib_db")
  quarantine_notify_error=""
  # Fail closed: a state directory or marker directory this run cannot
  # search or read, or an entry at the marker path that is not a readable
  # regular file, may hide a marker (GPT-6.2 Astra on #415). Refused and
  # reported like a stranded marker, never read as absent. A state directory
  # that does not appear to exist is created here: on a fresh city that
  # succeeds (no marker can exist), while one hidden by an unreadable parent
  # fails to be created, which refuses.
  _ib_unreadable=""
  if [ ! -e "$PACK_STATE_DIR" ] && [ ! -L "$PACK_STATE_DIR" ] && ! mkdir -p "$PACK_STATE_DIR" 2>/dev/null; then
    _ib_unreadable="state directory $PACK_STATE_DIR cannot be looked up or created"
  fi
  for _ib_d in "$PACK_STATE_DIR" "$in_progress_dir"; do
    [ -z "$_ib_unreadable" ] || break
    if [ -e "$_ib_d" ] || [ -L "$_ib_d" ]; then
      if [ ! -d "$_ib_d" ] || [ ! -r "$_ib_d" ] || [ ! -x "$_ib_d" ]; then
        _ib_unreadable="directory $_ib_d cannot be read"
        break
      fi
    else
      break
    fi
  done
  if [ -z "$_ib_unreadable" ] && { [ -e "$_ib_marker" ] || [ -L "$_ib_marker" ]; }; then
    if [ ! -f "$_ib_marker" ] || [ ! -r "$_ib_marker" ]; then
      _ib_unreadable="marker path $_ib_marker is not a readable file"
    fi
  fi
  if [ -n "$_ib_unreadable" ]; then
    _ib_reason="in-progress marker cannot be checked: $_ib_unreadable"
    printf 'compact: db=%s %s — refusing compaction and GC until it can be checked\n' "$_ib_db" "$_ib_reason" >&2
    emit_compact_quarantine_event "$_ib_db" "compact-in-progress" "$_ib_marker" "$_ib_reason" "<unknown>"
    if mail_compact_quarantine_alert "$_ib_db" "compact-in-progress" "$_ib_marker" "$_ib_reason" "<unknown>"; then :; fi
    return 0
  fi
  [ -f "$_ib_marker" ] || return 1
  _ib_created_at=$(compact_marker_value "$in_progress_dir" "$_ib_db" created_at || true)
  _ib_token=$(compact_marker_value "$in_progress_dir" "$_ib_db" run_token || true)
  _ib_head=$(compact_marker_value "$in_progress_dir" "$_ib_db" flatten_preflight_head || true)
  _ib_outcome=$(awk 'index($0, "outcome=") == 1 { v = substr($0, 9) } END { print v }' "$_ib_marker" 2>/dev/null || true)
  _ib_reason="in-progress marker left by run ${_ib_token:-<unknown>}: that run ended without a quarantine or pending-GC marker recording its verdict (killed, crashed, or its marker install failed; its stderr and compact-decisions.jsonl say which), so its flatten may be unproven"
  printf 'compact: db=%s in-progress marker exists at %s run_token=%s created_at=%s flatten_preflight_head=%s — a compaction run ended without recording its verdict in a marker; manual review required before compaction or GC\n' \
    "$_ib_db" "$_ib_marker" "${_ib_token:-<unknown>}" "${_ib_created_at:-<unknown>}" "${_ib_head:-<unknown>}" >&2
  if [ -n "$_ib_outcome" ]; then
    printf 'compact: db=%s that run recorded: %s\n' "$_ib_db" "$_ib_outcome" >&2
  fi
  printf 'compact: db=%s in-progress recovery: keep %s until the steps in docs/troubleshooting/dolt-bloat-recovery.md ("A flatten in progress, or a run that ended without a verdict") prove nothing was lost; then remove it and rerun gc dolt compact --only-db %s\n' \
    "$_ib_db" "$_ib_marker" "$_ib_db" >&2
  emit_compact_quarantine_event "$_ib_db" "compact-in-progress" "$_ib_marker" "$_ib_reason" "${_ib_created_at:-<unknown>}"
  _ib_emitted=0
  if marker_should_notify "$in_progress_dir" "$_ib_db" "$_ib_reason" "$compact_renotify_backstop_secs"; then
    if mail_compact_quarantine_alert "$_ib_db" "compact-in-progress" "$_ib_marker" "$_ib_reason" "${_ib_created_at:-<unknown>}"; then
      _ib_emitted=1
    fi
  fi
  record_marker_notify_state "$in_progress_dir" "$_ib_db" "$_ib_reason" "$_ib_emitted" "$quarantine_notify_error"
  return 0
}

# parse_compact_timestamp TIMESTAMP
#   Parses a UTC "%Y-%m-%dT%H:%M:%SZ" marker timestamp field to epoch
#   seconds, trying GNU date then BSD date. Empty or non-timestamp-charset
#   input fails without invoking date.
parse_compact_timestamp() {
  _pt_ts="$1"
  [ -n "$_pt_ts" ] || return 1
  case "$_pt_ts" in
    *[!0-9TZ:.-]*)
      return 1
      ;;
  esac
  date -u -d "$_pt_ts" +%s 2>/dev/null ||
    date -ju -f "%Y-%m-%dT%H:%M:%SZ" "$_pt_ts" +%s 2>/dev/null
}

compact_marker_created_at_epoch() {
  dir="$1"
  db="$2"
  created_at=$(compact_marker_value "$dir" "$db" created_at || true)
  parse_compact_timestamp "$created_at"
}

# ensure_remote_push_retry_fresh DIR DB MARKER_LABEL
#   Gates an automatic remote-push retry on marker age: markers older than
#   pending_push_max_age_secs fail the retry and alert. The alert event
#   fires every cycle; the alert mail is gated by marker_should_notify so
#   an unresolved stale marker pages on first detection and then again only
#   after the renotify backstop elapses, instead of on every single cycle
#   (previously: unconditional mail on every invocation past max-age).
ensure_remote_push_retry_fresh() {
  dir="$1"
  db="$2"
  marker_label="$3"

  created_epoch=$(compact_marker_created_at_epoch "$dir" "$db" || true)
  if [ -z "$created_epoch" ]; then
    printf 'compact: db=%s %s marker has missing or invalid created_at — manual review required before remote push retry\n' \
      "$db" "$marker_label" >&2
    return 1
  fi
  now_epoch=$(date -u +%s)
  age_secs=$(( now_epoch - created_epoch ))
  if [ "$age_secs" -lt 0 ]; then
    age_secs=0
  fi
  if [ "$age_secs" -gt "$pending_push_max_age_secs" ]; then
    printf 'compact: db=%s %s marker is stale age=%ss max_age=%ss — manual review required before remote push retry\n' \
      "$db" "$marker_label" "$age_secs" "$pending_push_max_age_secs" >&2
    stale_reason="$marker_label marker is stale"
    stale_marker_path=$(compact_marker_path "$dir" "$db")
    stale_marker_type=$(basename "$dir")
    stale_created_at=$(compact_marker_value "$dir" "$db" created_at || true)
    emit_compact_quarantine_event "$db" "$stale_marker_type" "$stale_marker_path" "$stale_reason" "$stale_created_at"
    if marker_should_notify "$dir" "$db" "$stale_reason" "$compact_renotify_backstop_secs"; then
      stale_seen_count=$(compact_notify_state_value "$dir" "$db" seen_count || true)
      case "$stale_seen_count" in ''|*[!0-9]*) stale_seen_count=0 ;; esac
      if mail_compact_quarantine_alert "$db" "$stale_marker_type" "$stale_marker_path" "$stale_reason age=${age_secs}s seen=$((stale_seen_count + 1))" "$stale_created_at"; then
        record_marker_notify_state "$dir" "$db" "$stale_reason" 1
      else
        record_marker_notify_state "$dir" "$db" "$stale_reason" 0
      fi
    else
      record_marker_notify_state "$dir" "$db" "$stale_reason" 0
    fi
    return 1
  fi
  return 0
}

recover_legacy_pending_push_contract() {
  db="$1"

  legacy_remote=$(select_remote "$db") || return 1
  if [ -z "$legacy_remote" ]; then
    printf 'compact: db=%s legacy pending_push marker recovery found no remote — manual intervention required\n' \
      "$db" >&2
    return 1
  fi
  valid_remote_name "$legacy_remote" || {
    printf 'compact: db=%s legacy pending_push marker recovery found invalid remote=%s — manual intervention required\n' \
      "$db" "$legacy_remote" >&2
    return 1
  }

  legacy_active=$(query_single_cell "$db" "active branch probe failed" "SELECT active_branch()" 2>/dev/null || true)
  if [ -z "$legacy_active" ] || ! valid_branch_name "$legacy_active"; then
    printf 'compact: db=%s legacy pending_push marker recovery requires resolved active branch — manual intervention required\n' \
      "$db" >&2
    return 1
  fi

  legacy_override=$(refspec_env_value "$db") || return 1
  if [ -n "$legacy_override" ]; then
    legacy_parts=$(refspec_parts "$legacy_override") || {
      printf 'compact: db=%s legacy pending_push marker recovery found invalid refspec override=%s — manual intervention required\n' \
        "$db" "$legacy_override" >&2
      return 1
    }
    legacy_local_branch=$(printf '%s\n' "$legacy_parts" | sed -n '1p')
    legacy_remote_branch=$(printf '%s\n' "$legacy_parts" | sed -n '2p')
    if [ "$legacy_local_branch" != "$legacy_active" ]; then
      printf 'compact: db=%s legacy pending_push marker recovery local branch=%s does not match active branch=%s — manual intervention required\n' \
        "$db" "$legacy_local_branch" "$legacy_active" >&2
      return 1
    fi
  else
    legacy_local_branch="$legacy_active"
    legacy_remote_branch="$legacy_active"
  fi

  legacy_remote_head=$(remote_branch_head "$db" "$legacy_remote" "$legacy_remote_branch") || return 1
  if [ -z "$legacy_remote_head" ]; then
    printf 'compact: db=%s legacy pending_push marker recovery requires non-empty remote HEAD — manual intervention required\n' \
      "$db" >&2
    return 1
  fi
  case "$legacy_remote_head" in
    *[!A-Za-z0-9]*)
      printf 'compact: db=%s legacy pending_push marker recovery found invalid remote HEAD=%s — manual intervention required\n' \
        "$db" "$legacy_remote_head" >&2
      return 1
      ;;
  esac

  legacy_in_local=$(commit_exists_in_local_log "$db" "$legacy_remote_head") || return 1
  if [ "$legacy_in_local" != "1" ]; then
    printf 'compact: db=%s legacy pending_push marker recovery requires remote HEAD=%s in local history; got=%s — manual intervention required\n' \
      "$db" "$legacy_remote_head" "${legacy_in_local:-<empty>}" >&2
    return 1
  fi

  printf '%s\n%s\n%s\n%s\n' "$legacy_remote" "$legacy_local_branch" "$legacy_remote_branch" "$legacy_remote_head"
  return 0
}

clear_compact_marker() {
  dir="$1"
  db="$2"
  rm -f "$(compact_marker_path "$dir" "$db")"
}

# explain_full_gc_cancellation DB ERR_FILE ELAPSED
#   One extra stderr line after a failed
#   CALL DOLT_GC('--full', '--archive-level=0') that ended the
#   way a sql-server read deadline ends a statement. The sql-server reports a
#   statement that outran listener.read_timeout_millis as `connection was
#   closed` or `row read wait bigger than connection timeout` (the pair
#   mol-dog-backup.sh classifies for `dolt backup sync`); DOLT_GC also surfaces
#   the kill as `context canceled` through its own context, so this set is a
#   superset of that one. DOLT_GC produces no rows until it finishes, so the
#   timeout caps the whole reclaim.
#
#   The signature alone cannot tell the deadline from another cancellation (a
#   server stop or restart, a dropped connection). ELAPSED is the statement's
#   wall time, measured from before it started, so a deadline kill always has
#   ELAPSED >= ceiling - 1s; the ceiling is blamed only when ELAPSED reached it.
#   Both managed config writers render the file right before they launch the
#   server, so it holds the running server's value. GC_DOLT_READ_TIMEOUT_MILLIS
#   in this command's env is not read: it carries city.toml's current value,
#   which an edit makes differ from the running server's until gc dolt restart.
#   With no readable config the line is hedged. An explicit external-local
#   target reads only GC_DOLT_CONFIG_FILE, never the managed pack state, and
#   gets a target-neutral remedy.
explain_full_gc_cancellation() {
  db="$1"
  err_file="$2"
  gc_elapsed="$3"
  [ -s "$err_file" ] || return 0
  gc_stderr=$(tr '\n' ' ' <"$err_file")
  case "$gc_stderr" in
    *"connection was closed"*|*"row read wait bigger than connection timeout"*|*"context canceled"*) ;;
    *) return 0 ;;
  esac
  if [ "$explicit_external_local_dolt" = "1" ]; then
    gc_server="sql-server"
    gc_server_config="${GC_DOLT_CONFIG_FILE:-}"
    gc_remedy="raise it in that sql-server's own config, then restart the server"
  else
    gc_server="managed sql-server"
    gc_server_config="${GC_DOLT_CONFIG_FILE:-${DOLT_STATE_DIR:-}/dolt-config.yaml}"
    gc_remedy='raise it via city.toml [dolt] read_timeout_millis (keep it under half of write_timeout_millis), then gc dolt restart (see docs/troubleshooting/dolt-bloat-recovery.md "A full GC canceled at the read timeout")'
  fi
  gc_ceiling=""
  if [ -n "$gc_server_config" ] && [ -r "$gc_server_config" ]; then
    gc_ceiling=$(sed -n 's/^[[:space:]]*read_timeout_millis:[[:space:]]*\([1-9][0-9]*\).*/\1/p' "$gc_server_config" | sed -n '1p')
  fi
  if [ -z "$gc_ceiling" ]; then
    printf 'compact: db=%s DOLT_GC was canceled after %ss, most likely by the %s at its listener.read_timeout_millis ceiling — DOLT_GC produces no rows until it finishes, so that timeout caps the whole reclaim; if the sql-server log shows an i/o timeout on that connection, %s\n' \
      "$db" "$gc_elapsed" "$gc_server" "$gc_remedy" >&2
    return 0
  fi
  if [ "$(( (gc_elapsed + 1) * 1000 ))" -lt "$gc_ceiling" ]; then
    printf 'compact: db=%s DOLT_GC was canceled after %ss, before the listener.read_timeout_millis=%s ceiling in %s, so that timeout did not end it — look in the sql-server log for a stop, restart, or dropped connection\n' \
      "$db" "$gc_elapsed" "$gc_ceiling" "$gc_server_config" >&2
    return 0
  fi
  printf 'compact: db=%s the %s ended DOLT_GC after %ss at its listener.read_timeout_millis=%s ceiling in %s — DOLT_GC produces no rows until it finishes, so that timeout caps the whole reclaim and the next full GC hits the same ceiling; %s\n' \
    "$db" "$gc_server" "$gc_elapsed" "$gc_ceiling" "$gc_server_config" "$gc_remedy" >&2
}

# Live-database gate. A flatten or DOLT_GC rewrites a live database's storage
# under the running sql-server, and a rewrite that goes wrong can leave the
# database out of the data dir while the statement itself reports success. Every
# per-database pass that reaches a storage rewrite arms the gate immediately
# before its first rewrite and checks it after each one: a database whose
# <data_dir>/<db>/.dolt directory was present before the pass must still be
# present, and the server must still serve the database with a resolvable HEAD.
# A failed check quarantines the database, sets live_gate_failed, and makes the
# pass return 1 before any further statement touches the database.
#
# The gate state is shared shell globals (POSIX sh has no locals), so every
# helper uses an _lg_ prefix and must run in the current shell, never in a
# pipeline or command substitution.
live_gate_quarantine_reason="live database unavailable after compaction"
live_probe_query="SELECT CONCAT(DATABASE(), ':', HASHOF('HEAD'))"

# live_gate_reset clears the gate state at the start of each database pass.
live_gate_reset() {
  live_gate_armed=0
  live_gate_failed=0
  live_gate_failed_step=""
  live_gate_steps=""
  live_gate_dir_before=""
  live_gate_pre_head=""
  live_probe_head=""
  live_probe_failure=""
}

# live_gate_data_dir_entry DB prints the local data-dir entry the gate watches.
live_gate_data_dir_entry() {
  printf '%s/%s/.dolt\n' "$DOLT_DATA_DIR" "$1"
}

# live_gate_dir_state DB prints present or absent for the watched entry.
live_gate_dir_state() {
  if [ -d "$(live_gate_data_dir_entry "$1")" ]; then
    printf 'present\n'
  else
    printf 'absent\n'
  fi
}

# live_gate_probe DB asks the server which database it serves under DB and the
# HEAD it resolves there. It returns 0 with live_probe_head set when the answer
# names DB (case-insensitively) and a non-empty alphanumeric HEAD, and 1 with a
# single-line live_probe_failure otherwise. The HEAD may differ from the
# pre-rewrite HEAD: a flatten moves it on purpose.
live_gate_probe() {
  _lg_db="$1"
  live_probe_head=""
  live_probe_failure=""
  _lg_out=$(mktemp)
  _lg_err=$(mktemp)
  _lg_rc=0
  dolt_query_bounded "$live_probe_timeout" "$_lg_db" "$live_probe_query" >"$_lg_out" 2>"$_lg_err" || _lg_rc=$?
  _lg_cell=$(awk 'NR==4 {gsub(/[| ]/, ""); print; exit}' "$_lg_out")
  _lg_detail=$(tr '\n\r\t' '   ' < "$_lg_err" | sed 's/  */ /g; s/^ //; s/ $//' | cut -c1-300)
  rm -f "$_lg_out" "$_lg_err"
  if [ "$_lg_rc" -eq 124 ]; then
    live_probe_failure="probe timed out after ${live_probe_timeout}s"
    return 1
  fi
  if [ "$_lg_rc" -ne 0 ]; then
    live_probe_failure="probe failed rc=$_lg_rc: ${_lg_detail:-no server error}"
    return 1
  fi
  case "$_lg_cell" in
    *:*) ;;
    *)
      live_probe_failure="probe returned no database:HEAD answer (got '$_lg_cell')"
      return 1
      ;;
  esac
  _lg_served_db="${_lg_cell%%:*}"
  _lg_served_head="${_lg_cell#*:}"
  if [ "$(printf '%s' "$_lg_served_db" | tr '[:upper:]' '[:lower:]')" != "$(printf '%s' "$_lg_db" | tr '[:upper:]' '[:lower:]')" ]; then
    live_probe_failure="probe served database '$_lg_served_db', not '$_lg_db'"
    return 1
  fi
  case "$_lg_served_head" in
    ''|*[!0-9A-Za-z]*)
      live_probe_failure="probe returned unresolvable HEAD '$_lg_served_head'"
      return 1
      ;;
  esac
  live_probe_head="$_lg_served_head"
  return 0
}

# live_gate_probe_served DB runs live_gate_probe up to live_probe_attempts
# times, waiting live_probe_delay seconds between attempts, so a server that
# recovers from a brief stall after a rewrite is not quarantined. It logs each
# failed attempt and a recovery, and leaves live_probe_failure set to the last
# failure when every attempt fails.
live_gate_probe_served() {
  _lg_attempt=1
  while :; do
    if live_gate_probe "$1"; then
      if [ "$_lg_attempt" -gt 1 ]; then
        printf 'compact: db=%s live probe recovered on attempt %s/%s\n' \
          "$1" "$_lg_attempt" "$live_probe_attempts" >&2
      fi
      return 0
    fi
    printf 'compact: db=%s live probe attempt %s/%s failed: %s\n' \
      "$1" "$_lg_attempt" "$live_probe_attempts" "$live_probe_failure" >&2
    if [ "$_lg_attempt" -ge "$live_probe_attempts" ]; then
      return 1
    fi
    sleep "$live_probe_delay"
    _lg_attempt=$((_lg_attempt + 1))
  done
}

# live_gate_arm DB STEP PRE_HEAD records the pre-rewrite evidence the first
# time a pass arms the gate; later arms in the same pass keep that baseline and
# only append STEP to the list of rewrites the pass ran. A pass whose first
# rewrite is a GC has no preflight HEAD, so an empty PRE_HEAD makes the gate
# probe for one. A database the server does not serve before the GC is an
# ordinary failure: the arm returns 1, the GC never starts, and nothing is
# quarantined.
live_gate_arm() {
  _lg_db="$1"
  _lg_step="$2"
  if [ "$live_gate_armed" = "1" ]; then
    live_gate_steps="$live_gate_steps,$_lg_step"
    return 0
  fi
  live_gate_dir_before=$(live_gate_dir_state "$_lg_db")
  live_gate_pre_head="$3"
  if [ -z "$live_gate_pre_head" ]; then
    if ! live_gate_probe_served "$_lg_db"; then
      printf 'compact: db=%s live database baseline probe failed before %s: %s — not starting the rewrite\n' \
        "$_lg_db" "$_lg_step" "$live_probe_failure" >&2
      return 1
    fi
    live_gate_pre_head="$live_probe_head"
  fi
  live_gate_steps="$_lg_step"
  live_gate_armed=1
  return 0
}

# live_gate_check DB STEP runs after the rewrite STEP, whatever its exit
# status. It returns 0 when the database is still live and 1, after
# quarantining it, when it is not.
live_gate_check() {
  _lg_db="$1"
  _lg_step="$2"
  _lg_entry=$(live_gate_data_dir_entry "$_lg_db")
  _lg_dir_after=$(live_gate_dir_state "$_lg_db")
  if [ "$live_gate_dir_before" = "present" ] && [ "$_lg_dir_after" != "present" ]; then
    # Probe anyway so the marker records what the server says about it.
    live_gate_probe "$_lg_db" || true
    live_gate_fail "$_lg_db" "$_lg_step" "$_lg_entry" "$_lg_dir_after" "data-dir entry $_lg_entry disappeared"
    return 1
  fi
  if live_gate_probe_served "$_lg_db"; then
    return 0
  fi
  live_gate_fail "$_lg_db" "$_lg_step" "$_lg_entry" "$_lg_dir_after" "served-HEAD probe failed"
  return 1
}

# live_gate_fail DB STEP ENTRY DIR_AFTER WHY records the failed gate and writes
# the quarantine marker; write_compact_marker raises the quarantine event and
# mail. The run aborts on live_gate_failed even when the marker cannot be
# written, so the evidence then goes to stderr instead.
live_gate_fail() {
  _lg_db="$1"
  _lg_step="$2"
  _lg_entry="$3"
  _lg_dir_after="$4"
  _lg_why="$5"
  live_gate_failed=1
  live_gate_failed_step="$_lg_step"
  _lg_probe_failure="${live_probe_failure:-none (served $_lg_db:$live_probe_head)}"
  printf 'compact: db=%s live database gate failed after %s: %s (probe=%s data_dir_entry=%s before=%s after=%s pre_compaction_head=%s) — quarantining\n' \
    "$_lg_db" "$_lg_step" "$_lg_why" "$_lg_probe_failure" "$_lg_entry" "$live_gate_dir_before" "$_lg_dir_after" "${live_gate_pre_head:-<unknown>}" >&2
  if ! write_compact_marker "$quarantine_dir" "$_lg_db" "$live_gate_quarantine_reason" \
    "live_gate_steps=$live_gate_steps" \
    "live_gate_failed_step=$_lg_step" \
    "live_gate_failure=$_lg_why" \
    "live_gate_probe_failure=$_lg_probe_failure" \
    "live_gate_data_dir_entry=$_lg_entry" \
    "live_gate_data_dir_entry_before=$live_gate_dir_before" \
    "live_gate_data_dir_entry_after=$_lg_dir_after" \
    "live_gate_pre_compaction_head=$live_gate_pre_head" \
    "decision=preserve_marker_manual_review_required" \
    "clear_decision=clear_only_after_restoring_the_database_and_verifying_resolvable_head_and_healthy_bead_data"; then
    printf 'compact: db=%s unable to write the live-database quarantine marker; the run still aborts — restore the database before compacting it again\n' \
      "$_lg_db" >&2
  fi
  return 0
}

# live_session_count DB — prints how many sessions are connected to DB. The
# probe selects no database (no --use-db), so its own connection is not counted
# in information_schema.processlist. Reads the same information_schema.processlist
# surface as ProbeLiveSessions in cmd/gc/dolt_cleanup_drop.go, filtered to one
# database. Any error, timeout, or non-numeric answer returns non-zero.
live_session_count() {
  probe_db="$1"
  valid_database_name "$probe_db" || return 1
  export DOLT_CLI_PASSWORD="${GC_DOLT_PASSWORD:-}"
  probe_out=$(run_bounded "$live_session_probe_timeout" \
    dolt --host "$host" --port "$GC_DOLT_PORT" \
    --user "$GC_DOLT_USER" --no-tls \
    sql -r tabular -q "SELECT COUNT(*) FROM information_schema.processlist WHERE db = '$probe_db'") || return 1
  probe_count=$(printf '%s\n' "$probe_out" | awk 'NR==4 {gsub(/[| ]/, ""); print; exit}')
  case "$probe_count" in
    ""|*[!0-9]*) return 1 ;;
  esac
  printf '%s\n' "$probe_count"
}

# gc_live_session_gate DB — run immediately before every CALL DOLT_GC. DOLT_GC
# also collects dolt_ignore'd tables (mail, wisps) that no retention policy
# protects, so GC only runs on a database no session is connected to. Returns
# 0 to proceed, 1 when sessions are connected (a routine skip), 2 when the
# probe failed (fail-closed: not confirmed quiescent is not quiescent).
# --force logs and proceeds in both cases.
#
# This is a point-in-time check, not a lock: a session can connect between the
# probe and the CALL DOLT_GC that follows, and nothing here fences it. The
# conservative any-connection bar lowers the odds; retries give a busy database
# another chance to be seen idle. Neither closes the window.
gc_live_session_gate() {
  gate_db="$1"
  gate_rc=0
  gate_err_tmp=$(mktemp)
  gate_count=$(live_session_count "$gate_db" 2>"$gate_err_tmp") || gate_rc=$?
  if [ "$gate_rc" -ne 0 ]; then
    emit_error_file "$gate_db" "$gate_err_tmp"
    rm -f "$gate_err_tmp"
    if [ "$force_gc" = "1" ]; then
      printf 'compact: db=%s live-session probe failed rc=%s — running DOLT_GC anyway (--force)\n' "$gate_db" "$gate_rc" >&2
      return 0
    fi
    printf 'compact: db=%s live-session probe failed rc=%s — cannot confirm the database is quiescent, skipping DOLT_GC; re-run with --force to override\n' \
      "$gate_db" "$gate_rc" >&2
    return 2
  fi
  rm -f "$gate_err_tmp"
  [ "$gate_count" -gt 0 ] || return 0
  if [ "$force_gc" = "1" ]; then
    printf 'compact: db=%s %s live session(s) connected — running DOLT_GC anyway (--force)\n' "$gate_db" "$gate_count" >&2
    return 0
  fi
  printf 'compact: db=%s %s live session(s) connected — skipping DOLT_GC to protect dolt_ignore'"'"'d tables; re-run with --force to override\n' \
    "$gate_db" "$gate_count" >&2
  return 1
}

# Every GC here passes --archive-level=0: Dolt 2.3.3-2.5.1 default to
# SimpleArchive, which duplicates its zstd dictionaries once an archive holds
# more than 256, and each duplicate pins about 137 KB of C memory for the whole
# GC, enough to OOM a large store (ga-rgwfyg4). Level 0 writes classic table
# files instead.
run_full_gc() {
  db="$1"
  failure_prefix="$2"
  success_prefix="$3"
  start="$4"
  gc_step="$5"

  gc_live_session_gate "$db" || return 1
  live_gate_arm "$db" "$gc_step" "" || return 1
  printf "compact: db=%s — running DOLT_GC('--full', '--archive-level=0')...\n" "$db"
  gc_rc=0
  gc_err_tmp=$(mktemp)
  gc_start=$(date +%s)
  dolt_query "$db" "CALL DOLT_GC('--full', '--archive-level=0')" >/dev/null 2>"$gc_err_tmp" || gc_rc=$?

  elapsed=$(( $(date +%s) - start ))
  gc_elapsed=$(( $(date +%s) - gc_start ))
  if [ "$gc_rc" -ne 0 ]; then
    printf 'compact: db=%s %s DOLT_GC failed rc=%s duration=%ss\n' \
      "$db" "$failure_prefix" "$gc_rc" "$elapsed" >&2
    emit_error_file "$db" "$gc_err_tmp"
    explain_full_gc_cancellation "$db" "$gc_err_tmp" "$gc_elapsed"
    rm -f "$gc_err_tmp"
    live_gate_check "$db" "$gc_step" || return 1
    return 1
  fi
  rm -f "$gc_err_tmp"
  compact_gc_ran=1
  live_gate_check "$db" "$gc_step" || return 1

  printf 'compact: db=%s %s duration=%ss — ok\n' \
    "$db" "$success_prefix" "$elapsed"
  return 0
}

push_remote_after_compaction() {
  db="$1"
  remote="$2"
  expected_remote_head="${3:-}"
  expected_remote_head_verified="${4:-0}"
  push_context="${5:-initial}"
  compacted_from_head="${6:-}"
  local_branch="${7:-main}"
  remote_branch="${8:-$local_branch}"
  push_marker_dir="${9:-$pending_push_dir}"
  push_marker_key="${10:-$db}"
  [ -n "$remote" ] || return 0
  valid_branch_name "$local_branch" || {
    printf 'compact: db=%s invalid local branch=%s before remote push\n' "$db" "$local_branch" >&2
    return 1
  }
  valid_branch_name "$remote_branch" || {
    printf 'compact: db=%s invalid remote branch=%s before remote push\n' "$db" "$remote_branch" >&2
    return 1
  }

  if skip_fetch_for_db "$db"; then
    # skip-fetch opt-out (#2361): the pre-push fetch carries the same managed-
    # server crash risk as the pre-flatten one (B23 sibling). Skip both the fetch
    # and the force-push; local compaction already succeeded, so record a pending-
    # push marker and defer remote sync until credentials are wired.
    printf 'compact: db=%s remote=%s — skip-fetch set, deferring remote push after local compaction\n' \
      "$db" "$remote"
    write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
      "flatten and full GC succeeded but remote push deferred by skip-fetch" "$local_branch" "$remote_branch" || return 1
    return 0
  fi

  fetch_rc=0
  fetch_err_tmp=$(mktemp)
  fetch_remote "$db" "$remote" >/dev/null 2>"$fetch_err_tmp" || fetch_rc=$?
  if [ "$fetch_rc" -ne 0 ]; then
    printf 'compact: db=%s remote=%s fetch failed rc=%s before push after local compaction\n' \
      "$db" "$remote" "$fetch_rc" >&2
    emit_error_file "$db" "$fetch_err_tmp"
    rm -f "$fetch_err_tmp"
    write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
      "flatten and full GC succeeded but remote fetch before push failed" "$local_branch" "$remote_branch" || return 1
    return 0
  fi
  rm -f "$fetch_err_tmp"

  if ! latest_remote_head=$(remote_branch_head "$db" "$remote" "$remote_branch"); then
    printf 'compact: db=%s remote=%s HEAD probe failed before push after local compaction\n' \
      "$db" "$remote" >&2
    write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
      "flatten and full GC succeeded but remote HEAD probe before push failed" "$local_branch" "$remote_branch" || return 1
    return 0
  fi
  if [ -n "$latest_remote_head" ]; then
    case "$latest_remote_head" in
      *[!A-Za-z0-9]*)
        printf 'compact: db=%s remote=%s returned invalid HEAD=%s before push — fail\n' \
          "$db" "$remote" "$latest_remote_head" >&2
        write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
          "flatten and full GC succeeded but remote HEAD before push was invalid" "$local_branch" "$remote_branch" || return 1
        return 0
        ;;
    esac
  fi
  if [ "$latest_remote_head" != "$expected_remote_head" ]; then
    if [ -z "$expected_remote_head" ] && [ -n "$latest_remote_head" ]; then
      printf 'compact: db=%s remote=%s recovered HEAD=%s after unknown preflight HEAD — verifying before push\n' \
        "$db" "$remote" "$latest_remote_head"
      expected_remote_head="$latest_remote_head"
      expected_remote_head_verified=0
    elif [ "$push_context" = "retry" ]; then
      if [ -z "$latest_remote_head" ]; then
        printf 'compact: db=%s remote=%s HEAD changed during pending push retry expected_HEAD=%s got_HEAD=<empty> — deferred for next run; manual reconciliation required if this persists\n' \
          "$db" "$remote" "${expected_remote_head:-<empty>}" >&2
        write_pending_push_marker "$db" "$remote" "" 0 "$compacted_from_head" \
          "remote push retry deferred: remote HEAD changed during pending push retry" "$local_branch" "$remote_branch" || return 1
        return 1
      fi
      printf 'compact: db=%s remote=%s HEAD changed during pending push retry expected_HEAD=%s got_HEAD=%s — verifying latest remote HEAD\n' \
        "$db" "$remote" "${expected_remote_head:-<empty>}" "$latest_remote_head" >&2
      expected_remote_head="$latest_remote_head"
      expected_remote_head_verified=0
    else
      printf 'compact: db=%s remote=%s HEAD changed before push expected_HEAD=%s got_HEAD=%s — leaving local compaction pending remote repair\n' \
        "$db" "$remote" "${expected_remote_head:-<empty>}" "${latest_remote_head:-<empty>}" >&2
      write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
        "flatten and full GC succeeded but remote HEAD changed before push" "$local_branch" "$remote_branch" || return 1
      return 0
    fi
  fi
  if [ -n "$latest_remote_head" ] && [ "$expected_remote_head_verified" != "1" ]; then
    if [ -n "$compacted_from_head" ] && [ "$latest_remote_head" = "$compacted_from_head" ]; then
      expected_remote_head_verified=1
      printf 'compact: db=%s remote=%s HEAD=%s matches compacted source head — retrying push\n' \
        "$db" "$remote" "$latest_remote_head"
    else
      if ! in_local=$(commit_exists_in_local_log "$db" "$latest_remote_head"); then
        printf 'compact: db=%s remote=%s HEAD=%s ancestry probe failed before push after local compaction\n' \
          "$db" "$remote" "$latest_remote_head" >&2
        write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
          "flatten and full GC succeeded but remote ancestry probe before push failed" "$local_branch" "$remote_branch" || return 1
        return 0
      fi
      case "$in_local" in
        1)
          expected_remote_head_verified=1
          printf 'compact: db=%s remote=%s HEAD=%s is now verified in local history — retrying push\n' \
            "$db" "$remote" "$latest_remote_head"
          ;;
        0)
          if [ "$push_context" = "retry" ]; then
            printf 'compact: db=%s remote=%s HEAD=%s remains absent from local history — deferred for next run; manual reconciliation required if this persists\n' \
              "$db" "$remote" "$latest_remote_head" >&2
            write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
              "remote push retry deferred: remote has unique commits not in local history" "$local_branch" "$remote_branch" || return 1
            return 1
          fi
          printf 'compact: db=%s remote=%s HEAD=%s was not verified in local history before flatten — leaving local compaction pending remote repair\n' \
            "$db" "$remote" "$latest_remote_head" >&2
          write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
            "flatten and full GC succeeded but remote has unique commits not in local history" "$local_branch" "$remote_branch" || return 1
          return 0
          ;;
        *)
          printf 'compact: db=%s remote=%s ancestry probe returned invalid value=%s before push after local compaction\n' \
            "$db" "$remote" "$in_local" >&2
          write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
            "flatten and full GC succeeded but remote ancestry probe returned invalid result" "$local_branch" "$remote_branch" || return 1
          return 0
          ;;
      esac
    fi
  fi

  push_rc=0
  push_err_tmp=$(mktemp)
  push_remote_refspec "$db" "$remote" "$local_branch" "$remote_branch" >/dev/null 2>"$push_err_tmp" || push_rc=$?
  if [ "$push_rc" -ne 0 ]; then
    printf 'compact: db=%s remote=%s push failed rc=%s after local compaction\n' \
      "$db" "$remote" "$push_rc" >&2
    emit_error_file "$db" "$push_err_tmp"
    rm -f "$push_err_tmp"
    write_pending_push_marker "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "$compacted_from_head" \
      "flatten and full GC succeeded but remote push failed" "$local_branch" "$remote_branch" || return 1
    return 0
  fi
  rm -f "$push_err_tmp"
  clear_compact_marker "${push_marker_dir:-$pending_push_dir}" "${push_marker_key:-$db}"
  write_backup_push_stamp "$db" "$remote" "$local_branch" "$remote_branch"
  printf 'compact: db=%s remote=%s pushed compacted %s\n' "$db" "$remote" "$remote_branch"
  return 0
}

# reconcile_backup_remotes pushes the compacted database to every file://
# backup remote (backup_remotes), reusing push_remote_after_compaction's
# fetch/verify/push protocol unchanged for each. Each backup remote gets its
# own compact-pending-push-backup marker, namespaced by "$db.$name" so a
# failure on one backup remote never collides with the authoritative push's
# marker or another backup remote's marker. Always returns success: a backup
# remote is a redundancy measure, never a condition the authoritative push
# depends on.
reconcile_backup_remotes() {
  db="$1"
  authoritative="$2"
  compacted_from_head="$3"
  local_branch="${4:-main}"
  remote_branch="${5:-$local_branch}"

  backup_tmp=$(mktemp)
  if ! backup_remotes "$db" "$authoritative" > "$backup_tmp"; then
    rm -f "$backup_tmp"
    return 0
  fi
  while read -r name; do
    [ -n "$name" ] || continue
    if ! valid_remote_name "$name"; then
      printf 'compact: db=%s backup remote name=%s invalid — skipping\n' "$db" "$name" >&2
      continue
    fi
    push_remote_after_compaction "$db" "$name" "" 0 "initial" "$compacted_from_head" "$local_branch" "$remote_branch" \
      "$pending_push_backup_dir" "$db.$name" || true
  done < "$backup_tmp"
  rm -f "$backup_tmp"
  return 0
}

# restore_head_if_current DB HEAD EXPECTED_CURRENT REASON
#   Moves the branch back to HEAD (the pre-flatten head) when it sits at
#   EXPECTED_CURRENT (the base a failed flatten reset to), with
#   DOLT_RESET('--soft'): the branch pointer moves and the working set is left
#   alone. After DOLT_RESET('--soft', base) succeeded and the flatten's commit
#   failed, the working set holds the whole database, including a writer's
#   commit made after preflight (no longer reachable from the branch) and any
#   pending write. A '--hard' reset would discard both, and a later full GC
#   (DOLT_GC('--full')) can reclaim the orphaned commit (ga-36j6br). Kept in
#   the working set, they stay readable, and a later -Am commit records them,
#   except rows of a dolt_ignore'd table, which -A never stages (see the
#   ignored-table note at db_root_drift_within_verified_tables).
restore_head_if_current() {
  db="$1"
  head="$2"
  expected_current="$3"
  reason="$4"

  current_head=$(head_commit "$db" || true)
  if [ "$current_head" = "$head" ]; then
    printf 'compact: db=%s already at pre-flatten HEAD=%s after %s\n' \
      "$db" "$head" "$reason" >&2
    record_compact_decision "$db" restore flatten_failure already-at-head
    return 0
  fi
  if [ "$current_head" != "$expected_current" ]; then
    printf 'compact: db=%s current HEAD=%s is neither pre-flatten HEAD=%s nor expected recovery HEAD=%s after %s — refusing to move the branch; manual repair required\n' \
      "$db" "${current_head:-<empty>}" "$head" "$expected_current" "$reason" >&2
    record_compact_decision "$db" restore flatten_failure refused
    return 1
  fi

  restore_rc=0
  restore_err_tmp=$(mktemp)
  dolt_query "$db" "CALL DOLT_RESET('--soft', '$head')" >/dev/null 2>"$restore_err_tmp" || restore_rc=$?
  if [ "$restore_rc" -ne 0 ]; then
    printf 'compact: db=%s restore to pre-flatten HEAD=%s failed rc=%s — manual repair required\n' \
      "$db" "$head" "$restore_rc" >&2
    emit_error_file "$db" "$restore_err_tmp"
    rm -f "$restore_err_tmp"
    record_compact_decision "$db" restore flatten_failure reset-failed
    return 1
  fi
  rm -f "$restore_err_tmp"

  restored_head=$(head_commit "$db" || true)
  if [ "$restored_head" != "$head" ]; then
    printf 'compact: db=%s restore verification failed want_HEAD=%s got_HEAD=%s after %s — manual repair required\n' \
      "$db" "$head" "${restored_head:-<empty>}" "$reason" >&2
    record_compact_decision "$db" restore flatten_failure verify-failed
    return 1
  fi
  printf 'compact: db=%s restored pre-flatten HEAD=%s after %s (soft reset: working set kept)\n' \
    "$db" "$head" "$reason" >&2
  record_compact_decision "$db" restore flatten_failure soft-restored
  return 0
}

restore_head_after_flatten_failure() {
  db="$1"
  head="$2"
  root="$3"
  restore_head_if_current "$db" "$head" "$root" "flatten failure"
}

preserve_head_after_integrity_failure() {
  db="$1"
  flatten_head="$2"
  current_head=$(head_commit "$db" || true)
  if [ -z "$current_head" ]; then
    current_head="$flatten_head"
  fi
  printf 'compact: db=%s leaving post-flatten HEAD=%s in place after integrity failure; manual repair required before compaction or GC to avoid discarding possible writer data\n' \
    "$db" "${current_head:-<empty>}" >&2
  return 0
}

preserve_head_after_writer_race_defer() {
  db="$1"
  flatten_head="$2"
  current_head=$(head_commit "$db" || true)
  if [ -z "$current_head" ]; then
    current_head="$flatten_head"
  fi
  printf 'compact: db=%s leaving post-flatten HEAD=%s in place after writer race; pending-GC marker will retry full GC next run\n' \
    "$db" "${current_head:-<empty>}" >&2
  return 0
}

# quarantine_flatten_proof DB REASON PATH — the quarantine the flatten proof
# writes (ga-xluyfg.2): the marker with the proof's evidence, the head left in
# place, and one decision record (kind quarantine, PATH naming the proof that
# refused), so the rate of these quarantines can be counted.
quarantine_flatten_proof() {
  qf_db="$1"
  qf_reason="$2"
  qf_path="$3"
  printf 'compact: db=%s %s — quarantine and investigate before GC (sequence=[%s] content=[%s])\n' \
    "$qf_db" "$qf_reason" "$flatten_sequence_result" "$flatten_content_result" >&2
  qf_rc=0
  qf_written=0
  write_quarantine_marker "$qf_db" "$qf_reason" \
    "flatten_checkpoint=${checkpoint_commit:-}" \
    "flatten_pre_reset_head_proven=${flatten_pre_reset_head:-}" \
    "flatten_sequence_check=$flatten_sequence_result" \
    "flatten_content_check=$flatten_content_result" \
    "flatten_fence_check=${flatten_fence_result:-not run}" \
    "reset_snapshot_present=$([ -n "${reset_snapshot:-}" ] && echo yes || echo no)" && qf_written=1
  # Installed means read back complete at its exact path, not just written.
  if [ "$qf_written" = "1" ] && ! marker_carries_this_run "$quarantine_dir" "$qf_db"; then
    printf 'compact: db=%s quarantine marker did not read back complete at %s\n' \
      "$qf_db" "$(compact_marker_path "$quarantine_dir" "$qf_db")" >&2
    qf_written=0
  fi
  [ "$qf_written" = "1" ] || qf_rc=1
  preserve_head_after_integrity_failure "$qf_db" "${flatten_head:-}" || true
  if [ "$qf_rc" -eq 0 ]; then
    record_compact_decision "$qf_db" quarantine "$qf_path" quarantined
    # The quarantine marker now blocks everything the in-progress marker
    # did. Had its install failed, the in-progress marker stays as the only
    # durable block: the ledger line is read by no GC path.
    lift_in_progress_marker "$qf_db" "replaced by the quarantine marker" || true
  else
    record_compact_decision "$qf_db" quarantine "$qf_path" marker-write-failed
    printf 'compact: db=%s quarantine marker not written; the in-progress marker at %s stays as the GC block\n' \
      "$qf_db" "$(compact_marker_path "$in_progress_dir" "$qf_db")" >&2
  fi
  return 0
}

defer_writer_race_after_flatten() {
  db="$1"
  flatten_head="$2"
  defer_remote="$3"
  defer_expected_remote_head="$4"
  defer_expected_remote_head_verified="$5"
  defer_compacted_from_head="$6"
  defer_local_branch="$7"
  defer_remote_branch="$8"
  if ! write_pending_gc_marker "$db" "writer race during flatten deferred full GC" \
    "$defer_remote" "$defer_expected_remote_head" "$defer_expected_remote_head_verified" \
    "$defer_compacted_from_head" "$defer_local_branch" "$defer_remote_branch" || \
     ! marker_carries_this_run "$pending_gc_dir" "$db"; then
    current_head=$(head_commit "$db" || true)
    if [ -z "$current_head" ]; then
      current_head="$flatten_head"
    fi
    printf 'compact: db=%s leaving post-flatten HEAD=%s in place after writer race; pending-GC marker write failed or did not read back complete, the in-progress marker stays as the GC block; manual repair required before compaction or GC\n' \
      "$db" "${current_head:-<empty>}" >&2
    record_compact_decision "$db" defer "${defer_path:-unknown}" marker-write-failed
    return 1
  fi
  preserve_head_after_writer_race_defer "$db" "$flatten_head" || true
  record_compact_decision "$db" defer "${defer_path:-unknown}" deferred
  lift_in_progress_marker "$db" "the defer is recorded in the pending-GC marker" || return 1
  return 0
}

# --- History protection (#5958) ---------------------------------------------
#
# The compactor may only squash history after its watermark, the Dolt tag
# gc-compact-base. The watermark is a position, not an author: commits from any
# writer after it are squashed. The tag is stored IN the database: it survives
# runtime-state wipes, travels with dolt backups, and keeps the protected
# history reachable through DOLT_GC --full. Branch pushes never carry it.
compact_base_tag="gc-compact-base"
compact_flatten_message="compaction: flatten history"

# compact_base_tag_hash prints the commit gc-compact-base points at, or an
# empty line when the tag does not exist yet.
compact_base_tag_hash() {
  db="$1"
  query_single_cell "$db" "$compact_base_tag tag probe failed" \
    "SELECT tag_hash FROM dolt_tags WHERE tag_name = '$compact_base_tag'"
}

# history_is_compactor_owned prints a non-zero count when root's child on the
# current branch is a compactor flatten commit — the fingerprint of a database
# this compactor has already flattened from root. Only messages this compactor
# generates count: the legacy exact message, or the message with the run token
# this compactor would have written for THIS database, "(<db> <pid>.<epoch>)"
# with <db> this database's own (already validated) name, a pid of 1 to 7
# digits (no system here gives a longer one) and a 10-digit epoch (this
# compactor's own runs, 2001 to 2286), neither with a leading zero; a hand-written message that merely starts the same way,
# or names another database, does not. Both comparisons use a binary
# collation, so a case-insensitive default cannot widen them (GPT-6.2 Astra
# rounds 4-6 on #411).
history_is_compactor_owned() {
  db="$1"
  owned_root="$2"
  query_single_cell "$db" "flatten provenance probe failed" \
    "SELECT COUNT(*) FROM dolt_log l JOIN dolt_commit_ancestors a ON a.commit_hash = l.commit_hash WHERE a.parent_hash = '$owned_root' AND (l.message COLLATE utf8mb4_0900_bin = '$compact_flatten_message' OR l.message COLLATE utf8mb4_0900_bin REGEXP '^$compact_flatten_message [(]$db [1-9][0-9]{0,6}[.][1-9][0-9]{9}[)]\$')"
}

# commits_since_base counts commits reachable from HEAD but not from base
# (bounded like commit_count).
commits_since_base() {
  db="$1"
  since_base="$2"
  query_single_cell "$db" "commits-since-$compact_base_tag probe failed" \
    "SELECT COUNT(*) FROM (SELECT 1 FROM DOLT_LOG('$since_base..HEAD') LIMIT 200000) AS t"
}

compact_full_history_marker() {
  printf '%s/%s/.compact-full-history\n' "$DOLT_DATA_DIR" "$1"
}

# resolve_compact_base DB ROOT
#   Sets compact_base to the commit the flatten may soft-reset to. Stamps the
#   watermark on first sight (a dry run only reports what it would stamp).
#   Refuses (returns 1) when the existing watermark is not an ancestor of HEAD.
resolve_compact_base() {
  db="$1"
  base_root="$2"
  compact_base=""
  base_tag=$(compact_base_tag_hash "$db") || return 1
  if [ -n "$base_tag" ]; then
    case "$base_tag" in
      *[!A-Za-z0-9]*)
        printf 'compact: db=%s %s probe returned invalid hash=%s — refusing flatten\n' \
          "$db" "$compact_base_tag" "$base_tag" >&2
        return 1
        ;;
    esac
    base_in_log=$(commit_exists_in_local_log "$db" "$base_tag") || return 1
    if [ "$base_in_log" != "1" ]; then
      base_head=$(head_commit "$db" || true)
      base_delete_sql="CALL DOLT_TAG('-d', '$compact_base_tag')"
      printf 'compact: db=%s REFUSING flatten: %s=%s is not an ancestor of HEAD=%s — the history was rolled back or restored to before the watermark, or the tag was moved; nothing was changed. Operator action: run %s in database %s and the next run re-stamps the tag by the first-sight rule — at HEAD, protecting the current history as-is, unless the child of root is a compactor flatten commit or %s exists, in which case at root (touch that marker first only if this history was grown entirely by this city) (see docs/troubleshooting/dolt-bloat-recovery.md "History protection")\n' \
        "$db" "$compact_base_tag" "$base_tag" "${base_head:-<unknown>}" "$base_delete_sql" "$db" "$(compact_full_history_marker "$db")" >&2
      return 1
    fi
    compact_base="$base_tag"
    return 0
  fi

  base_roots=$(root_count "$db") || return 1
  case "$base_roots" in
    ''|*[!0-9]*)
      printf 'compact: db=%s root count probe returned invalid value=%s — fail\n' \
        "$db" "$base_roots" >&2
      return 1
      ;;
  esac
  base_owned=0
  if [ "$base_roots" -le 1 ]; then
    base_owned=$(history_is_compactor_owned "$db" "$base_root") || return 1
  fi
  case "$base_owned" in
    ''|*[!0-9]*)
      printf 'compact: db=%s flatten provenance probe returned invalid value=%s — fail\n' \
        "$db" "$base_owned" >&2
      return 1
      ;;
  esac
  if [ "$base_roots" -gt 1 ]; then
    if ! compact_base=$(head_commit "$db"); then
      return 1
    fi
    if [ -z "$compact_base" ]; then
      printf 'compact: db=%s HEAD commit probe returned empty value — fail\n' "$db" >&2
      return 1
    fi
    base_why="$base_roots parentless commits reachable from HEAD (unrelated histories merged) — no single root is trusted, so the whole current history is protected; only later commits will be flattened"
  elif [ "$base_owned" -gt 0 ]; then
    compact_base="$base_root"
    base_why="history already flattened by this compactor"
  elif [ -f "$(compact_full_history_marker "$db")" ]; then
    compact_base="$base_root"
    base_why="operator opt-in $(compact_full_history_marker "$db")"
  else
    if ! compact_base=$(head_commit "$db"); then
      return 1
    fi
    if [ -z "$compact_base" ]; then
      printf 'compact: db=%s HEAD commit probe returned empty value — fail\n' "$db" >&2
      return 1
    fi
    base_why="history not grown by this compactor (adopted, imported, or pre-existing) is protected; only later commits will be flattened"
  fi
  if [ -n "$dry_run" ]; then
    printf 'compact: db=%s would set %s=%s: %s — dry-run\n' \
      "$db" "$compact_base_tag" "$compact_base" "$base_why"
    return 0
  fi
  tag_err_tmp=$(mktemp)
  if ! dolt_query "$db" "CALL DOLT_TAG('-m', 'gc dolt compact provenance watermark: flatten never rewrites history at or before this commit', '$compact_base_tag', '$compact_base')" >/dev/null 2>"$tag_err_tmp"; then
    printf 'compact: db=%s failed to set %s=%s — refusing flatten\n' \
      "$db" "$compact_base_tag" "$compact_base" >&2
    emit_error_file "$db" "$tag_err_tmp"
    rm -f "$tag_err_tmp"
    return 1
  fi
  rm -f "$tag_err_tmp"
  printf 'compact: db=%s set %s=%s: %s\n' \
    "$db" "$compact_base_tag" "$compact_base" "$base_why"
  return 0
}

# run_bare_gc runs a working-set CALL DOLT_GC('--archive-level=0'): it reclaims
# journal and working-set garbage without touching history. A database with live
# sessions is skipped (return 0, routine); a failed probe returns 1.
run_bare_gc() {
  db="$1"
  gc_step="$2"
  gate_status=0
  gc_live_session_gate "$db" || gate_status=$?
  case "$gate_status" in
    0) ;;
    1) return 0 ;;
    *) return 1 ;;
  esac
  live_gate_arm "$db" "$gc_step" "" || return 1
  start=$(date +%s)
  gc_rc=0
  gc_err_tmp=$(mktemp)
  dolt_query "$db" "CALL DOLT_GC('--archive-level=0')" >/dev/null 2>"$gc_err_tmp" || gc_rc=$?
  elapsed=$(( $(date +%s) - start ))
  if [ "$gc_rc" -ne 0 ]; then
    printf 'compact: db=%s bare-gc failed rc=%s duration=%ss\n' \
      "$db" "$gc_rc" "$elapsed" >&2
    emit_error_file "$db" "$gc_err_tmp"
    rm -f "$gc_err_tmp"
    live_gate_check "$db" "$gc_step" || return 1
    return 1
  fi
  rm -f "$gc_err_tmp"
  compact_gc_ran=1
  live_gate_check "$db" "$gc_step" || return 1

  printf 'compact: db=%s bare-gc duration=%ss — ok\n' "$db" "$elapsed"
  return 0
}

# report_held_pending_push DB REMOTE
#   Raise a pending-push marker held by the shared-history guard through the
#   compactor alert path (event every run; mail gated by marker_should_notify
#   and the renotify backstop). Bookkeeping lives in the notify-state sidecar,
#   so the held marker itself is never rewritten.
report_held_pending_push() {
  held_db="$1"
  held_remote="$2"
  held_marker=$(compact_marker_path "$pending_push_dir" "$held_db")
  held_created_at=$(compact_marker_value "$pending_push_dir" "$held_db" created_at || true)
  held_reason="pending push to remote=$held_remote held by shared-history guard; reconcile manually or push during an announced window with GC_DOLT_COMPACT_ALLOW_FEDERATED=1"
  emit_compact_quarantine_event "$held_db" "compact-pending-push-held" "$held_marker" "$held_reason" "${held_created_at:-<unknown>}"
  if marker_should_notify "$pending_push_dir" "$held_db" "$held_reason" "$compact_renotify_backstop_secs"; then
    quarantine_notify_error=""
    if mail_compact_quarantine_alert "$held_db" "compact-pending-push-held" "$held_marker" "$held_reason" "${held_created_at:-<unknown>}"; then
      record_marker_notify_state "$pending_push_dir" "$held_db" "$held_reason" 1
    else
      record_marker_notify_state "$pending_push_dir" "$held_db" "$held_reason" 0 "$quarantine_notify_error"
    fi
  else
    record_marker_notify_state "$pending_push_dir" "$held_db" "$held_reason" 0
  fi
  return 0
}

# pending_push_remote_is_gone DB REMOTE
#   True only when the existence probe answered and REMOTE is not configured.
#   A probe that fails or returns anything else proves nothing, so it is not
#   "gone" and the marker keeps its existing handling.
pending_push_remote_is_gone() {
  gone_db="$1"
  gone_remote="$2"
  gone_count=$(remote_exists "$gone_db" "$gone_remote" 2>/dev/null) || return 1
  [ "$gone_count" = "0" ]
}

# report_unsatisfiable_pending_push DB REMOTE
#   A pending-push marker whose remote was removed can never be retried: the
#   retry would fail forever and the stale-age alert would re-fire every cycle.
#   Report it once as its own defect (compact-pending-push-unsatisfiable): the
#   event fires every run, the mail only on first sight or when the reason
#   changes (backstop 0). Bookkeeping lives in the notify-state sidecar; the
#   evidence marker is never rewritten. The database stays blocked until an
#   operator reconciles or clears the marker.
report_unsatisfiable_pending_push() {
  unsat_db="$1"
  unsat_remote="$2"
  unsat_marker=$(compact_marker_path "$pending_push_dir" "$unsat_db")
  unsat_created_at=$(compact_marker_value "$pending_push_dir" "$unsat_db" created_at || true)
  unsat_reason="pending push to remote=$unsat_remote can never complete: the remote no longer exists; restore the remote or clear the pending-push marker after reconciling the database manually"
  emit_compact_quarantine_event "$unsat_db" "compact-pending-push-unsatisfiable" "$unsat_marker" "$unsat_reason" "${unsat_created_at:-<unknown>}"
  if marker_should_notify "$pending_push_dir" "$unsat_db" "$unsat_reason" 0; then
    quarantine_notify_error=""
    if mail_compact_quarantine_alert "$unsat_db" "compact-pending-push-unsatisfiable" "$unsat_marker" "$unsat_reason" "${unsat_created_at:-<unknown>}"; then
      record_marker_notify_state "$pending_push_dir" "$unsat_db" "$unsat_reason" 1
    else
      record_marker_notify_state "$pending_push_dir" "$unsat_db" "$unsat_reason" 0 "$quarantine_notify_error"
    fi
  else
    record_marker_notify_state "$pending_push_dir" "$unsat_db" "$unsat_reason" 0
  fi
  return 0
}

# compact_shared_history_database handles a database the shared-history guard
# protects: never flatten, never push. A pending-GC marker (an earlier run
# already flattened locally) still gets its local DOLT_GC --full, with the
# deferred push dropped rather than re-recorded; a pending-push marker is held
# for operator review, or reported unsatisfiable when its remote no longer
# exists; everything else gets a bare working-set GC.
compact_shared_history_database() {
  db="$1"
  guard_remote_count="$2"
  guard_remote="$3"
  printf 'compact: db=%s remote=%s remotes=%s — history may be shared with other clones; skipping flatten and remote push (set GC_DOLT_COMPACT_ALLOW_FEDERATED=1 only during a compaction window announced to every clone)\n' \
    "$db" "$guard_remote" "$guard_remote_count"

  if [ "$disk_critical" = "1" ] && [ "$pending_gc_recovery_only" != "1" ] && has_compact_marker "$pending_gc_dir" "$db"; then
    printf 'compact: db=%s pending_gc=present — skipping full GC under critical disk; working-set GC only, marker kept; select it alone with --only-db %s to recover\n' \
      "$db" "$db" >&2
    record_disk_hold "$db" "pending-GC full GC held below the disk floor, working-set GC only"
  elif has_compact_marker "$pending_gc_dir" "$db"; then
    guard_pending_remote=$(compact_marker_value "$pending_gc_dir" "$db" remote || true)
    guard_pending_from_head=$(compact_marker_value "$pending_gc_dir" "$db" compacted_from_head || true)
    # The marker is the operator's only record of the pre-flatten HEAD, and
    # DOLT_GC --full below makes that commit unreachable; log it first.
    printf 'compact: db=%s pending_gc marker=%s compacted_from_head=%s remote=%s — pre-flatten HEAD recorded before full GC\n' \
      "$db" "$(compact_marker_path "$pending_gc_dir" "$db")" "${guard_pending_from_head:-<unknown>}" "${guard_pending_remote:-<none>}" >&2
    if [ -n "$dry_run" ]; then
      printf 'compact: db=%s pending_gc=present — dry-run (would retry DOLT_GC --full locally; deferred push dropped by shared-history guard)\n' "$db"
      return 0
    fi
    printf 'compact: db=%s pending_gc=present — retrying DOLT_GC --full locally; deferred push dropped by shared-history guard\n' "$db"
    start=$(date +%s)
    if ! run_full_gc "$db" "pending-GC retry" "pending-GC retry" "$start" "shared-history pending-GC retry"; then
      return 1
    fi
    clear_compact_marker "$pending_gc_dir" "$db"
    if [ -n "$guard_pending_remote" ]; then
      printf 'compact: db=%s an earlier run flattened this database locally but never pushed it; remote=%s still holds the full shared history, so gc dolt sync will report diverged until an operator reconciles (see docs/troubleshooting/dolt-bloat-recovery.md "Databases with remotes")\n' \
        "$db" "$guard_pending_remote" >&2
    fi
    return 0
  fi

  if has_compact_marker "$pending_push_dir" "$db"; then
    guard_pending_remote=$(compact_marker_value "$pending_push_dir" "$db" remote || true)
    # The marker's remote is interpolated into the existence probe, so only a
    # valid name is probed; anything else, like a probe that fails, is not
    # "gone" and the marker stays held.
    if [ -n "$guard_pending_remote" ] && valid_remote_name "$guard_pending_remote" &&
      pending_push_remote_is_gone "$db" "$guard_pending_remote"; then
      printf 'compact: db=%s pending_push=present but remote=%s no longer exists — unsatisfiable, manual review required\n' \
        "$db" "$guard_pending_remote" >&2
      if [ -z "$dry_run" ]; then
        report_unsatisfiable_pending_push "$db" "$guard_pending_remote"
      fi
    else
      printf 'compact: db=%s pending_push=present remote=%s — NOT force-pushing: the shared-history guard holds %s for operator review. Reconcile the flattened local history manually, or re-run with GC_DOLT_COMPACT_ALLOW_FEDERATED=1 during an announced window to force-push it (see docs/troubleshooting/dolt-bloat-recovery.md "Databases with remotes")\n' \
        "$db" "${guard_pending_remote:-<unknown>}" "$(compact_marker_path "$pending_push_dir" "$db")" >&2
      if [ -z "$dry_run" ]; then
        report_held_pending_push "$db" "${guard_pending_remote:-<unknown>}"
      fi
    fi
  fi

  if [ -n "$dry_run" ]; then
    printf 'compact: db=%s — dry-run (would bare GC)\n' "$db"
    return 0
  fi
  run_bare_gc "$db" "shared-history bare GC"
}

flatten_database() {
  db="$1"
  # The flatten proof's state (ga-xluyfg.2), cleared per database so a
  # record or marker never carries an earlier database's values.
  checkpoint_commit=""
  flatten_pre_reset_head=""
  flatten_sequence_head=""
  flatten_checkpoint_parent=""
  flatten_sequence_first=""
  flatten_fence_result="not run"
  flatten_sequence_result="not run"
  flatten_content_result="not run"
  flatten_content_tables=""
  preflight_server_time=""
  head=""
  head_before_reset=""
  flatten_commit=""
  flatten_head=""
  final_verify_head=""
  flatten_preflight_ref=""
  preflight_hash=""
  preflight_excluded_tables=""
  integrity_defer_blocked_by=""
  defer_path=""
  flatten_branch=""
  flatten_base=""
  flatten_content_target=""
  flatten_descendants_after=""
  compact_run_token=""
  compact_checkpoint_message=""
  # The committed-root proof sets these per call; clear them so a database
  # it never ran on does not record an earlier one's tables.
  db_root_drift_proven_tables=""
  db_root_drift_first_committed_tables=""
  db_root_drift_dropped_ignored_tables=""

  if [ -n "$only_dbs" ]; then
    case ",$only_dbs," in
      *,"$db",*) ;;
      *)
        printf 'compact: db=%s not in GC_DOLT_COMPACT_ONLY_DBS — skip\n' "$db"
        return 0
        ;;
    esac
  fi

  if [ "$pending_gc_recovery_only" = "1" ] && ! has_compact_marker "$pending_gc_dir" "$db"; then
    printf 'compact: db=%s pending_gc marker disappeared — skipping under critical disk\n' "$db" >&2
    record_disk_hold "$db" "$recovery_marker_gone_hold"
    return 0
  fi

  if has_compact_marker "$quarantine_dir" "$db"; then
    quarantine_marker=$(compact_marker_path "$quarantine_dir" "$db")
    quarantine_reason=$(compact_marker_value "$quarantine_dir" "$db" reason || true)
    quarantine_created_at=$(compact_marker_value "$quarantine_dir" "$db" created_at || true)
    case "${quarantine_reason:-}" in
      "post-flatten table value hash changed without row-count increase"|"post-flatten value hash changed without row-count increase"|"post-flatten table value hash changed with row-count increase"|"post-flatten value hash changed with row-count increase")
        autoclear_preflight_head=$(compact_marker_value "$quarantine_dir" "$db" flatten_preflight_head || true)
        # Prove preservation from the pinned evidence branch when the marker
        # names it: flatten orphaned the raw preflight commit, and auto-GC may
        # already have collected it (ga-f5n). Only the exact branch this
        # script pins for $db is trusted; anything else falls back to the hash.
        autoclear_diff_from="$autoclear_preflight_head"
        autoclear_marker_ref=$(compact_marker_value "$quarantine_dir" "$db" flatten_preflight_ref || true)
        if [ -n "$autoclear_marker_ref" ] && \
           [ "$autoclear_marker_ref" = "$(preflight_evidence_ref "$db" || true)" ]; then
          autoclear_diff_from="$autoclear_marker_ref"
        fi
        autoclear_preserved_tables_tmp=$(mktemp)
        if autoclear_current_head=$(head_commit "$db") && [ -n "$autoclear_current_head" ] && \
           diff_stat_preserved_tables "$db" "$autoclear_diff_from" "$autoclear_current_head" > "$autoclear_preserved_tables_tmp" && \
           db_root_drift_within_verified_tables "$db" "$autoclear_diff_from" "$autoclear_current_head" "$autoclear_preserved_tables_tmp"; then
          rm -f "$autoclear_preserved_tables_tmp"
          printf 'compact: db=%s integrity quarantine marker auto-cleared — drift confined to content-preserved table(s) [%s] via DOLT_DIFF_STAT(%s..%s), reason=%s created_at=%s\n' \
            "$db" "${db_root_drift_proven_tables:-}" "${autoclear_diff_from:-<empty>}" "$autoclear_current_head" "${quarantine_reason:-<unknown>}" "${quarantine_created_at:-<unknown>}" >&2
          emit_compact_quarantine_event "$db" "compact-quarantine-autoclear" "$quarantine_marker" "${quarantine_reason:-<unknown>}" "${quarantine_created_at:-<unknown>}"
          mail_compact_quarantine_alert "$db" "compact-quarantine-autoclear" "$quarantine_marker" "${quarantine_reason:-<unknown>}" "${quarantine_created_at:-<unknown>}" || true
          rm -f "$quarantine_marker"
          # Preservation is proven, so the evidence branch has done its job;
          # drop it so it stops holding the orphaned pre-flatten graph.
          unpin_preflight_evidence "$db"
        else
          rm -f "$autoclear_preserved_tables_tmp"
          printf 'compact: db=%s cannot auto-clear integrity quarantine marker — preservation proof did not confirm drift is confined to content-preserved, verified tables (reason=%s)\n' \
            "$db" "${quarantine_reason:-<unknown>}" >&2
          report_existing_quarantine "$db"
          return 1
        fi
        ;;
      *)
        report_existing_quarantine "$db"
        return 1
        ;;
    esac
  fi

  # A stranded in-progress marker blocks everything below: the shared-history
  # guard's pending-GC retry, the pending retries and a new flatten
  # (ga-xluyfg.3).
  if in_progress_marker_blocks "$db"; then
    return 1
  fi

  if [ "$pending_gc_recovery_only" = "1" ] && ! has_compact_marker "$pending_gc_dir" "$db"; then
    printf 'compact: db=%s pending_gc marker disappeared — refusing non-recovery work under critical disk\n' "$db" >&2
    record_disk_hold "$db" "$recovery_marker_gone_hold"
    return 0
  fi

  # Shared-history guard (#5958; remote guard adapted from #6052). Any
  # configured remote means other clones may share this history, and a flatten
  # would have to be force-pushed over it. Checked independently of remote
  # selection, .no-sync, --skip-fetch, and --dry-run, and before the deferred
  # GC/push markers so an earlier run's push is never replayed without opt-in.
  if [ "$allow_federated" != "1" ]; then
    guard_remote_count=$(remote_count "$db") || return 1
    case "$guard_remote_count" in
      ''|*[!0-9]*)
        printf 'compact: db=%s remote count probe returned invalid value=%s — refusing flatten\n' \
          "$db" "$guard_remote_count" >&2
        return 1
        ;;
    esac
    if [ "$guard_remote_count" -gt 0 ]; then
      guard_remote=$(single_remote_name "$db") || return 1
      if [ -z "$guard_remote" ]; then
        printf 'compact: db=%s remote probe returned empty name — refusing flatten\n' "$db" >&2
        return 1
      fi
      compact_shared_history_database "$db" "$guard_remote_count" "$guard_remote"
      return $?
    fi
  fi

  if [ "$disk_critical" = "1" ] && [ "$pending_gc_recovery_only" != "1" ]; then
    if has_compact_marker "$pending_gc_dir" "$db"; then
      printf 'compact: db=%s pending_gc=present — skipping full GC under critical disk, marker kept; select it alone with --only-db %s to recover\n' \
        "$db" "$db" >&2
      record_disk_hold "$db" "pending-GC full GC held below the disk floor"
    else
      printf 'compact: db=%s skipping history rewrite under critical disk\n' "$db" >&2
      record_disk_hold "$db" "compaction held below the disk floor"
    fi
    return 0
  fi

  if has_compact_marker "$pending_gc_dir" "$db"; then
    if [ -n "$dry_run" ]; then
      printf 'compact: db=%s pending_gc=present — dry-run (would retry DOLT_GC --full)\n' "$db"
      return 0
    fi
    pending_remote=$(compact_marker_value "$pending_gc_dir" "$db" remote || true)
    if [ -n "$pending_remote" ] && no_sync_database "$db"; then
      # Marker predates the .no-sync marker: retry the GC, drop the push.
      printf 'compact: db=%s pending_gc remote=%s dropped — remote sync disabled (.no-sync)\n' "$db" "$pending_remote"
      pending_remote=""
    fi
    pending_expected_remote_head=$(compact_marker_value "$pending_gc_dir" "$db" expected_remote_head || true)
    pending_expected_remote_head_verified=$(compact_marker_value "$pending_gc_dir" "$db" expected_remote_head_verified || true)
    pending_compacted_from_head=$(compact_marker_value "$pending_gc_dir" "$db" compacted_from_head || true)
    pending_local_branch=$(compact_marker_value "$pending_gc_dir" "$db" local_branch || true)
    pending_remote_branch=$(compact_marker_value "$pending_gc_dir" "$db" remote_branch || true)
    [ -n "$pending_local_branch" ] || pending_local_branch="main"
    [ -n "$pending_remote_branch" ] || pending_remote_branch="$pending_local_branch"
    if [ -n "$pending_remote" ] && ! valid_remote_name "$pending_remote"; then
      printf 'compact: db=%s pending_gc marker has invalid remote=%s — manual intervention required\n' \
        "$db" "$pending_remote" >&2
      return 1
    fi
    if ! valid_branch_name "$pending_local_branch"; then
      printf 'compact: db=%s pending_gc marker has invalid local_branch=%s — manual intervention required\n' \
        "$db" "$pending_local_branch" >&2
      return 1
    fi
    if ! valid_branch_name "$pending_remote_branch"; then
      printf 'compact: db=%s pending_gc marker has invalid remote_branch=%s — manual intervention required\n' \
        "$db" "$pending_remote_branch" >&2
      return 1
    fi
    if [ -n "$pending_expected_remote_head" ]; then
      case "$pending_expected_remote_head" in
        *[!A-Za-z0-9]*)
          printf 'compact: db=%s pending_gc marker has invalid expected_remote_head=%s — manual intervention required\n' \
            "$db" "$pending_expected_remote_head" >&2
          return 1
          ;;
      esac
    fi
    case "$pending_expected_remote_head_verified" in
      ''|0|1)
        ;;
      *)
        printf 'compact: db=%s pending_gc marker has invalid expected_remote_head_verified=%s — manual intervention required\n' \
          "$db" "$pending_expected_remote_head_verified" >&2
        return 1
        ;;
    esac
    if [ -n "$pending_compacted_from_head" ]; then
      case "$pending_compacted_from_head" in
        *[!A-Za-z0-9]*)
          printf 'compact: db=%s pending_gc marker has invalid compacted_from_head=%s — manual intervention required\n' \
            "$db" "$pending_compacted_from_head" >&2
          return 1
          ;;
      esac
    fi
    if [ -n "$pending_remote" ]; then
      ensure_remote_push_retry_fresh "$pending_gc_dir" "$db" "pending_gc" || return 1
    fi
    printf 'compact: db=%s pending_gc=present — retrying DOLT_GC --full\n' "$db"
    start=$(date +%s)
    if run_full_gc "$db" "pending-GC retry" "pending-GC retry" "$start" "pending-GC retry"; then
      push_rc=0
      push_remote_after_compaction "$db" "$pending_remote" "$pending_expected_remote_head" "${pending_expected_remote_head_verified:-0}" "retry" "$pending_compacted_from_head" "$pending_local_branch" "$pending_remote_branch" || push_rc=$?
      if [ "$push_rc" -eq 0 ] || { [ -n "$pending_remote" ] && has_compact_marker "$pending_push_dir" "$db"; }; then
        clear_compact_marker "$pending_gc_dir" "$db"
      fi
      return "$push_rc"
    fi
    return 1
  fi

  if [ "$pending_gc_recovery_only" = "1" ]; then
    printf 'compact: db=%s pending_gc marker disappeared — refusing non-recovery work under critical disk\n' "$db" >&2
    record_disk_hold "$db" "$recovery_marker_gone_hold"
    return 0
  fi

  if has_compact_marker "$pending_push_dir" "$db" && no_sync_database "$db"; then
    # The marker records a push this database must never make. Keeping it would
    # block flatten forever: the retry branch below returns before the flatten
    # path, and past the max-age window it hard-fails as stale on every run.
    if [ -n "$dry_run" ]; then
      printf 'compact: db=%s pending_push=present but remote sync disabled (.no-sync) — dry-run (would clear deferred push)\n' "$db"
      return 0
    fi
    printf 'compact: db=%s pending_push=present but remote sync disabled (.no-sync) — clearing deferred push\n' "$db"
    clear_compact_marker "$pending_push_dir" "$db"
  fi

  if has_compact_marker "$pending_push_dir" "$db"; then
    legacy_pending_push_recovered=0
    pending_remote=$(compact_marker_value "$pending_push_dir" "$db" remote || true)
    pending_expected_remote_head=$(compact_marker_value "$pending_push_dir" "$db" expected_remote_head || true)
    pending_expected_remote_head_verified=$(compact_marker_value "$pending_push_dir" "$db" expected_remote_head_verified || true)
    pending_compacted_from_head=$(compact_marker_value "$pending_push_dir" "$db" compacted_from_head || true)
    pending_local_branch=$(compact_marker_value "$pending_push_dir" "$db" local_branch || true)
    pending_remote_branch=$(compact_marker_value "$pending_push_dir" "$db" remote_branch || true)
    [ -n "$pending_local_branch" ] || pending_local_branch="main"
    [ -n "$pending_remote_branch" ] || pending_remote_branch="$pending_local_branch"
    if [ -z "$pending_remote" ]; then
      legacy_contract=$(recover_legacy_pending_push_contract "$db") || return 1
      pending_remote=$(printf '%s\n' "$legacy_contract" | sed -n '1p')
      pending_local_branch=$(printf '%s\n' "$legacy_contract" | sed -n '2p')
      pending_remote_branch=$(printf '%s\n' "$legacy_contract" | sed -n '3p')
      pending_expected_remote_head=$(printf '%s\n' "$legacy_contract" | sed -n '4p')
      pending_expected_remote_head_verified=1
      pending_compacted_from_head=""
      legacy_pending_push_recovered=1
      printf 'compact: db=%s legacy pending_push marker recovered remote=%s local_branch=%s remote_branch=%s expected_remote_head=%s — retrying with live remote verification\n' \
        "$db" "$pending_remote" "$pending_local_branch" "$pending_remote_branch" "$pending_expected_remote_head"
    fi
    if ! valid_branch_name "$pending_local_branch"; then
      printf 'compact: db=%s pending_push marker has invalid local_branch=%s — manual intervention required\n' \
        "$db" "$pending_local_branch" >&2
      return 1
    fi
    if ! valid_branch_name "$pending_remote_branch"; then
      printf 'compact: db=%s pending_push marker has invalid remote_branch=%s — manual intervention required\n' \
        "$db" "$pending_remote_branch" >&2
      return 1
    fi
    if ! valid_remote_name "$pending_remote"; then
      printf 'compact: db=%s pending_push marker has invalid remote=%s — manual intervention required\n' \
        "$db" "$pending_remote" >&2
      return 1
    fi
    if [ -n "$pending_expected_remote_head" ]; then
      case "$pending_expected_remote_head" in
        *[!A-Za-z0-9]*)
          printf 'compact: db=%s pending_push marker has invalid expected_remote_head=%s — manual intervention required\n' \
            "$db" "$pending_expected_remote_head" >&2
          return 1
          ;;
      esac
    fi
    case "$pending_expected_remote_head_verified" in
      ''|0|1)
        ;;
      *)
        printf 'compact: db=%s pending_push marker has invalid expected_remote_head_verified=%s — manual intervention required\n' \
          "$db" "$pending_expected_remote_head_verified" >&2
        return 1
        ;;
    esac
    if [ -n "$pending_compacted_from_head" ]; then
      case "$pending_compacted_from_head" in
        *[!A-Za-z0-9]*)
          printf 'compact: db=%s pending_push marker has invalid compacted_from_head=%s — manual intervention required\n' \
            "$db" "$pending_compacted_from_head" >&2
          return 1
          ;;
      esac
    fi
    if [ "$legacy_pending_push_recovered" != "1" ] && pending_push_remote_is_gone "$db" "$pending_remote"; then
      if [ -n "$dry_run" ]; then
        printf 'compact: db=%s pending_push=present but remote=%s no longer exists — dry-run (would report unsatisfiable pending push)\n' \
          "$db" "$pending_remote"
        return 0
      fi
      printf 'compact: db=%s pending_push=present but remote=%s no longer exists — unsatisfiable, manual review required\n' \
        "$db" "$pending_remote" >&2
      report_unsatisfiable_pending_push "$db" "$pending_remote"
      return 1
    fi
    if [ "$legacy_pending_push_recovered" != "1" ]; then
      ensure_remote_push_retry_fresh "$pending_push_dir" "$db" "pending_push" || return 1
    fi
    if [ -n "$dry_run" ]; then
      printf 'compact: db=%s pending_push=present — dry-run (would retry remote push)\n' "$db"
      return 0
    fi
    printf 'compact: db=%s pending_push=present — retrying remote push before threshold check\n' "$db"
    push_remote_after_compaction "$db" "$pending_remote" "$pending_expected_remote_head" "${pending_expected_remote_head_verified:-0}" "retry" "$pending_compacted_from_head" "$pending_local_branch" "$pending_remote_branch"
    return $?
  fi

  if ! count=$(commit_count "$db"); then
    return 1
  fi
  case "$count" in
    ''|*[!0-9]*)
      printf 'compact: db=%s commit count probe returned invalid value=%s\n' "$db" "$count" >&2
      return 1
      ;;
  esac

  if ! root=$(root_commit "$db"); then
    return 1
  fi
  if [ -z "$root" ]; then
    printf 'compact: db=%s root commit probe returned empty value — fail\n' "$db" >&2
    return 1
  fi

  # Provenance watermark: stamped on first sight at any commit count, so the
  # threshold below only ever counts history written after the stamp.
  resolve_compact_base "$db" "$root" || return 1
  flatten_base="$compact_base"
  if [ "$flatten_base" = "$root" ]; then
    compactable_count="$count"
    base_detail=""
    flatten_target_detail=" root=$root"
  else
    if ! compactable_count=$(commits_since_base "$db" "$flatten_base"); then
      return 1
    fi
    case "$compactable_count" in
      ''|*[!0-9]*)
        printf 'compact: db=%s commits-since-%s probe returned invalid value=%s\n' \
          "$db" "$compact_base_tag" "$compactable_count" >&2
        return 1
        ;;
    esac
    base_detail=" commits_since_base=$compactable_count base=$flatten_base"
    flatten_target_detail="$base_detail"
  fi

  if [ "$compactable_count" -lt "$threshold_commits" ]; then
    if oldgen_has_files "$db"; then
      printf 'compact: db=%s commits=%s%s below_threshold=%s oldgen_archives=present pending_gc=absent — skip (run "gc dolt compact --gc-only" to reclaim if these archives are orphaned)\n' \
        "$db" "$count" "$base_detail" "$threshold_commits"
      return 0
    fi
    printf 'compact: db=%s commits=%s%s below_threshold=%s — skip\n' \
      "$db" "$count" "$base_detail" "$threshold_commits"
    return 0
  fi

  # Runs before the HEAD probe below because it may commit, and every commit
  # hash this run relies on must be captured after it. Skipped under dry-run,
  # which mutates nothing. The watermark above is an ancestor of anything this
  # commits, so it stays valid.
  if [ -z "$dry_run" ]; then
    version_dirty_dolt_ignore "$db"
  fi

  if ! head=$(head_commit "$db"); then
    return 1
  fi
  if [ -z "$head" ]; then
    printf 'compact: db=%s HEAD commit probe returned empty value — fail\n' "$db" >&2
    return 1
  fi
  compacted_from_head="$head"

  if [ -n "$dry_run" ]; then
    printf 'compact: db=%s commits=%s%s — dry-run (would flatten)\n' \
      "$db" "$count" "$flatten_target_detail"
    return 0
  fi

  remote=""
  local_branch="main"
  remote_branch="main"
  expected_remote_head=""
  expected_remote_head_verified=0
  if no_sync_database "$db"; then
    printf 'compact: db=%s remote sync disabled (.no-sync) — compacting locally only\n' "$db"
  elif probed_remote=$(select_remote "$db"); then
    remote="$probed_remote"
  else
    printf 'compact: db=%s remote selection failed — fail\n' "$db" >&2
    return 1
  fi
  if [ -n "$remote" ]; then
    if ! valid_remote_name "$remote"; then
      printf 'compact: db=%s invalid remote name=%s — fail\n' "$db" "$remote" >&2
      return 1
    fi

    refspec_pair=$(resolve_refspec_sql "$db") || return 1
    local_branch=$(printf '%s\n' "$refspec_pair" | sed -n '1p')
    remote_branch=$(printf '%s\n' "$refspec_pair" | sed -n '2p')

    if skip_fetch_for_db "$db"; then
      # skip-fetch opt-out (#2361): the fetch crashes the managed dolt server for
      # uncredentialed remotes. Bypass it and take the same downstream path the
      # fetch-failure branch takes — remote stays set, expected_remote_head="" and
      # expected_remote_head_verified=0 (their initialized values), so the push
      # after local compaction is deferred via a pending-push marker.
      printf 'compact: db=%s remote=%s — skip-fetch set, proceeding from local source of truth\n' "$db" "$remote"
    else
      printf 'compact: db=%s remote=%s — fetching before flatten...\n' "$db" "$remote"
      fetch_rc=0
      fetch_err_tmp=$(mktemp)
      fetch_remote "$db" "$remote" >/dev/null 2>"$fetch_err_tmp" || fetch_rc=$?
      if [ "$fetch_rc" -ne 0 ]; then
        printf 'compact: db=%s remote=%s fetch failed rc=%s — proceeding from local source of truth\n' \
          "$db" "$remote" "$fetch_rc" >&2
        emit_error_file "$db" "$fetch_err_tmp"
      else
        if ! remote_head=$(remote_branch_head "$db" "$remote" "$remote_branch"); then
          rm -f "$fetch_err_tmp"
          return 1
        fi
        expected_remote_head="$remote_head"
        if [ -n "$remote_head" ] && [ "$remote_head" != "$head" ]; then
          case "$remote_head" in
            *[!A-Za-z0-9]*)
              printf 'compact: db=%s remote=%s returned invalid HEAD=%s — fail\n' \
                "$db" "$remote" "$remote_head" >&2
              rm -f "$fetch_err_tmp"
              return 1
              ;;
          esac
          if ! in_local=$(commit_exists_in_local_log "$db" "$remote_head"); then
            rm -f "$fetch_err_tmp"
            return 1
          fi
          if [ "$in_local" != "1" ]; then
            printf 'compact: db=%s remote=%s remote HEAD=%s is not in local history — proceeding from local source of truth; remote push will remain pending\n' \
              "$db" "$remote" "$remote_head" >&2
          else
            expected_remote_head_verified=1
            printf 'compact: db=%s remote=%s fetch ok\n' "$db" "$remote"
          fi
        elif [ "$remote_head" = "$head" ]; then
          expected_remote_head_verified=1
          printf 'compact: db=%s remote=%s fetch ok\n' "$db" "$remote"
        else
          expected_remote_head_verified=0
          printf 'compact: db=%s remote=%s fetch ok; remote HEAD empty — push will verify after local compaction\n' "$db" "$remote"
        fi
      fi
      rm -f "$fetch_err_tmp"
    fi
  fi

  ensure_repair_marker_paths_writable "$db" "$remote" || return 1

  # Race window: between the `head` capture above and the flatten transaction
  # below, a busy database (notably hq, where many writers commit constantly)
  # may move HEAD. The post-flatten value-hash check then fails and the DB is
  # quarantined. Retry preflight up to 3 times with jittered 1-5s sleep,
  # refreshing HEAD between attempts; require HEAD to stay stable across a
  # preflight gather before flattening. This narrows but does not eliminate the
  # race: a writer can still commit between the final HEAD check and DOLT_RESET,
  # in which case post-flatten quarantine catches the run and the next order can
  # retry.
  preflight_tmp=$(mktemp)
  preflight_max_attempts=3
  preflight_attempt=1
  preflight_succeeded=false
  current_head=""
  while [ "$preflight_attempt" -le "$preflight_max_attempts" ]; do
    if [ "$preflight_attempt" -gt 1 ]; then
      if ! head=$(head_commit "$db"); then
        rm -f "$preflight_tmp"
        return 1
      fi
      if [ -z "$head" ]; then
        printf 'compact: db=%s HEAD commit probe returned empty value during retry — fail\n' "$db" >&2
        rm -f "$preflight_tmp"
        return 1
      fi
      compacted_from_head="$head"
    fi

    : > "$preflight_tmp"
    if ! preflight_counts "$db" "$preflight_tmp" "$head"; then
      rm -f "$preflight_tmp"
      return 1
    fi
    if ! preflight_hash=$(db_value_hash "$db"); then
      rm -f "$preflight_tmp"
      return 1
    fi
    if [ -z "$preflight_hash" ]; then
      printf 'compact: db=%s pre-flatten value hash probe returned empty value — fail\n' "$db" >&2
      rm -f "$preflight_tmp"
      return 1
    fi

    # The server's clock, read BEFORE the final HEAD check: the reflog entry
    # that put the branch at the pre-flight head must be no newer than this
    # (prove_flatten_sequence), so a rewind to that head after preflight
    # cannot pass as the head preflight read. Empty on failure, which leaves
    # the sequence unproven.
    preflight_server_time=$(query_single_cell "$db" "server clock probe failed" "SELECT UNIX_TIMESTAMP(NOW())" || true)
    if ! current_head=$(head_commit "$db"); then
      rm -f "$preflight_tmp"
      return 1
    fi
    if [ -z "$current_head" ]; then
      printf 'compact: db=%s HEAD commit probe returned empty value during preflight verify — fail\n' "$db" >&2
      rm -f "$preflight_tmp"
      return 1
    fi
    if [ "$current_head" = "$head" ]; then
      preflight_succeeded=true
      break
    fi

    if [ "$preflight_attempt" -lt "$preflight_max_attempts" ]; then
      printf 'compact: db=%s HEAD moved during preflight attempt=%s/%s want_HEAD=%s got_HEAD=%s — retrying\n' \
        "$db" "$preflight_attempt" "$preflight_max_attempts" "$head" "${current_head:-<empty>}" >&2
      sleep "$(awk 'BEGIN{srand(); printf "%d", 1 + rand() * 5}')"
    fi
    preflight_attempt=$((preflight_attempt + 1))
  done

  if [ "$preflight_succeeded" != "true" ]; then
    printf 'compact: db=%s HEAD kept moving across %s preflight attempts last_want_HEAD=%s last_got_HEAD=%s — aborting before flatten\n' \
      "$db" "$preflight_max_attempts" "$head" "${current_head:-<empty>}" >&2
    rm -f "$preflight_tmp"
    return 1
  fi

  if ! pin_preflight_evidence "$db" "$head"; then
    rm -f "$preflight_tmp"
    return 1
  fi

  table_count=$(($(wc -l < "$preflight_tmp")))
  # A checkpoint at HEAD is a run that stopped between its checkpoint and
  # its reset (a timeout, a killed order, a restart). It holds the working
  # set as it was then and nothing else; this flatten absorbs it like any
  # commit. Said once, so the leftover is not mistaken for writer history.
  # The message is read for the captured head itself, as hex so its spaces
  # survive, and must start with the generated "compaction: checkpoint <db> "
  # exactly (GPT-6.2 Astra round 3 on #411).
  if lone_k_prefix=$(hex_text "compaction: checkpoint $db ") && \
     head_message_hex=$(query_single_cell "$db" "HEAD message probe failed" \
       "SELECT HEX(message) FROM dolt_log WHERE commit_hash = '$head' LIMIT 1" 2>/dev/null); then
    case "$head_message_hex" in
      "$lone_k_prefix"*)
        # ...and end in the generated "<pid>.<epoch>" (hex digits 30-39, a
        # 2E dot), so a hand-written "compaction: checkpoint <db> manual
        # import" is not announced as an interrupted run.
        printf '%s\n' "${head_message_hex#"$lone_k_prefix"}" | grep -qxE '(3[0-9])+2E(3[0-9])+' || head_message_hex=""
        ;;
    esac
    case "$head_message_hex" in
      "$lone_k_prefix"*)
        printf 'compact: db=%s HEAD %s is a checkpoint left by an interrupted compaction run; this flatten absorbs it\n' \
          "$db" "$head" >&2
        ;;
    esac
  fi
  printf 'compact: db=%s commits=%s%s tables=%s — flattening...\n' \
    "$db" "$count" "$flatten_target_detail" "$table_count"

  start=$(date +%s)

  # A SAMPLE of HEAD just before the flatten call, kept for the decision
  # record (pre_reset_head_sampled) and the quarantine marker only. No verdict
  # reads it: a writer can commit after it, so it is not the pre-reset head.
  # The proven pre-reset head comes from the reflog (prove_flatten_sequence).
  head_before_reset=$(head_commit "$db" || true)

  live_gate_arm "$db" "flatten" "$head"

  # Reset-time snapshot: every verified table's working-set value hash, read
  # in the same invocation just before the checkpoint. Recorded in the
  # quarantine marker; no verdict reads it since ga-xluyfg.2.
  reset_snapshot_sql=$(reset_snapshot_query "$preflight_tmp")

  # Every field a decision record or marker carries starts unknown for this
  # database: a value left by another database earlier in the same run, or
  # by a legacy proof, must never be recorded as this flatten's (GPT-6.2
  # Astra round 4 on #411).
  db_root_drift_result="not run"
  flatten_sequence_result="not run"
  flatten_content_result="not run"
  flatten_fence_result="not run"
  flatten_content_tables=""
  flatten_content_target=""
  flatten_pre_reset_head=""
  flatten_sequence_first=""
  flatten_descendants_after=""
  flatten_head=""
  checkpoint_commit=""
  flatten_commit=""
  flatten_commit_attributed=false
  # Read by write_quarantine_marker and set by no line of this flow: never
  # let an inherited value read as an observation.
  post_verify_head=""
  postflight_hash=""

  # The flatten invocation (ga-xluyfg.2): a checkpoint commit K of the whole
  # working set, the soft reset to the watermark, and the flatten commit F of
  # everything, in one dolt sql call so the session keeps its USE selection.
  # K turns "what the branch held just before the reset" into a commit, so
  # the flatten can be compared with it exactly instead of with a sample:
  # the reflog then proves which commit was current at the reset (K, or a
  # writer's commit on top of K: that is P) and dolt_diff_stat(P, F) proves
  # what the flatten kept. K's message is unique to this run. --allow-empty,
  # so K exists on a clean working set too. History at or before the
  # watermark is never rewritten; K is orphaned by the reset like the rest of
  # the flattened history.
  reset_rc=0
  reset_err_tmp=$(mktemp)
  reset_out_tmp=$(mktemp)
  # One run token names both of our commits: K's message is the checkpoint
  # message, F's is the flatten message with the token in parentheses (the
  # owned-history probe matches both forms). The sequence proof requires the
  # reflog entries it takes as K and F to carry exactly these messages, so a
  # hash from any other statement cannot stand in for either (GPT-6.2 Astra
  # round 3 on #411).
  compact_run_token="$db $$.$(date +%s)"
  compact_checkpoint_message="compaction: checkpoint $compact_run_token"
  compact_flatten_run_message="$compact_flatten_message ($compact_run_token)"
  # The durable GC block, before anything below can move the branch
  # (ga-xluyfg.3): a crash, a kill or a failed marker install after the reset
  # leaves it standing, and every GC path refuses while it does. The branch
  # it names is the one the flatten resets (the session's active branch).
  if ! flatten_branch=$(query_single_cell "$db" "active branch probe failed" "SELECT active_branch()") || \
     ! valid_branch_name "$flatten_branch"; then
    printf 'compact: db=%s active branch could not be read for the in-progress marker — refusing flatten\n' "$db" >&2
    flatten_branch=""
    rm -f "$preflight_tmp" "$reset_err_tmp" "$reset_out_tmp"
    return 1
  fi
  if ! write_in_progress_marker "$db"; then
    printf 'compact: db=%s in-progress marker could not be written — refusing flatten before its checkpoint\n' "$db" >&2
    rm -f "$preflight_tmp" "$reset_err_tmp" "$reset_out_tmp"
    return 1
  fi
  dolt_query "$db" "
    ${reset_snapshot_sql}
    CALL DOLT_COMMIT('-A', '--allow-empty', '-m', '$compact_checkpoint_message');
    SELECT 'checkpoint' AS gc_compact_step;
    CALL DOLT_RESET('--soft', '$flatten_base');
    CALL DOLT_COMMIT('-A', '--allow-empty', '-m', '$compact_flatten_run_message');
    SELECT 'flatten' AS gc_compact_step;
  " >"$reset_out_tmp" 2>"$reset_err_tmp" || reset_rc=$?
  reset_snapshot=$(parse_reset_snapshot "$reset_out_tmp")
  # K and F from their own DOLT_COMMIT result rows, each bound to its
  # statement by the marker after it (parse_step_hashes). A later
  # HASHOF('HEAD') probe cannot give either on a busy db: a writer that
  # commits in between becomes "the flatten" (hq 2026-09-27). F is committed
  # with --allow-empty, so a reset working set equal to the watermark still
  # gives F, and a writer whose -Am commits the reset working set first (W)
  # leaves F as an empty child of W instead of "nothing to commit".
  flatten_steps=$(parse_step_hashes "$reset_out_tmp")
  rm -f "$reset_out_tmp"
  checkpoint_commit=$(printf '%s\n' "$flatten_steps" | awk '$1 == "checkpoint" {n++; h = $2} END {if (n == 1) print h}')
  # Bound whenever its marker printed, even if the invocation then failed:
  # the record then says parsed and not attributed. No proof runs on a
  # failed invocation (the restore below returns first), so this never lets
  # a failed run reach the verdict (GPT-6.2 Astra round 7 on #411).
  flatten_commit=$(printf '%s\n' "$flatten_steps" | awk '$1 == "flatten" {n++; h = $2} END {if (n == 1) print h}')
  flatten_hash_count=$(printf '%s\n' "$flatten_steps" | awk 'NF == 2' | wc -l | tr -d ' ')

  # A writer whose -Am commits the reset working set before our F (E3 on
  # ga-xluyfg) leaves F as an empty child of that commit, W: F is committed
  # with --allow-empty, so it never finds "nothing to commit". A failed F is
  # therefore never read as W from its error text: every failure after the
  # checkpoint goes to the restore below, and a restore that cannot put the
  # branch back quarantines (GPT-6.2 Astra round 3 on #411).

  # K committed and then the reset failed: HEAD is K, a plain descendant of
  # the pre-flight head holding the working set as it was. Nothing was
  # flattened, so nothing is restored; the next run flattens K with the rest.
  if [ "$reset_rc" -ne 0 ] && [ -n "$checkpoint_commit" ] && \
     [ "$(head_commit "$db" 2>/dev/null || true)" = "$checkpoint_commit" ]; then
    printf 'compact: db=%s flatten failed rc=%s after its checkpoint %s and before the reset; HEAD is the checkpoint, nothing to restore\n' \
      "$db" "$reset_rc" "$checkpoint_commit" >&2
    emit_error_file "$db" "$reset_err_tmp"
    rm -f "$preflight_tmp" "$reset_err_tmp"
    record_compact_decision "$db" restore flatten_failure at-checkpoint
    # HEAD is the checkpoint, a plain child of the pre-flight head. The
    # in-progress marker stays all the same: a failed call's exit code does
    # not show that the server has finished the statements it was sent, so
    # its reset may still land (Opus and GPT-6.2 Astra reads of #415).
    note_in_progress_outcome "$db" "flatten call failed rc=$reset_rc after the checkpoint $checkpoint_commit; HEAD was the checkpoint when read; the reset may still have been running"
    printf 'compact: db=%s the in-progress marker stays: a failed flatten call may still have statements running\n' "$db" >&2
    live_gate_check "$db" "flatten" || return 1
    return 1
  fi
  if [ "$reset_rc" -ne 0 ]; then
    printf 'compact: db=%s flatten failed rc=%s — restoring pre-flatten HEAD=%s\n' \
      "$db" "$reset_rc" "$head" >&2
    emit_error_file "$db" "$reset_err_tmp"
    rm -f "$preflight_tmp"
    rm -f "$reset_err_tmp"
    # A restore refuses unless HEAD is the base or already the pre-flight
    # head. Anything else (the statement after F failed with HEAD at F, a
    # writer moved the branch) may hold a flatten nobody proved: block GC,
    # including a later --gc-only (GPT-6.2 Astra round 3 on #411).
    if restore_head_after_flatten_failure "$db" "$head" "$flatten_base"; then
      # Restored, but the failed call may still have statements running
      # (see the at-checkpoint exit above): the in-progress marker stays.
      note_in_progress_outcome "$db" "flatten call failed rc=$reset_rc; branch soft-restored to the pre-flight head $head; the call's statements may still have been running"
      printf 'compact: db=%s the in-progress marker stays: a failed flatten call may still have statements running\n' "$db" >&2
    else
      # No proof ran: F, P and the content target stay unknown. The HEAD the
      # restore refused to move is printed, not recorded as a flatten head.
      flatten_sequence_result="not run: the flatten invocation failed (rc=$reset_rc) and the branch could not be restored"
      if [ -n "$checkpoint_commit" ]; then
        quarantine_flatten_proof "$db" "flatten failed after its checkpoint and the branch could not be restored" restore
      else
        quarantine_flatten_proof "$db" "flatten failed, its checkpoint not parsed, and the branch could not be restored" restore
      fi
    fi
    live_gate_check "$db" "flatten" || return 1
    return 1
  fi
  rm -f "$reset_err_tmp"
  if ! live_gate_check "$db" "flatten"; then
    # No proof ran, so the in-progress marker stays beside the gate's own.
    note_in_progress_outcome "$db" "the live-database gate failed after the flatten call; the flatten was not proven"
    rm -f "$preflight_tmp"
    return 1
  fi

  # The verdict (ga-xluyfg.2). Nothing below trusts HEAD movement or a sample:
  #   1. Both hashes parsed (or K and the E3 case), else UNPROVEN: no defer
  #      and no certification without the parsed flatten commit.
  #   2. prove_flatten_sequence: the reflog shows H, writers, K, writers (P),
  #      one move to the base, F (or W), then only descendants. Else UNPROVEN.
  #   3. flatten_content_proof(P, F): no difference CERTIFIES; only rows
  #      added DEFERS full GC (rows written after P explain it);
  #      any deleted or modified row or a lost table is UNEXPLAINED.
  # UNPROVEN and UNEXPLAINED quarantine on the first occurrence: a defer
  # authorizes a later full GC without replaying the proof. This replaces
  # the HEAD-proven writer-race defers, the absorbed-writer and same-count
  # diff defers, the reset-time snapshot defer, the database-hash defers and
  # the committed-root defer, all of which compared the flatten with the
  # pre-flight snapshot and attributed the difference to a writer by
  # inference (ga-xluyfg (a), (b), (c1)-(c3)).
  db_root_drift_result="not run"
  flatten_sequence_result="not run"
  flatten_content_result="not run"
  flatten_content_tables=""
  flatten_pre_reset_head=""
  flatten_descendants_after=""
  flatten_head=""
  flatten_decision=""
  if [ -z "$checkpoint_commit" ] || [ -z "$flatten_commit" ]; then
    flatten_sequence_result="unproven: the checkpoint or flatten commit hash could not be parsed from the flatten invocation (steps read: $flatten_hash_count)"
    flatten_decision=unproven
  elif ! prove_flatten_sequence "$db" "$head" "$checkpoint_commit" "$flatten_commit" "$flatten_base" "$preflight_server_time" \
       "$compact_checkpoint_message" "$compact_flatten_run_message"; then
    flatten_decision=unproven
  else
    # The reflog proved the parsed F carries this run's flatten message.
    # flatten_commit_parsed says only that a hash bound at the flatten
    # marker; this says it is ours (GPT-6.2 Astra rounds 4 and 6 on #411).
    flatten_commit_attributed=true
    flatten_head="$flatten_sequence_head"
    # The head this compaction replaced, as a remote could know it: the
    # branch head just before the checkpoint. K, and any writer commit on top
    # of it, exist only in this database, so a remote can never hold them and
    # the push path's "remote is at the compacted source" check would never
    # match (found by the stub-test rework).
    compacted_from_head="$flatten_checkpoint_parent"
    # A table committed at the pre-flight head and gone at the pre-reset
    # head was dropped from the working set (the checkpoint's -A then
    # commits the drop) or by a commit in the window; nothing the flatten
    # did explains it, and the content proof against P cannot see it. No
    # table is excused, dolt_ignore'd or not (the mayor's ruling of
    # 2026-12-20 on ga-xluyfg; preflight's own exclusion is unchanged).
    flatten_gone_before_reset=""
    if ! fp_gone=$(tables_gone_between "$db" "$head" "$flatten_pre_reset_head"); then
      flatten_content_result="failed: DOLT_DIFF_SUMMARY probe or name decode of the pre-flight head against the pre-reset head failed"
      flatten_decision=probe_failed
    else
      for fp_t in $fp_gone; do
        flatten_gone_before_reset="$flatten_gone_before_reset $fp_t"
      done
    fi
    if [ -n "$flatten_decision" ]; then
      :
    elif [ -n "$flatten_gone_before_reset" ]; then
      flatten_content_result="unexplained: table(s) committed at the pre-flight head are gone at the pre-reset head:$flatten_gone_before_reset"
      flatten_content_tables=${flatten_gone_before_reset# }
      flatten_decision=unexplained
    # Content is proven on the first child of the base, W: the commit that
    # took the reset working set (our F, or a writer's -Am that got there
    # first). Commits after it, our F on top of a writer's W included, are
    # later writes, proven only as its descendants (GPT-6.2 Astra on #411).
    elif flatten_content_target="$flatten_sequence_first" && \
         flatten_content_proof "$db" "$flatten_pre_reset_head" "$flatten_sequence_first"; then
      case "$flatten_content_result" in
        certified*) flatten_decision=certified ;;
        *) flatten_decision=added_only ;;
      esac
    else
      case "$flatten_content_result" in
        unexplained*) flatten_decision=unexplained ;;
        *) flatten_decision=probe_failed ;;
      esac
    fi
  fi
  printf 'compact: db=%s flatten proof: checkpoint=%s pre_reset_head=%s flatten=%s sequence=[%s] content=[%s] decision=%s\n' \
    "$db" "${checkpoint_commit:-<unparsed>}" "${flatten_pre_reset_head:-<unproven>}" "${flatten_head:-<unproven>}" \
    "$flatten_sequence_result" "$flatten_content_result" "$flatten_decision" >&2

  case "$flatten_decision" in
    certified|added_only) ;;
    unproven)
      quarantine_flatten_proof "$db" "post-flatten sequence unproven" sequence
      rm -f "$preflight_tmp"
      return 1
      ;;
    unexplained)
      quarantine_flatten_proof "$db" "post-flatten content differs from the pre-reset head" content
      rm -f "$preflight_tmp"
      return 1
      ;;
    *)
      quarantine_flatten_proof "$db" "post-flatten content proof failed" content
      rm -f "$preflight_tmp"
      return 1
      ;;
  esac

  # The final fence, for every outcome that leads to full GC, now or on the
  # pending-GC retry: the sequence is proven again on a fresh reflog read.
  # A HEAD sample is not enough (GPT-6.2 Astra on #411): a branch that left
  # the flatten commit and came back reads as the flatten commit again, and
  # full GC would reclaim what was committed in between. Only descendants of
  # the flatten commit may follow it; anything else, or a read that fails,
  # quarantines. Commits after it mean a writer is active: full GC waits for
  # a quieter run.
  # The fence's own result goes in flatten_fence_result; the first proof's
  # endpoints and result are kept as they were, so a record or marker never
  # mixes the two reads (GPT-6.2 Astra on #411).
  fence_flatten_head="$flatten_head"
  fence_saved_p="$flatten_pre_reset_head"
  fence_saved_first="$flatten_sequence_first"
  fence_saved_result="$flatten_sequence_result"
  fence_ok=1
  if ! prove_flatten_sequence "$db" "$head" "$checkpoint_commit" "$flatten_commit" "$flatten_base" "$preflight_server_time" \
       "$compact_checkpoint_message" "$compact_flatten_run_message"; then
    fence_ok=0
  elif [ "$flatten_sequence_head" != "$fence_flatten_head" ] || [ "$flatten_sequence_first" != "$fence_saved_first" ]; then
    fence_ok=0
    flatten_sequence_result="unproven: the final read names a different flatten head ($flatten_sequence_head) or first child ($flatten_sequence_first)"
  fi
  flatten_fence_result="$flatten_sequence_result"
  fence_after="${flatten_sequence_after:-0}"
  flatten_descendants_after="${flatten_sequence_after:-}"
  flatten_pre_reset_head="$fence_saved_p"
  flatten_sequence_first="$fence_saved_first"
  flatten_sequence_result="$fence_saved_result"
  if [ "$fence_ok" != "1" ]; then
    printf 'compact: db=%s the final reflog proof does not show the branch still on the flatten commit %s (%s) — quarantine\n' \
      "$db" "$fence_flatten_head" "$flatten_fence_result" >&2
    quarantine_flatten_proof "$db" "post-flatten final fence unproven" final_fence
    rm -f "$preflight_tmp"
    return 1
  fi
  if [ "$flatten_decision" = "added_only" ]; then
    printf 'compact: db=%s the commit that took the reset working set (%s) holds every row of the pre-reset head %s and adds rows the pre-reset head did not hold to [%s]; deferring full GC, will retry next run\n' \
      "$db" "$flatten_sequence_first" "$flatten_pre_reset_head" "$flatten_content_tables" >&2
    defer_path=content_added_only
  elif [ "$fence_after" != "0" ]; then
    printf 'compact: db=%s writer race detected during flatten verification (snapshot_HEAD=%s flatten_HEAD=%s, %s commit(s) on top of it, all its descendants) — deferring full GC until the next quiet run\n' \
      "$db" "$head" "$flatten_head" "$fence_after" >&2
    defer_path=final_fence
  else
    defer_path=""
  fi
  if [ -n "$defer_path" ]; then
    if ! defer_writer_race_after_flatten "$db" "$flatten_head" \
      "$remote" "$expected_remote_head" "$expected_remote_head_verified" \
      "$compacted_from_head" "$local_branch" "$remote_branch"; then
      rm -f "$preflight_tmp"
      return 1
    fi
    rm -f "$preflight_tmp"
    return 0
  fi
  record_compact_decision "$db" certify flatten_proof certified

  rm -f "$preflight_tmp"

  if ! lift_in_progress_marker "$db" "the flatten is certified"; then
    printf 'compact: db=%s full GC not run: the in-progress marker could not be lifted\n' "$db" >&2
    return 1
  fi

  after_count=$(commit_count "$db" || true)

  # Integrity passed, so the preflight commit is no longer needed as
  # review evidence. Drop the pin before full GC so the flatten's
  # orphaned graph (including that commit) can actually be reclaimed.
  unpin_preflight_evidence "$db"

  # A bare CALL DOLT_GC('--archive-level=0') only reclaims working-set chunks —
  # the bulk of the orphaned history lives in noms/oldgen/ archives that
  # require --full to rewrite. Since flatten always orphans the entire prior
  # commit graph, --full is always appropriate here.
  if run_full_gc "$db" "flatten ok commits=$count->${after_count:-?} but" \
    "commits=$count->${after_count:-?}" "$start" "post-flatten full GC"; then
    clear_compact_marker "$pending_gc_dir" "$db"
    primary_push_rc=0
    push_remote_after_compaction "$db" "$remote" "$expected_remote_head" "$expected_remote_head_verified" "initial" "$compacted_from_head" "$local_branch" "$remote_branch" || primary_push_rc=$?
    if [ -n "$remote" ]; then
      reconcile_backup_remotes "$db" "$remote" "$compacted_from_head" "$local_branch" "$remote_branch" || true
    fi
    return "$primary_push_rc"
  fi
  if [ "$live_gate_failed" = "1" ]; then
    return 1
  fi
  write_pending_gc_marker "$db" "flatten succeeded but full GC failed" \
    "$remote" "$expected_remote_head" "$expected_remote_head_verified" \
    "$compacted_from_head" "$local_branch" "$remote_branch" || return 1
  return 1
}

bare_gc_database() {
  db="$1"

  if [ -n "$only_dbs" ]; then
    case ",$only_dbs," in
      *,"$db",*) ;;
      *)
        printf 'compact: db=%s not in GC_DOLT_COMPACT_ONLY_DBS — skip\n' "$db"
        return 0
        ;;
    esac
  fi

  if has_compact_marker "$quarantine_dir" "$db"; then
    report_existing_quarantine "$db"
    return 1
  fi
  if in_progress_marker_blocks "$db"; then
    return 1
  fi

  if [ -n "$dry_run" ]; then
    printf 'compact: db=%s — dry-run (would bare GC)\n' "$db"
    return 0
  fi

  run_bare_gc "$db" "bare GC"
}

# gc_only_database — reclaim orphaned chunks on one database via a full
# CALL DOLT_GC('--full', '--archive-level=0'), with no flatten and no
# commit-count threshold. This is
# the operator-invoked reclaim path (--gc-only) for a database stranded below
# the flatten threshold with orphaned oldgen archives: a prior flatten dropped
# its commit count below the threshold but the post-flatten full GC was
# deferred, quarantined-then-cleared, or otherwise never ran, so the scheduled
# threshold-gated compactor skips it forever and never reclaims the orphaned
# chunks. Unlike bare-GC (working-set CALL DOLT_GC('--archive-level=0')),
# --full rewrites oldgen so
# the orphaned history is actually reclaimed (see
# docs/troubleshooting/dolt-bloat-recovery.md). Honors GC_DOLT_COMPACT_ONLY_DBS,
# GC_DOLT_COMPACT_DRY_RUN, and the per-db quarantine marker; does NOT write
# pending-GC / pending-push markers (those are flatten-remediation state).
gc_only_database() {
  db="$1"

  if [ -n "$only_dbs" ]; then
    case ",$only_dbs," in
      *,"$db",*) ;;
      *)
        printf 'compact: db=%s not in GC_DOLT_COMPACT_ONLY_DBS — skip\n' "$db"
        return 0
        ;;
    esac
  fi

  if has_compact_marker "$quarantine_dir" "$db"; then
    # Same operator-visible state as a scheduled refusal, so it reports the
    # same way: stdout alone leaves the quarantine off the bus entirely.
    report_existing_quarantine "$db"
    return 1
  fi
  if in_progress_marker_blocks "$db"; then
    return 1
  fi

  if [ -n "$dry_run" ]; then
    printf 'compact: db=%s — dry-run (would reclaim via DOLT_GC --full)\n' "$db"
    return 0
  fi

  start=$(date +%s)
  run_full_gc "$db" "gc-only reclaim" "gc-only reclaim" "$start" "gc-only reclaim"
}

# shellcheck disable=SC2317
cleanup() {
  if [ "$flock_acquired" = "1" ]; then
    flock -u 9 2>/dev/null || true
    exec 9>&- 2>/dev/null || true
    rm -f "$lock_path" 2>/dev/null || true
  fi
  if [ -n "$lock_cleanup" ]; then
    rm -f "$lock_pid_path" "$lock_cmd_path" 2>/dev/null || true
    rmdir "$lock_cleanup" 2>/dev/null || true
  fi
  if [ -n "${_meta_tmp:-}" ]; then
    rm -f "$_meta_tmp"
  fi
  if [ -n "${_db_tmp:-}" ]; then
    rm -f "$_db_tmp"
  fi
  if [ -n "${_unique_db_tmp:-}" ]; then
    rm -f "$_unique_db_tmp"
  fi
}

lock_process_command() {
  pid="$1"
  command -v ps >/dev/null 2>&1 || return 1
  ps -p "$pid" -o command= 2>/dev/null | sed -n '1p'
}

lock_holder_alive() {
  [ -f "$lock_pid_path" ] || return 1
  pid=$(sed -n '1p' "$lock_pid_path" 2>/dev/null || true)
  case "$pid" in
    ''|*[!0-9]*) return 1 ;;
  esac

  current_cmd=$(lock_process_command "$pid" || true)
  if [ -f "$lock_cmd_path" ]; then
    expected_cmd=$(sed -n '1p' "$lock_cmd_path" 2>/dev/null || true)
    if [ -n "$current_cmd" ] && [ "$current_cmd" = "$expected_cmd" ]; then
      return 0
    fi
    if [ -n "$current_cmd" ]; then
      return 1
    fi
  fi

  if kill -0 "$pid" 2>/dev/null; then
    return 0
  fi
  [ -n "$current_cmd" ]
}

claim_lock_dir() {
  old_umask=$(umask)
  umask 077
  if ! mkdir "$lock_dir" 2>/dev/null; then
    umask "$old_umask"
    return 1
  fi
  if ! printf '%s\n' "$$" > "$lock_pid_path"; then
    umask "$old_umask"
    rmdir "$lock_dir" 2>/dev/null || true
    printf 'compact: unable to write lock metadata %s\n' "$lock_pid_path" >&2
    exit 1
  fi
  lock_cmd=$(lock_process_command "$$" || true)
  if [ -n "$lock_cmd" ]; then
    printf '%s\n' "$lock_cmd" > "$lock_cmd_path" 2>/dev/null || true
  fi
  umask "$old_umask"
  lock_cleanup="$lock_dir"
  return 0
}

clear_stale_lock_dir() {
  [ -d "$lock_dir" ] || return 0
  if [ ! -f "$lock_pid_path" ]; then
    sleep 1
  fi
  if lock_holder_alive; then
    return 1
  fi
  rm -f "$lock_pid_path" "$lock_cmd_path" 2>/dev/null || true
  rmdir "$lock_dir" 2>/dev/null
}

decimal_less_than() {
  awk -v left="$1" -v right="$2" 'BEGIN {
    while (length(left) > 1 && substr(left, 1, 1) == "0") left = substr(left, 2)
    while (length(right) > 1 && substr(right, 1, 1) == "0") right = substr(right, 2)
    if (length(left) < length(right)) exit 0
    if (length(left) > length(right)) exit 1
    exit !("x" left < "x" right)
  }'
}

disk_preflight() {
  _dp_min_free="${GC_DOLT_COMPACT_MIN_FREE_BYTES:-5368709120}"
  case "$_dp_min_free" in
    0)
      return 0
      ;;
    ''|*[!0-9]*)
      printf 'compact: GC_DOLT_COMPACT_MIN_FREE_BYTES=%s is invalid — must be a non-negative integer\n' \
        "$_dp_min_free" >&2
      exit 2
      ;;
  esac

  if [ "$explicit_external_local_dolt" = "1" ]; then
    return 0
  fi

  _dp_data_dir="$DOLT_DATA_DIR"
  case "$_dp_data_dir" in
    -*) _dp_data_dir="./$_dp_data_dir" ;;
  esac
  if ! _dp_df_out=$(df -Pk "$_dp_data_dir" 2>/dev/null); then
    printf 'compact: disk pre-flight probe failed: %s\n' "$DOLT_DATA_DIR" >&2
    return 1
  fi
  _dp_available_kb=$(printf '%s\n' "$_dp_df_out" | awk 'NR==2{
    for (i = 4; i <= NF; i++) {
      if ($i ~ /^[0-9]+%$/ && $(i-1) ~ /^-?[0-9]+$/ && $(i-2) ~ /^[0-9]+$/ && $(i-3) ~ /^[0-9]+$/) {
        print $(i-1)
        exit
      }
    }
  }')
  case "${_dp_available_kb:-}" in
    -[0-9]*)
      case "${_dp_available_kb#-}" in
        *[!0-9]*) ;;
        *) _dp_available_kb=0 ;;
      esac
      ;;
  esac
  case "${_dp_available_kb:-}" in
    ''|*[!0-9]*)
      printf 'compact: disk pre-flight probe failed: %s\n' "$DOLT_DATA_DIR" >&2
      return 1
      ;;
  esac
  _dp_available_bytes=$(awk -v available_kb="$_dp_available_kb" 'BEGIN { printf "%.0f", available_kb * 1024 }')
  if decimal_less_than "$_dp_available_bytes" "$_dp_min_free"; then
    disk_critical=1
    disk_critical_reason="free disk below GC_DOLT_COMPACT_MIN_FREE_BYTES: free_bytes=$_dp_available_bytes floor=$_dp_min_free"
    printf 'compact: disk CRITICAL: free_bytes=%s floor=%s DOLT_DATA_DIR=%s\n' \
      "$_dp_available_bytes" "$_dp_min_free" "$DOLT_DATA_DIR" >&2
    case "$only_dbs" in
      ''|*,*)
        ;;
      *)
        if valid_database_name "$only_dbs" && has_compact_marker "$pending_gc_dir" "$only_dbs"; then
          if [ -n "$only_dbs_env_input" ]; then
            printf 'compact: db=%s pending_gc=present — GC_DOLT_COMPACT_ONLY_DBS does not grant recovery under critical disk; run gc dolt compact --only-db %s without it set\n' \
              "$only_dbs" "$only_dbs" >&2
            return 0
          fi
          pending_gc_recovery_only=1
          printf 'compact: db=%s pending_gc=present — proceeding with recovery only under critical disk\n' "$only_dbs" >&2
          return 0
        fi
        ;;
    esac
    return 0
  fi
}

# record_disk_hold DB REASON
#   Record a database whose work the critical-disk floor held, for the order
#   outcome declaration. Database names pass valid_database_name and reasons
#   are fixed text, so neither needs JSON escaping.
record_disk_hold() {
  disk_held_scopes="${disk_held_scopes:+$disk_held_scopes,}$(printf '{"scope":"%s","reason":"%s"}' "$1" "$2")"
}

# write_order_outcome declares critical-disk holds to the order runner through
# GC_ORDER_OUTCOME_FILE (contract: core assets/scripts/order_outcome.sh):
# skipped when no GC ran, partial when a working-set GC still ran.
# A run that held nothing writes nothing and records as a plain completion.
write_order_outcome() {
  if [ -z "${GC_ORDER_OUTCOME_FILE:-}" ] || [ -z "$disk_held_scopes" ]; then
    return 0
  fi
  outcome_kind=skipped
  if [ "$compact_gc_ran" = "1" ]; then
    outcome_kind=partial
  fi
  if ! printf '{"outcome":"%s","reason":"%s","scopes":[%s]}\n' \
    "$outcome_kind" "$disk_critical_reason" "$disk_held_scopes" > "$GC_ORDER_OUTCOME_FILE"; then
    printf 'compact: unable to write order outcome declaration to %s\n' "$GC_ORDER_OUTCOME_FILE" >&2
    return 1
  fi
}

acquire_lock() {
  if command -v flock >/dev/null 2>&1; then
    old_umask=$(umask)
    umask 077
    if ! : >> "$lock_path" 2>/dev/null; then
      umask "$old_umask"
      if [ -d "$lock_path" ]; then
        return 1
      fi
      printf 'compact: unable to create lock file %s\n' "$lock_path" >&2
      exit 1
    fi
    if ! exec 9<>"$lock_path"; then
      umask "$old_umask"
      if [ -d "$lock_path" ]; then
        return 1
      fi
      printf 'compact: unable to open lock file %s\n' "$lock_path" >&2
      exit 1
    fi
    umask "$old_umask"
    chmod 600 "$lock_path" 2>/dev/null || true
    if ! flock -n 9; then
      return 1
    fi
    flock_acquired=1
    if claim_lock_dir; then
      return 0
    fi
    if [ -d "$lock_dir" ] && clear_stale_lock_dir && claim_lock_dir; then
      return 0
    fi
    return 1
  fi

  if claim_lock_dir; then
    return 0
  fi
  if [ -d "$lock_dir" ] && clear_stale_lock_dir && claim_lock_dir; then
    return 0
  fi
  if [ -d "$lock_dir" ]; then
    return 1
  fi

  printf 'compact: unable to create lock directory %s\n' "$lock_dir" >&2
  exit 1
}

# compact_db_selected DB succeeds when GC_DOLT_COMPACT_ONLY_DBS (with --only-db)
# is unset or names DB, the same rule every per-database pass applies.
compact_db_selected() {
  [ -n "$only_dbs" ] || return 0
  case ",$only_dbs," in
    *,"$1",*) return 0 ;;
  esac
  return 1
}

# compact_unreached_databases INDEX prints, comma-separated, the selected
# databases after line INDEX of the unique database list, or none.
compact_unreached_databases() {
  _cud_list=""
  _cud_line=0
  while IFS= read -r _cud_db; do
    _cud_line=$((_cud_line + 1))
    [ "$_cud_line" -gt "$1" ] || continue
    [ -n "$_cud_db" ] || continue
    compact_db_selected "$_cud_db" || continue
    _cud_list="${_cud_list:+$_cud_list,}$_cud_db"
  done < "$_unique_db_tmp"
  printf '%s\n' "${_cud_list:-none}"
}

# compact_each_database PASS FAILURE_LABEL runs the per-database PASS on every
# discovered database. An ordinary failure is counted and the run moves on to
# the next database; the run exits 1 after the last one if any failed. A failed
# live-database gate ends the run at once: no further database is touched, and
# the diagnostic names the step that failed and the selected databases the run
# never reached.
compact_each_database() {
  _ced_pass="$1"
  _ced_label="$2"
  failed_count=0
  _ced_line=0
  while IFS= read -r _ced_db; do
    _ced_line=$((_ced_line + 1))
    [ -n "$_ced_db" ] || continue
    live_gate_reset
    _ced_rc=0
    "$_ced_pass" "$_ced_db" || _ced_rc=$?
    if [ "$live_gate_failed" = "1" ]; then
      printf 'compact: db=%s live database gate failed after %s — aborting the run; selected databases not reached: %s\n' \
        "$_ced_db" "$live_gate_failed_step" "$(compact_unreached_databases "$_ced_line")" >&2
      exit 1
    fi
    if [ "$_ced_rc" -ne 0 ]; then
      failed_count=$((failed_count + 1))
    fi
  done < "$_unique_db_tmp"

  if [ "$failed_count" -gt 0 ]; then
    printf 'compact: %s database(s) failed %s\n' "$failed_count" "$_ced_label" >&2
    exit 1
  fi
  return 0
}

main() {
  lock_cleanup=""
  flock_acquired=""
  _meta_tmp=""
  _db_tmp=""
  _unique_db_tmp=""
  trap cleanup EXIT

  # Non-blocking host:port lock. Skip rather than queue up; the other
  # compactor is handling this Dolt server.
  if ! acquire_lock; then
    printf 'compact: another compaction already running for %s:%s — skipping\n' \
      "$host" "$GC_DOLT_PORT"
    exit 0
  fi

  if [ "$gc_only" != "1" ] && [ "$bare_gc" != "1" ]; then
    disk_preflight
  fi

  _meta_tmp=$(mktemp)
  metadata_files > "$_meta_tmp"

  _db_tmp=$(mktemp)
  _unique_db_tmp=$(mktemp)
  discover_database_names > "$_db_tmp"

  seen_dbs=""
  while IFS= read -r db; do
    [ -n "$db" ] || continue
    case " $seen_dbs " in
      *" $db "*) continue ;;
    esac
    seen_dbs="$seen_dbs $db"
    printf '%s\n' "$db" >> "$_unique_db_tmp"
  done < "$_db_tmp"

  if [ "$gc_only" = "1" ]; then
    compact_each_database gc_only_database "gc-only reclaim"
    exit 0
  fi

  if [ "$bare_gc" = "1" ]; then
    compact_each_database bare_gc_database "bare GC"
    exit 0
  fi

  compact_each_database flatten_database "compaction"
  write_order_outcome || exit 1
  exit 0
}

main "$@"
