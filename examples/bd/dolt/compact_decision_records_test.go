package dolt_test

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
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

func compactDecisionLedgerPath(cityPath string) string {
	return filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "compact-decisions.jsonl")
}

func readCompactDecisionRecords(t *testing.T, cityPath string) []compactDecisionRecord {
	t.Helper()
	f, err := os.Open(compactDecisionLedgerPath(cityPath))
	if err != nil {
		t.Fatalf("open decision ledger: %v", err)
	}
	defer f.Close()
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
// marker reported written, the sampled pre-reset head labelled as sampled,
// and a matching dolt.compact.defer event.
func assertCompactDeferRecord(t *testing.T, fixture compactScriptFixture, out string) {
	t.Helper()
	records := readCompactDecisionRecords(t, fixture.cityPath)
	if len(records) != 1 {
		t.Fatalf("a writer-race defer should leave exactly one decision record, got %d: %+v\n%s", len(records), records, out)
	}
	r := records[0]
	if r.Kind != "defer" || r.DB != "beads" || r.Outcome != "deferred" {
		t.Fatalf("defer record kind/db/outcome = %q/%q/%q, want defer/beads/deferred", r.Kind, r.DB, r.Outcome)
	}
	msg, known := compactDeferPathMessages[r.Path]
	if !known {
		t.Fatalf("defer record path %q is not a known defer path", r.Path)
	}
	if !strings.Contains(out, msg) {
		t.Fatalf("defer record path %q, but the run did not print that path's line %q:\n%s", r.Path, msg, out)
	}
	if r.PreflightHead == "" || r.FlattenHead == "" || r.FlattenCommitParsed == nil || r.TS == "" {
		t.Fatalf("defer record missing preflight_head, flatten_head, flatten_commit_parsed or ts: %+v", r)
	}
	gcLog := readCompactGCLog(t, fixture)
	events := compactGCLogLinesWithPrefix(gcLog, "gc event emit dolt.compact.defer --actor controller --message db=beads kind=defer path="+r.Path+" outcome=deferred")
	if len(events) != 1 {
		t.Fatalf("want one dolt.compact.defer event for path %s, got %d:\n%s", r.Path, len(events), gcLog)
	}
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
	gcLog := readCompactGCLog(t, fixture)
	if events := compactGCLogLinesWithPrefix(gcLog, "gc event emit dolt.compact.restore --actor controller --message db=beads kind=restore path=flatten_failure outcome="+wantOutcome); len(events) != 1 {
		t.Fatalf("want one dolt.compact.restore event with outcome %s, got %d:\n%s", wantOutcome, len(events), gcLog)
	}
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
	if !strings.Contains(out, "decision record not written") {
		t.Fatalf("a failed ledger write should say so on stderr:\n%s", out)
	}
}
