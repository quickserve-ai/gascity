//go:build integration || dolt_integration

package dolt_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// flattenWindowShim wraps the real dolt binary so a test can land a write at
// an exact point around the flatten transaction, which no sleep-based race
// can do reliably. The shim matches the flatten call by its commit message.
//
//   - GC_TEST_AFTER_FLATTEN_SQL runs once, right after the flatten call
//     returns and before run.sh probes anything else: the window a routine bd
//     write hit on a production hq (two "bd: update" commits 1-2s after the
//     flatten, 2026-09-27).
//   - GC_TEST_BEFORE_FLATTEN_SQL runs once, right before the flatten call, as
//     an uncommitted working-set write from another session: a writer between
//     preflight and the reset, whose write the flatten's -Am folds into the
//     flatten commit (hq 2026-12-09, ga-hxnjc4).
//   - GC_TEST_INSIDE_FLATTEN_SQL is spliced into the flatten call itself, after
//     the reset-time snapshot read and before DOLT_RESET, so the content change
//     happens inside the flatten, after everything the script read: the stand-in
//     for a flatten that rewrote a row.
//   - GC_TEST_FAIL_FLATTEN_COMMIT replaces the flatten's DOLT_COMMIT with a
//     statement the server rejects, so DOLT_RESET('--soft') has already moved
//     the branch to the base when the call fails: a commit that fails after
//     the reset (a timeout, a dropped connection, a server restart).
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
  *"DOLT_RESET('--soft'"*"DOLT_COMMIT('-Am', 'compaction: flatten history')"*)
    run_side_sql "${GC_TEST_BEFORE_FLATTEN_SQL:-}" "$GC_TEST_SHIM_DIR/before.done"
    inside=""
    if [ -n "${GC_TEST_INSIDE_FLATTEN_SQL:-}" ] && [ ! -f "$GC_TEST_SHIM_DIR/inside.done" ]; then
      inside=1
      first=1
      for a do
        if [ "$first" = 1 ]; then set --; first=0; fi
        case "$a" in
          *"CALL DOLT_RESET('--soft'"*)
            pre=${a%%"CALL DOLT_RESET('--soft'"*}
            a="$pre$GC_TEST_INSIDE_FLATTEN_SQL ${a#"$pre"}"
            ;;
        esac
        set -- "$@" "$a"
      done
    fi
    if [ -n "${GC_TEST_FAIL_FLATTEN_COMMIT:-}" ]; then
      commit="CALL DOLT_COMMIT('-Am', 'compaction: flatten history');"
      first=1
      for a do
        if [ "$first" = 1 ]; then set --; first=0; fi
        case "$a" in
          *"$commit"*)
            a="${a%%"$commit"*}SELECT gc_test_commit_failure FROM gc_test_no_such_table;${a#*"$commit"}"
            ;;
        esac
        set -- "$@" "$a"
      done
    fi
    rc=0
    "$real" "$@" || rc=$?
    if [ -n "$inside" ]; then
      printf '%s\n' "$rc" > "$GC_TEST_SHIM_DIR/inside.done"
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
// that write succeeded; a skipped or failed write would let either test pass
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
	env := append([]string{
		"GC_TEST_SHIM_DIR=" + shimDir,
		"GC_DOLT_COMPACT_THRESHOLD_COMMITS=1",
		"GC_DOLT_COMPACT_CALL_TIMEOUT_SECS=20",
	}, extraEnv...)
	return runCompactScriptForRealDoltTest(t, filepath.Join(shimDir, "dolt"), repoRoot(t), cityPath, dataDir, port, nil, env...)
}

// A routine same-count UPDATE that commits right after the flatten must not
// quarantine the database. The flatten preserved every row; only a later
// writer changed one. Verification has to read the flatten commit itself,
// not whatever the live tables hold by the time each probe runs.
func TestCompactScriptRealDoltWriterAfterFlattenDoesNotQuarantine(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)

	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_AFTER_FLATTEN_SQL=UPDATE beads SET name = 'updated' WHERE id = 1; CALL DOLT_COMMIT('-am', 'bd: update first');",
	)
	assertShimSideSQLRan(t, shimDir, "after.done", out)
	marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
	if _, statErr := os.Stat(marker); statErr == nil {
		data, _ := os.ReadFile(marker)
		t.Fatalf("a writer that committed after the flatten quarantined the database:\nmarker:\n%s\noutput:\n%s", data, out)
	}
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	// The flatten happened and the writer's commit survives on top of it.
	log := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC")
	joined := strings.Join(log, "\n")
	if !strings.Contains(joined, compactFlattenMessageForTest) || !strings.Contains(joined, "bd: update first") {
		t.Fatalf("dolt_log should hold the flatten and the writer's commit:\n%s", joined)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT name FROM beads WHERE id = 1"); len(rows) != 1 || rows[0] != "updated" {
		t.Fatalf("writer's update lost: %q", rows)
	}
	// Verification passes; the writer is then seen past the flatten's own
	// commit, so full GC waits for a quiet run instead of starting now.
	if !strings.Contains(out, "deferring full GC until the next quiet run") {
		t.Fatalf("a writer past the flatten commit should defer full GC to the next run:\n%s", out)
	}
	pendingGC := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-pending-gc", "beads")
	if _, statErr := os.Stat(pendingGC); statErr != nil {
		t.Fatalf("deferred full GC should leave a pending-GC retry marker: %v\n%s", statErr, out)
	}
}

// hq's steady state: a standing uncommitted cell on a checked table before
// the run starts (production hq carries one in config). Preflight reads it
// live, the flatten's -Am commits it, and the pinned per-table reads match.
// Only the database hash moves against the committed root, and the
// committed-root drift proof admits it as absorbed working-set state: the run
// defers full GC, does not quarantine, and the dirty value lands in the
// flatten commit.
func TestCompactScriptRealDoltStandingDirtyCellIsAbsorbedNotQuarantined(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	doltServerQueryForCompactTest(t, realDolt, port, "UPDATE beads SET name = 'dirty' WHERE id = 2")
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM dolt_status"); len(rows) != 1 || rows[0] == "0" {
		t.Fatalf("setup should leave the working set dirty, dolt_status rows = %q", rows)
	}

	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port)
	marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
	if _, statErr := os.Stat(marker); statErr == nil {
		data, _ := os.ReadFile(marker)
		t.Fatalf("a standing dirty cell quarantined the database:\nmarker:\n%s\noutput:\n%s", data, out)
	}
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "absorbed working-set state committed by the flatten") {
		t.Fatalf("the dirty cell should be admitted as absorbed working-set state:\n%s", out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT name FROM beads AS OF 'HEAD' WHERE id = 2"); len(rows) != 1 || rows[0] != "dirty" {
		t.Fatalf("the flatten commit should carry the dirty value, got %q\n%s", rows, out)
	}
}

// A writer between preflight and the flatten's reset (hq 2026-12-09: one bd
// metadata update, uncommitted, folded into the flatten by its -Am; ga-hxnjc4)
// changes nothing the flatten did. The flatten commit equals the working set
// read at its reset, so the run defers instead of quarantining, the written
// value is in the flatten commit, and full GC waits for the next run.
func TestCompactScriptRealDoltWriterBeforeResetIsAbsorbedNotQuarantined(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	cases := []struct {
		name  string
		write string
		check string
		want  string
	}{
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
				"GC_TEST_BEFORE_FLATTEN_SQL="+tc.write)
			assertShimSideSQLRan(t, shimDir, "before.done", out)
			marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
			if _, statErr := os.Stat(marker); statErr == nil {
				data, _ := os.ReadFile(marker)
				t.Fatalf("a write between preflight and the reset quarantined the database:\nmarker:\n%s\noutput:\n%s", data, out)
			}
			if err != nil {
				t.Fatalf("compact failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "matches the working set read at its reset for every verified table") {
				t.Fatalf("the write should be admitted by the reset-time snapshot:\n%s", out)
			}
			if strings.Contains(out, "running DOLT_GC --full") {
				t.Fatalf("full GC must wait for the next run after drift against preflight:\n%s", out)
			}
			if rows := doltServerQueryForCompactTest(t, realDolt, port, tc.check); len(rows) != 1 || rows[0] != tc.want {
				t.Fatalf("the flatten commit should carry the write: %s = %q, want %q\n%s", tc.check, rows, tc.want, out)
			}
			log := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC LIMIT 1")
			if len(log) != 1 || log[0] != compactFlattenMessageForTest {
				t.Fatalf("HEAD should be the flatten commit, got %q\n%s", log, out)
			}
		})
	}
}

// The reset-time match covers only the verified tables. A committed table
// missing from the working set at preflight (here: dropped, uncommitted) is
// outside them, and the flatten commit loses it. A writer between preflight
// and the reset must not turn that into a defer: the committed-root proof
// still has to pass, so the run quarantines and names the table.
func TestCompactScriptRealDoltWriterBeforeResetDoesNotHideALostTable(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	cases := []struct {
		name, seed, drop, write, lost, why string
	}{
		{
			name:  "dropped table",
			seed:  "CREATE TABLE extra (id int primary key); INSERT INTO extra VALUES (1), (2); CALL DOLT_COMMIT('-Am', 'seed extra');",
			drop:  "DROP TABLE extra",
			write: "UPDATE beads SET name = 'written' WHERE id = 2;",
			lost:  "extra",
		},
		{
			// awk compares numeric-looking names numerically: a lost "01" must not pass as the verified "1"
			// (GPT-6.2 Astra on #401).
			name:  "dropped table whose name equals a verified one as a number",
			seed:  "CREATE TABLE `01` (id int primary key); CREATE TABLE `1` (id int primary key, v int); INSERT INTO `01` VALUES (1), (2); INSERT INTO `1` VALUES (1, 1); CALL DOLT_COMMIT('-Am', 'seed 01 and 1');",
			drop:  "DROP TABLE `01`",
			write: "UPDATE `1` SET v = 2 WHERE id = 1;",
			lost:  "01",
		},
		{
			// Tabular output pads cells, so a lost " beads" read as the verified "beads" until names were read
			// between markers (GPT-6.2 Astra on #401).
			name:  "dropped table whose name differs from a verified one only by a leading space",
			seed:  "CREATE TABLE ` beads` (id int primary key); INSERT INTO ` beads` VALUES (1), (2); CALL DOLT_COMMIT('-Am', 'seed space');",
			drop:  "DROP TABLE ` beads`",
			write: "UPDATE beads SET name = 'written' WHERE id = 2;",
			lost:  "%beads",
			why:   "invalid name",
		},
		{
			// A line break in a name is printed literally in tabular output; names are read as hex since.
			name:  "dropped table whose name holds a line break around a verified name",
			seed:  "CREATE TABLE `beads>\n<beads` (id int primary key); INSERT INTO `beads>\n<beads` VALUES (1); CALL DOLT_COMMIT('-Am', 'seed newline');",
			drop:  "DROP TABLE `beads>\n<beads`",
			write: "UPDATE beads SET name = 'written' WHERE id = 2;",
			lost:  "beads%%%beads",
			why:   "invalid name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			doltServerQueryForCompactTest(t, realDolt, port, tc.seed)
			doltServerQueryForCompactTest(t, realDolt, port, tc.drop)
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
				"GC_TEST_BEFORE_FLATTEN_SQL="+tc.write)
			assertShimSideSQLRan(t, shimDir, "before.done", out)
			if err == nil {
				t.Fatalf("compact succeeded although the flatten commit lost a committed table:\n%s", out)
			}
			marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
			check := compactMarkerValue(t, marker, "reset_snapshot_check")
			why := tc.why
			if why == "" {
				why = "outside verified set"
			}
			want := "matched, but the committed root also changed outside the verified tables: [" + tc.lost + " (" + why + ")]"
			if check != want {
				t.Fatalf("reset_snapshot_check = %q, want %q\n%s", check, want, out)
			}
			if strings.Contains(out, "running DOLT_GC --full") {
				t.Fatalf("full GC must not run after the flatten lost a table:\n%s", out)
			}
		})
	}
}

// The absorbed-writer defer (Option A) proves only that the gained tables
// kept every pre-flight row. A committed table missing from the working set
// at preflight is outside those tables, and the flatten commit loses it. An
// absorbed INSERT, which Option A admits on its own, must not turn that into a
// defer: the committed-root proof has to pass on that path too, so the run
// quarantines and names the table (ga-1b7c5u).
func TestCompactScriptRealDoltAbsorbedInsertDoesNotHideALostTable(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	doltServerQueryForCompactTest(t, realDolt, port,
		"CREATE TABLE extra (id int primary key); INSERT INTO extra VALUES (1), (2); CALL DOLT_COMMIT('-Am', 'seed extra');")
	doltServerQueryForCompactTest(t, realDolt, port, "DROP TABLE extra")
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BEFORE_FLATTEN_SQL=INSERT INTO beads VALUES (4, 'fourth');")
	assertShimSideSQLRan(t, shimDir, "before.done", out)
	if err == nil {
		t.Fatalf("compact succeeded although the flatten commit lost a committed table:\n%s", out)
	}
	if strings.Contains(out, "absorbed-writer race), not corruption; deferring") {
		t.Fatalf("the absorbed-writer defer admitted a flatten that lost a committed table:\n%s", out)
	}
	marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
	check := compactMarkerValue(t, marker, "reset_snapshot_check")
	want := "matched, but the committed root also changed outside the verified tables: [extra (outside verified set)]"
	if check != want {
		t.Fatalf("reset_snapshot_check = %q, want %q\n%s", check, want, out)
	}
	if got := compactMarkerValue(t, marker, "committed_root_check"); got != "unproven: extra (outside verified set)" {
		t.Fatalf("committed_root_check = %q, want the lost table\n%s", got, out)
	}
	if strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("full GC must not run after the flatten lost a table:\n%s", out)
	}
}

// An uncommitted DELETE undone before the reset leaves the flatten commit's
// root equal to the pre-flight head's, so DOLT_DIFF_STAT between them is
// empty. Preflight read the working set without the row, so verification sees
// a gain, and the absorbed-writer path admits it. An empty diff with equal
// committed-root value hashes means nothing committed changed: it must still
// defer, not quarantine (GPT-6.2 Astra on #402).
func TestCompactScriptRealDoltRestoredRowWithUnchangedRootStillDefers(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	doltServerQueryForCompactTest(t, realDolt, port, "DELETE FROM beads WHERE id = 3")
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BEFORE_FLATTEN_SQL=INSERT INTO beads VALUES (3, 'third');")
	assertShimSideSQLRan(t, shimDir, "before.done", out)
	marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
	if _, statErr := os.Stat(marker); statErr == nil {
		data, _ := os.ReadFile(marker)
		t.Fatalf("an unchanged committed root quarantined the database:\nmarker:\n%s\noutput:\n%s", data, out)
	}
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "committed root unchanged between") {
		t.Fatalf("the committed-root proof should pass on equal roots:\n%s", out)
	}
	if !strings.Contains(out, "absorbed-writer race), not corruption; deferring") {
		t.Fatalf("the restored row should defer through the absorbed-writer path:\n%s", out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM beads AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "3" {
		t.Fatalf("the flatten commit should hold all three rows: got %q\n%s", rows, out)
	}
}

// DOLT_DIFF_STAT lists only tables whose rows differ, so a committed table
// that held no rows and is dropped from the working set does not appear in it
// at all. The proof also reads DOLT_DIFF_SUMMARY's dropped tables, so the
// absorbed-writer defer must still refuse (fresh Opus on #402).
func TestCompactScriptRealDoltAbsorbedInsertDoesNotHideALostEmptyTable(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	doltServerQueryForCompactTest(t, realDolt, port,
		"CREATE TABLE extra (id int primary key); CALL DOLT_COMMIT('-Am', 'seed empty extra');")
	doltServerQueryForCompactTest(t, realDolt, port, "DROP TABLE extra")
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BEFORE_FLATTEN_SQL=INSERT INTO beads VALUES (4, 'fourth');")
	assertShimSideSQLRan(t, shimDir, "before.done", out)
	if err == nil {
		t.Fatalf("compact succeeded although the flatten commit lost an empty committed table:\n%s", out)
	}
	marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
	if got := compactMarkerValue(t, marker, "committed_root_check"); got != "unproven: extra (outside verified set)" {
		t.Fatalf("committed_root_check = %q, want the lost empty table\n%s", got, out)
	}
	if strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("full GC must not run after the flatten lost a table:\n%s", out)
	}
}

// A lost table must be named in the quarantine marker whichever way the run
// quarantines, not only when a defer path ran the committed-root proof. Here
// a same-count UPDATE lands inside the flatten call: no writer is HEAD-proven
// and nothing is gained, so no defer path reaches the proof, and the
// reset-time snapshot mismatches. Only the record-only run before the
// quarantine can name the lost table (fresh Opus and GPT-6.2 Astra on #402).
func TestCompactScriptRealDoltLostTableIsNamedInMarkerOnSnapshotMismatch(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	doltServerQueryForCompactTest(t, realDolt, port,
		"CREATE TABLE extra (id int primary key); INSERT INTO extra VALUES (1), (2); CALL DOLT_COMMIT('-Am', 'seed extra');")
	doltServerQueryForCompactTest(t, realDolt, port, "DROP TABLE extra")
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=UPDATE beads SET name = 'rewritten' WHERE id = 2;")
	assertShimSideSQLRan(t, shimDir, "inside.done", out)
	if err == nil {
		t.Fatalf("compact succeeded although the flatten commit lost a committed table:\n%s", out)
	}
	marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
	if check := compactMarkerValue(t, marker, "reset_snapshot_check"); !strings.HasPrefix(check, "mismatch:") || !strings.Contains(check, "beads") {
		t.Fatalf("this case needs the reset-time snapshot read and mismatched on beads, got %q\n%s", check, out)
	}
	if got := compactMarkerValue(t, marker, "committed_root_check"); got != "unproven: extra (outside verified set)" {
		t.Fatalf("committed_root_check = %q, want the lost table\n%s", got, out)
	}
}

// Control for the test above: an absorbed INSERT with nothing lost still
// defers through the absorbed-writer path; the committed-root proof admits
// the gained table as a verified one.
func TestCompactScriptRealDoltAbsorbedInsertStillDefers(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_BEFORE_FLATTEN_SQL=INSERT INTO beads VALUES (4, 'fourth');")
	assertShimSideSQLRan(t, shimDir, "before.done", out)
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
	if _, statErr := os.Stat(marker); statErr == nil {
		data, _ := os.ReadFile(marker)
		t.Fatalf("an absorbed INSERT quarantined the database:\nmarker:\n%s\noutput:\n%s", data, out)
	}
	if !strings.Contains(out, "absorbed-writer race), not corruption; deferring") {
		t.Fatalf("the absorbed INSERT should defer through the absorbed-writer path:\n%s", out)
	}
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM beads AS OF 'HEAD'"); len(rows) != 1 || rows[0] != "4" {
		t.Fatalf("the flatten commit should carry the absorbed row: got %q\n%s", rows, out)
	}
}

// Controls: a content change made inside the flatten call, after the
// reset-time snapshot read and before DOLT_RESET (the stand-in for a flatten
// that rewrote a row), differs from everything the script read. It must
// quarantine and must not run full GC, alone or with a routine writer
// committing right after the flatten: a commit after the flatten cannot
// explain what is inside it, so it must not be read as writer-race evidence.
func TestCompactScriptRealDoltChangeInsideFlattenStillQuarantines(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	const laterWriter = "GC_TEST_AFTER_FLATTEN_SQL=UPDATE beads SET name = 'updated' WHERE id = 1; CALL DOLT_COMMIT('-am', 'bd: update first');"
	cases := []struct {
		name       string
		inFlatten  string
		laterWrite bool
		wantReason string
	}{
		{
			name:       "same-count change",
			inFlatten:  "UPDATE beads SET name = 'lost' WHERE id = 2;",
			wantReason: "post-flatten table value hash changed without row-count increase",
		},
		{
			name:       "same-count change with a later writer",
			inFlatten:  "UPDATE beads SET name = 'lost' WHERE id = 2;",
			laterWrite: true,
			wantReason: "post-flatten table value hash changed without row-count increase",
		},
		{
			name:       "row loss with a later writer",
			inFlatten:  "DELETE FROM beads WHERE id = 3;",
			laterWrite: true,
			wantReason: "post-flatten row count decreased",
		},
		{
			name:       "row gain masking a change with a later writer",
			inFlatten:  "INSERT INTO beads VALUES (4, 'fourth'); UPDATE beads SET name = 'lost' WHERE id = 2;",
			laterWrite: true,
			wantReason: "post-flatten table value hash changed with row-count increase",
		},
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
			if err == nil {
				t.Fatalf("compact succeeded although the flatten commit changed rows:\n%s", out)
			}
			marker := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
			if reason := compactMarkerValue(t, marker, "reason"); reason != tc.wantReason {
				t.Fatalf("quarantine reason = %q, want %q\n%s", reason, tc.wantReason, out)
			}
			if check := compactMarkerValue(t, marker, "reset_snapshot_check"); !strings.HasPrefix(check, "mismatch: ") || !strings.Contains(check, "beads") {
				t.Fatalf("reset_snapshot_check = %q, want a mismatch naming beads\n%s", check, out)
			}
			if strings.Contains(out, "running DOLT_GC --full") {
				t.Fatalf("full GC must not run after an in-flatten change:\n%s", out)
			}
		})
	}
}

const compactFlattenMessageForTest = "compaction: flatten history"

// A flatten whose DOLT_COMMIT fails after DOLT_RESET('--soft') succeeded
// leaves the branch at the base with the whole database in the working set.
// A writer that committed after preflight, and one whose write is still
// pending, both live only there: the writer's commit is no longer reachable
// from the branch. Restoring with DOLT_RESET('--hard') to the pre-flatten
// HEAD discards both, and the next full GC deletes the orphaned commit for
// good (ga-36j6br). The restore must keep the working set.
func TestCompactScriptRealDoltFailedFlattenCommitKeepsWriterRows(t *testing.T) {
	realDolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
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
