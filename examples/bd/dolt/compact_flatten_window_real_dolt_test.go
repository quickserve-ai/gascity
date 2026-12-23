//go:build integration || dolt_integration

package dolt_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// flattenWindowShim wraps the real dolt binary so a test can land a write at
// an exact point around the flatten invocation, which no sleep-based race
// can do reliably. The shim matches the flatten call by its commit message.
// The flatten invocation (ga-xluyfg.2) is: the reset-time snapshot read, the
// checkpoint commit K, DOLT_RESET('--soft', base), the flatten commit F.
//
//   - GC_TEST_BEFORE_FLATTEN_SQL runs once, right before the flatten call,
//     from another session: a writer between preflight and the flatten.
//   - GC_TEST_INSIDE_FLATTEN_SQL is spliced into the flatten call just before
//     DOLT_RESET, so after K: a write in the K-to-reset gap, and the stand-in
//     for a flatten that changed what it committed (the two are the same to
//     the content proof, which fails closed on both).
//   - GC_TEST_BETWEEN_RESET_AND_COMMIT_SQL is spliced in after DOLT_RESET and
//     before the flatten's DOLT_COMMIT: a writer whose -Am commits the reset
//     working set first, so the flatten's own commit finds nothing to commit
//     (E3 on ga-xluyfg).
//   - GC_TEST_AFTER_FLATTEN_SQL runs once, right after the flatten call
//     returns: a routine bd write 1-2 s after the flatten (hq 2026-09-27).
//   - GC_TEST_FAIL_FLATTEN_COMMIT replaces the flatten's DOLT_COMMIT with a
//     statement the server rejects, after DOLT_RESET has moved the branch.
//   - GC_TEST_AT_HEAD_PROBE_N / GC_TEST_AT_HEAD_PROBE_SQL run the SQL, from
//     another session, just before the Nth SELECT HASHOF('HEAD') probe is
//     answered. The shim records how many probes came before the flatten
//     call (probes_before_flatten) so a test can check its write landed at
//     the probe it meant: the pre-reset sample, the last probe before the
//     flatten, which the HEAD-proven defers trusted (ga-xluyfg (a)).
//   - GC_TEST_HIDE_FLATTEN_HASHES drops the commit-hash results from the
//     flatten call's output, as an unreadable result would (ga-xluyfg (b)).
//   - GC_TEST_DROP_FLATTEN_HASH=row removes only the value row of the hash
//     result just before the flatten marker; =result removes that whole
//     result. Earlier hashes (K, a spliced writer's W) stay readable
//     (GPT-6.2 Astra round 3 on #411).
//   - GC_TEST_FAIL_AFTER_FLATTEN_COMMIT replaces the flatten marker SELECT,
//     the statement after F, with one the server rejects: F is committed and
//     the call still fails.
//   - GC_TEST_AFTER_FLATTEN_CHMOD_DIR names a directory the shim makes
//     read-only (mode 0500) right after the flatten call returns, so a marker
//     install the run makes after its writability probe fails (ga-xluyfg.3).
//   - GC_TEST_FAIL_FLATTEN_RESET replaces the flatten's DOLT_RESET with a
//     statement the server rejects, after the checkpoint K: the call fails
//     with HEAD still at K (ga-xluyfg.3).
//   - GC_TEST_CHMOD_AT_ACTIVE_BRANCH_DIR names a directory the shim makes
//     read-only (mode 0500) when the first SELECT active_branch() arrives:
//     in the flatten-window fixture that is the probe right before the
//     in-progress marker is written, after the run's writability probe
//     (ga-xluyfg.3).
//   - GC_TEST_FAIL_DIFF_STAT fails every DOLT_DIFF_STAT read, as a server that
//     drops the connection would: the content proof cannot answer
//     (ga-xluyfg.3.1).
//   - GC_TEST_FAIL_FULL_GC fails CALL DOLT_GC('--full') without sending it
//     (ga-xluyfg.3.1). Whether or not it is set, the shim writes the tags that
//     stood when a full GC was asked for to tags_at_gc.
//   - GC_TEST_KILL_AFTER_FLATTEN kills the compactor right after the flatten
//     call returns, before its verdict: SIGKILL to the shim's parent (the
//     bounded-call wrapper) and grandparent (run.sh, whose dolt_query calls
//     the wrapper directly), as an order timeout or a host restart would
//     (ga-xluyfg.3).
//
// The shim directory also carries a gc stub: a quarantine sends mail, and the
// real gc on PATH must never be reached from a test.
func flattenWindowShim(t *testing.T, realDolt string) string {
	t.Helper()
	dir := t.TempDir()
	writeExecutable(t, filepath.Join(dir, "dolt"), `#!/bin/sh
real=`+realDolt+`
run_side_sql() {
  [ -n "$1" ] || return 0
  [ ! -f "$2" ] || return 0
  side_rc=0
  "$real" --host 127.0.0.1 --port "$GC_DOLT_PORT" --user root --no-tls \
    --use-db beads sql -q "$1" >"$2.out" 2>&1 || side_rc=$?
  printf '%s\n' "$side_rc" > "$2"
}
case "$*" in
  *"SELECT active_branch()"*)
    if [ -n "${GC_TEST_CHMOD_AT_ACTIVE_BRANCH_DIR:-}" ] && [ ! -f "$GC_TEST_SHIM_DIR/branchchmod.done" ]; then
      chmod 500 "$GC_TEST_CHMOD_AT_ACTIVE_BRANCH_DIR"
      printf '%s\n' "$?" > "$GC_TEST_SHIM_DIR/branchchmod.done"
    fi
    exec "$real" "$@"
    ;;
  *"SELECT HASHOF('HEAD')"*)
    n=$(cat "$GC_TEST_SHIM_DIR/headprobes" 2>/dev/null || echo 0)
    n=$((n + 1))
    printf '%s\n' "$n" > "$GC_TEST_SHIM_DIR/headprobes"
    if [ -n "${GC_TEST_AT_HEAD_PROBE_N:-}" ] && [ "$n" = "$GC_TEST_AT_HEAD_PROBE_N" ]; then
      run_side_sql "${GC_TEST_AT_HEAD_PROBE_SQL:-}" "$GC_TEST_SHIM_DIR/probe.done"
    fi
    exec "$real" "$@"
    ;;
  *"DOLT_DIFF_STAT("*)
    if [ -n "${GC_TEST_FAIL_DIFF_STAT:-}" ]; then
      echo "gc test: diff stat unavailable" >&2
      exit 1
    fi
    run_side_sql "${GC_TEST_AT_DIFF_STAT_SQL:-}" "$GC_TEST_SHIM_DIR/diffstat.done"
    exec "$real" "$@"
    ;;
  *"SELECT COUNT(*) AS n FROM dolt_log('"*)
    if [ -n "${GC_TEST_FAIL_GONE_PROBE:-}" ]; then
      echo "gc test: connection refused" >&2
      exit 1
    fi
    exec "$real" "$@"
    ;;
  *"SELECT COUNT(*) FROM dolt_log WHERE commit_hash = '"*)
    if [ -n "${GC_TEST_AFTER_ANCESTRY_SQL:-}" ]; then
      rc=0
      "$real" "$@" || rc=$?
      run_side_sql "$GC_TEST_AFTER_ANCESTRY_SQL" "$GC_TEST_SHIM_DIR/ancestry.done"
      exit "$rc"
    fi
    exec "$real" "$@"
    ;;
  *"DOLT_DIFF_SUMMARY("*)
    if [ -n "${GC_TEST_FAIL_DIFF_SUMMARY:-}" ]; then
      echo "gc test: diff summary unavailable" >&2
      exit 1
    fi
    exec "$real" "$@"
    ;;
  *"DOLT_GC('--full')"*)
    if [ -n "${GC_TEST_MARKER_AT_GC:-}" ]; then
      cp "$GC_TEST_MARKER_AT_GC" "$GC_TEST_SHIM_DIR/marker_at_gc"
    fi
    "$real" --host 127.0.0.1 --port "$GC_DOLT_PORT" --user root --no-tls \
      --use-db beads sql -r csv -q "SELECT tag_name FROM dolt_tags" > "$GC_TEST_SHIM_DIR/tags_at_gc" 2>&1 || \
      echo "gc-compact-pin: the tags could not be read" >> "$GC_TEST_SHIM_DIR/tags_at_gc"
    if [ -n "${GC_TEST_FAIL_FULL_GC:-}" ]; then
      echo "gc test: full GC failed" >&2
      exit 1
    fi
    if [ -n "${GC_TEST_LOSE_FULL_GC_ANSWER:-}" ]; then
      "$real" "$@" > "$GC_TEST_SHIM_DIR/full_gc.out" 2>&1
      printf '%s\n' "$?" > "$GC_TEST_SHIM_DIR/full_gc.done"
      echo "gc test: connection lost after full GC" >&2
      exit 1
    fi
    exec "$real" "$@"
    ;;
  *"DOLT_RESET('--soft'"*"'compaction: flatten history"*)
    cat "$GC_TEST_SHIM_DIR/headprobes" > "$GC_TEST_SHIM_DIR/probes_before_flatten" 2>/dev/null || \
      printf '0\n' > "$GC_TEST_SHIM_DIR/probes_before_flatten"
    run_side_sql "${GC_TEST_BEFORE_FLATTEN_SQL:-}" "$GC_TEST_SHIM_DIR/before.done"
    first=1
    for a do
      if [ "$first" = 1 ]; then set --; first=0; fi
      case "$a" in
        *"CALL DOLT_RESET('--soft'"*)
          # The flatten commit statement, read from the call itself: its
          # message carries the run's token.
          cpre=${a%%"CALL DOLT_COMMIT('-A', '--allow-empty', '-m', 'compaction: flatten history"*}
          crest=${a#"$cpre"}
          commit="${crest%%"');"*}');"
          if [ -n "${GC_TEST_INSIDE_FLATTEN_SQL:-}" ] && [ ! -f "$GC_TEST_SHIM_DIR/inside.done" ]; then
            pre=${a%%"CALL DOLT_RESET('--soft'"*}
            a="$pre$GC_TEST_INSIDE_FLATTEN_SQL ${a#"$pre"}"
            printf '0\n' > "$GC_TEST_SHIM_DIR/inside.done"
          fi
          if [ -n "${GC_TEST_BETWEEN_RESET_AND_COMMIT_SQL:-}" ] && [ ! -f "$GC_TEST_SHIM_DIR/between.done" ]; then
            a="${a%%"$commit"*}$GC_TEST_BETWEEN_RESET_AND_COMMIT_SQL $commit${a#*"$commit"}"
            printf '0\n' > "$GC_TEST_SHIM_DIR/between.done"
          fi
          if [ -n "${GC_TEST_FAIL_FLATTEN_COMMIT:-}" ]; then
            a="${a%%"$commit"*}SELECT gc_test_commit_failure FROM gc_test_no_such_table;${a#*"$commit"}"
          fi
          if [ -n "${GC_TEST_FAIL_FLATTEN_RESET:-}" ]; then
            rpre=${a%%"CALL DOLT_RESET('--soft'"*}
            rrest=${a#"$rpre"}
            rstmt="${rrest%%"');"*}');"
            a="${rpre}SELECT gc_test_reset_failure FROM gc_test_no_such_table;${rrest#"$rstmt"}"
          fi
          if [ -n "${GC_TEST_FAIL_AFTER_FLATTEN_COMMIT:-}" ]; then
            marker="SELECT 'flatten' AS gc_compact_step;"
            a="${a%%"$marker"*}SELECT gc_test_after_failure FROM gc_test_no_such_table;${a#*"$marker"}"
          fi
          ;;
      esac
      set -- "$@" "$a"
    done
    rc=0
    if [ -n "${GC_TEST_HIDE_FLATTEN_HASHES:-}" ]; then
      "$real" "$@" > "$GC_TEST_SHIM_DIR/flatten.raw" || rc=$?
      grep -v '| hash ' "$GC_TEST_SHIM_DIR/flatten.raw" | sed 's/^| [0-9a-v]\{32\} |$/| (hidden) |/'
      printf '0\n' > "$GC_TEST_SHIM_DIR/hidden.done"
    elif [ -n "${GC_TEST_DROP_FLATTEN_HASH:-}" ]; then
      "$real" "$@" > "$GC_TEST_SHIM_DIR/flatten.raw" || rc=$?
      # Find the "| flatten |" marker row, then the last "| hash" header
      # before it; drop that result's value row (row) or the result from the
      # border above its header to the border below its value row (result).
      awk -v mode="$GC_TEST_DROP_FLATTEN_HASH" -v done="$GC_TEST_SHIM_DIR/dropped.done" '
        { l[NR] = $0 }
        END {
          for (i = 1; i <= NR; i++) if (l[i] ~ /^\| *flatten *\|$/) m = i
          for (i = 1; i < m; i++) if (l[i] ~ /^\| *hash *\|$/) hi = i
          if (!m || !hi) { for (i = 1; i <= NR; i++) print l[i]; exit }
          lo = (mode == "result") ? hi - 1 : hi + 2
          up = hi + 2
          if (mode == "result") up = hi + 3
          for (i = 1; i <= NR; i++) if (i < lo || i > up) print l[i]
          print "0" > done
        }' "$GC_TEST_SHIM_DIR/flatten.raw"
    else
      "$real" "$@" || rc=$?
    fi
    if [ -n "${GC_TEST_AFTER_FLATTEN_CHMOD_DIR:-}" ]; then
      chmod 500 "$GC_TEST_AFTER_FLATTEN_CHMOD_DIR"
      printf '%s\n' "$?" > "$GC_TEST_SHIM_DIR/chmod.done"
    fi
    if [ -n "${GC_TEST_KILL_AFTER_FLATTEN:-}" ]; then
      wrapper=$PPID
      compactor=$(ps -o ppid= -p "$wrapper" | tr -d ' ')
      printf '%s\n' "$rc" > "$GC_TEST_SHIM_DIR/killed.done"
      kill -KILL "$compactor" "$wrapper"
      exit 137
    fi
    if [ "$rc" -eq 0 ]; then
      run_side_sql "${GC_TEST_AFTER_FLATTEN_SQL:-}" "$GC_TEST_SHIM_DIR/after.done"
    fi
    exit "$rc"
    ;;
esac
exec "$real" "$@"
`)
	writeExecutable(t, filepath.Join(dir, "gc"), `#!/bin/sh
printf '%s\n' "$*" >> "$GC_TEST_SHIM_DIR/gc.log"
exit 0
`)
	return dir
}

// setupFlattenWindowDB seeds a local, unshared beads database with enough
// history to flatten and starts a real sql-server on it.
func setupFlattenWindowDB(t *testing.T, doltPath string) (cityPath, dataDir string, port int) {
	t.Helper()
	cityPath = t.TempDir()
	dataDir = filepath.Join(cityPath, ".beads", "dolt")
	dbDir := filepath.Join(dataDir, "beads")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatalf("mkdir db dir: %v", err)
	}
	runDoltForCompactTest(t, doltPath, dbDir, "init", "--name", "Gas City", "--email", "test@example.com")
	runDoltForCompactTest(t, doltPath, dbDir, "sql", "-q",
		"CREATE TABLE beads (id int primary key, name varchar(20)); INSERT INTO beads VALUES (1, 'first'), (2, 'second');")
	runDoltForCompactTest(t, doltPath, dbDir, "commit", "-Am", "seed beads")
	runDoltForCompactTest(t, doltPath, dbDir, "sql", "-q", "INSERT INTO beads VALUES (3, 'third');")
	runDoltForCompactTest(t, doltPath, dbDir, "commit", "-Am", "seed third bead")
	if err := os.WriteFile(filepath.Join(dbDir, ".compact-full-history"), nil, 0o644); err != nil {
		t.Fatalf("write .compact-full-history: %v", err)
	}
	var pid int
	port, pid = startRealDoltServerForCompactTest(t, doltPath, dataDir)
	writeManagedRuntimeStateForScriptWithPID(t, cityPath, port, pid)
	waitForDoltServerQueryForCompactTest(t, doltPath, port)
	return cityPath, dataDir, port
}

// assertShimSideSQLRan fails the test unless the shim ran its side write and
// that write succeeded; a skipped or failed write would let a test pass
// without exercising the window it names.
func assertShimSideSQLRan(t *testing.T, shimDir, name, out string) {
	t.Helper()
	rc, err := os.ReadFile(filepath.Join(shimDir, name))
	if err != nil {
		t.Fatalf("shim never ran its %s write; the test exercised nothing:\n%s", name, out)
	}
	if strings.TrimSpace(string(rc)) != "0" {
		side, _ := os.ReadFile(filepath.Join(shimDir, name+".out"))
		t.Fatalf("shim %s write failed rc=%s:\n%s", name, strings.TrimSpace(string(rc)), side)
	}
}

func runFlattenWindowCompact(t *testing.T, realDolt, shimDir, cityPath, dataDir string, port int, extraEnv ...string) (string, error) {
	t.Helper()
	// The sequence proof refuses a pre-flight head whose reflog entry falls in
	// the same server-clock second as preflight's read (a return to it cannot
	// be ruled out there). A fixture whose last commit or server start lands
	// in that second would read as unproven by chance, so start the run in
	// the next second.
	time.Sleep(1100 * time.Millisecond)
	env := append([]string{
		"GC_TEST_SHIM_DIR=" + shimDir,
		"GC_DOLT_COMPACT_THRESHOLD_COMMITS=1",
		"GC_DOLT_COMPACT_CALL_TIMEOUT_SECS=20",
	}, extraEnv...)
	return runCompactScriptForRealDoltTest(t, filepath.Join(shimDir, "dolt"), repoRoot(t), cityPath, dataDir, port, nil, env...)
}

func flattenWindowQuarantineMarker(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
}

func flattenWindowPendingGCMarker(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-pending-gc", "beads")
}

func flattenWindowInProgressMarker(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-in-progress", "beads")
}

// assertFlattenCertified: no quarantine, the proof certified, full GC ran.
func assertFlattenCertified(t *testing.T, cityPath, out string, err error) {
	t.Helper()
	if data, statErr := os.ReadFile(flattenWindowQuarantineMarker(cityPath)); statErr == nil {
		t.Fatalf("the run quarantined:\nmarker:\n%s\noutput:\n%s", data, out)
	}
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "decision=certified") {
		t.Fatalf("the flatten proof should certify:\n%s", out)
	}
	if !strings.Contains(out, "running DOLT_GC --full") || !regexp.MustCompile(`commits=\d+->\d+ duration=\d+s — ok`).MatchString(out) {
		t.Fatalf("a certified flatten should run full GC to completion:\n%s", out)
	}
}

// assertFlattenQuarantined: the run failed, quarantined with REASON, its
// marker's CHECK field contains WANT, and full GC did not run.
func assertFlattenQuarantined(t *testing.T, cityPath, out string, err error, reason, check, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("compact succeeded; want a quarantine (%s):\n%s", reason, out)
	}
	marker := flattenWindowQuarantineMarker(cityPath)
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("no quarantine (%s): %v\n%s", reason, statErr, out)
	}
	if got := compactMarkerValue(t, marker, "reason"); got != reason {
		t.Fatalf("quarantine reason = %q, want %q\n%s", got, reason, out)
	}
	if got := compactMarkerValue(t, marker, check); !strings.Contains(got, want) {
		t.Fatalf("%s = %q, want it to contain %q\n%s", check, got, want, out)
	}
	if strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("full GC must not run after a quarantine:\n%s", out)
	}
}

func realDoltForFlattenWindow(t *testing.T) string {
	t.Helper()
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	return realDolt
}

const (
	flattenUnexplained = "post-flatten content differs from the pre-reset head"
	flattenUnproven    = "post-flatten sequence unproven"
)

// The control: a quiet database flattens, the reflog proves the sequence,
// the flatten commit equals the checkpoint, and full GC runs.
func TestCompactScriptRealDoltQuietFlattenIsCertified(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port)
	assertFlattenCertified(t, cityPath, out, err)
	if !strings.Contains(out, "sequence=[proven] content=[certified]") {
		t.Fatalf("want the sequence proven and the content certified:\n%s", out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM beads AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "3" {
		t.Fatalf("the flatten commit should hold the three rows: %q\n%s", rows, out)
	}
}

// ga-xluyfg (a): a writer commits just before the pre-reset HEAD sample, so
// the sample differs from the pre-flight head, and the flatten loses a row of
// another table... here of the same table. The HEAD-proven DELETE defer
// excused the lost row as the writer's (and the gain+drift defer a masked
// change); full GC followed. The content proof against the proven pre-reset
// head sees the lost row and the changed one.
func TestCompactScriptRealDoltHeadProvenWriterDoesNotExcuseALostRow(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	const writer = "UPDATE beads SET name = 'w' WHERE id = 1; CALL DOLT_COMMIT('-Am', 'bd: writer before the reset');"
	cases := []struct {
		name, inFlatten, want string
	}{
		{name: "row lost", inFlatten: "DELETE FROM beads WHERE id = 3;", want: "beads (rows added=0 deleted=1 modified=0)"},
		{name: "row gain masking a change", inFlatten: "INSERT INTO beads VALUES (4, 'fourth'); UPDATE beads SET name = 'lost' WHERE id = 2;", want: "deleted=0 modified=1)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			// Probe 3 is the pre-reset sample: the last HEAD probe before the
			// flatten call, on carry/operational and here alike.
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
				"GC_TEST_AT_HEAD_PROBE_N=3",
				"GC_TEST_AT_HEAD_PROBE_SQL="+writer,
				"GC_TEST_INSIDE_FLATTEN_SQL="+tc.inFlatten)
			assertShimSideSQLRan(t, shimDir, "probe.done", out)
			assertShimSideSQLRan(t, shimDir, "inside.done", out)
			if got, _ := os.ReadFile(filepath.Join(shimDir, "probes_before_flatten")); strings.TrimSpace(string(got)) != "3" {
				t.Fatalf("the writer must land at the last HEAD probe before the flatten; probes before it = %q\n%s", got, out)
			}
			assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check", tc.want)
		})
	}
}

// ga-xluyfg (b): with the flatten's commit hash unreadable, carry/operational
// fell back to a live HEAD probe, verified that, and ran full GC. No verdict
// may stand without the parsed commit.
func TestCompactScriptRealDoltUnparsedFlattenCommitIsNotCertified(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_HIDE_FLATTEN_HASHES=1")
	assertShimSideSQLRan(t, shimDir, "hidden.done", out)
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnproven, "flatten_sequence_check", "could not be parsed")
}

// GPT-6.2 Astra Q1 on ga-xluyfg: a writer commits P after the checkpoint and
// before the reset, and the flatten commits a stale value. carry/operational
// compared the flatten with preflight, found it equal, and ran full GC: the
// writer's committed value was gone for good. Compared with P, the reflog's
// proven pre-reset head, the flatten modified a row.
func TestCompactScriptRealDoltStaleFlattenOverAWriterCommitQuarantines(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=UPDATE beads SET name = 'p' WHERE id = 2; CALL DOLT_COMMIT('-Am', 'bd: writer P'); UPDATE beads SET name = 'second' WHERE id = 2;")
	assertShimSideSQLRan(t, shimDir, "inside.done", out)
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check", "deleted=0 modified=1)")
	if p := compactMarkerValue(t, flattenWindowQuarantineMarker(cityPath), "flatten_pre_reset_head_proven"); p == "" {
		t.Fatalf("the marker should name the proven pre-reset head (the writer's commit)\n%s", out)
	}
}

// GPT-6.2 Astra Q3 on ga-xluyfg: after preflight a writer commits and the
// branch is rewound to the pre-flight head. carry/operational saw HEAD where
// preflight left it and ran full GC; the rewound commit was lost. The reflog
// shows the branch came back to the head after preflight read it.
func TestCompactScriptRealDoltRewindAfterPreflightQuarantines(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BEFORE_FLATTEN_SQL=INSERT INTO beads VALUES (9, 'p'); CALL DOLT_COMMIT('-Am', 'bd: writer P'); CALL DOLT_RESET('--hard', 'HEAD~1');")
	assertShimSideSQLRan(t, shimDir, "before.done", out)
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnproven, "flatten_sequence_check", "preflight read")
}

// The reflog is Dolt's in-memory ring of its newest root updates
// (DOLT_REFLOG_RECORD_LIMIT, default 5,000). A ring that no longer reaches the
// pre-flight head cannot prove the sequence, so the run quarantines; the
// control with a ring large enough certifies.
func TestCompactScriptRealDoltReflogRingThatMissesThePreflightHeadQuarantines(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	cases := []struct {
		name, limit string
		certified   bool
	}{
		{name: "ring of 2", limit: "2"},
		{name: "ring of 50", limit: "50", certified: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DOLT_REFLOG_RECORD_LIMIT", tc.limit)
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port)
			if tc.certified {
				assertFlattenCertified(t, cityPath, out, err)
				return
			}
			assertFlattenQuarantined(t, cityPath, out, err, flattenUnproven, "flatten_sequence_check", "is not in the reflog")
		})
	}
}

// E3 on ga-xluyfg: a writer's -Am lands between the reset and the flatten's
// own commit and commits the reset working set itself. On carry/operational
// the flatten's commit then found nothing to commit, the restore refused
// (HEAD was neither the pre-flight head nor the base) and no marker was
// written. The flatten commit is now --allow-empty and lands on top of the
// writer's W; W, the base's first child, is proven against the pre-reset
// head: it adds the writer's row only, so full GC is deferred.
func TestCompactScriptRealDoltWriterCommitAfterTheResetIsProvenAsTheFlatten(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BETWEEN_RESET_AND_COMMIT_SQL=INSERT INTO beads VALUES (4, 'fourth'); CALL DOLT_COMMIT('-Am', 'bd: writer W');")
	assertShimSideSQLRan(t, shimDir, "between.done", out)
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if data, statErr := os.ReadFile(flattenWindowQuarantineMarker(cityPath)); statErr == nil {
		t.Fatalf("the writer's flatten quarantined:\n%s\n%s", data, out)
	}
	if !strings.Contains(out, "decision=added_only") {
		t.Fatalf("W adds a row to the checkpoint: want added_only\n%s", out)
	}
	if _, statErr := os.Stat(flattenWindowPendingGCMarker(cityPath)); statErr != nil {
		t.Fatalf("full GC should be deferred with a pending-GC marker: %v\n%s", statErr, out)
	}
	log := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC LIMIT 2")
	if len(log) != 2 || !isFlattenMessageForTest(log[0]) || log[1] != "bd: writer W" {
		t.Fatalf("the flatten commit should sit on the writer's W, got %q\n%s", log, out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM beads AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "4" {
		t.Fatalf("W should hold all four rows: %q\n%s", rows, out)
	}
}

// A write between the checkpoint and the reset that only adds rows: F holds
// every row of P and more. Full GC is deferred, with a decision record.
func TestCompactScriptRealDoltInsertAfterTheCheckpointDefers(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=INSERT INTO beads VALUES (4, 'fourth');")
	assertShimSideSQLRan(t, shimDir, "inside.done", out)
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "decision=added_only") || strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("an insert after the checkpoint should defer full GC:\n%s", out)
	}
	if _, statErr := os.Stat(flattenWindowPendingGCMarker(cityPath)); statErr != nil {
		t.Fatalf("deferred full GC should leave a pending-GC marker: %v\n%s", statErr, out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM beads AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "4" {
		t.Fatalf("the flatten commit should carry the inserted row: %q\n%s", rows, out)
	}
	ledger, readErr := os.ReadFile(filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-decisions.jsonl"))
	if readErr != nil || !strings.Contains(string(ledger), `"path":"content_added_only"`) || !strings.Contains(string(ledger), `"sequence_check":"proven"`) {
		t.Fatalf("the defer should leave a content_added_only decision record with the proven sequence (err=%v):\n%s\n%s", readErr, ledger, out)
	}
}

// A routine same-count UPDATE that commits right after the flatten must not
// quarantine the database. The flatten is certified; the writer is then seen
// past the flatten's own commit, as its descendant, so full GC waits for a
// quiet run instead of starting now.
func TestCompactScriptRealDoltWriterAfterFlattenDoesNotQuarantine(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_AFTER_FLATTEN_SQL=UPDATE beads SET name = 'updated' WHERE id = 1; CALL DOLT_COMMIT('-am', 'bd: update first');",
	)
	assertShimSideSQLRan(t, shimDir, "after.done", out)
	if data, statErr := os.ReadFile(flattenWindowQuarantineMarker(cityPath)); statErr == nil {
		t.Fatalf("a writer that committed after the flatten quarantined the database:\nmarker:\n%s\noutput:\n%s", data, out)
	}
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	log := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC")
	joined := strings.Join(log, "\n")
	if !strings.Contains(joined, compactFlattenMessageForTest+" (beads ") || !strings.Contains(joined, "bd: update first") {
		t.Fatalf("dolt_log should hold the flatten and the writer's commit:\n%s", joined)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT name FROM beads WHERE id = 1"); len(rows) != 1 || rows[0] != "updated" {
		t.Fatalf("writer's update lost: %q", rows)
	}
	if !strings.Contains(out, "deferring full GC until the next quiet run") {
		t.Fatalf("a writer past the flatten commit should defer full GC to the next run:\n%s", out)
	}
	if _, statErr := os.Stat(flattenWindowPendingGCMarker(cityPath)); statErr != nil {
		t.Fatalf("deferred full GC should leave a pending-GC retry marker: %v\n%s", statErr, out)
	}
}

// Working-set state that predates the flatten call (hq's standing dirty cell
// in config, a writer's uncommitted update, delete or insert between
// preflight and the flatten; hq 2026-12-09, ga-hxnjc4) is in the checkpoint,
// and the flatten commit equals the checkpoint: certified, and it lands in
// the flatten commit. carry/operational deferred these and GC waited a run.
func TestCompactScriptRealDoltWorkingSetStateBeforeTheFlattenIsCertified(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	cases := []struct {
		name, setup, write, check, want string
	}{
		{
			name:  "standing dirty cell",
			setup: "UPDATE beads SET name = 'dirty' WHERE id = 2",
			check: "SELECT name FROM beads AS OF 'HEAD' WHERE id = 2",
			want:  "dirty",
		},
		{
			name:  "same-count update",
			write: "UPDATE beads SET name = 'written' WHERE id = 2;",
			check: "SELECT name FROM beads AS OF 'HEAD' WHERE id = 2",
			want:  "written",
		},
		{
			name:  "delete",
			write: "DELETE FROM beads WHERE id = 3;",
			check: "SELECT COUNT(*) FROM beads AS OF 'HEAD'",
			want:  "2",
		},
		{
			name:  "insert and update",
			write: "INSERT INTO beads VALUES (4, 'fourth'); UPDATE beads SET name = 'written' WHERE id = 2;",
			check: "SELECT COUNT(*) FROM beads AS OF 'HEAD' WHERE name IN ('written', 'fourth')",
			want:  "2",
		},
		{
			// An uncommitted DELETE undone before the flatten (GPT-6.2 Astra on #402).
			name:  "restored row",
			setup: "DELETE FROM beads WHERE id = 3",
			write: "INSERT INTO beads VALUES (3, 'third');",
			check: "SELECT name FROM beads AS OF 'HEAD' WHERE id = 3",
			want:  "third",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			if tc.setup != "" {
				doltServerQueryForCompactTest(t, realDolt, port, tc.setup)
			}
			var env []string
			if tc.write != "" {
				env = append(env, "GC_TEST_BEFORE_FLATTEN_SQL="+tc.write)
			}
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, env...)
			if tc.write != "" {
				assertShimSideSQLRan(t, shimDir, "before.done", out)
			}
			assertFlattenCertified(t, cityPath, out, err)
			if rows := doltServerQueryForCompactTest(t, realDolt, port, tc.check); len(rows) != 1 || rows[0] != tc.want {
				t.Fatalf("the flatten commit should carry the working-set state: %s = %q, want %q\n%s", tc.check, rows, tc.want, out)
			}
			log := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC LIMIT 1")
			if len(log) != 1 || !isFlattenMessageForTest(log[0]) {
				t.Fatalf("HEAD should be the flatten commit, got %q\n%s", log, out)
			}
		})
	}
}

// A committed table missing from the working set (dropped, uncommitted) is
// committed as dropped by the checkpoint, and the content proof against P
// alone would not see it. The check of the pre-flight head against P does:
// the run quarantines and names the table, whatever else a writer did
// (ga-1b7c5u). Names are read as hex, so a lost name that differs from a
// verified one only by a digit form, a space or a line break is not aliased
// to it (GPT-6.2 Astra on #401).
func TestCompactScriptRealDoltTableMissingFromTheWorkingSetQuarantines(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	cases := []struct {
		name, seed, drop, write, inFlatten, lost string
	}{
		{
			name:  "dropped table with a writer",
			seed:  "CREATE TABLE extra (id int primary key); INSERT INTO extra VALUES (1), (2); CALL DOLT_COMMIT('-Am', 'seed extra');",
			drop:  "DROP TABLE extra",
			write: "UPDATE beads SET name = 'written' WHERE id = 2;",
			lost:  "extra",
		},
		{
			name:  "dropped empty table with an absorbed insert",
			seed:  "CREATE TABLE extra (id int primary key); CALL DOLT_COMMIT('-Am', 'seed empty extra');",
			drop:  "DROP TABLE extra",
			write: "INSERT INTO beads VALUES (4, 'fourth');",
			lost:  "extra",
		},
		{
			name:      "dropped table with a change inside the flatten",
			seed:      "CREATE TABLE extra (id int primary key); INSERT INTO extra VALUES (1), (2); CALL DOLT_COMMIT('-Am', 'seed extra');",
			drop:      "DROP TABLE extra",
			inFlatten: "UPDATE beads SET name = 'rewritten' WHERE id = 2;",
			lost:      "extra",
		},
		{
			name:  "dropped table whose name equals a verified one as a number",
			seed:  "CREATE TABLE `01` (id int primary key); CREATE TABLE `1` (id int primary key, v int); INSERT INTO `01` VALUES (1), (2); INSERT INTO `1` VALUES (1, 1); CALL DOLT_COMMIT('-Am', 'seed 01 and 1');",
			drop:  "DROP TABLE `01`",
			write: "UPDATE `1` SET v = 2 WHERE id = 1;",
			lost:  "01",
		},
		{
			name:  "dropped table whose name differs from a verified one only by a leading space",
			seed:  "CREATE TABLE ` beads` (id int primary key); INSERT INTO ` beads` VALUES (1), (2); CALL DOLT_COMMIT('-Am', 'seed space');",
			drop:  "DROP TABLE ` beads`",
			write: "UPDATE beads SET name = 'written' WHERE id = 2;",
			lost:  "%beads",
		},
		{
			name:  "dropped table whose name holds a line break around a verified name",
			seed:  "CREATE TABLE `beads>\n<beads` (id int primary key); INSERT INTO `beads>\n<beads` VALUES (1); CALL DOLT_COMMIT('-Am', 'seed newline');",
			drop:  "DROP TABLE `beads>\n<beads`",
			write: "UPDATE beads SET name = 'written' WHERE id = 2;",
			lost:  "beads%%%beads",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			doltServerQueryForCompactTest(t, realDolt, port, tc.seed)
			doltServerQueryForCompactTest(t, realDolt, port, tc.drop)
			var env []string
			if tc.write != "" {
				env = append(env, "GC_TEST_BEFORE_FLATTEN_SQL="+tc.write)
			}
			if tc.inFlatten != "" {
				env = append(env, "GC_TEST_INSIDE_FLATTEN_SQL="+tc.inFlatten)
			}
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, env...)
			if tc.write != "" {
				assertShimSideSQLRan(t, shimDir, "before.done", out)
			}
			if tc.inFlatten != "" {
				assertShimSideSQLRan(t, shimDir, "inside.done", out)
			}
			assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check",
				"gone at the pre-reset head: "+tc.lost)
		})
	}
}

// Controls: a content change made inside the flatten call, after the
// checkpoint and before DOLT_RESET (the stand-in for a flatten that rewrote a
// row), differs from the proven pre-reset head. It must quarantine and must
// not run full GC, alone or with a routine writer committing right after the
// flatten: a commit after the flatten cannot explain what is inside it.
func TestCompactScriptRealDoltChangeInsideFlattenStillQuarantines(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	const laterWriter = "GC_TEST_AFTER_FLATTEN_SQL=UPDATE beads SET name = 'updated' WHERE id = 1; CALL DOLT_COMMIT('-am', 'bd: update first');"
	cases := []struct {
		name       string
		inFlatten  string
		laterWrite bool
		want       string
	}{
		{name: "same-count change", inFlatten: "UPDATE beads SET name = 'lost' WHERE id = 2;", want: "deleted=0 modified=1)"},
		{name: "same-count change with a later writer", inFlatten: "UPDATE beads SET name = 'lost' WHERE id = 2;", laterWrite: true, want: "deleted=0 modified=1)"},
		{name: "row loss with a later writer", inFlatten: "DELETE FROM beads WHERE id = 3;", laterWrite: true, want: "beads (rows added=0 deleted=1 modified=0)"},
		{name: "row gain masking a change with a later writer", inFlatten: "INSERT INTO beads VALUES (4, 'fourth'); UPDATE beads SET name = 'lost' WHERE id = 2;", laterWrite: true, want: "deleted=0 modified=1)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			env := []string{"GC_TEST_INSIDE_FLATTEN_SQL=" + tc.inFlatten}
			if tc.laterWrite {
				env = append(env, laterWriter)
			}
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, env...)
			assertShimSideSQLRan(t, shimDir, "inside.done", out)
			if tc.laterWrite {
				assertShimSideSQLRan(t, shimDir, "after.done", out)
			}
			assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check", tc.want)
		})
	}
}

// A schema change moves no row count, so the row statistics cannot see it,
// and an added row would let a lost index pass as added-only (GPT-6.2 Astra
// on #411). The schema check refuses it.
func TestCompactScriptRealDoltLostIndexMaskedByAnInsertQuarantines(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	doltServerQueryForCompactTest(t, realDolt, port, "CREATE INDEX idx_name ON beads(name); CREATE TABLE notes (id int primary key); CALL DOLT_COMMIT('-Am', 'index beads.name, add notes');")
	// The row is added to ANOTHER table, so only a schema check that does not
	// depend on the row statistics of the changed table can see the loss.
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=DROP INDEX idx_name ON beads; INSERT INTO notes VALUES (1);")
	assertShimSideSQLRan(t, shimDir, "inside.done", out)
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check", "schema changed")
}

// A branch that leaves the flatten commit and comes back reads as the
// flatten commit again to a HEAD sample, and full GC would reclaim what was
// committed in between (GPT-6.2 Astra on #411). The reflog shows the return.
func TestCompactScriptRealDoltBranchThatLeavesTheFlattenAndReturnsQuarantines(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_AFTER_FLATTEN_SQL=INSERT INTO beads VALUES (7, 'd'); CALL DOLT_COMMIT('-Am', 'bd: D'); CALL DOLT_RESET('--hard', 'HEAD~1');")
	assertShimSideSQLRan(t, shimDir, "after.done", out)
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnproven, "flatten_sequence_check", "does not keep the commit before it as a parent")
	if head := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC LIMIT 1"); len(head) != 1 || !isFlattenMessageForTest(head[0]) {
		t.Fatalf("the branch should be back on the flatten commit, got %q\n%s", head, out)
	}
}

// A writer's -Am commits the reset working set first (W, a child of the
// base), another write lands, and the flatten's own commit then succeeds on
// top of W. Nothing is lost; the flatten commit is a descendant of W and its
// content holds every row of the pre-reset head plus the two written rows,
// so full GC is deferred, not quarantined (GPT-6.2 Astra on #411).
func TestCompactScriptRealDoltFlattenCommitOnTopOfAWritersFlattenDefers(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BETWEEN_RESET_AND_COMMIT_SQL=INSERT INTO beads VALUES (4, 'fourth'); CALL DOLT_COMMIT('-Am', 'bd: writer W'); INSERT INTO beads VALUES (5, 'fifth');")
	assertShimSideSQLRan(t, shimDir, "between.done", out)
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "decision=added_only") {
		t.Fatalf("want added_only for the flatten on top of W:\n%s", out)
	}
	if _, statErr := os.Stat(flattenWindowPendingGCMarker(cityPath)); statErr != nil {
		t.Fatalf("full GC should be deferred with a pending-GC marker: %v\n%s", statErr, out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM beads AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "5" {
		t.Fatalf("the flatten commit should hold all five rows: %q\n%s", rows, out)
	}
}

// A writer's W takes the reset working set intact, then a client updates a
// row, and the flatten commit lands on W carrying the update. W is the
// flatten and holds every row of the pre-reset head; the update is a later
// write. Proving content on W, not on the flatten commit, keeps this healthy
// case from quarantining (GPT-6.2 Astra on #411).
func TestCompactScriptRealDoltUpdateAfterAWritersFlattenDefers(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BETWEEN_RESET_AND_COMMIT_SQL=INSERT INTO beads VALUES (4, 'fourth'); CALL DOLT_COMMIT('-Am', 'bd: writer W'); UPDATE beads SET name = 'new' WHERE id = 1;")
	assertShimSideSQLRan(t, shimDir, "between.done", out)
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if data, statErr := os.ReadFile(flattenWindowQuarantineMarker(cityPath)); statErr == nil {
		t.Fatalf("an update after the writer's flatten quarantined:\n%s\n%s", data, out)
	}
	if !strings.Contains(out, "decision=added_only") {
		t.Fatalf("W adds the writer's row to the pre-reset head: want added_only\n%s", out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT name FROM beads AS OF 'HEAD' WHERE id = 1"); len(rows) != 1 || rows[0] != "new" {
		t.Fatalf("the flatten commit should carry the update: %q\n%s", rows, out)
	}
}

const compactFlattenMessageForTest = "compaction: flatten history"

// isFlattenMessageForTest: the flatten commit's message carries the run's
// token since GPT-6.2 Astra round 3 on #411: "compaction: flatten history
// (beads <pid>.<epoch>)".
func isFlattenMessageForTest(msg string) bool {
	return regexp.MustCompile(`^compaction: flatten history \(beads [0-9]+\.[0-9]+\)$`).MatchString(msg)
}

// A flatten whose DOLT_COMMIT fails after DOLT_RESET('--soft') succeeded
// leaves the branch at the base with the whole database in the working set.
// A writer that committed after preflight, and one whose write is still
// pending, both live only there: the writer's commit is no longer reachable
// from the branch. Restoring with DOLT_RESET('--hard') to the pre-flatten
// HEAD discards both, and the next full GC deletes the orphaned commit for
// good (ga-36j6br). The restore must keep the working set.
func TestCompactScriptRealDoltFailedFlattenCommitKeepsWriterRows(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	preflightHead := doltServerHeadForCompactTest(t, realDolt, port)

	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BEFORE_FLATTEN_SQL=INSERT INTO beads VALUES (200, 'committed'); CALL DOLT_COMMIT('-Am', 'bd: writer after preflight'); INSERT INTO beads VALUES (201, 'pending');",
		"GC_TEST_FAIL_FLATTEN_COMMIT=1",
	)
	assertShimSideSQLRan(t, shimDir, "before.done", out)
	if err == nil {
		t.Fatalf("compact succeeded although the flatten commit failed:\n%s", out)
	}
	if !strings.Contains(out, "gc_test_no_such_table") {
		t.Fatalf("the flatten call did not fail at the injected commit; the test exercised nothing:\n%s", out)
	}
	if !strings.Contains(out, "restored pre-flatten HEAD="+preflightHead) {
		t.Fatalf("restore to the pre-flatten HEAD %s not confirmed:\n%s", preflightHead, out)
	}
	if head := doltServerHeadForCompactTest(t, realDolt, port); head != preflightHead {
		t.Fatalf("HEAD = %s after the restore, want the pre-flatten HEAD %s:\n%s", head, preflightHead, out)
	}
	rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT id, name FROM beads WHERE id >= 200 ORDER BY id")
	if strings.Join(rows, "|") != "200,committed|201,pending" {
		t.Fatalf("writer rows after the restore = %q, want the committed row 200 and the pending row 201 kept:\n%s", rows, out)
	}
}

// A flatten commit whose hash result lost its value row, or vanished as a
// whole, must not be replaced by the hash before it: with a writer's W
// spliced in after the reset, W's readable hash would otherwise stand in for
// F, and the walk would count the real F as a later descendant and defer.
// Either way the run quarantines, with no pending-GC marker (GPT-6.2 Astra
// round 3 on #411).
func TestCompactScriptRealDoltMissingFlattenHashIsNotReplacedByAWritersHash(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	for _, tc := range []struct{ mode, want string }{
		{"row", "could not be parsed"},
		{"result", "does not carry this run's flatten message"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
				"GC_TEST_BETWEEN_RESET_AND_COMMIT_SQL=INSERT INTO beads VALUES (4, 'fourth'); CALL DOLT_COMMIT('-Am', 'bd: writer W');",
				"GC_TEST_DROP_FLATTEN_HASH="+tc.mode)
			assertShimSideSQLRan(t, shimDir, "between.done", out)
			assertShimSideSQLRan(t, shimDir, "dropped.done", out)
			assertFlattenQuarantined(t, cityPath, out, err, flattenUnproven, "flatten_sequence_check", tc.want)
			if _, statErr := os.Stat(flattenWindowPendingGCMarker(cityPath)); statErr == nil {
				t.Fatalf("an unproven flatten must not leave a pending-GC marker:\n%s", out)
			}
		})
	}
}

// The proof excuses no table the flatten commit lacks, whatever dolt_ignore
// says (the mayor's ruling of 2026-12-20 on ga-xluyfg, after review rounds 3
// to 5 on #411 each found a way the old exception could hide a loss). A table
// lost between the checkpoint and the reset quarantines under a pattern with
// a space or an overridden ignore; an exactly ignored, force-added table that
// Dolt keeps in F still certifies.
func TestCompactScriptRealDoltIgnoredTablesGetNoException(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	const table = "CREATE TABLE auditlog (id int primary key); INSERT INTO auditlog VALUES (1), (2); "
	for _, tc := range []struct {
		name, seed, inFlatten, want string
		lost, keepsRows             bool
	}{
		{
			name:      "pattern with an internal space",
			seed:      table + "INSERT INTO dolt_ignore VALUES ('audit log', true); CALL DOLT_COMMIT('-Am', 'seed auditlog, pattern with a space');",
			inFlatten: "DROP TABLE auditlog;",
			lost:      true,
		},
		{
			name:      "ignore overridden by a more specific unignore",
			seed:      table + "INSERT INTO dolt_ignore VALUES ('audit*', true), ('auditlog', false); CALL DOLT_COMMIT('-Am', 'seed auditlog, unignored');",
			inFlatten: "DROP TABLE auditlog;",
			lost:      true,
		},
		{
			// Dropping a tracked, exactly ignored table from the working set
			// between K and the reset: Dolt 2.2.4's -A does not commit the drop
			// of an ignored table, so F still holds it and nothing committed is
			// lost (measured on a scratch repo, 2026-12-20). If a Dolt version
			// ever committed that drop, F would lack the table and the run
			// would quarantine: the proof keeps no exception.
			name:      "exact ignore, table dropped from the working set before the flatten",
			seed:      "INSERT INTO dolt_ignore VALUES ('auditlog', true); CALL DOLT_COMMIT('-Am', 'ignore auditlog'); CREATE TABLE auditlog (id int primary key); INSERT INTO auditlog VALUES (1), (2); CALL DOLT_ADD('--force', 'auditlog'); CALL DOLT_COMMIT('-m', 'force-add auditlog');",
			inFlatten: "DROP TABLE auditlog;",
			keepsRows: true,
		},
		{
			// Force-added after the ignore rule, so the table is tracked at the
			// pre-flight head under an exact ignore rule (ga-1b7c5u's shape;
			// committing the rule with -Am instead drops the table from the
			// committed root).
			name: "control: an exact ignore pattern",
			seed: "INSERT INTO dolt_ignore VALUES ('auditlog', true); CALL DOLT_COMMIT('-Am', 'ignore auditlog'); CREATE TABLE auditlog (id int primary key); INSERT INTO auditlog VALUES (1), (2); CALL DOLT_ADD('--force', 'auditlog'); CALL DOLT_COMMIT('-m', 'force-add auditlog');",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			doltServerQueryForCompactTest(t, realDolt, port, tc.seed)
			if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM auditlog AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "2" {
				t.Fatalf("precondition: auditlog must be committed at the pre-flight head, got %q", rows)
			}
			var env []string
			if tc.inFlatten != "" {
				env = append(env, "GC_TEST_INSIDE_FLATTEN_SQL="+tc.inFlatten)
			}
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, env...)
			if tc.inFlatten != "" {
				assertShimSideSQLRan(t, shimDir, "inside.done", out)
			}
			if tc.lost {
				want := tc.want
				if want == "" {
					want = "auditlog (missing from the flatten commit)"
				}
				assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check", want)
				return
			}
			// Dolt 2.2.4 keeps a force-added table through both -A commits, so
			// nothing is lost here: the control shows the stricter rule
			// quarantines nothing a healthy flatten of an ignored table needs.
			assertFlattenCertified(t, cityPath, out, err)
			if tc.keepsRows {
				if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM auditlog AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "2" {
					t.Fatalf("the flatten commit should still hold auditlog's two rows: %q\n%s", rows, out)
				}
			}
		})
	}
}

// A statement after the flatten commit that fails leaves the branch on F
// with no proof run. The restore refuses to move a branch that is neither
// the pre-flight head nor the base, and the run must leave a GC block that a
// later --gc-only honors (GPT-6.2 Astra round 3 on #411).
func TestCompactScriptRealDoltFailureAfterTheFlattenCommitBlocksGC(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_FAIL_AFTER_FLATTEN_COMMIT=1")
	if err == nil {
		t.Fatalf("compact succeeded although the statement after the flatten commit failed:\n%s", out)
	}
	if !strings.Contains(out, "gc_test_no_such_table") {
		t.Fatalf("the flatten call did not fail after F; the test exercised nothing:\n%s", out)
	}
	if head := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC LIMIT 1"); len(head) != 1 || !isFlattenMessageForTest(head[0]) {
		t.Fatalf("HEAD should still be the flatten commit, got %q\n%s", head, out)
	}
	marker := flattenWindowQuarantineMarker(cityPath)
	if got := compactMarkerValue(t, marker, "reason"); got != "flatten failed after its checkpoint and the branch could not be restored" {
		t.Fatalf("quarantine reason = %q\n%s", got, out)
	}
	if strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("full GC must not run:\n%s", out)
	}
	gcOut, _ := runCompactScriptForRealDoltTest(t, filepath.Join(shimDir, "dolt"), repoRoot(t), cityPath, dataDir, port, []string{"--gc-only"},
		"GC_TEST_SHIM_DIR="+shimDir, "GC_DOLT_COMPACT_CALL_TIMEOUT_SECS=20")
	if strings.Contains(gcOut, "running DOLT_GC --full") {
		t.Fatalf("--gc-only ran full GC over an unproven flatten:\n%s", gcOut)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("the quarantine marker must survive --gc-only: %v\n%s", statErr, gcOut)
	}
}

// A merge on the branch after the flatten commit keeps the commit before it
// reachable as a parent, so nothing is orphaned: the run defers full GC as
// for any writer after F, and does not quarantine (GPT-6.2 Astra round 3 on
// #411).
func TestCompactScriptRealDoltMergeAfterTheFlattenDefers(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_AFTER_FLATTEN_SQL=CALL DOLT_BRANCH('side'); CALL DOLT_CHECKOUT('side'); INSERT INTO beads VALUES (9, 'side'); CALL DOLT_COMMIT('-Am', 'bd: side'); CALL DOLT_CHECKOUT('main'); INSERT INTO beads VALUES (8, 'main'); CALL DOLT_COMMIT('-Am', 'bd: main'); CALL DOLT_MERGE('side');")
	assertShimSideSQLRan(t, shimDir, "after.done", out)
	if data, statErr := os.ReadFile(flattenWindowQuarantineMarker(cityPath)); statErr == nil {
		t.Fatalf("a merge after the flatten quarantined:\n%s\n%s", data, out)
	}
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "deferring full GC until the next quiet run") {
		t.Fatalf("commits on top of F should defer full GC:\n%s", out)
	}
	if parents := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM dolt_commit_ancestors WHERE commit_hash = HASHOF('HEAD')"); len(parents) != 1 || parents[0] != "2" {
		t.Fatalf("HEAD should be a merge commit: %q\n%s", parents, out)
	}
}
