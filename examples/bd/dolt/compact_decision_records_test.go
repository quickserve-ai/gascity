package dolt_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// compactDecisionRecord is one line of the compactor's decision ledger
// (compact-decisions.jsonl beside the markers): one record per writer-race
// defer and per restore after a failed flatten (ga-xluyfg.1).
type compactDecisionRecord struct {
	TS                  string `json:"ts"`
	DB                  string `json:"db"`
	Kind                string `json:"kind"`
	Path                string `json:"path"`
	Outcome             string `json:"outcome"`
	PreflightHead       string `json:"preflight_head"`
	PreResetHeadSampled string `json:"pre_reset_head_sampled"`
	FlattenHead         string `json:"flatten_head"`
	FlattenCommitParsed *bool  `json:"flatten_commit_parsed"`
	CommittedRootCheck  string `json:"committed_root_check"`
	DriftTables         string `json:"drift_tables"`
}

// compactDeferPathMessages maps each defer path id to the log line only that
// path prints just before it defers. A record is checked against the run's
// own output, so a path id that names the wrong branch fails here.
var compactDeferPathMessages = map[string]string{
	"gain_drift_head_proven":  "— table value hash drift with row-count increase is concurrent-writer data",
	"mixed_drift_head_proven": "— mixed row-count gain+hash drift with same-count hash drift is concurrent-writer INSERT+UPDATE",
	"gain_drift_additive":     "gain+drift proven additive-only via DOLT_DIFF",
	"decrease_head_proven":    "row-count decrease is concurrent-writer DELETE",
	"same_count_additive":     "same-count table value hash drift proven additive-only via DOLT_DIFF",
	"reset_snapshot_match":    "matches the working set read at its reset",
	"db_hash_writer_race":     "pre_db_hash_HEAD=",
	"db_hash_gain_drift":      "— database value hash drift with row-count increase",
	"committed_root_confined": "committed-root drift confined to verified table(s)",
	"final_fence":             "writer race detected during flatten verification (snapshot_HEAD=",
}

// compactDecisionKeys is every field a decision record must carry.
var compactDecisionKeys = []string{
	"ts", "db", "kind", "path", "outcome", "preflight_head",
	"pre_reset_head_sampled", "flatten_head", "flatten_commit_parsed", "committed_root_check", "drift_tables",
}

func readCompactDecisionLines(t *testing.T, cityPath string) []string {
	t.Helper()
	data, err := os.ReadFile(compactDecisionLedgerPath(cityPath))
	if err != nil {
		t.Fatalf("read decision ledger: %v", err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// assertCompactDecisionKeys fails unless every ledger line is a JSON object
// carrying every decision field.
func assertCompactDecisionKeys(t *testing.T, cityPath string) {
	t.Helper()
	for _, line := range readCompactDecisionLines(t, cityPath) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("decision ledger line is not JSON: %v\n%s", err, line)
		}
		for _, k := range compactDecisionKeys {
			if _, ok := m[k]; !ok {
				t.Fatalf("decision record lacks %q:\n%s", k, line)
			}
		}
	}
}

// compactDecisionEventFields is every evidence field a decision event carries
// after its db, kind, path and outcome.
var compactDecisionEventFields = []string{
	" preflight_head=", " pre_reset_head_sampled=", " flatten_head=",
	" flatten_commit_parsed=", " committed_root_check=[", " drift_tables=[", " ts=",
}

func assertCompactDecisionEventFields(t *testing.T, event string) {
	t.Helper()
	for _, f := range compactDecisionEventFields {
		if !strings.Contains(event, f) {
			t.Fatalf("decision event lacks %q:\n%s", strings.TrimSpace(f), event)
		}
	}
}

// assertCompactEventMatchesRecord fails unless the event carries exactly the
// record's values, field by field.
func assertCompactEventMatchesRecord(t *testing.T, event string, r compactDecisionRecord) {
	t.Helper()
	parsed := false
	if r.FlattenCommitParsed != nil {
		parsed = *r.FlattenCommitParsed
	}
	want := fmt.Sprintf("gc event emit dolt.compact.%s --actor controller --message db=%s kind=%s path=%s outcome=%s preflight_head=%s pre_reset_head_sampled=%s flatten_head=%s flatten_commit_parsed=%t committed_root_check=[%s] drift_tables=[%s] ts=%s",
		r.Kind, r.DB, r.Kind, r.Path, r.Outcome, r.PreflightHead, r.PreResetHeadSampled, r.FlattenHead, parsed, r.CommittedRootCheck, r.DriftTables, r.TS)
	if event != want {
		t.Fatalf("decision event does not carry the record's values:\n got %s\nwant %s", event, want)
	}
}

// compactDecisionEvents is every decision event the run emitted.
func compactDecisionEvents(t *testing.T, fixture compactScriptFixture) []string {
	t.Helper()
	gcLog := readCompactGCLog(t, fixture)
	return append(compactGCLogLinesWithPrefix(gcLog, "gc event emit dolt.compact.defer "),
		compactGCLogLinesWithPrefix(gcLog, "gc event emit dolt.compact.restore ")...)
}

func compactDecisionLedgerPath(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-decisions.jsonl")
}

func readCompactDecisionRecords(t *testing.T, cityPath string) []compactDecisionRecord {
	t.Helper()
	f, err := os.Open(compactDecisionLedgerPath(cityPath))
	if err != nil {
		t.Fatalf("open decision ledger: %v", err)
	}
	defer func() { _ = f.Close() }()
	var records []compactDecisionRecord
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r compactDecisionRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("decision ledger line is not JSON: %v\n%s", err, sc.Text())
		}
		records = append(records, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read decision ledger: %v", err)
	}
	return records
}

// assertCompactDeferRecord checks the one record a writer-race defer leaves:
// kind defer, a known path whose own log line the run printed, the pending-GC
// marker reported written, the sampled pre-reset head labeled as sampled,
// and a matching dolt.compact.defer event.
func assertCompactDeferRecord(t *testing.T, fixture compactScriptFixture, out, wantPath string) {
	t.Helper()
	records := readCompactDecisionRecords(t, fixture.cityPath)
	if len(records) != 1 {
		t.Fatalf("a writer-race defer should leave exactly one decision record, got %d: %+v\n%s", len(records), records, out)
	}
	r := records[0]
	if r.Kind != "defer" || r.DB != "beads" || r.Outcome != "deferred" {
		t.Fatalf("defer record kind/db/outcome = %q/%q/%q, want defer/beads/deferred", r.Kind, r.DB, r.Outcome)
	}
	if r.Path != wantPath {
		t.Fatalf("defer record path = %q, want %q (the branch this fixture drives):\n%s", r.Path, wantPath, out)
	}
	msg, known := compactDeferPathMessages[r.Path]
	if !known {
		t.Fatalf("defer record path %q is not a known defer path", r.Path)
	}
	if !strings.Contains(out, msg) {
		t.Fatalf("defer record path %q, but the run did not print that path's line %q:\n%s", r.Path, msg, out)
	}
	assertCompactDecisionKeys(t, fixture.cityPath)
	if r.PreflightHead != "headcommit" {
		t.Fatalf("defer record preflight_head = %q, want the fixture's preflight head \"headcommit\"", r.PreflightHead)
	}
	if r.FlattenHead == "" || r.FlattenHead == "unknown" || r.PreResetHeadSampled == "" || r.CommittedRootCheck == "" {
		t.Fatalf("defer record lacks a flatten head, a sampled pre-reset head or a committed-root result: %+v", r)
	}
	events := compactDecisionEvents(t, fixture)
	if len(events) != 1 {
		t.Fatalf("a defer should emit exactly one decision event, got %d: %q", len(events), events)
	}
	wantEvent := "gc event emit dolt.compact.defer --actor controller --message db=beads kind=defer path=" + wantPath + " outcome=deferred preflight_head=headcommit "
	if !strings.HasPrefix(events[0], wantEvent) {
		t.Fatalf("defer event does not name the record:\n got %s\nwant prefix %s", events[0], wantEvent)
	}
	assertCompactDecisionEventFields(t, events[0])
	assertCompactEventMatchesRecord(t, events[0], r)
}

func assertCompactRestoreRecord(t *testing.T, fixture compactScriptFixture, wantOutcome string) {
	t.Helper()
	records := readCompactDecisionRecords(t, fixture.cityPath)
	if len(records) != 1 {
		t.Fatalf("a failed flatten should leave exactly one decision record, got %d: %+v", len(records), records)
	}
	r := records[0]
	if r.Kind != "restore" || r.Path != "flatten_failure" || r.Outcome != wantOutcome {
		t.Fatalf("restore record kind/path/outcome = %q/%q/%q, want restore/flatten_failure/%s", r.Kind, r.Path, r.Outcome, wantOutcome)
	}
	if r.CommittedRootCheck != "not run" {
		t.Fatalf("a restore runs before any proof; committed_root_check = %q, want \"not run\"", r.CommittedRootCheck)
	}
	assertCompactDecisionKeys(t, fixture.cityPath)
	if r.PreflightHead != "headcommit" || r.DriftTables != "" {
		t.Fatalf("restore record preflight_head/drift_tables = %q/%q, want \"headcommit\"/\"\"", r.PreflightHead, r.DriftTables)
	}
	events := compactDecisionEvents(t, fixture)
	want := "gc event emit dolt.compact.restore --actor controller --message db=beads kind=restore path=flatten_failure outcome=" + wantOutcome + " preflight_head=headcommit "
	if len(events) != 1 || !strings.HasPrefix(events[0], want) {
		t.Fatalf("want exactly one decision event, a restore with outcome %s; got %q", wantOutcome, events)
	}
	assertCompactDecisionEventFields(t, events[0])
	assertCompactEventMatchesRecord(t, events[0], r)
}

func TestCompactScriptRecordsFailedFlattenRestore(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	out, err := fixture.run(t, "commit_failure_after_reset", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err == nil {
		t.Fatalf("compact succeeded despite reset-success commit failure:\n%s", out)
	}
	assertCompactRestoreRecord(t, fixture, "soft-restored")
}

func TestCompactScriptRecordsRefusedRestore(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	out, err := fixture.run(t, "commit_failure_after_external_head_advance", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err == nil {
		t.Fatalf("compact succeeded despite commit failure after an external writer:\n%s", out)
	}
	assertCompactRestoreRecord(t, fixture, "refused")
}

// The record is evidence, never a gate: a ledger that cannot be written
// leaves the defer exactly as it was (exit 0, pending-GC marker, no GC) and
// says so on stderr.
func TestCompactScriptDeferStandsWhenDecisionRecordCannotBeWritten(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	ledger := compactDecisionLedgerPath(fixture.cityPath)
	if err := os.MkdirAll(ledger, 0o755); err != nil { // a directory where the file should be
		t.Fatalf("block ledger path: %v", err)
	}
	out, err := fixture.run(t, "writer_race_during_verify", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertCompactWriterRaceDeferredDecisionOnly(t, fixture, out, err, "deferring, will retry next run")
	if !strings.Contains(out, "decision record not written") || !strings.Contains(out, "is not a regular file") {
		t.Fatalf("a failed ledger write should say so on stderr:\n%s", out)
	}
}

// A flatten call that fails before its reset leaves HEAD where it was: the
// restore has nothing to move, and records that.
func TestCompactScriptRecordsAlreadyAtHeadRestore(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	out, err := fixture.run(t, "flatten_failure", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err == nil {
		t.Fatalf("compact succeeded despite a failed flatten:\n%s", out)
	}
	assertCompactRestoreRecord(t, fixture, "already-at-head")
}

// The ledger keeps its newest compact_decisions_max (2000) lines: a full
// ledger drops its oldest line for each new record, and stays whole JSON
// lines.
func TestCompactScriptDecisionLedgerIsCapped(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	ledger := compactDecisionLedgerPath(fixture.cityPath)
	if err := os.MkdirAll(filepath.Dir(ledger), 0o755); err != nil {
		t.Fatalf("mkdir ledger dir: %v", err)
	}
	var seed strings.Builder
	for i := 0; i < 2000; i++ {
		seed.WriteString(`{"ts":"seed","db":"beads","kind":"defer","path":"seed","outcome":"seed-` + strconv.Itoa(i) + `","preflight_head":"x","pre_reset_head_sampled":"x","flatten_head":"x","flatten_commit_parsed":false,"committed_root_check":"x","drift_tables":""}` + "\n")
	}
	if err := os.WriteFile(ledger, []byte(seed.String()), 0o644); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	out, err := fixture.run(t, "writer_race_during_verify", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertCompactWriterRaceDeferredDecisionOnly(t, fixture, out, err, "deferring, will retry next run")
	lines := readCompactDecisionLines(t, fixture.cityPath)
	if len(lines) != 2000 {
		t.Fatalf("a full ledger should stay at 2000 lines, got %d", len(lines))
	}
	if !strings.Contains(lines[0], `"outcome":"seed-1"`) {
		t.Fatalf("the oldest line should be dropped first; line 1 = %s", lines[0])
	}
	if !strings.Contains(lines[1999], `"kind":"defer"`) || strings.Contains(lines[1999], `"seed`) {
		t.Fatalf("the newest line should be this run's record; got %s", lines[1999])
	}
	assertCompactDecisionKeys(t, fixture.cityPath)
}

// The restore's own reset can fail, or report success without moving HEAD;
// each is recorded as what it is.
func TestCompactScriptRecordsFailedRestoreOutcomes(t *testing.T) {
	for mode, want := range map[string]string{
		"commit_failure_after_reset_restore_fails": "reset-failed",
		"commit_failure_after_reset_restore_noop":  "verify-failed",
	} {
		t.Run(want, func(t *testing.T) {
			fixture := newCompactScriptFixture(t)
			out, err := fixture.run(t, mode, "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
			if err == nil {
				t.Fatalf("compact succeeded despite a failed flatten and a failed restore:\n%s", out)
			}
			assertCompactRestoreRecord(t, fixture, want)
		})
	}
}

// A ledger whose last line lacks its newline (written by hand, or by anything
// but this writer) must not have the new record glued onto that line.
func TestCompactScriptDecisionLedgerKeepsLineBoundary(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	ledger := compactDecisionLedgerPath(fixture.cityPath)
	if err := os.MkdirAll(filepath.Dir(ledger), 0o755); err != nil {
		t.Fatalf("mkdir ledger dir: %v", err)
	}
	seed := `{"ts":"seed","db":"beads","kind":"defer","path":"seed","outcome":"seed","preflight_head":"x","pre_reset_head_sampled":"x","flatten_head":"x","flatten_commit_parsed":false,"committed_root_check":"x","drift_tables":""}`
	if err := os.WriteFile(ledger, []byte(seed), 0o644); err != nil { // no trailing newline
		t.Fatalf("seed ledger: %v", err)
	}
	out, err := fixture.run(t, "writer_race_during_verify", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertCompactWriterRaceDeferredDecisionOnly(t, fixture, out, err, "deferring, will retry next run")
	lines := readCompactDecisionLines(t, fixture.cityPath)
	if len(lines) != 2 || lines[0] != seed {
		t.Fatalf("want the seed line intact and the new record on its own line, got %d lines:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	assertCompactDecisionKeys(t, fixture.cityPath)
}

// seedCompactDecisionLock creates the ledger's lock directory as a writer that
// is still holding it, or was killed while holding it, would leave it. pid ""
// leaves no pid file.
func seedCompactDecisionLock(t *testing.T, cityPath, pid string) string {
	t.Helper()
	lock := compactDecisionLedgerPath(cityPath) + ".lock"
	if err := os.MkdirAll(lock, 0o755); err != nil {
		t.Fatalf("seed ledger lock: %v", err)
	}
	if pid != "" {
		if err := os.WriteFile(filepath.Join(lock, "pid"), []byte(pid+"\n"), 0o644); err != nil {
			t.Fatalf("seed ledger lock pid: %v", err)
		}
	}
	return lock
}

// A writer stopped by a catchable signal while it holds the ledger lock
// releases it on the way out, so later records are not blocked. The fake tail
// sends TERM to the writer that called it while the writer holds the lock.
func TestCompactScriptDecisionLedgerLockReleasedOnTerm(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	// The real tail is found by dropping this script's own directory from
	// the front of PATH, where the fixture puts it.
	writeExecutable(t, filepath.Join(fixture.binDir, "tail"), `#!/bin/sh
case "$*" in
  *compact-decisions.jsonl*) [ "$1" = "-n" ] && kill -TERM "$PPID" ;;
esac
self_dir=$(dirname "$0")
case "$PATH" in
  "$self_dir":*) PATH=${PATH#*:} ;;
  *) echo "fake tail: $self_dir is not first on PATH" >&2; exit 97 ;;
esac
exec tail "$@"
`)
	ledger := compactDecisionLedgerPath(fixture.cityPath)
	if err := os.MkdirAll(filepath.Dir(ledger), 0o755); err != nil {
		t.Fatalf("mkdir ledger dir: %v", err)
	}
	seed := `{"ts":"seed","db":"beads","kind":"defer","path":"seed","outcome":"seed","preflight_head":"x","pre_reset_head_sampled":"x","flatten_head":"x","flatten_commit_parsed":false,"committed_root_check":"x","drift_tables":""}`
	if err := os.WriteFile(ledger, []byte(seed+"\n"), 0o644); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	out, err := fixture.run(t, "writer_race_during_verify", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertCompactWriterRaceDeferredDecisionOnly(t, fixture, out, err, "deferring, will retry next run")
	if _, statErr := os.Stat(ledger + ".lock"); !os.IsNotExist(statErr) {
		t.Fatalf("a writer stopped by TERM must not leave its lock behind (stat err %v):\n%s", statErr, out)
	}
	if !strings.Contains(out, "stopped by a signal (status 143)") || !strings.Contains(out, "no lock is left") {
		t.Fatalf("the stopped write should be reported on stderr:\n%s", out)
	}
	if lines := readCompactDecisionLines(t, fixture.cityPath); len(lines) != 1 || lines[0] != seed {
		t.Fatalf("a stopped write must leave the ledger as it was; got %q", lines)
	}
}

// A lock whose recorded owner is not running was left by a killed writer: it
// is taken over, and the record is written.
func TestCompactScriptDecisionLedgerTakesOverADeadOwnersLock(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	// Above every system's pid limit (Linux at most 4194304, macOS 99999), so
	// kill -0 always reports no such process.
	const deadPID = "2147483646"
	lock := seedCompactDecisionLock(t, fixture.cityPath, deadPID)
	out, err := fixture.run(t, "writer_race_during_verify", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	assertCompactWriterRaceDeferredDecisionOnly(t, fixture, out, err, "deferring, will retry next run")
	if !strings.Contains(out, "was left by pid "+deadPID+", which is not running; taken over") {
		t.Fatalf("the takeover should be reported on stderr:\n%s", out)
	}
	if strings.Contains(out, "decision record not written") {
		t.Fatalf("a taken-over lock must not cost the record:\n%s", out)
	}
	if _, statErr := os.Stat(lock); !os.IsNotExist(statErr) {
		t.Fatalf("the writer should release the lock it took over (stat err %v)", statErr)
	}
	if lines := readCompactDecisionLines(t, fixture.cityPath); len(lines) != 1 {
		t.Fatalf("want this run's record as the only ledger line, got %d", len(lines))
	}
	assertCompactDecisionKeys(t, fixture.cityPath)
}

// A lock held by a running process, or with no readable owner, is never taken
// over: the writer waits, then gives up on the ledger line and says so, and
// the lock is left exactly as it was.
func TestCompactScriptDecisionLedgerLeavesALiveOrUnknownOwnersLock(t *testing.T) {
	for name, pid := range map[string]string{
		"running owner": strconv.Itoa(os.Getpid()),
		"no pid file":   "",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newCompactScriptFixture(t)
			lock := seedCompactDecisionLock(t, fixture.cityPath, pid)
			out, err := fixture.run(t, "writer_race_during_verify", "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
			assertCompactWriterRaceDeferredDecisionOnly(t, fixture, out, err, "deferring, will retry next run")
			if strings.Contains(out, "taken over") {
				t.Fatalf("a lock with a running or unknown owner must not be taken over:\n%s", out)
			}
			if !strings.Contains(out, "stayed held for 10s") {
				t.Fatalf("the skipped ledger line should be reported on stderr:\n%s", out)
			}
			got, readErr := os.ReadFile(filepath.Join(lock, "pid"))
			if pid == "" {
				if !os.IsNotExist(readErr) {
					t.Fatalf("the lock should be left as it was, with no pid file (read err %v, %q)", readErr, got)
				}
			} else if readErr != nil || strings.TrimSpace(string(got)) != pid {
				t.Fatalf("the lock should be left as it was, owner %s; got %q (err %v)", pid, got, readErr)
			}
			if _, statErr := os.Stat(compactDecisionLedgerPath(fixture.cityPath)); !os.IsNotExist(statErr) {
				t.Fatalf("no ledger should be written past a held lock (stat err %v)", statErr)
			}
		})
	}
}
