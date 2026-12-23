//go:build integration || dolt_integration

package dolt_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Slice 4b of ga-xluyfg (ga-xluyfg.3.1): the incident pin, the pending-GC
// retry that proves the flatten again before it reclaims, and the re-check of
// a v2 quarantine whose content proof failed as a probe.

const (
	flattenProbeFailed  = "post-flatten content proof failed"
	flattenRetryRefused = "pending-GC retry not re-proven"
)

// pinTags returns this database's incident pin tags as name -> commit.
func pinTags(t *testing.T, realDolt string, port int) map[string]string {
	t.Helper()
	tags := map[string]string{}
	for _, row := range doltServerQueryForCompactTest(t, realDolt, port,
		"SELECT tag_name, tag_hash FROM dolt_tags WHERE tag_name LIKE 'gc-compact-pin-%'") {
		name, hash, ok := strings.Cut(strings.TrimSpace(row), ",")
		if !ok {
			t.Fatalf("unreadable tag row %q", row)
		}
		tags[name] = hash
	}
	return tags
}

// commitReadable reports whether COMMIT can still be read on the server.
func commitReadable(t *testing.T, realDolt string, port int, commit string) bool {
	t.Helper()
	if len(commit) != 32 {
		t.Fatalf("not a commit hash: %q", commit)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, realDolt, "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port),
		"--user", "root", "--no-tls", "--use-db", "beads",
		"sql", "-r", "csv", "-q", fmt.Sprintf("SELECT COUNT(*) FROM beads AS OF '%s'", commit))
	cmd.Env = append(filteredEnv("DOLT_CLI_PASSWORD"), "DOLT_CLI_PASSWORD=")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true
	}
	if !strings.Contains(string(out), "target commit not found") {
		t.Fatalf("reading commit %s failed for another reason: %v\n%s", commit, err, out)
	}
	return false
}

// assertPinned: MARKER records PIN_BASIS, and the commit it names is the
// proven pre-reset head, held by a tag, and still readable.
func assertPinned(t *testing.T, realDolt string, port int, marker, basis string) string {
	t.Helper()
	pin := compactMarkerValue(t, marker, "pin_commit")
	if got := compactMarkerValue(t, marker, "pin_basis"); got != basis {
		t.Fatalf("pin_basis = %q, want %q", got, basis)
	}
	if proven := compactMarkerValue(t, marker, "flatten_pre_reset_head_proven"); basis == "P" && pin != proven {
		t.Fatalf("pin_commit = %q, want the proven pre-reset head %q", pin, proven)
	}
	held := false
	for _, hash := range pinTags(t, realDolt, port) {
		held = held || hash == pin
	}
	if !held {
		t.Fatalf("no pin tag holds %s: %v", pin, pinTags(t, realDolt, port))
	}
	if !commitReadable(t, realDolt, port, pin) {
		t.Fatalf("the pinned commit %s is gone", pin)
	}
	return pin
}

// assertReclaimed: full GC ran with no pin tag standing, none stands now, and
// the commit PIN is gone.
func assertReclaimed(t *testing.T, realDolt, shimDir string, port int, pin, out string) {
	t.Helper()
	atGC, err := os.ReadFile(filepath.Join(shimDir, "tags_at_gc"))
	if err != nil {
		t.Fatalf("full GC was never asked for:\n%s", out)
	}
	if strings.Contains(string(atGC), "gc-compact-pin") {
		t.Fatalf("a pin tag still stood when full GC ran:\n%s\n%s", atGC, out)
	}
	if tags := pinTags(t, realDolt, port); len(tags) != 0 {
		t.Fatalf("pin tags left after full GC: %v\n%s", tags, out)
	}
	if pin != "" && commitReadable(t, realDolt, port, pin) {
		t.Fatalf("full GC did not reclaim the flattened commit %s:\n%s", pin, out)
	}
}

func assertNoMarker(t *testing.T, path, out string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		data, readErr := os.ReadFile(path)
		t.Fatalf("marker %s should not stand (lstat: %v, read: %v):\n%s\noutput:\n%s", path, err, readErr, data, out)
	}
}

// deferredFlatten runs a flatten that a write in the K-to-reset gap defers,
// and returns the pending-GC marker's path.
func deferredFlatten(t *testing.T, realDolt, shimDir, cityPath, dataDir string, port int, inside string) string {
	t.Helper()
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_INSIDE_FLATTEN_SQL="+inside)
	if err != nil || !strings.Contains(out, "decision=added_only") {
		t.Fatalf("want a deferred flatten (err=%v):\n%s", err, out)
	}
	marker := flattenWindowPendingGCMarker(cityPath)
	if compactMarkerValue(t, marker, "marker_version") != "2" {
		t.Fatalf("the defer should write a v2 pending-GC marker:\n%s", out)
	}
	return marker
}

// rollBackSQL moves the branch off the flatten commit, back to BASE and one
// commit further: with HEAD at the root commit, Dolt 2.3.1 drops the connection
// when dolt_log is asked for a commit that is not on the branch.
func rollBackSQL(base string) string {
	return "CALL DOLT_RESET('--hard', '" + base + "'); CREATE TABLE beads (id int primary key, name varchar(20)); CALL DOLT_COMMIT('-Am', 'bd: rolled back');"
}

// Certified: the pin exists only between the checkpoint and full GC.
func TestCompactPinRealDoltCertifiedFlattenLeavesNoPin(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_MARKER_AT_GC="+flattenWindowPendingGCMarker(cityPath))
	assertFlattenCertified(t, cityPath, out, err)
	if !strings.Contains(out, "incident pin") {
		t.Fatalf("the run should say it pinned the pre-reset head:\n%s", out)
	}
	assertReclaimed(t, realDolt, shimDir, port, "", out)
	// A run killed at any point of its full GC leaves the marker that leads
	// the next run to finish the job.
	if got := compactMarkerValue(t, filepath.Join(shimDir, "marker_at_gc"), "full_gc_authorized"); got == "" {
		t.Fatalf("no pending-GC marker with its authorization stood when full GC ran:\n%s", out)
	}
	assertNoMarker(t, flattenWindowPendingGCMarker(cityPath), out)
}

// A defer keeps the proven pre-reset head pinned, through a full GC another
// caller runs; the retry proves the flatten again, drops the pin and
// reclaims. A writer's commit on top of K makes P differ from K, so a second
// tag holds it.
func TestCompactPinRealDoltDeferredFlattenIsReprovenThenReclaimed(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	for _, tc := range []struct{ name, inside string }{
		{"checkpoint_is_the_pre_reset_head", "INSERT INTO beads VALUES (4, 'fourth');"},
		{"writer_commit_on_the_checkpoint", "INSERT INTO beads VALUES (4, 'fourth'); CALL DOLT_COMMIT('-Am', 'bd: writer P'); INSERT INTO beads VALUES (5, 'fifth');"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, tc.inside)
			pin := assertPinned(t, realDolt, port, marker, "P")
			doltServerQueryForCompactTest(t, realDolt, port, "CALL DOLT_GC('--full')")
			if !commitReadable(t, realDolt, port, pin) {
				t.Fatalf("a full GC run by another caller reclaimed the pinned commit %s", pin)
			}

			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
			if err != nil {
				t.Fatalf("the retry should reclaim: %v\n%s", err, out)
			}
			if !strings.Contains(out, "re-proven") {
				t.Fatalf("the retry should say what it proved:\n%s", out)
			}
			assertReclaimed(t, realDolt, shimDir, port, pin, out)
			assertNoMarker(t, marker, out)
			assertNoMarker(t, flattenWindowQuarantineMarker(cityPath), out)
		})
	}
}

// A retry whose recorded flatten commit is no longer on the branch refuses:
// the rows it would reclaim are held by nothing else.
func TestCompactPinRealDoltRetryRefusesWhenTheFlattenLeftTheBranch(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
	pre := compactMarkerValue(t, marker, "flatten_pre_reset_head_proven")
	base := compactMarkerValue(t, marker, "flatten_base")
	doltServerQueryForCompactTest(t, realDolt, port,
		rollBackSQL(base))

	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertFlattenQuarantined(t, cityPath, out, err, flattenRetryRefused, "flatten_retry_check", "is not on the branch")
	assertPinned(t, realDolt, port, flattenWindowQuarantineMarker(cityPath), "P")
	if !commitReadable(t, realDolt, port, pre) {
		t.Fatalf("the pre-reset head %s was reclaimed:\n%s", pre, out)
	}
	assertNoMarker(t, marker, out)
}

// A pending-GC marker with no recorded proof (written before the v2 evidence)
// is refused and quarantined, never reclaimed on its word: not when it says
// its full GC finished, and not left pending because its push is too old.
func TestCompactPinRealDoltLegacyPendingMarkerIsQuarantined(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	for _, tc := range []struct{ name, remote, extra string }{
		{"plain", "", ""},
		{"claims_full_gc_finished", "", "full_gc_completed=2026-09-27T00:01:00Z\nfull_gc_authorized=2026-09-27T00:00:30Z\n"},
		{"owes_an_old_push", "origin", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			marker := flattenWindowPendingGCMarker(cityPath)
			if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
				t.Fatal(err)
			}
			body := "db=beads\nreason=flatten succeeded but full GC failed\ncreated_at=2026-09-27T00:00:00Z\nremote=" + tc.remote +
				"\nexpected_remote_head=\nexpected_remote_head_verified=0\ncompacted_from_head=abcdefgh01234567abcdefgh01234567\n" + tc.extra
			if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port)
			assertFlattenQuarantined(t, cityPath, out, err, flattenRetryRefused, "flatten_retry_check", "no marker_version")
			quarantine := flattenWindowQuarantineMarker(cityPath)
			for key, want := range map[string]string{
				"compacted_from_head": "abcdefgh01234567abcdefgh01234567", "remote": tc.remote, "created_at": "2026-09-27T00:00:00Z",
			} {
				if got := compactMarkerValue(t, quarantine, key); got != want {
					t.Fatalf("the quarantine should keep the old marker's %s %q, got %q", key, want, got)
				}
			}
			assertNoMarker(t, marker, out)
		})
	}
}

// Control state is never read from a marker's free text: a quarantine whose
// reason happens to be a word the script uses still blocks.
func TestCompactPinRealDoltQuarantineReasonIsNotAnInstruction(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	quarantine := flattenWindowQuarantineMarker(cityPath)
	if err := os.MkdirAll(filepath.Dir(quarantine), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"re-checked", "1:x"} {
		if err := os.WriteFile(quarantine, []byte("db=beads\nreason="+reason+"\ncreated_at=2026-09-27T00:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port)
		assertFlattenQuarantined(t, cityPath, out, err, reason, "reason", reason)
		if strings.Contains(out, "flatten proof:") {
			t.Fatalf("the database was flattened under a quarantine:\n%s", out)
		}
	}
}

// The branch is read after the content proof: a branch that leaves the flatten
// commit while the proof runs is seen.
func TestCompactPinRealDoltRetrySeesABranchMovedDuringItsProof(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
	base := compactMarkerValue(t, marker, "flatten_base")
	if err := os.Remove(filepath.Join(shimDir, "diffstat.done")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500",
		"GC_TEST_AT_DIFF_STAT_SQL="+rollBackSQL(base))
	if rc, readErr := os.ReadFile(filepath.Join(shimDir, "diffstat.done")); readErr != nil || strings.TrimSpace(string(rc)) != "0" {
		t.Fatalf("the branch was not moved during the proof (%q, %v):\n%s", rc, readErr, out)
	}
	assertFlattenQuarantined(t, cityPath, out, err, flattenRetryRefused, "flatten_retry_check", "is not on the branch")
	assertPinned(t, realDolt, port, flattenWindowQuarantineMarker(cityPath), "P")
}

// The branch is read again after everything that can wait, right before the pins
// go: a branch that moves after the proof keeps its pins and its marker, and the
// next run quarantines.
func TestCompactPinRealDoltBranchIsReadAgainBeforeThePinsGo(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
	base := compactMarkerValue(t, marker, "flatten_base")
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500",
		"GC_TEST_AFTER_ANCESTRY_SQL="+rollBackSQL(base))
	if rc, readErr := os.ReadFile(filepath.Join(shimDir, "ancestry.done")); readErr != nil || strings.TrimSpace(string(rc)) != "0" {
		t.Fatalf("the branch was not moved after the first read (%q, %v):\n%s", rc, readErr, out)
	}
	if err == nil || !strings.Contains(out, "re-proven") || !strings.Contains(out, "full GC not run") || strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("want a proof, then a refusal at the last branch read (err=%v):\n%s", err, out)
	}
	assertPinned(t, realDolt, port, marker, "P")
	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertFlattenQuarantined(t, cityPath, out, err, flattenRetryRefused, "flatten_retry_check", "is not on the branch")
	assertPinned(t, realDolt, port, flattenWindowQuarantineMarker(cityPath), "P")
}

// What a quarantine says about its pin is read when it is written: a tag that
// went since the marker was made is made again.
func TestCompactPinRealDoltQuarantinePinsAgainWhatLostItsTag(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
	base := compactMarkerValue(t, marker, "flatten_base")
	for tag := range pinTags(t, realDolt, port) {
		doltServerQueryForCompactTest(t, realDolt, port, "CALL DOLT_TAG('-d', '"+tag+"')")
	}
	doltServerQueryForCompactTest(t, realDolt, port, rollBackSQL(base))
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertFlattenQuarantined(t, cityPath, out, err, flattenRetryRefused, "flatten_retry_check", "is not on the branch")
	quarantine := flattenWindowQuarantineMarker(cityPath)
	assertPinned(t, realDolt, port, quarantine, "P")
	for _, tag := range strings.Fields(compactMarkerValue(t, quarantine, "pin_tags")) {
		if _, ok := pinTags(t, realDolt, port)[tag]; !ok {
			t.Fatalf("the marker names a tag %s that does not stand", tag)
		}
	}
}

// A run stopped between writing its pending-GC marker and lifting its
// in-progress marker has left its verdict: the next run finishes. An outcome
// line, or a marker of another run, still blocks.
func TestCompactPinRealDoltInProgressMarkerWithItsVerdictIsLifted(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	for _, tc := range []struct {
		name, token, extra string
		lifted             bool
	}{
		{"same_run", "", "", true},
		{"recorded_a_failure", "", "outcome=the branch could not be restored\n", false},
		{"another_run", "beads 12.1700000000", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
			token := tc.token
			if token == "" {
				token = compactMarkerValue(t, marker, "run_token")
			}
			inProgress := flattenWindowInProgressMarker(cityPath)
			if err := os.MkdirAll(filepath.Dir(inProgress), 0o755); err != nil {
				t.Fatal(err)
			}
			body := "db=beads\nreason=" + inProgressMarkerReason + "\ncreated_at=2026-12-20T00:00:00Z\nmarker_version=2\nrun_token=" + token + "\nmarker_end=" + token + "\n" + tc.extra
			if err := os.WriteFile(inProgress, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
			if tc.lifted {
				if err != nil {
					t.Fatalf("the next run should finish the job: %v\n%s", err, out)
				}
				assertReclaimed(t, realDolt, shimDir, port, "", out)
				assertNoMarker(t, inProgress, out)
				assertNoMarker(t, marker, out)
				return
			}
			if err == nil || strings.Contains(out, "running DOLT_GC --full") {
				t.Fatalf("the in-progress marker must block (err=%v):\n%s", err, out)
			}
			if _, err := os.Stat(inProgress); err != nil {
				t.Fatalf("the in-progress marker went: %v\n%s", err, out)
			}
			assertPinned(t, realDolt, port, marker, "P")
		})
	}
}

// The re-check repeats the comparison of the pre-flight head with the pre-reset
// head: a table a writer dropped on top of the checkpoint is invisible to the
// other one.
func TestCompactPinRealDoltRecheckSeesATableDroppedBeforeTheReset(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	doltServerQueryForCompactTest(t, realDolt, port,
		"CREATE TABLE notes (id int primary key); INSERT INTO notes VALUES (1); CALL DOLT_COMMIT('-Am', 'bd: notes');")
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=DROP TABLE notes; CALL DOLT_COMMIT('-Am', 'bd: drop notes');", "GC_TEST_FAIL_DIFF_SUMMARY=1")
	assertFlattenQuarantined(t, cityPath, out, err, flattenProbeFailed, "flatten_sequence_check", "proven")
	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertFlattenQuarantined(t, cityPath, out, err, flattenProbeFailed, "flatten_sequence_check", "proven")
	if !strings.Contains(out, "gone at the pre-reset head: notes") {
		t.Fatalf("the re-check should name the dropped table:\n%s", out)
	}
	assertPinned(t, realDolt, port, flattenWindowQuarantineMarker(cityPath), "P")
}

// A marker that lacks a line the push needs is not used: an empty value is an
// answer, a missing one is not.
func TestCompactPinRealDoltRetryRefusesAMarkerWithoutItsPushFields(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	cut := strings.Replace(string(data), "\nremote=\n", "\n", 1)
	if cut == string(data) {
		t.Fatalf("the marker has no empty remote line:\n%s", data)
	}
	if err := os.WriteFile(marker, []byte(cut), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertFlattenQuarantined(t, cityPath, out, err, flattenRetryRefused, "flatten_retry_check", "does not record remote")
	assertPinned(t, realDolt, port, flattenWindowQuarantineMarker(cityPath), "P")
}

// A quarantine whose sequence was proven and whose content proof failed as a
// probe is proven again from the recorded commits. The later delete and
// update would fail a comparison with the current head; the recorded pair
// still certifies.
func TestCompactPinRealDoltProbeFailureQuarantineIsRecheckedOnRecordedCommits(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	for _, probe := range []string{"GC_TEST_FAIL_DIFF_STAT=1", "GC_TEST_FAIL_DIFF_SUMMARY=1"} {
		t.Run(probe, func(t *testing.T) { recheckAfterProbeFailure(t, realDolt, probe) })
	}
}

func recheckAfterProbeFailure(t *testing.T, realDolt, probe string) {
	t.Helper()
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, probe)
	assertFlattenQuarantined(t, cityPath, out, err, flattenProbeFailed, "flatten_sequence_check", "proven")
	quarantine := flattenWindowQuarantineMarker(cityPath)
	pin := assertPinned(t, realDolt, port, quarantine, "P")
	doltServerQueryForCompactTest(t, realDolt, port,
		"DELETE FROM beads WHERE id = 1; UPDATE beads SET name = 'later' WHERE id = 2; CALL DOLT_COMMIT('-Am', 'bd: later work');")

	// The probe still fails: the marker and the pin stay.
	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, probe, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertFlattenQuarantined(t, cityPath, out, err, flattenProbeFailed, "flatten_sequence_check", "proven")
	assertPinned(t, realDolt, port, quarantine, "P")

	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err != nil {
		t.Fatalf("the re-check should clear the quarantine and reclaim: %v\n%s", err, out)
	}
	assertNoMarker(t, quarantine, out)
	assertNoMarker(t, flattenWindowPendingGCMarker(cityPath), out)
	assertReclaimed(t, realDolt, shimDir, port, pin, out)
	if rows := doltServerQueryForCompactTest(t, realDolt, port, "SELECT COUNT(*) FROM beads"); len(rows) != 1 || rows[0] != "2" {
		t.Fatalf("the later work should stand: %q", rows)
	}
}

// Any other v2 reason never clears itself, even once the current head holds
// the lost row again. The pin survives the quarantine and another caller's
// full GC; after an operator removes the marker, --gc-only drops the pin and
// reclaims.
func TestCompactPinRealDoltPinSurvivesAQuarantineUntilGCOnly(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port,
		"GC_TEST_INSIDE_FLATTEN_SQL=DELETE FROM beads WHERE id = 2;")
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check", "beads")
	quarantine := flattenWindowQuarantineMarker(cityPath)
	pin := assertPinned(t, realDolt, port, quarantine, "P")
	doltServerQueryForCompactTest(t, realDolt, port, "INSERT INTO beads VALUES (2, 'second'); CALL DOLT_COMMIT('-Am', 'bd: put back');")

	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnexplained, "flatten_content_check", "beads")
	doltServerQueryForCompactTest(t, realDolt, port, "CALL DOLT_GC('--full')")
	assertPinned(t, realDolt, port, quarantine, "P")
	if out, err := runGCOnly(t, shimDir, cityPath, dataDir, port); err == nil {
		t.Fatalf("--gc-only must refuse under a quarantine:\n%s", out)
	}
	assertPinned(t, realDolt, port, quarantine, "P")

	if err := os.Remove(quarantine); err != nil {
		t.Fatal(err)
	}
	out, err = runGCOnly(t, shimDir, cityPath, dataDir, port)
	if err != nil {
		t.Fatalf("--gc-only after a manual clear should reclaim: %v\n%s", err, out)
	}
	assertReclaimed(t, realDolt, shimDir, port, pin, out)
}

// An unproven sequence is pinned at the tag made right after the checkpoint.
func TestCompactPinRealDoltUnprovenSequenceKeepsTheCheckpointPin(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_HIDE_FLATTEN_HASHES=1")
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnproven, "flatten_sequence_check", "could not be parsed")
	// The checkpoint is the last commit the reflog shows before the reset.
	assertPinned(t, realDolt, port, flattenWindowQuarantineMarker(cityPath), "R")
}

// A writer commits on the checkpoint, its row is changed back before the reset,
// and no proof can be read: only that commit holds the row, and the quarantine
// holds the commit.
func TestCompactPinRealDoltUnprovenSequencePinsTheWritersCommit(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_HIDE_FLATTEN_HASHES=1",
		"GC_TEST_INSIDE_FLATTEN_SQL=UPDATE beads SET name = 'p' WHERE id = 2; CALL DOLT_COMMIT('-Am', 'bd: writer P'); UPDATE beads SET name = 'second' WHERE id = 2;")
	assertFlattenQuarantined(t, cityPath, out, err, flattenUnproven, "flatten_sequence_check", "could not be parsed")
	pin := assertPinned(t, realDolt, port, flattenWindowQuarantineMarker(cityPath), "R")
	doltServerQueryForCompactTest(t, realDolt, port, "CALL DOLT_GC('--full')")
	if got := strings.Join(doltServerQueryForCompactTest(t, realDolt, port, "SELECT name FROM beads AS OF '"+pin+"' WHERE id = 2"), "|"); !strings.Contains(got, "p") || strings.Contains(got, "second") {
		t.Fatalf("the writer's row is not readable at the pin %s after a full GC: %q", pin, got)
	}
}

// The authorization marker is written and its first read-back fails: the run
// stops, says nothing false about it, and the next run finishes.
func TestCompactPinRealDoltFailedReadBackOfAWrittenMarkerIsNotAVerdict(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Fatal(err)
	}
	shim := "#!/bin/sh\ncase \"$*\" in\n  *marker_end=*compact-pending-gc/beads)\n    if [ ! -f \"$GC_TEST_SHIM_DIR/awk.done\" ]; then : > \"$GC_TEST_SHIM_DIR/awk.done\"; exit 2; fi ;;\nesac\nexec " + awk + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "awk"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port)
	if _, statErr := os.Stat(filepath.Join(shimDir, "awk.done")); statErr != nil {
		t.Fatalf("the read-back was not failed, so this proves nothing: %v\n%s", statErr, out)
	}
	if err == nil || strings.Contains(out, "running DOLT_GC --full") {
		t.Fatalf("no full GC without a read-back (err=%v):\n%s", err, out)
	}
	marker := flattenWindowPendingGCMarker(cityPath)
	assertPinned(t, realDolt, port, marker, "P")
	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err != nil {
		t.Fatalf("the next run should finish: %v\n%s", err, out)
	}
	assertReclaimed(t, realDolt, shimDir, port, "", out)
	assertNoMarker(t, marker, out)
	assertNoMarker(t, flattenWindowInProgressMarker(cityPath), out)
}

// --gc-only refuses while a flatten waits for its re-proof.
func TestCompactPinRealDoltGCOnlyRefusesWhileAPendingMarkerStands(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
	out, err := runGCOnly(t, shimDir, cityPath, dataDir, port)
	if err == nil || strings.Contains(out, "running DOLT_GC --full") || !strings.Contains(out, "pending-GC marker") {
		t.Fatalf("--gc-only must refuse while a pending-GC marker stands (err=%v):\n%s", err, out)
	}
	assertPinned(t, realDolt, port, marker, "P")
}

// A full GC that fails after the pin was dropped pins the pre-reset head
// again and records it, so the retry can prove the flatten once more.
func TestCompactPinRealDoltFailedFullGCPinsAgain(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_FAIL_FULL_GC=1")
	if err == nil {
		t.Fatalf("a failed full GC must fail the run:\n%s", out)
	}
	marker := flattenWindowPendingGCMarker(cityPath)
	assertPinned(t, realDolt, port, marker, "P")
	created := compactMarkerValue(t, marker, "created_at")

	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_FAIL_FULL_GC=1", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err == nil {
		t.Fatalf("a failed retry must fail the run:\n%s", out)
	}
	pin := assertPinned(t, realDolt, port, marker, "P")
	if got := compactMarkerValue(t, marker, "created_at"); got != created {
		t.Fatalf("the rewritten marker's created_at moved from %s to %s", created, got)
	}

	out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err != nil {
		t.Fatalf("the second retry should reclaim: %v\n%s", err, out)
	}
	assertReclaimed(t, realDolt, shimDir, port, pin, out)
	assertNoMarker(t, marker, out)
}

// A full GC that finished while its answer was lost leaves the pre-reset head
// gone and the marker standing. The proof that authorized it compared two
// commits that cannot change, so the retry finishes the job; without that
// record the same state is refused.
func TestCompactPinRealDoltRetryAfterALostFullGCAnswer(t *testing.T) {
	realDolt := realDoltForFlattenWindow(t)
	for _, authorized := range []bool{true, false} {
		t.Run(fmt.Sprintf("authorized_%t", authorized), func(t *testing.T) {
			shimDir := flattenWindowShim(t, realDolt)
			cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
			out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_LOSE_FULL_GC_ANSWER=1")
			if err == nil {
				t.Fatalf("a lost full GC answer must fail the run:\n%s", out)
			}
			marker := flattenWindowPendingGCMarker(cityPath)
			if commitReadable(t, realDolt, port, compactMarkerValue(t, marker, "flatten_pre_reset_head_proven")) {
				t.Fatalf("the full GC did not run, so the test proves nothing:\n%s", out)
			}
			if got := compactMarkerValue(t, marker, "pin_basis"); got != "none" {
				t.Fatalf("pin_basis = %q, want none: there is nothing left to hold", got)
			}
			if !authorized {
				data, err := os.ReadFile(marker)
				if err != nil {
					t.Fatal(err)
				}
				var kept []string
				for _, line := range strings.Split(string(data), "\n") {
					if !strings.HasPrefix(line, "full_gc_authorized=") {
						kept = append(kept, line)
					}
				}
				if err := os.WriteFile(marker, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if authorized {
				// The server cannot be asked whether the head is gone: no GC, and
				// the quarantine keeps the authorization for the next run.
				out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_TEST_FAIL_GONE_PROBE=1", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
				assertFlattenQuarantined(t, cityPath, out, err, flattenProbeFailed, "flatten_retry_check", "refused")
			}
			out, err = runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
			if !authorized {
				assertFlattenQuarantined(t, cityPath, out, err, flattenProbeFailed, "flatten_retry_check", "refused")
				return
			}
			if err != nil || !strings.Contains(out, "already reclaimed") {
				t.Fatalf("the retry should finish the job (err=%v):\n%s", err, out)
			}
			assertNoMarker(t, marker, out)
			assertNoMarker(t, flattenWindowQuarantineMarker(cityPath), out)
		})
	}
}

// A marker directory that cannot be searched may hide a marker: no path reaches
// full GC, and the pins stay.
func TestCompactPinRealDoltUnreadableMarkerDirectoryBlocksFullGC(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can search any directory")
	}
	realDolt := realDoltForFlattenWindow(t)
	shimDir := flattenWindowShim(t, realDolt)
	cityPath, dataDir, port := setupFlattenWindowDB(t, realDolt)
	marker := deferredFlatten(t, realDolt, shimDir, cityPath, dataDir, port, "INSERT INTO beads VALUES (4, 'fourth');")
	for _, dir := range []string{filepath.Dir(marker), filepath.Dir(flattenWindowQuarantineMarker(cityPath))} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		gcOut, gcErr := runGCOnly(t, shimDir, cityPath, dataDir, port)
		out, err := runFlattenWindowCompact(t, realDolt, shimDir, cityPath, dataDir, port, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, run := range map[string]struct {
			out string
			err error
		}{"--gc-only": {gcOut, gcErr}, "scheduled": {out, err}} {
			if run.err == nil || strings.Contains(run.out, "running DOLT_GC --full") || !strings.Contains(run.out, "cannot be checked") {
				t.Fatalf("%s must refuse when it cannot look into %s (err=%v):\n%s", name, dir, run.err, run.out)
			}
		}
		assertPinned(t, realDolt, port, marker, "P")
	}
}

// Branch pushes, the backup-remote push, the watermark, the commit count and
// the owned-history probe neither carry nor read a pin. The pin here belongs
// to another run, so this run must also leave it alone and name it.
func TestCompactPinRealDoltIsNeverPushedNorCounted(t *testing.T) {
	c := newHistoryProtectionCity(t)
	if err := os.MkdirAll(c.dbDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	seedTeamHistory(t, c.dolt, c.dbDir(), 3)
	remotes := map[string]string{"origin": t.TempDir(), "backup": t.TempDir()}
	for name, dir := range remotes {
		runDoltForCompactTest(t, c.dolt, c.dbDir(), "remote", "add", name, "file://"+dir)
		runDoltForCompactTest(t, c.dolt, c.dbDir(), "push", "--set-upstream", name, "main")
	}
	if err := os.WriteFile(filepath.Join(c.dbDir(), ".compact-full-history"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c.start()
	const pin = "gc-compact-pin-beads-999-1700000000-k"
	c.sql("CALL DOLT_TAG('" + pin + "', 'HEAD~1')")
	c.addCommits(1000, historyProtectionThreshold)
	commits := c.commits()
	// A backup remote is pushed only when it already holds the compacted source.
	c.sql("CALL DOLT_PUSH('backup', 'main')")

	out := c.compact("GC_DOLT_COMPACT_ALLOW_FEDERATED=1", "GC_DOLT_COMPACT_REMOTE=origin")
	if !strings.Contains(out, fmt.Sprintf("commits=%d", commits)) || !strings.Contains(out, "pushed compacted main") {
		t.Fatalf("the run should count %d commits and push:\n%s", commits, out)
	}
	if !strings.Contains(out, pin) {
		t.Fatalf("the run should name the pin another run left:\n%s", out)
	}
	if got := c.cell("SELECT COUNT(*) FROM dolt_tags WHERE tag_name = '" + pin + "'"); got != "1" {
		t.Fatalf("another run's pin was removed (count %s):\n%s", got, out)
	}
	if got, want := c.tag(), c.rootCommit(); got != want {
		t.Fatalf("the watermark is %s, want the root %s", got, want)
	}
	remoteTags := func(dir string) string {
		parent := t.TempDir()
		runDoltForCompactTest(t, c.dolt, parent, "clone", "file://"+dir, "cloned")
		if head := doltHeadForCompactTest(t, c.dolt, filepath.Join(parent, "cloned")); head != c.head() {
			t.Fatalf("remote %s is at %s, want the compacted head %s", dir, head, c.head())
		}
		return runDoltForCompactTest(t, c.dolt, filepath.Join(parent, "cloned"), "tag")
	}
	for name, dir := range remotes {
		if tags := remoteTags(dir); strings.Contains(tags, "gc-compact") {
			t.Fatalf("a compactor tag reached remote %s:\n%s", name, tags)
		}
	}
	// The control: the same read shows a tag that was pushed.
	c.sql("CALL DOLT_PUSH('origin', '" + pin + "')")
	if tags := remoteTags(remotes["origin"]); !strings.Contains(tags, pin) {
		t.Fatalf("the clone read cannot see a pushed tag, so it proves nothing:\n%s", tags)
	}

	// The owned-history probe with the watermark gone and the pin standing.
	c.sql("CALL DOLT_TAG('-d', 'gc-compact-base')")
	if err := os.Remove(filepath.Join(c.dbDir(), ".compact-full-history")); err != nil {
		t.Fatal(err)
	}
	out = c.compact("GC_DOLT_COMPACT_ALLOW_FEDERATED=1", "GC_DOLT_COMPACT_REMOTE=origin")
	if !strings.Contains(out, "history already flattened by this compactor") {
		t.Fatalf("the owned-history probe should not depend on the pin:\n%s", out)
	}
}
