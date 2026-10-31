#!/bin/sh

: "${GC_CITY_PATH:?GC_CITY_PATH must be set}"

CITY_RUNTIME_DIR="${GC_CITY_RUNTIME_DIR:-$GC_CITY_PATH/.gc/runtime}"
PACK_STATE_DIR="${GC_PACK_STATE_DIR:-$CITY_RUNTIME_DIR/packs/dolt}"
LEGACY_GC_DIR="$GC_CITY_PATH/.gc"

if [ -d "$PACK_STATE_DIR" ] || [ ! -d "$LEGACY_GC_DIR/dolt-data" ]; then
  DOLT_STATE_DIR="$PACK_STATE_DIR"
else
  DOLT_STATE_DIR="$LEGACY_GC_DIR"
fi

# Data lives under .beads/dolt (gc-beads-bd canonical path). Honor
# GC_DOLT_DATA_DIR first so shell pack commands target the same managed data
# directory as the Go lifecycle and doctor code.
DOLT_BEADS_DATA_DIR="${GC_DOLT_DATA_DIR:-$GC_CITY_PATH/.beads/dolt}"
if [ -n "${GC_DOLT_DATA_DIR:-}" ]; then
  DOLT_DATA_DIR="$GC_DOLT_DATA_DIR"
elif [ -d "$DOLT_BEADS_DATA_DIR" ]; then
  DOLT_DATA_DIR="$DOLT_BEADS_DATA_DIR"
else
  DOLT_DATA_DIR="$DOLT_STATE_DIR/dolt-data"
fi

DOLT_LOG_FILE="${GC_DOLT_LOG_FILE:-$DOLT_STATE_DIR/dolt.log}"
DOLT_PID_FILE="${GC_DOLT_PID_FILE:-$DOLT_STATE_DIR/dolt.pid}"
if [ -n "${GC_DOLT_STATE_FILE:-}" ]; then
  DOLT_STATE_FILE="$GC_DOLT_STATE_FILE"
else
  DOLT_STATE_FILE="$DOLT_STATE_DIR/dolt-state.json"
fi
DOLT_PROVIDER_STATE_FILE="$DOLT_STATE_DIR/dolt-provider-state.json"

# Backup remote-verification stamps (qc-lu207, ga-a8w1c). One file per
# database-and-remote PAIR under $PACK_STATE_DIR/backup-freshness/<db>@<remote>,
# written after a push succeeds OR a fetch-and-classify proves local and remote
# are up to date. Health reads these stamps without making its own network
# round trip.
#
# SEMANTICS — a stamp means "the sync path recently proved THIS remote contains
# the local branch", either because the push returned 0 or because a successful
# fetch found zero commits ahead and behind. This local proxy avoids remote
# probes in health itself, which must stay cheap and bounded when the remote is
# down.
#
# WHY THE KEY CARRIES THE REMOTE (ga-3o5xrw). The stamp used to be one file per
# DATABASE, which structurally cannot represent a database with N remotes: the
# last writer won, so a fresh stamp could mean "the live mirror was pushed" OR
# "the dead mirror was picked and nothing was pushed at all". qcore has two
# configured remotes and read fresh in exactly that second case. One stamp per
# pair makes the question health asks ("was EVERY configured remote verified
# recently?") expressible; a single per-db stamp could only ever answer "was
# SOMETHING verified recently?", which is not a durability claim.
#
# `@` is a safe separator: database names are constrained by valid_database_name
# and remote names by valid_remote_name, and neither admits '@' or '/'.
BACKUP_FRESHNESS_DIR="$PACK_STATE_DIR/backup-freshness"

# backup_stamp_path <db> <remote> — the stamp file for one database/remote pair.
backup_stamp_path() {
  printf '%s/%s@%s\n' "$BACKUP_FRESHNESS_DIR" "$1" "$2"
}

# write_backup_push_stamp <db> <remote> <local_branch> <remote_branch>
# Best-effort: a stamp failure must never fail a successful push or remote
# verification, so every step degrades to a silent no-op. tmp+mv keeps a
# concurrent health read from seeing a torn file.
write_backup_push_stamp() {
  bfs_db="$1"
  bfs_remote="$2"
  bfs_path=$(backup_stamp_path "$bfs_db" "$bfs_remote")
  mkdir -p "$BACKUP_FRESHNESS_DIR" 2>/dev/null || return 0
  {
    printf 'pushed_at_epoch=%s\n' "$(date +%s)"
    printf 'remote=%s\n' "$bfs_remote"
    printf 'refspec=%s:%s\n' "$3" "$4"
  } > "$bfs_path.tmp" 2>/dev/null || { rm -f "$bfs_path.tmp" 2>/dev/null; return 0; }
  mv -f "$bfs_path.tmp" "$bfs_path" 2>/dev/null || return 0
}

# _backup_stamp.sh carries write_local_backup_sync_stamp (ga-g3p5rm); the
# backup molecule sources it on its own, so it must not depend on runtime.sh.
# Resolve it the way the sibling helpers below are resolved: the commands run
# under POSIX sh, where `.` of a missing path is fatal and $0 is the command.
. "${GC_PACK_DIR:-${PACK_DIR:-${GC_SYSTEM_PACKS_DIR:-$GC_CITY_PATH/.gc/system/packs}/dolt}}/assets/scripts/_backup_stamp.sh"

GC_BEADS_BD_SCRIPT="$GC_CITY_PATH/.gc/scripts/gc-beads-bd.sh"

# Shared by health (which excludes a parked pair from the durability verdict
# but still prints it) and by sync (which does not touch a parked remote at
# all, so one abandoned mirror cannot hold the patrol permanently red).
# mirror_park_reason <db> <remote> — echo the reason a database/remote pair is
# deliberately excluded from the durability verdict, or nothing if it is not.
#
# THE DECLARATION HAS TWO SOURCES, in this precedence order:
#
#   1. GC_DOLT_MIRROR_PARKED — a comma-separated list of `<db>/<remote>[=reason]`,
#      e.g. "qcore/origin=gated on ga-qo9w". An explicit override for one
#      invocation or one order. A reason here may not contain a comma.
#   2. $GC_CITY_PATH/config/dolt/mirrors-parked — the city's declaration file,
#      one entry per line, `#` comments and blank lines ignored, reasons free to
#      contain commas. This is the source of truth; the env var exists to
#      override it.
#
# Parking is PER REMOTE, never per database: parking a whole database would also
# silence its healthy mirrors, which is the failure the park is supposed to make
# visible, not hide.
#
# WHY HEALTH KNOWS ABOUT PARKS AT ALL (ga-3o5xrw). qcore's dead mirror was
# deliberately parked on 2026-08-05, but the decision existed only as an env var
# inside an order file and a note on a bead — not in `gc dolt health`, which is
# where anyone actually looks. Three agents in one night each investigated that
# documented silence as a broken alarm, and each filed it as a monitoring defect
# before finding the park. A monitor must state what it is NOT covering and why,
# or correct silence costs more than a false alarm would have.
#
# WHY THE FILE EXISTS (ga-p2xtt4). Fixing the above by teaching health to read an
# env var did not finish the job: [order.env] reaches the two patrols and nothing
# else, so a person or agent typing `gc dolt health` still saw the parked mirror
# as "unknown" and the aggregate as STALE — the same false alarm, from the same
# decision, on the read path that everyone actually uses. A declaration that only
# some callers can see is not a declaration. It is also why the file, not the env
# var, is the source of truth: gc has no city-wide pack env (ga-7fbot5), so an
# env-only park has to be copied into every caller and silently rots out of step.
MIRROR_PARK_FILE="$GC_CITY_PATH/config/dolt/mirrors-parked"

# _mirror_park_match_entry <db/remote key> <entry> — echo the reason and succeed
# when this one declaration entry parks the key, else fail. Both sources share it
# so the env form and the file form cannot drift in how they match.
_mirror_park_match_entry() {
  _mpm_key="$1"
  _mpm_entry=$(printf '%s' "$2" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')
  case "$_mpm_entry" in
    ''|'#'*) return 1 ;;
    "$_mpm_key")
      printf 'parked\n'
      return 0
      ;;
    "$_mpm_key="*)
      _mpm_reason=${_mpm_entry#"$_mpm_key="}
      printf '%s\n' "${_mpm_reason:-parked}"
      return 0
      ;;
  esac
  return 1
}

mirror_park_reason() {
  _mp_key="$1/$2"
  if [ -n "${GC_DOLT_MIRROR_PARKED:-}" ]; then
    # Split on commas via $IFS word-splitting rather than a `| while read` loop:
    # the right-hand side of a pipeline is a subshell in POSIX sh, where `return`
    # is not portable and any state set inside is discarded on exit.
    _mp_saved_ifs="$IFS"
    IFS=','
    # Intentionally unquoted: this is the split.
    # shellcheck disable=SC2086
    set -- $GC_DOLT_MIRROR_PARKED
    IFS="$_mp_saved_ifs"
    for _mp_entry in "$@"; do
      _mirror_park_match_entry "$_mp_key" "$_mp_entry" && return 0
    done
    return 0
  fi
  [ -r "$MIRROR_PARK_FILE" ] || return 0
  # A redirect, not a pipe: `while ... done < file` runs in this shell, so the
  # `return` below actually returns from mirror_park_reason.
  while IFS= read -r _mp_line || [ -n "$_mp_line" ]; do
    _mirror_park_match_entry "$_mp_key" "$_mp_line" && return 0
  done < "$MIRROR_PARK_FILE"
  return 0
}


# is_local_dolt_host returns 0 (true) when the argument names the local managed
# Dolt server — loopback, the unspecified address, or an unset/empty host — and
# 1 (false) for a configured external endpoint. The health, status, and logs
# commands share it so they agree on whether GC owns a local managed process or
# is merely pointed at a remote server it cannot inspect on-disk. Mirrors the
# gc-beads-bd `is_remote` classification (gastownhall/gascity su-deol8).
is_local_dolt_host() {
  case "$1" in
    ""|127.0.0.1|0.0.0.0|localhost|::1|"[::1]") return 0 ;;
    *) return 1 ;;
  esac
}

# remote_identity_sql_args <db> <remote> prints the leading "'--user', '<user>', "
# fragment for a DOLT_FETCH/DOLT_PUSH/DOLT_PULL call, or nothing when no identity
# is configured, so an unconfigured call is byte-identical to one written without
# this helper. The username comes from GC_DOLT_REMOTE_USER_<DB>_<REMOTE>.
#
# The server-side DOLT_* procedures authenticate to a remote as the LOCAL SQL
# session user unless told otherwise; this pack connects as GC_DOLT_USER (root), so
# a remotesapi hub that knows a different account denies every fetch, push and pull
# with nothing naming identity as the cause (ga-tj1bgl).
#
# Both halves of the key are uppercased with '-' and '.' folded to '_' (qcore +
# origin -> GC_DOLT_REMOTE_USER_QCORE_ORIGIN). Scoping is per (database, remote)
# with deliberately NO global fallback: remote names are not unique across
# databases, so a city-wide identity would silently attach a hub account to
# unrelated local mirrors.
#
# A username that is not a plausible account name is refused, so a typo cannot be
# spliced into SQL. It is read by assignment, never through $(...): command
# substitution strips trailing newlines, which would pass "cherub<newline>" as
# cherub and a bare newline as no identity at all, reaching the remote as the
# session user instead of refusing.
#
# THE PASSWORD IS NEVER EMITTED HERE: it comes from the dolt SERVER process
# environment (DOLT_REMOTE_PASSWORD), because argv is world-readable via ps.
remote_identity_sql_args() {
  risa_key="$(printf '%s' "$1" | tr 'a-z.-' 'A-Z__')_$(printf '%s' "$2" | tr 'a-z.-' 'A-Z__')"
  # Guard the eval: anything outside [A-Z0-9_] cannot be an env key, and this
  # case is the only thing between a database/remote name and shell expansion.
  case "$risa_key" in
    *[!A-Z0-9_]*) return 0 ;;
  esac
  eval "risa_user=\${GC_DOLT_REMOTE_USER_$risa_key:-}"
  [ -n "$risa_user" ] || return 0
  case "$risa_user" in
    *[!A-Za-z0-9_.-]*)
      printf 'gc dolt: refusing remote user %s for %s/%s (allowed A-Za-z0-9_.-)\n' "$risa_user" "$1" "$2" >&2
      return 1
      ;;
  esac
  printf "'--user', '%s', " "$risa_user"
}

# beads_config_value <config.yaml> <section.field> prints a two-part dotted
# bd config key's value in either spelling bd reads: the flat top-level
# `section.field: v` gc writes, or the nested `section:` / `  field: v` that
# bd >= 1.3.1 writes on `bd config set`. The flat spelling wins when both are
# present, as it does in viper. Trailing comments and surrounding quotes are
# stripped; an absent file or key prints nothing. Mirrors findConfigValue in
# internal/beads/contract/files.go and beads_config_value in the bd pack's
# gc-beads-bd.sh.
beads_config_value() {
  [ -f "$1" ] || return 0
  awk -v key="$2" '
    function clean(v) {
      sub(/^[[:space:]]+/, "", v)
      if (v ~ /^#/) v = ""
      sub(/[[:space:]]+#.*$/, "", v)
      sub(/[[:space:]]+$/, "", v)
      if (v ~ /^".*"$/ || v ~ /^\047.*\047$/) v = substr(v, 2, length(v) - 2)
      return v
    }
    BEGIN {
      dot = index(key, ".")
      section = substr(key, 1, dot - 1)
      field = substr(key, dot + 1)
    }
    { sub(/\r$/, "") }
    /^[[:space:]]*(#.*)?$/ { next }
    /^[^[:space:]]/ {
      in_section = 0
      child_indent = -1
      if (!flat_seen && index($0, key ":") == 1) {
        flat_seen = 1
        flat = clean(substr($0, length(key) + 2))
      }
      if (index($0, section ":") == 1 && clean(substr($0, length(section) + 2)) == "") in_section = 1
      next
    }
    in_section {
      match($0, /^[[:space:]]+/)
      if (child_indent < 0) child_indent = RLENGTH
      if (RLENGTH == child_indent && nested == "" && index(substr($0, RLENGTH + 1), field ":") == 1)
        nested = clean(substr($0, RLENGTH + length(field) + 2))
    }
    END {
      if (flat_seen) print flat
      else if (nested != "") print nested
    }
  ' "$1"
}

read_runtime_state_flag() (
  state_file="$1"
  key="$2"
  [ -f "$state_file" ] || return 0
  value=$(sed -n "s/.*\"$key\"[[:space:]]*:[[:space:]]*\\([^,}[:space:]]*\\).*/\\1/p" "$state_file" 2>/dev/null | head -1 || true)
  case "$value" in
    true|false)
      printf '%s\n' "$value"
      ;;
  esac
)

read_runtime_state_number() (
  state_file="$1"
  key="$2"
  [ -f "$state_file" ] || return 0
  sed -n "s/.*\"$key\"[[:space:]]*:[[:space:]]*\\([0-9][0-9]*\\).*/\\1/p" "$state_file" 2>/dev/null | head -1 || true
)

read_runtime_state_string() (
  state_file="$1"
  key="$2"
  [ -f "$state_file" ] || return 0
  sed -n "s/.*\"$key\"[[:space:]]*:[[:space:]]*\"\\([^\"]*\\)\".*/\\1/p" "$state_file" 2>/dev/null | head -1 || true
)

canonical_path() (
  path="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$path" <<'PY'
import os
import sys

print(os.path.realpath(sys.argv[1]))
PY
    return $?
  fi
  if command -v readlink >/dev/null 2>&1; then
    readlink -f "$path" 2>/dev/null && return 0
  fi
  printf '%s\n' "$path"
)

same_path() (
  left="$1"
  right="$2"
  [ "$left" = "$right" ] && return 0
  [ "$(canonical_path "$left")" = "$(canonical_path "$right")" ]
)

pid_is_running() (
  pid="$1"

  case "$pid" in
    ''|*[!0-9]*)
      return 1
      ;;
  esac

  if kill -0 "$pid" 2>/dev/null; then
    return 0
  fi

  if command -v ps >/dev/null 2>&1; then
    ps_pid=$(ps -p "$pid" -o pid= 2>/dev/null | tr -d '[:space:]')
    [ "$ps_pid" = "$pid" ] && return 0
  fi

  return 1
)

# managed_runtime_listener_pids prints every PID holding a LISTEN socket on
# PORT, ascending and deduplicated. On a host with a readable kernel socket
# table the answer comes from that table plus the /proc/<pid>/fd link text
# and lsof is never run: an -i-only lsof query stats every /proc/<pid>/fd
# entry before it filters, so a single stalled FUSE mount anywhere on the
# host parks lsof in uninterruptible sleep — unkillable, and with it every
# dolt order that waits on the probe (gascity#7553). Only when no table is
# readable (no procfs) does the probe fall back to lsof. GC_DOLT_PROC_ROOT
# repoints the proc root for tests.
managed_runtime_listener_pids() (
  port="$1"

  case "$port" in
    ''|*[!0-9]*)
      return 0
      ;;
  esac

  proc_root="${GC_DOLT_PROC_ROOT:-/proc}"

  set --
  for table in "$proc_root/net/tcp" "$proc_root/net/tcp6"; do
    if [ -r "$table" ]; then
      set -- "$@" "$table"
    fi
  done

  if [ $# -eq 0 ]; then
    command -v lsof >/dev/null 2>&1 || return 0
    lsof -nP -t -iTCP:"$port" -sTCP:LISTEN 2>/dev/null
    return 0
  fi

  # One awk pass over the readable tables collects the socket inodes of every
  # LISTEN row on PORT ($4 is the connection state, 0A is TCP_LISTEN; the
  # port is the hex field after the last colon of the local address; rows
  # without an inode, like TIME_WAIT, are skipped). An empty answer is a
  # definitive no-listener; lsof is not consulted as a second opinion,
  # because that call is the one the kernel tables exist to replace.
  port_hex=$(printf '%04X' "$port")

  inodes=$(awk -v want="$port_hex" '
    NF >= 10 && $4 == "0A" && $10 ~ /^[1-9][0-9]*$/ {
      local_address = $2
      sub(/.*:/, "", local_address)
      if (local_address == want) {
        print $10
      }
    }
  ' "$@")

  [ -n "$inodes" ] || return 0

  # One find maps the inodes to their holders. -lname matches the text of
  # each /proc/<pid>/fd symlink — the kernel-rendered socket:[inode] name —
  # and never stats the link target, so the scan cannot block on any mounted
  # filesystem. The brackets in each pattern are escaped: unescaped, find
  # reads them as an fnmatch character class. Unreadable fd directories
  # (other users, processes that exit mid-scan) are skipped.
  set --
  for inode in $inodes; do
    if [ $# -gt 0 ]; then
      set -- "$@" -o
    fi
    set -- "$@" -lname 'socket:\['"$inode"'\]'
  done

  find "$proc_root" -mindepth 3 -maxdepth 3 \
    -path "$proc_root/[0-9]*/fd/[0-9]*" \
    \( "$@" \) 2>/dev/null \
    | while IFS= read -r fd_path; do
        pid_path=${fd_path%/fd/*}
        printf '%s\n' "${pid_path##*/}"
      done \
    | sort -n -u
)

# managed_runtime_listener_pid PORT [CANDIDATE...] prints the PID of the
# process holding a LISTEN socket on PORT: the first CANDIDATE among the
# running holders, else the first running holder, or nothing when there is
# none. Callers pass the pids of state files port resolution trusts, so a
# lower pid that also listens on PORT (on another address, or through an
# inherited descriptor) cannot mask the recorded server. Each holder's
# liveness is judged as the probe lists it.
managed_runtime_listener_pid() (
  port="$1"
  shift

  case "$port" in
    ''|*[!0-9]*)
      return 0
      ;;
  esac

  running=$(managed_runtime_listener_pids "$port" \
    | while IFS= read -r holder_pid; do
        case "$holder_pid" in
          (''|*[!0-9]*)
            continue
            ;;
        esac
        if pid_is_running "$holder_pid"; then
          printf '%s\n' "$holder_pid"
        fi
      done)

  for candidate in "$@"; do
    for holder_pid in $running; do
      if [ "$holder_pid" = "$candidate" ]; then
        printf '%s\n' "$candidate"
        return 0
      fi
    done
  done

  for holder_pid in $running; do
    printf '%s\n' "$holder_pid"
    return 0
  done
)

managed_runtime_tcp_reachable() (
  port="$1"

  case "$port" in
    ''|*[!0-9]*)
      return 1
      ;;
  esac

  if command -v nc >/dev/null 2>&1; then
    nc -z 127.0.0.1 "$port" >/dev/null 2>&1
    return $?
  fi

  if command -v python3 >/dev/null 2>&1; then
    python3 - "$port" <<'PY' >/dev/null 2>&1
import socket
import sys

sock = socket.socket()
sock.settimeout(0.25)
try:
    sock.connect(("127.0.0.1", int(sys.argv[1])))
except OSError:
    raise SystemExit(1)
finally:
    sock.close()
PY
    return $?
  fi

  return 1
)

# managed_runtime_live_state STATE_FILE EXPECTED_DATA_DIR prints the
# "PID PORT" a runtime state file records when it describes a running
# server on EXPECTED_DATA_DIR whose pid is alive, and nothing for any other
# file. It is the state-file half of managed_runtime_port's acceptance,
# shared with managed_runtime_server_pid.
managed_runtime_live_state() (
  state_file="$1"
  expected_data_dir="$2"

  [ -f "$state_file" ] || return 0

  running=$(read_runtime_state_flag "$state_file" running)
  pid=$(read_runtime_state_number "$state_file" pid)
  port=$(read_runtime_state_number "$state_file" port)
  data_dir=$(read_runtime_state_string "$state_file" data_dir)

  [ "$running" = "true" ] || return 0
  [ -n "$pid" ] || return 0
  [ -n "$port" ] || return 0
  if ! same_path "$data_dir" "$expected_data_dir"; then
    printf 'dolt runtime: managed state data_dir=%s does not match expected data_dir=%s\n' \
      "$data_dir" "$expected_data_dir" >&2
    return 0
  fi
  pid_is_running "$pid" || return 0

  printf '%s %s\n' "$pid" "$port"
)

managed_runtime_port() (
  state_file="$1"
  expected_data_dir="$2"

  state=$(managed_runtime_live_state "$state_file" "$expected_data_dir")
  [ -n "$state" ] || return 0
  pid=${state% *}
  port=${state#* }

  holder_pid=$(managed_runtime_listener_pid "$port" "$pid" || true)
  if [ -n "$holder_pid" ]; then
    [ "$holder_pid" = "$pid" ] || return 0
    printf '%s\n' "$port"
    return 0
  fi

  if ! managed_runtime_tcp_reachable "$port"; then
    return 0
  fi

  printf '%s\n' "$port"
)

# managed_runtime_server_pid PORT prints the PID of the managed server
# holding a LISTEN socket on PORT. Its candidates are the pids of the state
# files port resolution consults, in its order — DOLT_STATE_FILE, then
# DOLT_PROVIDER_STATE_FILE unless GC_DOLT_STATE_FILE pins the state file
# (resolve_dolt_port_or_die) — each only when managed_runtime_live_state
# accepts it for DOLT_DATA_DIR and it records PORT. A stopped, foreign or
# other-port state file therefore never names the server; with no
# candidate, the first running holder answers.
managed_runtime_server_pid() (
  port="$1"

  set -- "$DOLT_STATE_FILE"
  if [ -z "${GC_DOLT_STATE_FILE:-}" ]; then
    set -- "$@" "$DOLT_PROVIDER_STATE_FILE"
  fi

  candidates=""
  for state_file in "$@"; do
    state=$(managed_runtime_live_state "$state_file" "$DOLT_DATA_DIR" 2>/dev/null)
    if [ -n "$state" ] && [ "${state#* }" = "$port" ]; then
      candidates="$candidates ${state% *}"
    fi
  done

  # Recorded pids are digits only, so the list splits into one per word.
  # shellcheck disable=SC2086
  managed_runtime_listener_pid "$port" $candidates
)

. "${GC_PACK_DIR:-${PACK_DIR:-${GC_SYSTEM_PACKS_DIR:-$GC_CITY_PATH/.gc/system/packs}/dolt}}/assets/scripts/port_resolve.sh"
. "${GC_PACK_DIR:-${PACK_DIR:-${GC_SYSTEM_PACKS_DIR:-$GC_CITY_PATH/.gc/system/packs}/dolt}}/assets/scripts/proxied_scope.sh"

# On a bd-owned proxied scope there is no gc-managed Dolt server: bd starts,
# supervises and stops it. Every command in this pack is a typed no-op there,
# and there is no managed runtime port to resolve. A command that handles the
# scope itself sets GC_DOLT_PROXIED_HANDLED=1 before sourcing this file: health
# and cleanup emit their own skip document, and sync pushes each scope through
# gc bd.
#
# The guard runs before the commands parse their own flags, so it has to
# honour --json itself: status, cleanup, compact and sync all have machine
# consumers, and a plain sentence on stdout would break every one of them.
if bd_owns_proxied_scope; then
  GC_DOLT_SCOPE_BD_PROXIED=1
  if [ "${GC_DOLT_PROXIED_HANDLED:-0}" != "1" ]; then
    case " $* " in
      *" --json "*) print_proxied_skip_json ;;
      *) printf '%s\n' "$GC_DOLT_PROXIED_NOOP_MESSAGE" ;;
    esac
    exit 0
  fi
  GC_DOLT_PORT=""
else
  GC_DOLT_SCOPE_BD_PROXIED=0
  # Resolve GC_DOLT_PORT. The shared helper prefers validated live managed
  # runtime state over stale inherited env, then falls back to GC_DOLT_PORT as
  # an operator seed, and exits 78 if neither yields a port.
  GC_DOLT_PORT=$(resolve_dolt_port_or_die "$DOLT_STATE_FILE" "$DOLT_PROVIDER_STATE_FILE" "$DOLT_DATA_DIR" "$GC_CITY_PATH") || exit $?
fi

. "${GC_PACK_DIR:-${PACK_DIR:-${GC_SYSTEM_PACKS_DIR:-$GC_CITY_PATH/.gc/system/packs}/dolt}}/assets/scripts/_bounded.sh"

# Wall-clock bound (seconds) for `gc rig list --json` rig discovery, shared
# by the compact and health commands and tunable via
# GC_DOLT_RIG_LIST_TIMEOUT_SECS. The bound must absorb a slow-but-healthy gc
# on a busy host (~16s observed): discovery callers degrade to a city-only
# filesystem scan on timeout, which silently drops external rig databases
# (gascity#2740).
GC_DOLT_RIG_LIST_TIMEOUT_SECS="${GC_DOLT_RIG_LIST_TIMEOUT_SECS:-30}"

