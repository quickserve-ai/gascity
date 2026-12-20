//go:build integration || dolt_integration

package dolt_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The in-progress marker (ga-xluyfg.3, slice 4a of ga-xluyfg): written and
// read back before the flatten's reset, removed only by the run that wrote
// it on a certified proof, a recorded defer or a restore to the pre-flight
// head, and honoured by every path that can run GC. A run that dies after
// its reset, or whose quarantine or pending-GC marker cannot be installed,
// leaves it standing, so nothing reclaims an unproven flatten.

const inProgressMarkerReason = "flatten in progress: the run that wrote this marker has not reached its verdict"

func packStateDir(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt")
}

// runGCOnly runs --gc-only against the fixture through the same shim.
func runGCOnly(t *testing.T, shimDir, cityPath, dataDir string, port int, extraEnv ...string) string {
	t.Helper()
	env := append([]string{"GC_TEST_SHIM_DIR=" + shimDir, "GC_DOLT_COMPACT_CALL_TIMEOUT_SECS=20"}, extraEnv...)
	out, _ := runCompactScriptForRealDoltTest(t, filepath.Join(shimDir, "dolt"), repoRoot(t), cityPath, dataDir, port, []string{"--gc-only"}, env...)
	return out
}

// assertInProgressBlocks checks that the standing in-progress marker stops
// --gc-only, a bare GC and a scheduled run, that the scheduled run reports it
// through the quarantine alert path, and that the marker survives all three.
func assertInProgressBlocks(t *testing.T, realDolt, shimDir, cityPath, dataDir string, port int) {
	t.Helper()
	marker := flattenWindowInProgressMarker(cityPath)
	if got := compactMarkerValue(t, marker, "reason"); got != inProgressMarkerReason {
		t.Fatalf("in-progress marker reason = %q, want %q", got, inProgressMarkerReason)
	}
	if got := compactMarkerValue(t, marker, "marker_version"); got != "2" {
		t.Fatalf("in-progress marker_version = %q, want 2", got)
	}
	for _, key := range []string{"run_token", "flatten_preflight_head", "flatten_base", "flatten_branch"} {
		if compactMarkerValue(t, marker, key) == "" {
			t.Fatalf("in-progress marker has no %s", key)
		}
	}

	gcOut := runGCOnly(t, shimDir, cityPath, dataDir, port)
	if strings.Contains(gcOut, "running DOLT_GC --full") || !strings.Contains(gcOut, "in-progress marker") {
		t.Fatalf("--gc-only must refuse while the in-progress marker stands:\n%s", gcOut)
	}

	bareOut, _ := runCompactScriptForRealDoltTest(t, filepath.Join(shimDir, "dolt"), repoRoot(t), cityPath, dataDir, port, nil,
		"GC_TEST_SHIM_DIR="+shimDir, "GC_DOLT_COMPACT_CALL_TIMEOUT_SECS=20", "GC_DOLT_COMPACT_BARE_GC=1")
	if strings.Contains(bareOut, "bare-gc duration") || !strings.Contains(bareOut, "in-progress marker") {
		t.Fatalf("a bare GC must refuse while the in-progress marker stands:\n%s", bareOut)
	}

	runOut, runErr := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port)
	if runErr == nil || strings.Contains(runOut, "flattening...") || strings.Contains(runOut, "running DOLT_GC --full") {
		t.Fatalf("a scheduled run must refuse while the in-progress marker stands (err=%v):\n%s", runErr, runOut)
	}
	// Each refused run raises an event; the mail goes once, on first sight,
	// and again only after the renotify backstop.
	gcLog, _ := os.ReadFile(filepath.Join(shimDir, "gc.log"))
	events, mails := 0, 0
	for _, line := range strings.Split(string(gcLog), "\n") {
		if !strings.Contains(line, "type=compact-in-progress") {
			continue
		}
		switch {
		case strings.Contains(line, "event emit dolt.compact.quarantine"):
			events++
		case strings.Contains(line, "mail send"):
			mails++
		}
	}
	if events != 3 || mails != 1 {
		t.Fatalf("want one event per refused run (3) and one mail, got events=%d mails=%d:\n%s\n%s", events, mails, gcLog, runOut)
	}

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the in-progress marker must survive every refused run: %v", err)
	}
}

// A run killed after the flatten call and before its verdict: the flatten
// commit is on the branch and nothing proved it. The in-progress marker it
// wrote before the reset is the only block, and every GC path honours it.
func TestCompactScriptRealDoltRunKilledAfterTheResetLeavesABlock(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_KILL_AFTER_FLATTEN=1")
	assertShimSideSQLRan(t, shimDir, "killed.done", out)
	if err == nil {
		t.Fatalf("the compactor survived its kill:\n%s", out)
	}
	if strings.Contains(out, "flatten proof:") {
		t.Fatalf("the kill landed after the verdict; the test exercised nothing:\n%s", out)
	}
	if head := doltServerQueryForCompactTest(t, realDolt, port, "SELECT message FROM dolt_log ORDER BY commit_order DESC LIMIT 1"); len(head) != 1 || !isFlattenMessageForTest(head[0]) {
		t.Fatalf("HEAD should be the unproven flatten commit, got %q\n%s", head, out)
	}
	if _, statErr := os.Stat(flattenWindowQuarantineMarker(cityPath)); statErr == nil {
		t.Fatalf("the killed run wrote a quarantine marker; the block must come from the in-progress marker:\n%s", out)
	}
	if _, statErr := os.Stat(flattenWindowInProgressMarker(cityPath)); statErr != nil {
		t.Fatalf("a run killed after its reset must leave its in-progress marker: %v\n%s", statErr, out)
	}
	assertInProgressBlocks(t, realDolt, shimDir, cityPath, dataDir, port)
}

// A quarantine whose marker install fails after the writability probe (the
// directory turned read-only between the probe and the verdict) is recorded
// only as marker-write-failed in the ledger, which --gc-only never reads.
// The in-progress marker must stay and block.
func TestCompactScriptRealDoltFailedQuarantineMarkerInstallStillBlocksGC(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	qdir := filepath.Join(packStateDir(cityPath), "compact-quarantine")
	t.Cleanup(func() { _ = os.Chmod(qdir, 0o700) })
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=DELETE FROM beads WHERE id = 1;",
		"GC_TEST_AFTER_FLATTEN_CHMOD_DIR="+qdir)
	assertShimSideSQLRan(t, shimDir, "inside.done", out)
	assertShimSideSQLRan(t, shimDir, "chmod.done", out)
	if err == nil || !strings.Contains(out, "decision=unexplained") {
		t.Fatalf("the lost row should be unexplained and the run should fail (err=%v):\n%s", err, out)
	}
	if _, statErr := os.Stat(flattenWindowQuarantineMarker(cityPath)); statErr == nil {
		t.Fatalf("the quarantine marker was installed; the test exercised nothing:\n%s", out)
	}
	if strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("full GC must not run:\n%s", out)
	}
	if err := os.Chmod(qdir, 0o700); err != nil {
		t.Fatalf("restore quarantine dir mode: %v", err)
	}
	if _, statErr := os.Stat(flattenWindowInProgressMarker(cityPath)); statErr != nil {
		t.Fatalf("a failed quarantine marker install must leave the in-progress marker: %v\n%s", statErr, out)
	}
	gcOut := runGCOnly(t, shimDir, cityPath, dataDir, port)
	if strings.Contains(gcOut, "running DOLT_GC --full") || !strings.Contains(gcOut, "in-progress marker exists") {
		t.Fatalf("--gc-only must refuse on the in-progress marker after a failed quarantine install:\n%s", gcOut)
	}
}

// A defer whose pending-GC marker install fails leaves the in-progress
// marker standing; it is never lifted without the record of the defer.
func TestCompactScriptRealDoltFailedDeferMarkerInstallStillBlocksGC(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	pdir := filepath.Join(packStateDir(cityPath), "compact-pending-gc")
	t.Cleanup(func() { _ = os.Chmod(pdir, 0o700) })
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=INSERT INTO beads VALUES (4, 'fourth');",
		"GC_TEST_AFTER_FLATTEN_CHMOD_DIR="+pdir)
	assertShimSideSQLRan(t, shimDir, "inside.done", out)
	assertShimSideSQLRan(t, shimDir, "chmod.done", out)
	if err == nil || !strings.Contains(out, "decision=added_only") {
		t.Fatalf("the insert should defer and the failed marker should fail the run (err=%v):\n%s", err, out)
	}
	if err := os.Chmod(pdir, 0o700); err != nil {
		t.Fatalf("restore pending-gc dir mode: %v", err)
	}
	if _, statErr := os.Stat(flattenWindowPendingGCMarker(cityPath)); statErr == nil {
		t.Fatalf("the pending-GC marker was installed; the test exercised nothing:\n%s", out)
	}
	if _, statErr := os.Stat(flattenWindowInProgressMarker(cityPath)); statErr != nil {
		t.Fatalf("a failed pending-GC marker install must leave the in-progress marker: %v\n%s", statErr, out)
	}
	gcOut := runGCOnly(t, shimDir, cityPath, dataDir, port)
	if strings.Contains(gcOut, "running DOLT_GC --full") || !strings.Contains(gcOut, "in-progress marker exists") {
		t.Fatalf("--gc-only must refuse on the in-progress marker after a failed defer install:\n%s", gcOut)
	}
}

// An in-progress marker that cannot be written refuses the flatten before
// its checkpoint: the directory turns read-only after the writability probe,
// right before the write, and the branch is left where preflight found it.
func TestCompactScriptRealDoltUnwritableInProgressMarkerRefusesTheFlatten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	idir := filepath.Join(packStateDir(cityPath), "compact-in-progress")
	t.Cleanup(func() { _ = os.Chmod(idir, 0o700) })
	before := doltServerHeadForCompactTest(t, realDolt, port)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_CHMOD_AT_ACTIVE_BRANCH_DIR="+idir)
	assertShimSideSQLRan(t, shimDir, "branchchmod.done", out)
	if err == nil || !strings.Contains(out, "in-progress marker could not be written — refusing flatten before its checkpoint") {
		t.Fatalf("a flatten whose in-progress marker cannot be written must not start (err=%v):\n%s", err, out)
	}
	if after := doltServerHeadForCompactTest(t, realDolt, port); after != before {
		t.Fatalf("HEAD moved from %s to %s although the flatten was refused:\n%s", before, after, out)
	}
}

// Every outcome the run itself reaches lifts its own marker, and the marker
// that replaces it carries the v2 evidence (ga-xluyfg.3 Done 2): a certified
// proof (full GC), a recorded defer (pending-GC marker), a quarantine
// (quarantine marker), and a failed flatten commit restored to the pre-flight
// head.
func TestCompactScriptRealDoltInProgressMarkerLiftedOnEveryRecordedOutcome(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	evidence := []string{
		"marker_version", "run_token", "flatten_branch", "flatten_base", "flatten_preflight_head",
		"flatten_checkpoint", "flatten_pre_reset_head_proven", "flatten_head", "flatten_content_target",
		"flatten_content_check", "proof_version",
	}
	for _, tc := range []struct {
		name    string
		env     []string
		pending bool
		quar    bool
		restore bool
		atK     bool
	}{
		{name: "certified"},
		{name: "defer", env: []string{"GC_TEST_INSIDE_FLATTEN_SQL=INSERT INTO beads VALUES (4, 'fourth');"}, pending: true},
		{name: "quarantine", env: []string{"GC_TEST_INSIDE_FLATTEN_SQL=DELETE FROM beads WHERE id = 1;"}, quar: true},
		{name: "restore", env: []string{"GC_TEST_FAIL_FLATTEN_COMMIT=1"}, restore: true},
		{name: "at-checkpoint", env: []string{"GC_TEST_FAIL_FLATTEN_RESET=1"}, atK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, tc.env...)
			switch {
			case tc.pending:
				if err != nil || !strings.Contains(out, "decision=added_only") {
					t.Fatalf("want a recorded defer (err=%v):\n%s", err, out)
				}
				for _, key := range evidence {
					if compactMarkerValue(t, flattenWindowPendingGCMarker(cityPath), key) == "" {
						t.Fatalf("pending-GC marker has no %s:\n%s", key, out)
					}
				}
			case tc.quar:
				if err == nil {
					t.Fatalf("want a quarantine:\n%s", out)
				}
				for _, key := range evidence {
					if compactMarkerValue(t, flattenWindowQuarantineMarker(cityPath), key) == "" {
						t.Fatalf("quarantine marker has no %s:\n%s", key, out)
					}
				}
			case tc.atK:
				if err == nil || !strings.Contains(out, "HEAD is the checkpoint, nothing to restore") {
					t.Fatalf("want a reset that failed after the checkpoint, HEAD left at K (err=%v):\n%s", err, out)
				}
			case tc.restore:
				if err == nil || !strings.Contains(out, "restored pre-flatten HEAD=") {
					t.Fatalf("want a failed flatten restored to the pre-flight head (err=%v):\n%s", err, out)
				}
			default:
				assertFlattenCertified(t, cityPath, out, err)
			}
			if _, statErr := os.Stat(flattenWindowInProgressMarker(cityPath)); statErr == nil {
				data, _ := os.ReadFile(flattenWindowInProgressMarker(cityPath))
				t.Fatalf("the run left its own in-progress marker after a %s outcome:\n%s\n%s", tc.name, data, out)
			}
			if !strings.Contains(out, "in-progress marker written") {
				t.Fatalf("the run never wrote its in-progress marker; the test exercised nothing:\n%s", out)
			}
		})
	}
}
