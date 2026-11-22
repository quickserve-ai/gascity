//go:build unix

package dolt_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/orders"
)

// staleDBFilteredEnv scrubs the host's Gas City environment before a rendered
// formula shell runs. BEADS_ACTOR is named explicitly: it carries no GC_ prefix,
// so filteredEnv's prefix scrub misses it, and it is the identity a close runs
// under — a host that exports it (any gc session running this suite) would
// otherwise leak its own actor into a rendered-script run.
func staleDBFilteredEnv(keys ...string) []string {
	keys = append(keys,
		"GC_BEAD_ID",
		"GC_ESCALATE_SCRIPT",
		"GC_ESCALATE_SEARCH_PACKS",
		"GC_ESCALATION_RECIPIENT",
		"GC_SYSTEM_PACKS_DIR",
		"GC_MAINTENANCE_DONE_TARGET",
		"BEADS_ACTOR",
	)
	return filteredEnv(keys...)
}

func TestStaleDBFormulaRuntimeContract(t *testing.T) {
	root := repoRoot(t)
	f, err := formula.NewParser().ParseFile(filepath.Join(root, "formulas", "mol-dog-stale-db.toml"))
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}

	if len(f.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1 so shell state stays inside one formula step", len(f.Steps))
	}

	desc := f.Steps[0].Description
	for _, want := range []string{
		`set -euo pipefail`,
		`WORK_BEAD="${GC_BEAD_ID:-$(gc hook current --id-only)}"`,
		`TMP_DIR=$(mktemp -d`,
		`trap cleanup EXIT`,
		`drain_ack_once()`,
		`gc dolt-cleanup --json --probe > "$SCAN_FILE"`,
		`gc dolt-cleanup --json --probe --force --max-orphan-dbs "{{max_orphans_for_sql}}" > "$APPLY_FILE"`,
		`jq -r '.dropped.count // 0'`,
		`jq -r '[.dropped.skipped[]? | select(.reason == "invalid-identifier")] | length'`,
		`jq -r '[.force_blockers[]?] | length'`,
		`jq -r '.reaped.targets | length'`,
		`gc event emit mol-dog-stale-db.scan`,
		`gc event emit mol-dog-stale-db.drop`,
		`gc event emit mol-dog-stale-db.purge`,
		`gc event emit mol-dog-stale-db.reap`,
		`gc event emit mol-dog-stale-db.done`,
		`gc event emit mol-dog-stale-db.escalate`,
		`if [ "$APPLIED" -eq 1 ] && [ "$MISSED_PURGE_BYTES" -gt 0 ]; then`,
		`leaving work bead open`,
		`maintenance_notice "MAINTENANCE_WARN: $ORPHAN_TOTAL Dolt orphan(s) seen this scan`,
		`maintenance_notice "MAINTENANCE_DONE: stale-db - orphans: ${ORPHAN_TOTAL}, applied: ${APPLIED}, escalated: ${ESCALATED}"`,
		`escalated=${ESCALATED}`,
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("formula step missing %q", want)
		}
	}
	for _, bad := range []string{
		`/tmp/dolt-cleanup`,
		`gc nudge deacon`,
		`gc session nudge deacon`,
		`GC_BEAD_ID:-<work-bead>`,
		`GC_BEAD_ID:?`,
		`Dolt orphan(s) detected`,
		`GC_TRIGGER_`,
	} {
		if strings.Contains(desc, bad) {
			t.Errorf("formula step still contains retired or leaky pattern %q", bad)
		}
	}
}

func TestStaleDBFormulaRenderedShellIsStrictAndValid(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	for _, want := range []string{
		`set -euo pipefail`,
		`WORK_BEAD="${GC_BEAD_ID:-$(gc hook current --id-only)}"`,
		`if [ "$PROTECTED_NON_BASELINE" -ge "10" ]; then`,
		`protected_non_baseline: ((.summary.protected_total // 0) - (.summary.protected_by_kind["active-rig"] // 0))`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("rendered script missing %q", want)
		}
	}

	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n failed: %v\n%s", err, out)
	}
}

func TestStaleDBFormulaApplyErrorsLeaveWorkOpen(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":1,"failed":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`)
	writeTestFile(t, applyPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[{"name":"dolt_tmp","error":"drop failed"}]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":1}}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    case " $* " in
      *" --force "*) cat "$GC_TEST_APPLY_JSON" ;;
      *) cat "$GC_TEST_SCAN_JSON" ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_APPLY_JSON"),
		"GC_BEAD_ID=bead-1",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_APPLY_JSON="+applyPath,
	)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err == nil {
		t.Fatalf("rendered script exited successfully; want apply errors to fail before success close\nlog:\n%s\noutput:\n%s", log, out)
	}
	for _, want := range []string{
		staleDBReportWrite,
		"gc.dolt_cleanup.apply_report=apply (--force, refused)",
		"gc event emit mol-dog-stale-db.escalate",
		// A distinct call site/blocker-kind from the dry-run force-blocker
		// escalation; locks in that apply-path escalations dedup too.
		"--dedup mol-dog-stale-db:bead-1:apply-errors",
		"gc runtime drain-ack",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("command log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
	for _, forbidden := range []string{
		"gc event emit mol-dog-stale-db.drop",
		"gc event emit mol-dog-stale-db.purge",
		"gc event emit mol-dog-stale-db.reap",
		"gc event emit mol-dog-stale-db.done",
	} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("rendered script logged forbidden success path %q despite apply errors\nlog:\n%s\noutput:\n%s", forbidden, log, out)
		}
	}
	if strings.Contains(log, staleDBCloseWrite("bead-1")) {
		t.Fatalf("rendered script closed bead successfully despite apply errors\nlog:\n%s\noutput:\n%s", log, out)
	}
}

func TestStaleDBFormulaApplyCommandFailureAppendsApplyJSON(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":1,"failed":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`)
	writeTestFile(t, applyPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[{"name":"dolt_tmp","error":"drop failed"}]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":1},"errors":[{"stage":"drop","error":"drop failed"}]}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    case " $* " in
      *" --force "*)
        cat "$GC_TEST_APPLY_JSON"
        exit 42
        ;;
      *) cat "$GC_TEST_SCAN_JSON" ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_APPLY_JSON"),
		"GC_BEAD_ID=bead-1",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_APPLY_JSON="+applyPath,
	)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err == nil {
		t.Fatalf("rendered script exited successfully; want failed apply command to keep work open\nlog:\n%s\noutput:\n%s", log, out)
	}
	if !strings.Contains(log, "gc.dolt_cleanup.apply_report=apply (--force, failed)") {
		t.Fatalf("failed apply JSON was not appended to work bead\nlog:\n%s\noutput:\n%s", log, out)
	}
	if !strings.Contains(log, `"stage":"drop"`) {
		t.Fatalf("appended apply note missing JSON errors\nlog:\n%s\noutput:\n%s", log, out)
	}
	if strings.Contains(log, staleDBCloseWrite("bead-1")) {
		t.Fatalf("rendered script closed bead despite failed apply command\nlog:\n%s\noutput:\n%s", log, out)
	}
}

func TestStaleDBFormulaDryRunFailureAppendsScanJSON(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":1}}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    cat "$GC_TEST_SCAN_JSON"
    exit 42
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON"),
		"GC_BEAD_ID=bead-1",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
	)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err == nil {
		t.Fatalf("rendered script exited successfully; want dry-run failure to keep work open\nlog:\n%s\noutput:\n%s", log, out)
	}
	if !strings.Contains(log, staleDBReportWrite) {
		t.Fatalf("dry-run failure did not append scan JSON to work bead\nlog:\n%s\noutput:\n%s", log, out)
	}
	// The report is the stage title and timestamp, then the scan JSON verbatim
	// on the following lines, under the scan stage's own metadata key.
	if !strings.Contains(log, "gc.dolt_cleanup.scan_report=scan (dry-run failed) ") ||
		!strings.Contains(log, "\n"+`{"schema":"gc.dolt.cleanup.v1",`) || !strings.Contains(log, `"errors_total":1}}`) {
		t.Fatalf("dry-run failure report lost the scan JSON\nlog:\n%s\noutput:\n%s", log, out)
	}
	if strings.Contains(log, staleDBCloseWrite("bead-1")) {
		t.Fatalf("rendered script closed bead despite dry-run failure\nlog:\n%s\noutput:\n%s", log, out)
	}
}

func TestStaleDBFormulaCleanApplyClosesWorkAndUsesDBThreshold(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":20,"failed":[]},"purge":{"bytes_reclaimed":1000},"reaped":{"count":0,"targets":[{"pid":1},{"pid":2}]},"summary":{"bytes_freed_disk":1000,"bytes_freed_rss":200,"errors_total":0}}`)
	writeTestFile(t, applyPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":20,"failed":[]},"purge":{"bytes_reclaimed":1000},"reaped":{"count":2,"targets":[{"pid":1},{"pid":2}]},"summary":{"bytes_freed_disk":1000,"bytes_freed_rss":200,"errors_total":0}}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    echo "gc $*" >> "$GC_TEST_LOG"
    case " $* " in
      *" --force "*) cat "$GC_TEST_APPLY_JSON" ;;
      *) cat "$GC_TEST_SCAN_JSON" ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_APPLY_JSON"),
		"GC_BEAD_ID=bead-1",
		"GC_ALIAS=dog-alpha",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_APPLY_JSON="+applyPath,
	)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err != nil {
		t.Fatalf("rendered script failed: %v\nlog:\n%s\noutput:\n%s", err, log, out)
	}
	for _, want := range []string{
		"gc dolt-cleanup --json --probe --force --max-orphan-dbs 20",
		"gc event emit mol-dog-stale-db.done --message 1200 bytes freed; 0 errors",
		staleDBCloseWrite("bead-1"),
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("command log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
	if strings.Contains(log, "mol-dog-stale-db.escalate") {
		t.Fatalf("rendered script escalated at dropped.count == max_orphans_for_sql; want apply because threshold is >\nlog:\n%s\noutput:\n%s", log, out)
	}
}

// TestStaleDBFormulaCloseIsIndependentOfIdentityEnv pins that the close
// no longer depends on the session's identity env. It used to be `bd close
// --actor <chain>`, because bd fences a close on actor == assignee byte for
// byte and an unaliased pool dog claims under its session bead ID (the #5716
// shape). The close is now `gc bd close --reason` with no --actor: on a
// single-store city gc runs bd's close as the identity that claimed the wisp
// (the session's BEADS_ACTOR is that identity, and gc re-pins it for a close
// of the session's own claim), and for a relocated wisp gc serves the close in
// process, which refuses --actor. So every identity env below must produce the
// same close and none may smuggle an --actor back in.
func TestStaleDBFormulaCloseIsIndependentOfIdentityEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{
			name: "beads actor",
			env:  []string{"GC_ALIAS=", "BEADS_ACTOR=gc-dog7", "GC_SESSION_ID=gc-dog7", "GC_SESSION_NAME=dolt__dog-gc-dog7"},
			want: staleDBCloseWrite("bead-1"),
		},
		{
			name: "session id when beads actor absent",
			env:  []string{"GC_ALIAS=", "GC_SESSION_ID=gc-dog7", "GC_SESSION_NAME=dolt__dog-gc-dog7"},
			want: staleDBCloseWrite("bead-1"),
		},
		{
			name: "session name last",
			env:  []string{"GC_ALIAS=", "BEADS_ACTOR=", "GC_SESSION_NAME=dog-session-7"},
			want: staleDBCloseWrite("bead-1"),
		},
		{
			// The live pool-session shape (ga-n13msy, gm-5001gi): an unaliased
			// pool slot has BOTH GC_SESSION_ID and a stable GC_SESSION_NAME, and
			// the claim is stamped with the session ID. The close must still land.
			name: "pool session with distinct session id and name",
			env:  []string{"GC_ALIAS=", "BEADS_ACTOR=", "GC_SESSION_ID=dog-wisp-99", "GC_SESSION_NAME=dog-session-7"},
			want: staleDBCloseWrite("bead-1"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runStaleDBFormulaCloseActorCase(t, tc.env, tc.want)
		})
	}
}

func runStaleDBFormulaCloseActorCase(t *testing.T, identityEnv []string, wantClose string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":20,"failed":[]},"purge":{"bytes_reclaimed":1000},"reaped":{"count":0,"targets":[{"pid":1},{"pid":2}]},"summary":{"bytes_freed_disk":1000,"bytes_freed_rss":200,"errors_total":0}}`)
	writeTestFile(t, applyPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":20,"failed":[]},"purge":{"bytes_reclaimed":1000},"reaped":{"count":2,"targets":[{"pid":1},{"pid":2}]},"summary":{"bytes_freed_disk":1000,"bytes_freed_rss":200,"errors_total":0}}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    echo "gc $*" >> "$GC_TEST_LOG"
    case " $* " in
      *" --force "*) cat "$GC_TEST_APPLY_JSON" ;;
      *) cat "$GC_TEST_SCAN_JSON" ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_APPLY_JSON"),
		"GC_BEAD_ID=bead-1",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_APPLY_JSON="+applyPath,
	)
	cmd.Env = append(cmd.Env, identityEnv...)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err != nil {
		t.Fatalf("rendered script failed: %v\nlog:\n%s\noutput:\n%s", err, log, out)
	}
	for _, want := range []string{
		"gc dolt-cleanup --json --probe --force --max-orphan-dbs 20",
		"gc event emit mol-dog-stale-db.done --message 1200 bytes freed; 0 errors",
		wantClose,
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("command log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
	if strings.Contains(log, "--actor") {
		t.Fatalf("the close carries an --actor, which the in-process door refuses\nlog:\n%s\noutput:\n%s", log, out)
	}
	if strings.Contains(log, "mol-dog-stale-db.escalate") {
		t.Fatalf("rendered script escalated at dropped.count == max_orphans_for_sql; want apply because threshold is >\nlog:\n%s\noutput:\n%s", log, out)
	}
}

// TestStaleDBFormulaResolvesWorkBeadViaHookCurrentChain proves the formula
// runs in a real pool shell, where GC_BEAD_ID is not guaranteed: the bead-id
// chain must fall through to `gc hook current --id-only`, the back-channel
// stamped by `gc hook --claim`. Before this chain the formula required
// GC_BEAD_ID — an env var no session shell has ever received — so even a
// correctly claiming dog aborted at the WORK_BEAD guard (ga-2q2r0).
func TestStaleDBFormulaResolvesWorkBeadViaHookCurrentChain(t *testing.T) {
	log, out := runStaleDBFormulaViaHookCurrent(t)
	for _, want := range []string{
		"gc hook current --id-only",
		staleDBCloseWrite("bead-hook-1"),
		"gc runtime drain-ack",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("command log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
}

// Kills a bead-id chain that consults GC_TRIGGER_BEAD_ID: a shell that still
// carries a foreign id there (an older gc exported the frozen demand stamp)
// closes the bead its own claim names, never the foreign one
// (gastownhall/gascity#5738).
func TestStaleDBFormulaIgnoresForeignTriggerBeadID(t *testing.T) {
	log, out := runStaleDBFormulaViaHookCurrent(t, "GC_TRIGGER_BEAD_ID=bead-foreign")
	for _, want := range []string{
		"gc hook current --id-only",
		staleDBCloseWrite("bead-hook-1"),
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("command log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
	if strings.Contains(log, "bead-foreign") {
		t.Fatalf("command log names the foreign trigger id\nlog:\n%s\noutput:\n%s", log, out)
	}
}

// runStaleDBFormulaViaHookCurrent runs the rendered formula with GC_BEAD_ID
// unset, a fake gc whose `hook current --id-only` names bead-hook-1, and
// extraEnv appended, returning the command log and the combined output.
func runStaleDBFormulaViaHookCurrent(t *testing.T, extraEnv ...string) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":1,"failed":[]},"purge":{"bytes_reclaimed":100},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":100,"bytes_freed_rss":0,"errors_total":0}}`)
	writeTestFile(t, applyPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":1,"failed":[]},"purge":{"bytes_reclaimed":100},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":100,"bytes_freed_rss":0,"errors_total":0}}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "hook current")
    echo "gc $*" >> "$GC_TEST_LOG"
    echo "bead-hook-1"
    ;;
  "dolt-cleanup "*)
    echo "gc $*" >> "$GC_TEST_LOG"
    case " $* " in
      *" --force "*) cat "$GC_TEST_APPLY_JSON" ;;
      *) cat "$GC_TEST_SCAN_JSON" ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_APPLY_JSON"),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_APPLY_JSON="+applyPath,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err != nil {
		t.Fatalf("rendered script failed: %v\nlog:\n%s\noutput:\n%s", err, log, out)
	}
	return log, string(out)
}

// TestStaleDBFormulaFailsLoudlyWhenNoWorkBeadIDResolvable pins the chain's
// failure mode: a shell that cannot name its bead through any chain element
// must abort before touching Dolt, not run the cleanup and silently skip the
// close it owes.
func TestStaleDBFormulaFailsLoudlyWhenNoWorkBeadIDResolvable(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	writeTestFile(t, logPath, "")
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
echo "gc $*" >> "$GC_TEST_LOG"
case "${1:-} ${2:-}" in
  "hook current")
    echo "gc hook current: session has no current claim" >&2
    exit 1
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("PATH", "TMPDIR", "GC_TEST_LOG"),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
	)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err == nil {
		t.Fatalf("rendered script succeeded with no resolvable work bead id\nlog:\n%s\noutput:\n%s", log, out)
	}
	if strings.Contains(log, "dolt-cleanup") {
		t.Fatalf("script must abort before running cleanup when it cannot name its bead\nlog:\n%s\noutput:\n%s", log, out)
	}
}

func TestStaleDBFormulaPurgeOnlyScanApplies(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[]},"purge":{"bytes_reclaimed":4096},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":4096,"bytes_freed_rss":0,"errors_total":0}}`)
	writeTestFile(t, applyPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[]},"purge":{"bytes_reclaimed":4096},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":4096,"bytes_freed_rss":0,"errors_total":0}}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    echo "gc $*" >> "$GC_TEST_LOG"
    case " $* " in
      *" --force "*) cat "$GC_TEST_APPLY_JSON" ;;
      *) cat "$GC_TEST_SCAN_JSON" ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_APPLY_JSON"),
		"GC_BEAD_ID=bead-1",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_APPLY_JSON="+applyPath,
	)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err != nil {
		t.Fatalf("rendered script failed: %v\nlog:\n%s\noutput:\n%s", err, log, out)
	}
	for _, want := range []string{
		"gc dolt-cleanup --json --probe --force --max-orphan-dbs 20",
		"gc event emit mol-dog-stale-db.done --message 4096 bytes freed; 0 errors",
		staleDBCloseWrite("bead-1"),
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("command log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
	if strings.Contains(log, "mol-dog-stale-db.escalate") {
		t.Fatalf("rendered script escalated purge-only cleanup\nlog:\n%s\noutput:\n%s", log, out)
	}
}

func TestStaleDBFormulaPurgeOnlyApplySQLFailureLeavesWorkOpen(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	writeTestFile(t, scanPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[]},"purge":{"bytes_reclaimed":4096},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":4096,"bytes_freed_rss":0,"errors_total":0}}`)
	writeTestFile(t, applyPath, `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[]},"purge":{"ok":false,"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":2},"errors":[{"stage":"drop","error":"open dolt connection: refused"},{"stage":"purge","error":"open dolt connection: refused"}]}`)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    echo "gc $*" >> "$GC_TEST_LOG"
    case " $* " in
      *" --force "*)
        cat "$GC_TEST_APPLY_JSON"
        exit 42
        ;;
      *) cat "$GC_TEST_SCAN_JSON" ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    echo "gc $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  update|close)
    echo "bd $*" >> "$GC_TEST_LOG"
    ;;
  *)
    echo "unexpected bd command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_APPLY_JSON"),
		"GC_BEAD_ID=bead-1",
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_APPLY_JSON="+applyPath,
	)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	log := string(logData)
	if err == nil {
		t.Fatalf("rendered script exited successfully; want SQL-backed apply failure to keep work open\nlog:\n%s\noutput:\n%s", log, out)
	}
	for _, want := range []string{
		"gc dolt-cleanup --json --probe --force --max-orphan-dbs 20",
		staleDBReportWrite,
		"gc.dolt_cleanup.apply_report=apply (--force, failed)",
		`"stage":"purge"`,
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("command log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
	if strings.Contains(log, staleDBCloseWrite("bead-1")) {
		t.Fatalf("rendered script closed bead despite SQL-backed apply failure\nlog:\n%s\noutput:\n%s", log, out)
	}
}

func TestStaleDBFormulaExitZeroMaxOrphanRefusalLeavesWorkOpenWithoutSuccessEvents(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
		scanJSON:  `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":20,"failed":[]},"purge":{"bytes_reclaimed":4096},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":4096,"bytes_freed_rss":0,"errors_total":0}}`,
		applyJSON: `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":21,"failed":[]},"purge":{"ok":false,"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":1},"errors":[{"stage":"drop","kind":"max-orphan-refusal","error":"stale database threshold tripped"}]}`,
	})
	if err == nil {
		t.Fatalf("rendered script exited successfully; want exit-zero max-orphan refusal to keep work open\nlog:\n%s\noutput:\n%s", log, out)
	}
	for _, forbidden := range []string{
		"gc event emit mol-dog-stale-db.drop",
		"gc event emit mol-dog-stale-db.purge",
		"gc event emit mol-dog-stale-db.reap",
		staleDBCloseWrite("bead-1"),
	} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("exit-zero max-orphan refusal logged forbidden success path %q\nlog:\n%s\noutput:\n%s", forbidden, log, out)
		}
	}
	for _, want := range []string{
		staleDBReportWrite,
		"gc.dolt_cleanup.apply_report=apply (--force, refused)",
		"apply refused by max-orphan safety guard",
		"gc event emit mol-dog-stale-db.escalate",
		// Its own stream, apart from the apply errors that share this site.
		"--dedup mol-dog-stale-db:bead-1:apply-max-orphan-refusal\n",
		"gc runtime drain-ack",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("exit-zero max-orphan refusal log missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
}

func TestStaleDBFormulaDryRunForceBlockersLeaveWorkOpenBeforeApply(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
		scanJSON: staleDBForceBlockerScan,
		wantNote: "gc.dolt_cleanup.scan_report=scan (dry-run)",
		wantLog:  "force blocker",
	})
	if err == nil {
		t.Fatalf("rendered script exited successfully; want dry-run force blockers to keep work open\nlog:\n%s\noutput:\n%s", log, out)
	}
	for _, want := range []string{
		"gc event emit mol-dog-stale-db.escalate",
		"gc mail send human -s",
		// Dedup key must carry the blocker's own kind (not a static label) so a
		// *different* force blocker still alerts while repeats of this one are
		// suppressed; see pl-7etw2 (duplicate escalations ~7 minutes apart).
		"--dedup mol-dog-stale-db:bead-1:rig-protection",
		"gc runtime drain-ack",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("force-blocker path missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
		}
	}
	for _, forbidden := range []string{
		"gc dolt-cleanup --json --probe --force",
		"gc event emit mol-dog-stale-db.drop",
		"gc event emit mol-dog-stale-db.purge",
		"gc event emit mol-dog-stale-db.reap",
		"gc event emit mol-dog-stale-db.done",
		staleDBCloseWrite("bead-1"),
	} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("force-blocker path logged forbidden command %q\nlog:\n%s\noutput:\n%s", forbidden, log, out)
		}
	}
}

// staleDBForceBlockerScan is a dry-run report whose one force blocker sends
// the dry-run escalation and leaves the wisp open.
const staleDBForceBlockerScan = `{"schema":"gc.dolt.cleanup.v1","force_blockers":[{"kind":"rig-protection","name":"missing","error":"missing metadata"}],"dropped":{"count":1,"failed":[]},"purge":{"bytes_reclaimed":4096},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":4096,"bytes_freed_rss":0,"errors_total":0}}`

// staleDBForceBlockerSubject is the subject of the escalation
// staleDBForceBlockerScan sends.
const staleDBForceBlockerSubject = "ESCALATION: Dolt cleanup dry-run reported 0 error(s), 0 invalid stale database identifier(s), 1 force blocker(s)"

// staleDBOverThresholdScan is a dry-run report with more stale databases than
// max_orphans_for_sql: it sends the max-orphan escalation and closes the wisp.
const staleDBOverThresholdScan = `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":21,"failed":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`

// staleDBCoreEscalateScript is the core pack's escalate.sh, the hook a city
// can point GC_ESCALATE_SCRIPT at.
func staleDBCoreEscalateScript(t *testing.T) string {
	t.Helper()
	// repoRoot is examples/bd/dolt; the core pack lives three levels up.
	return filepath.Join(repoRoot(t), "..", "..", "..", "internal", "bootstrap", "packs", "core", "assets", "scripts", "escalate.sh")
}

// TestStaleDBFormulaDryRunEscalationKeyIsTheSortedSetOfConditions pins the
// dry-run escalation's dedup key to every condition the scan reports, sorted.
// The scan appends blockers in a fixed order, so a key read from the first one
// alone would suppress a kind found after it; scan errors and invalid
// identifiers are conditions of their own.
func TestStaleDBFormulaDryRunEscalationKeyIsTheSortedSetOfConditions(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	scan := func(blockers, skipped string, errs int) string {
		return fmt.Sprintf(`{"schema":"gc.dolt.cleanup.v1","force_blockers":[%s],"dropped":{"count":1,"failed":[],"skipped":[%s]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":%d}}`, blockers, skipped, errs)
	}
	const (
		legacyPort   = `{"kind":"legacy-fallback-port","error":"fell back to the legacy port"}`
		probeFailed  = `{"kind":"live-session-probe-failed","error":"probe timed out"}`
		rigA         = `{"kind":"rig-protection","name":"a","error":"missing metadata"}`
		rigB         = `{"kind":"rig-protection","name":"b","error":"missing metadata"}`
		invalidIdent = `{"name":"testdb_bad;drop","reason":"invalid-identifier"}`
	)
	for _, tc := range []struct {
		name     string
		scanJSON string
		wantKind string
	}{
		{"one blocker", scan(legacyPort, "", 0), "legacy-fallback-port"},
		{"a blocker found after the first", scan(legacyPort+","+probeFailed, "", 0), "legacy-fallback-port+live-session-probe-failed"},
		{"the same blockers reordered", scan(probeFailed+","+legacyPort, "", 0), "legacy-fallback-port+live-session-probe-failed"},
		{"one kind on two rigs", scan(rigA+","+rigB, "", 0), "rig-protection"},
		{"scan errors", scan("", "", 1), "scan-errors"},
		// The scan counts each invalid identifier as an error as well.
		{"invalid identifiers", scan("", invalidIdent, 1), "scan-errors+invalid-identifiers"},
		{"every condition", scan(rigA, invalidIdent, 1), "rig-protection+scan-errors+invalid-identifiers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{scanJSON: tc.scanJSON})
			if err == nil {
				t.Fatalf("rendered script exited successfully; want the dry-run escalation to keep work open\nlog:\n%s\noutput:\n%s", log, out)
			}
			if want := "--dedup mol-dog-stale-db:bead-1:" + tc.wantKind + "\n"; !strings.Contains(log, want) {
				t.Fatalf("dry-run escalation missing %q\nlog:\n%s\noutput:\n%s", want, log, out)
			}
		})
	}
}

// TestStaleDBFormulaMaxOrphanEscalationKeyOutlivesTheWisp runs two cron cycles
// over the orphan threshold. That branch closes its wisp, so each cycle runs a
// new one, and a key naming the wisp would never repeat: the human would get
// the same escalation every cycle.
func TestStaleDBFormulaMaxOrphanEscalationKeyOutlivesTheWisp(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	for _, wisp := range []string{"wisp-a", "wisp-b"} {
		log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{scanJSON: staleDBOverThresholdScan, beadID: wisp})
		if err != nil {
			t.Fatalf("%s: rendered script failed: %v\nlog:\n%s\noutput:\n%s", wisp, err, log, out)
		}
		for _, want := range []string{
			"gc mail send human -s ESCALATION: 21 stale Dolt databases exceed max_orphans_for_sql=20",
			"--dedup mol-dog-stale-db:max-orphan-threshold\n",
			staleDBCloseWrite(wisp),
		} {
			if !strings.Contains(log, want) {
				t.Fatalf("%s: command log missing %q\nlog:\n%s\noutput:\n%s", wisp, want, log, out)
			}
		}
	}
}

// TestStaleDBFormulaEscalateHookKeepsARepeatQuiet runs the same escalation
// twice through the core pack's escalate.sh, which keeps an incident quiet
// only when the escalation names one: the repeat must not be mailed again.
func TestStaleDBFormulaEscalateHookKeepsARepeatQuiet(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	for _, tc := range []struct {
		name     string
		scanJSON string
		wisps    []string
		incident string
	}{
		{"a re-run of the wisp a force blocker leaves open", staleDBForceBlockerScan, []string{"bead-1", "bead-1"}, "mol-dog-stale-db:bead-1:rig-protection"},
		{"two cron cycles over the orphan threshold", staleDBOverThresholdScan, []string{"wisp-a", "wisp-b"}, "mol-dog-stale-db:max-orphan-threshold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{
				"GC_ESCALATE_SCRIPT=" + staleDBCoreEscalateScript(t),
				"GC_ESCALATE_INCIDENT_DIR=" + t.TempDir(),
			}
			var transcript strings.Builder
			mails := 0
			lastOut := ""
			for _, wisp := range tc.wisps {
				log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{scanJSON: tc.scanJSON, beadID: wisp, env: env})
				fmt.Fprintf(&transcript, "run on %s (exit: %v)\nlog:\n%s\noutput:\n%s\n", wisp, err, log, out)
				mails += strings.Count(log, "gc mail send ")
				lastOut = string(out)
			}
			if mails != 1 {
				t.Fatalf("%d escalation mails over two runs, want 1\n%s", mails, transcript.String())
			}
			if want := "escalate: incident " + tc.incident + " unchanged since"; !strings.Contains(lastOut, want) {
				t.Fatalf("second run output missing %q\n%s", want, transcript.String())
			}
		})
	}
}

// TestStaleDBFormulaEscalateHookOverrides covers escalate.sh overrides. One
// written before incident keys refuses --incident-key as a usage error, so the
// escalation is sent to it again without the incident flags: it still
// arrives, undeduplicated, and the run says so in one line. One that takes the
// flags and fails to send is not sent the escalation again.
func TestStaleDBFormulaEscalateHookOverrides(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	const keyedCall = "CALL --subject --message --incident-key --fingerprint\n"
	for _, tc := range []struct {
		name    string
		refusal string
		deliver string
		// resent is whether the escalation is sent again without the flags.
		resent bool
	}{
		{"1.5.0 escalate.sh parser, exit 2", escalateRefusalV150, escalateDelivers, true},
		{"getopt parser naming the flag, exit 1", escalateRefusalGetopt, escalateDelivers, true},
		{"usage error naming no flag, exit 2", escalateRefusalUsage, escalateDelivers, true},
		{"takes the flags and fails to send", escalateSkipsUnknown, escalateSendFails, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script, overrideLog, env := writeEscalateOverride(t, tc.refusal, tc.deliver)

			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{scanJSON: staleDBForceBlockerScan, env: env})
			if err == nil {
				t.Fatalf("rendered script exited successfully; want the force blocker to keep work open\nlog:\n%s\noutput:\n%s", log, out)
			}
			wantCalls, wantWarnings := keyedCall, 0
			if tc.resent {
				wantCalls += "CALL --subject --message\nSENT " + staleDBForceBlockerSubject + "\n"
				wantWarnings = 1
			} else if !strings.Contains(string(out), "escalate: pager unreachable") {
				t.Fatalf("the override's error must reach the output\noutput:\n%s", out)
			}
			if got := readEscalateLog(t, overrideLog); got != wantCalls {
				t.Fatalf("override calls:\n%s\nwant:\n%s\noutput:\n%s", got, wantCalls, out)
			}
			if got := strings.Count(string(out), "predates incident keys"); got != wantWarnings {
				t.Fatalf("%d warnings that the override predates incident keys, want %d\noutput:\n%s", got, wantWarnings, out)
			}
			if tc.resent && !strings.Contains(string(out), script+" predates incident keys") {
				t.Fatalf("the warning must name the override\noutput:\n%s", out)
			}
			if strings.Contains(log, "gc mail send ") {
				t.Fatalf("an escalation the hook takes must not also be mailed directly\nlog:\n%s", log)
			}
		})
	}
}

// TestStaleDBFormulaNeverResendsThroughTheCoreEscalateScript: the core
// escalate.sh takes the incident flags, so its failure, even under the
// usage-error status, is a failed send and the escalation is not sent again
// without them.
func TestStaleDBFormulaNeverResendsThroughTheCoreEscalateScript(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	core, err := os.ReadFile(staleDBCoreEscalateScript(t))
	if err != nil {
		t.Fatalf("read core escalate.sh: %v", err)
	}
	// The formula finds the core hook among the city's system packs.
	packs := t.TempDir()
	scripts := filepath.Join(packs, "core", "assets", "scripts")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	writeTestFile(t, filepath.Join(scripts, "escalate.sh"), string(core), 0o755)

	log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
		scanJSON:     staleDBForceBlockerScan,
		failContains: "gc mail send ",
		failExit:     "2",
		env:          []string{"GC_SYSTEM_PACKS_DIR=" + packs, "GC_ESCALATE_INCIDENT_DIR=" + t.TempDir()},
	})
	if err == nil {
		t.Fatalf("rendered script exited successfully; want the force blocker to keep work open\nlog:\n%s\noutput:\n%s", log, out)
	}
	if got := strings.Count(log, "gc mail send "); got != 1 {
		t.Fatalf("%d mail sends, want the one failed keyed escalation\nlog:\n%s\noutput:\n%s", got, log, out)
	}
	if strings.Contains(string(out), "predates incident keys") {
		t.Fatalf("the core escalate.sh takes the incident flags\noutput:\n%s", out)
	}
}

// staleDBReportWrite is the logged prefix of bead-1's per-stage report write. The
// report rides the work bead's metadata through `gc bd update
// --set-metadata`, the shape gc serves in process when the order wisp lives in
// a relocated class store.
const staleDBReportWrite = "gc bd update bead-1 --set-metadata gc.dolt_cleanup."

// staleDBCloseWrite is the logged prefix of the successful close, `gc bd close
// --reason`: the one spelling that keeps the reason as the wisp's close reason
// both on a single-store city (bd's close_reason column) and where gc serves the
// wisp in process from a relocated class store.
func staleDBCloseWrite(bead string) string {
	return "gc bd close " + bead + " --reason Stale DB scan complete"
}

// staleDBOutcomeWrite is the logged outcome write the successful close follows.
func staleDBOutcomeWrite(bead string) string {
	return "gc bd update " + bead + " --set-metadata gc.outcome=pass"
}

// staleDBOutcomeWithdrawal is the logged write that takes the outcome back
// after a failed close, so the wisp left open carries no outcome.
func staleDBOutcomeWithdrawal(bead string) string {
	return "gc bd update " + bead + " --unset-metadata gc.outcome"
}

// TestStaleDBFormulaUsesOnlyShapesARelocatedWispAccepts pins the work-bead
// writes to the shapes both topologies take. On a city whose coordination
// classes live in their own store, the order wisp this formula works is held by
// that store: bare `bd` cannot see it (it reports the wisp missing), and gc
// serves `gc bd update` and `gc bd close --reason` in process but refuses
// `--append-notes` (the class store has no notes field) and `--actor`. On a
// single-store city a status-closed update would close the wisp with bd's
// close_reason column emptied, so the close must be the reasoned close and no
// update may carry a status.
func TestStaleDBFormulaUsesOnlyShapesARelocatedWispAccepts(t *testing.T) {
	script := renderStaleDBFormulaShell(t)
	updates, closes := 0, 0
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || !strings.Contains(line, `"$WORK_BEAD"`) {
			continue
		}
		if !strings.Contains(line, "bd ") {
			continue
		}
		switch {
		case strings.Contains(line, `gc bd update "$WORK_BEAD"`):
			updates++
		case strings.Contains(line, `gc bd close "$WORK_BEAD" --reason "`):
			closes++
		default:
			t.Errorf("work-bead write is neither `gc bd update` nor `gc bd close --reason`: %s", trimmed)
		}
		if strings.Count(line, "bd ") != strings.Count(line, "gc bd ") {
			t.Errorf("work-bead write runs bare bd, which cannot see a relocated wisp: %s", trimmed)
		}
		for _, refused := range []string{"--append-notes", "--notes", "--actor", "--force", "--status", " -s "} {
			if strings.Contains(line, refused) {
				t.Errorf("work-bead write uses %q, which one of the two topologies refuses or loses the close reason on: %s", refused, trimmed)
			}
		}
	}
	if updates < 2 || closes != 1 {
		t.Fatalf("found %d work-bead updates and %d closes; want the report and outcome updates and one reasoned close", updates, closes)
	}
}

// TestStaleDBFormulaRecordsTheOutcomeBeforeTheReasonedClose pins the success
// close end to end: the outcome is written first, so the wisp is never closed
// with no outcome, the close carries the scan summary as its reason, and only a
// failed close takes the outcome back (TestStaleDBFormulaSuccessPathFailuresDrainAck).
func TestStaleDBFormulaRecordsTheOutcomeBeforeTheReasonedClose(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
		scanJSON: `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[],"skipped":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`,
	})
	if err != nil {
		t.Fatalf("rendered script failed: %v\nlog:\n%s\noutput:\n%s", err, log, out)
	}
	outcome := strings.Index(log, staleDBOutcomeWrite("bead-1")+"\n")
	closeAt := strings.Index(log, "gc bd close bead-1 --reason Stale DB scan complete (orphans=0, applied=0, escalated=0)\n")
	if outcome < 0 || closeAt < 0 {
		t.Fatalf("command log is missing the outcome write (at %d) or the reasoned close (at %d)\nlog:\n%s\noutput:\n%s", outcome, closeAt, log, out)
	}
	if outcome > closeAt {
		t.Fatalf("the close ran before the outcome write\nlog:\n%s\noutput:\n%s", log, out)
	}
	if strings.Contains(log, staleDBOutcomeWithdrawal("bead-1")) {
		t.Fatalf("a close that succeeded took its outcome back\nlog:\n%s\noutput:\n%s", log, out)
	}
}

type staleDBFailureCase struct {
	scanJSON     string
	scanExit     string
	applyJSON    string
	applyExit    string
	failContains string
	// failExit is the status of the injected failure; empty means 70.
	failExit     string
	wantNote     string
	wantLog      string
	forbidLog    string
	forbidOutput string
	// beadID is the work bead the run claims; empty means bead-1.
	beadID string
	// env is appended after the scrubbed harness environment, so a case can
	// stand in for one runtime identity shape.
	env []string
	// dir is the cwd the rendered script starts in ("" = the test's own).
	dir string
}

func TestStaleDBFormulaFailurePathsDrainAck(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	applyScanJSON := `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":1,"failed":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`
	for _, tc := range []struct {
		name string
		spec staleDBFailureCase
		// wantDedup is the dedup key of the escalation mail the path sends.
		wantDedup string
	}{
		{
			name: "dry run command failure",
			spec: staleDBFailureCase{
				scanJSON: `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":1}}`,
				scanExit: "42",
				wantNote: "gc.dolt_cleanup.scan_report=scan (dry-run failed)",
			},
		},
		{
			name: "invalid scan JSON",
			spec: staleDBFailureCase{
				scanJSON: `{"schema":"wrong"}`,
				wantNote: "gc.dolt_cleanup.scan_report=scan (invalid JSON)",
			},
		},
		{
			name: "apply command failure",
			spec: staleDBFailureCase{
				scanJSON:  applyScanJSON,
				applyJSON: `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[{"name":"dolt_tmp","error":"drop failed"}]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":1},"errors":[{"stage":"drop","error":"drop failed"}]}`,
				applyExit: "42",
				wantNote:  "gc.dolt_cleanup.apply_report=apply (--force, failed)",
				wantLog:   "gc dolt cleanup --server-down-ok",
				forbidLog: "agent with --server-down-ok",
			},
			wantDedup: "mol-dog-stale-db:bead-1:apply-refused",
		},
		{
			name: "invalid apply JSON",
			spec: staleDBFailureCase{
				scanJSON:  applyScanJSON,
				applyJSON: `{"schema":"wrong"}`,
				wantNote:  "gc.dolt_cleanup.apply_report=apply (--force, invalid JSON)",
			},
		},
		{
			name: "apply misses dry-run reclaimable bytes",
			spec: staleDBFailureCase{
				scanJSON:     `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":1,"failed":[]},"purge":{"bytes_reclaimed":4096},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":4096,"bytes_freed_rss":0,"errors_total":0}}`,
				applyJSON:    `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":1,"failed":[]},"purge":{"ok":true,"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`,
				wantNote:     "gc.dolt_cleanup.apply_report=apply (--force)",
				wantLog:      "apply missed 4096 reclaimable bytes",
				forbidLog:    "apply reported",
				forbidOutput: "apply reported",
			},
		},
		{
			name: "invalid identifier skipped in scan",
			spec: staleDBFailureCase{
				scanJSON: `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[],"skipped":[{"name":"testdb_bad;drop","reason":"invalid-identifier"}]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`,
				wantNote: "gc.dolt_cleanup.scan_report=scan (dry-run)",
				wantLog:  "invalid stale database identifier",
			},
			wantDedup: "mol-dog-stale-db:bead-1:invalid-identifiers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out, err := runStaleDBFormulaFailureCase(t, tc.spec)
			if err == nil {
				t.Fatalf("rendered script exited successfully; want failure path to keep work open\nlog:\n%s\noutput:\n%s", log, out)
			}
			if tc.wantDedup != "" && !strings.Contains(log, "--dedup "+tc.wantDedup+"\n") {
				t.Fatalf("failure path did not escalate with dedup key %q\nlog:\n%s\noutput:\n%s", tc.wantDedup, log, out)
			}
			if !strings.Contains(log, "gc runtime drain-ack") {
				t.Fatalf("failure path did not drain-ack before exit\nlog:\n%s\noutput:\n%s", log, out)
			}
			if tc.spec.wantNote != "" && !strings.Contains(log, tc.spec.wantNote) {
				t.Fatalf("failure path did not append expected note %q\nlog:\n%s\noutput:\n%s", tc.spec.wantNote, log, out)
			}
			if tc.spec.wantLog != "" && !strings.Contains(log, tc.spec.wantLog) {
				t.Fatalf("failure path log missing %q\nlog:\n%s\noutput:\n%s", tc.spec.wantLog, log, out)
			}
			if tc.spec.forbidLog != "" && strings.Contains(log, tc.spec.forbidLog) {
				t.Fatalf("failure path log still contains unsupported copy %q\nlog:\n%s\noutput:\n%s", tc.spec.forbidLog, log, out)
			}
			if tc.spec.forbidOutput != "" && strings.Contains(string(out), tc.spec.forbidOutput) {
				t.Fatalf("failure path output still contains unsupported copy %q\nlog:\n%s\noutput:\n%s", tc.spec.forbidOutput, log, out)
			}
			if strings.Contains(log, staleDBCloseWrite("bead-1")) || strings.Contains(log, staleDBOutcomeWrite("bead-1")) {
				t.Fatalf("failure path recorded a pass outcome or closed bead despite non-zero outcome\nlog:\n%s\noutput:\n%s", log, out)
			}
		})
	}
}

func TestStaleDBFormulaSuccessPathFailuresDrainAck(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	cleanScan := `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[],"skipped":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`
	for _, tc := range []struct {
		name        string
		fail        string
		env         []string
		wantFailure bool
		forbid      string
		// then is a write that must follow the failed one.
		then string
		// wantLog lines must all be recorded after the injected failure, and
		// wantMail must appear on the escalation mail line itself.
		wantLog  []string
		wantMail string
	}{
		{
			name: "scan event failure",
			fail: "gc event emit mol-dog-stale-db.scan",
		},
		{
			name: "scan note failure",
			fail: staleDBReportWrite,
		},
		{
			name:        "outcome write failure",
			fail:        staleDBOutcomeWrite("bead-1"),
			wantFailure: true,
			forbid:      staleDBCloseWrite("bead-1"),
		},
		{
			// The terminal close is the one call whose failure is not
			// nonessential: the bead stays open behind a drained session and
			// the controller re-dispatches against it forever (we-m34w5). A
			// refusal must reach the operator on every channel the script's
			// other operator paths use — escalation mail carrying bd's own
			// refusal text, the escalate event, and the maintenance nudge —
			// before the fail-open exit, never as a bare non-zero status.
			name:        "close failure",
			fail:        staleDBCloseWrite("bead-1"),
			env:         []string{"GC_MAINTENANCE_DONE_TARGET=health"},
			wantFailure: true,
			then:        staleDBOutcomeWithdrawal("bead-1"),
			wantLog: []string{
				"gc mail send human -s ESCALATION: stale-db terminal close refused for bead-1 [HIGH] -m terminal close refused for bead-1: ",
				"gc event emit mol-dog-stale-db.escalate --message terminal close refused for bead-1: ",
				"gc session nudge health MAINTENANCE_ESCALATE: stale-db terminal close REFUSED for bead-1",
			},
			wantMail: `assignee is "dog-2", actor is "dog-1"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
				scanJSON:     cleanScan,
				failContains: tc.fail,
				env:          tc.env,
			})
			if tc.forbid != "" && strings.Contains(log, tc.forbid) {
				t.Fatalf("%q ran after the failed %q\nlog:\n%s\noutput:\n%s", tc.forbid, tc.fail, log, out)
			}
			if tc.wantFailure && err == nil {
				t.Fatalf("rendered script exited successfully; want %q failure to preserve non-zero status\nlog:\n%s\noutput:\n%s", tc.fail, log, out)
			}
			if !tc.wantFailure && err != nil {
				t.Fatalf("rendered script failed; want %q to be non-fatal\nlog:\n%s\noutput:\n%s", tc.fail, log, out)
			}
			if !strings.Contains(log, "gc runtime drain-ack") {
				t.Fatalf("%q path did not drain-ack\nlog:\n%s\noutput:\n%s", tc.fail, log, out)
			}
			if !strings.Contains(log, tc.fail) {
				t.Fatalf("command log missing injected failure %q\nlog:\n%s\noutput:\n%s", tc.fail, log, out)
			}
			if tc.then != "" && strings.Index(log, tc.then) < strings.Index(log, tc.fail) {
				t.Fatalf("%q did not follow the failed %q\nlog:\n%s\noutput:\n%s", tc.then, tc.fail, log, out)
			}
			for _, want := range tc.wantLog {
				if !strings.Contains(log, want) {
					t.Fatalf("%q path did not record %q\nlog:\n%s\noutput:\n%s", tc.fail, want, log, out)
				}
			}
			if tc.wantMail != "" {
				mail := staleDBLogLine(log, "gc mail send ")
				if !strings.Contains(mail, tc.wantMail) {
					t.Fatalf("%q path escalation mail does not carry bd's refusal %q\nmail: %q\nlog:\n%s\noutput:\n%s", tc.fail, tc.wantMail, mail, log, out)
				}
			}
			if !tc.wantFailure && !strings.Contains(log, staleDBCloseWrite("bead-1")) {
				t.Fatalf("%q path did not close work after nonessential failure\nlog:\n%s\noutput:\n%s", tc.fail, log, out)
			}
		})
	}
}

// TestStaleDBFormulaTerminalCloseRunsUnderTheClaimIdentity pins the identity
// the terminal close presents, read where it takes effect: the BEADS_ACTOR the
// close's `gc` ran under, which the fake gc records. bd's ownership guard
// compares the closer's actor with the assignee verbatim, and `gc hook --claim`
// records the assignee as GC_ALIAS, then the session bead id, then
// BEADS_ACTOR, GC_AGENT and GC_SESSION_NAME (hookClaimAssigneeIdentity in
// cmd/gc). The close is `gc bd close --reason` with no --actor, which the
// in-process close refuses, so the formula presents that identity in the
// close's environment. gc re-pins the actor to the session's own claim only
// for a wisp its guard read (closeActorForOwnClaim) and keeps an explicit
// BEADS_ACTOR otherwise, so the formula cannot leave the identity to gc. The
// pool row is the shipped dog — max_active_sessions with no namepool — with a
// blank GC_ALIAS, its session bead id in GC_SESSION_ID, and the slot name every
// occupant of that slot reuses in BEADS_ACTOR, GC_AGENT and GC_SESSION_NAME:
// presenting the slot name is exactly the refusal that re-dispatched a fresh
// dog every firing (we-m34w5).
func TestStaleDBFormulaTerminalCloseRunsUnderTheClaimIdentity(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}

	const (
		sessionID = "gcg-session-557fc1017792caa9a01355325b212416"
		slot      = "test-city--dog-1-pool"
		alias     = "test-city/dog"
	)
	cleanScan := `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[],"skipped":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`
	for _, tc := range []struct {
		name string
		env  []string
		// wantActor is the BEADS_ACTOR the close must run under.
		wantActor string
	}{
		{
			name:      "unaliased pool dog",
			env:       []string{"GC_ALIAS=", "GC_SESSION_ID=" + sessionID, "BEADS_ACTOR=" + slot, "GC_AGENT=" + slot, "GC_SESSION_NAME=" + slot},
			wantActor: sessionID,
		},
		{
			name:      "aliased session",
			env:       []string{"GC_ALIAS=" + alias, "GC_SESSION_ID=" + sessionID, "BEADS_ACTOR=" + alias, "GC_AGENT=" + alias, "GC_SESSION_NAME=test-city--dog"},
			wantActor: alias,
		},
		{
			name:      "no session bead id",
			env:       []string{"GC_ALIAS=", "GC_SESSION_ID=", "BEADS_ACTOR=" + slot, "GC_AGENT=" + slot},
			wantActor: slot,
		},
		{
			name:      "no identity at all",
			wantActor: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{scanJSON: cleanScan, env: tc.env})
			if err != nil {
				t.Fatalf("rendered script failed: %v\nlog:\n%s\noutput:\n%s", err, log, out)
			}
			closeLine := staleDBLogLine(log, "gc bd close ")
			if !strings.HasPrefix(closeLine, staleDBCloseWrite("bead-1")) {
				t.Fatalf("terminal close = %q, want prefix %q\nlog:\n%s\noutput:\n%s", closeLine, staleDBCloseWrite("bead-1"), log, out)
			}
			if strings.Contains(closeLine, "--actor") {
				t.Fatalf("terminal close %q presents an --actor\nlog:\n%s\noutput:\n%s", closeLine, log, out)
			}
			if strings.Contains(log, "\nbd close ") || strings.HasPrefix(log, "bd close ") {
				t.Fatalf("terminal close ran bare bd\nlog:\n%s\noutput:\n%s", log, out)
			}
			if got, want := staleDBLogLine(log, "close-env "), "close-env BEADS_ACTOR="+tc.wantActor; got != want {
				t.Fatalf("terminal close ran under %q, want %q\nlog:\n%s\noutput:\n%s", got, want, log, out)
			}
		})
	}
}

// TestStaleDBFormulaClosesFromStoreRootWhateverTheCwd pins ga-w8ptue's first
// defect: a dog that ran the script from a temp dir had its close
// find no store. The script now enters the first store root (rig root, then
// the city in gc's own order) that holds a .beads store, so every bd call runs
// in that store from any starting cwd, and the close is the work bead's.
func TestStaleDBFormulaClosesFromStoreRootWhateverTheCwd(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}
	newStore := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatalf("EvalSymlinks: %v", err)
		}
		return resolved
	}
	city := newStore(t)
	otherCity := newStore(t)
	rig := newStore(t)
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{name: "city path", env: []string{"GC_CITY_PATH=" + city}, want: city},
		{name: "rig root wins over the city", env: []string{"GC_RIG_ROOT=" + rig, "GC_CITY_PATH=" + city}, want: rig},
		{name: "empty rig root falls back to the city", env: []string{"GC_RIG_ROOT=", "GC_CITY_PATH=" + city}, want: city},
		{name: "GC_CITY outranks GC_CITY_PATH, as in gc", env: []string{"GC_CITY=" + otherCity, "GC_CITY_PATH=" + city}, want: otherCity},
		{name: "GC_CITY_ROOT as the last resort", env: []string{"GC_CITY_ROOT=" + city}, want: city},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The stores are shared across cases: start each with no close recorded.
			for _, store := range []string{city, otherCity, rig} {
				if err := os.Remove(filepath.Join(store, ".beads", "closed")); err != nil && !os.IsNotExist(err) {
					t.Fatalf("Remove: %v", err)
				}
			}
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
				scanJSON: staleDBCleanScan,
				dir:      t.TempDir(), // no .beads here: the dog's temp-dir cwd
				env:      append([]string{"GC_TEST_BD_NEEDS_STORE=1"}, tc.env...),
			})
			if err != nil {
				t.Fatalf("rendered script failed from a store-less cwd: %v\nlog:\n%s\noutput:\n%s", err, log, out)
			}
			if argv := staleDBLogLine(log, "bd-close-argv "); argv != "bd-close-argv [close] [bead-1] [--reason] [Stale DB scan complete (orphans=0, applied=0, escalated=0)]" {
				t.Fatalf("terminal close argv = %q, want exactly close bead-1 --reason <one argument>\nlog:\n%s", argv, log)
			}
			closed, err := os.ReadFile(filepath.Join(tc.want, ".beads", "closed"))
			if err != nil || string(closed) != "bead-1\n" {
				t.Fatalf("store %s recorded closed %q (err %v), want exactly bead-1\nlog:\n%s", tc.want, closed, err, log)
			}
			cwds := 0
			for _, line := range strings.Split(log, "\n") {
				if cwd, ok := strings.CutPrefix(line, "bd-cwd "); ok {
					cwds++
					if cwd != tc.want {
						t.Fatalf("a bd call ran in %q, want the store root %q\nlog:\n%s", cwd, tc.want, log)
					}
				}
			}
			if cwds < 2 {
				t.Fatalf("recorded %d bd working directories, want the note and the close at least\nlog:\n%s", cwds, log)
			}
		})
	}
}

// TestStaleDBFormulaStoreResolutionFailureIsNotAHumanRefusal pins ga-w8ptue's
// second defect: "no beads database found" is not an ownership refusal, so it
// must not reach the human escalation route as a HIGH "close refused". It
// still fails open (the bead stays open for the next firing), emits its own
// event, nudges the maintenance target, and mails the store-error route only
// when one is configured.
func TestStaleDBFormulaStoreResolutionFailureIsNotAHumanRefusal(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}
	for _, tc := range []struct {
		name     string
		env      []string
		wantMail string
	}{
		// No route: one plain infrastructure mail to the escalation recipient,
		// never a HIGH refusal (ga-w8ptue, ga-7ws7gu).
		{name: "no store-error route", env: nil, wantMail: "gc mail send human -s stale-db: terminal close could not reach a bead store for bead-1"},
		{name: "store-error route configured", env: []string{"GC_STORE_ERROR_RECIPIENT=woodhouse"}, wantMail: "gc mail send woodhouse -s stale-db: terminal close could not reach a bead store for bead-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No store root in the environment and none under the cwd.
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
				scanJSON: staleDBCleanScan,
				dir:      t.TempDir(),
				env:      append([]string{"GC_TEST_BD_NEEDS_STORE=1", "GC_MAINTENANCE_DONE_TARGET=health"}, tc.env...),
			})
			if err == nil {
				t.Fatalf("rendered script exited successfully; want the unclosed bead to fail open\nlog:\n%s\noutput:\n%s", log, out)
			}
			for _, forbidden := range []string{"gc mail send human -s ESCALATION", "[HIGH]", "mol-dog-stale-db.escalate"} {
				if strings.Contains(log, forbidden) {
					t.Fatalf("store-resolution failure took the refusal path (%q)\nlog:\n%s\noutput:\n%s", forbidden, log, out)
				}
			}
			for _, want := range []string{
				"gc bd update bead-1 --set-metadata gc.outcome=pass",
				"gc event emit mol-dog-stale-db.store-unresolved --message terminal close for bead-1 could not reach a bead store from ",
				"gc session nudge health MAINTENANCE_WARN: stale-db terminal close for bead-1 could not reach a bead store",
				"gc runtime drain-ack",
			} {
				if !strings.Contains(log, want) {
					t.Fatalf("store-resolution failure did not record %q\nlog:\n%s\noutput:\n%s", want, log, out)
				}
			}
			mail := staleDBLogLine(log, "gc mail send ")
			if !strings.HasPrefix(mail, tc.wantMail) || strings.Count(log, "gc mail send ") != 1 {
				t.Fatalf("store-error mail = %q (%d mail lines), want exactly one with prefix %q\nlog:\n%s", mail, strings.Count(log, "gc mail send "), tc.wantMail, log)
			}
		})
	}
}

// TestStaleDBFormulaUnusableStoreRootStopsBeforeAnyWork pins the review fix
// on #363: a store root the session names but that holds no store (missing,
// a file, a rig root with no .beads of its own) stops the run as
// store-unresolved before the scan, the notes or the close, with no fallback
// to another store or the cwd, and never on the human route.
func TestStaleDBFormulaUnusableStoreRootStopsBeforeAnyWork(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}
	city := t.TempDir()
	if err := os.Mkdir(filepath.Join(city, ".beads"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	bareRig := filepath.Join(city, "rigs", "bare") // under a real store, so bd could walk up into it
	if err := os.MkdirAll(bareRig, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// The starting cwd holds a store too: a fallback to the cwd would be caught.
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, ".beads"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{name: "city path names a missing directory", env: []string{"GC_CITY_PATH=/nonexistent/gc-city"}},
		{name: "city path names a file", env: []string{"GC_CITY_PATH=" + staleDBRegularFile(t)}},
		{name: "rig root without its own store", env: []string{"GC_RIG_ROOT=" + bareRig, "GC_CITY_PATH=" + city}},
		{name: "store-error route configured", env: []string{"GC_CITY_PATH=/nonexistent/gc-city", "GC_STORE_ERROR_RECIPIENT=woodhouse"}},
		// gc would resolve a NAME through its registry, maybe to another city: stop, never guess
		{name: "a city name in GC_CITY ahead of a valid city path", env: []string{"GC_CITY=mycity", "GC_CITY_PATH=" + city}},
		{name: "a relative city path", env: []string{"GC_CITY_PATH=."}},
		{name: "a relative rig root", env: []string{"GC_RIG_ROOT=rigs/bare", "GC_CITY_PATH=" + city}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
				scanJSON: staleDBCleanScan,
				dir:      cwd,
				env:      append([]string{"GC_TEST_BD_NEEDS_STORE=1", "GC_MAINTENANCE_DONE_TARGET=health"}, tc.env...),
			})
			if err == nil {
				t.Fatalf("rendered script exited successfully; want a stop before any work\nlog:\n%s\noutput:\n%s", log, out)
			}
			for _, forbidden := range []string{"bd ", "bd-cwd", "gc dolt-cleanup", "gc mail send human -s ESCALATION", "[HIGH]", "mol-dog-stale-db.escalate"} {
				if strings.Contains(log, forbidden) {
					t.Fatalf("an unusable store root still reached %q\nlog:\n%s\noutput:\n%s", forbidden, log, out)
				}
			}
			for _, want := range []string{
				"gc event emit mol-dog-stale-db.store-unresolved --message ",
				"gc session nudge health MAINTENANCE_WARN: stale-db ",
				"gc runtime drain-ack",
			} {
				if !strings.Contains(log, want) {
					t.Fatalf("an unusable store root did not record %q\nlog:\n%s\noutput:\n%s", want, log, out)
				}
			}
			// With a store-error route the notice goes there; with none, one
			// plain infrastructure mail goes to the escalation recipient
			// (ga-w8ptue: an unread event alone reaches nobody).
			mail := staleDBLogLine(log, "gc mail send ")
			wantMail := "gc mail send human -s stale-db: "
			if strings.Contains(strings.Join(tc.env, " "), "GC_STORE_ERROR_RECIPIENT=") {
				wantMail = "gc mail send woodhouse -s stale-db: "
			}
			if !strings.HasPrefix(mail, wantMail) || strings.Count(log, "gc mail send ") != 1 {
				t.Fatalf("store-error mail = %q (%d mail lines), want exactly one starting %q\nlog:\n%s", mail, strings.Count(log, "gc mail send "), wantMail, log)
			}
			if !strings.HasPrefix(mail, "gc mail send woodhouse") && !strings.Contains(mail, "an infrastructure failure, sent here because no store-error route") {
				t.Fatalf("fallback mail does not say why it came to the escalation recipient: %q", mail)
			}
		})
	}
}

// TestStaleDBFormulaUnreachableStoreAtCloseIsNotAHumanRefusal: the store was
// found, but bd could not open or reach it at the close (texts seen live on
// 2026-11-18). That is not an ownership refusal, so it takes the non-human
// route; a real refusal still goes to human as HIGH.
func TestStaleDBFormulaUnreachableStoreAtCloseIsNotAHumanRefusal(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}
	city := t.TempDir()
	if err := os.Mkdir(filepath.Join(city, ".beads"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	for _, tc := range []struct {
		name  string
		err   string
		human bool
	}{
		{name: "circuit breaker open", err: "Error: failed to open database: dolt circuit breaker is open: server appears down, failing fast (cooldown 5s)"},
		{name: "server unreachable", err: "Error: failed to open database: Dolt server unreachable at 100.122.207.22:3307: dial tcp 100.122.207.22:3307: i/o timeout"},
		{name: "connection refused", err: "Error: dial tcp 127.0.0.1:51361: connect: connection refused"},
		{name: "connection lost mid-close", err: "Error: close bead-1: driver: bad connection"},
		{name: "connection reset", err: "Error: read tcp 127.0.0.1:53110->127.0.0.1:51361: read: connection reset by peer"},
		{name: "an ownership refusal still reaches human", err: `Error: cannot close bead-1: assignee is "dog-2", actor is "dog-1"; reclaim or use --force to override`, human: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
				scanJSON: staleDBCleanScan,
				dir:      t.TempDir(),
				env:      []string{"GC_TEST_BD_NEEDS_STORE=1", "GC_TEST_BD_CLOSE_ERR=" + tc.err, "GC_CITY_PATH=" + city},
			})
			if err == nil {
				t.Fatalf("rendered script exited successfully; want the unclosed bead to fail open\nlog:\n%s\noutput:\n%s", log, out)
			}
			if !strings.Contains(log, "gc runtime drain-ack") {
				t.Fatalf("no drain-ack\nlog:\n%s", log)
			}
			tookHuman := strings.Contains(log, "gc mail send human -s ESCALATION: stale-db terminal close refused for bead-1 [HIGH]")
			tookStore := strings.Contains(log, "gc event emit mol-dog-stale-db.store-unresolved --message terminal close for bead-1 could not reach a bead store")
			if tookHuman != tc.human || tookStore == tc.human {
				t.Fatalf("human route %v, store-unresolved route %v; want human=%v\nlog:\n%s\noutput:\n%s", tookHuman, tookStore, tc.human, log, out)
			}
		})
	}
}

// TestStaleDBFormulaTerminalCloseRoutesByRefusalText pins ga-7ws7gu: only an
// authority refusal of the terminal close (bd's ownership guard, or the pinned
// flag) reaches the human route as HIGH, and it wins over an availability text
// printed in the same output. Every other failure takes the platform route as
// close-failed, with no advice to close the bead by hand. The texts are bd's
// own at 1.3.1-fleet.20261005.1 (internal/validation/issue.go,
// cmd/bd/close_direct.go).
func TestStaleDBFormulaTerminalCloseRoutesByRefusalText(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not found: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not found: %v", err)
	}
	city := t.TempDir()
	if err := os.Mkdir(filepath.Join(city, ".beads"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	const (
		human       = "human"
		store       = "store-unresolved"
		closeFailed = "close-failed"
	)
	for _, tc := range []struct {
		name  string
		err   string
		route string
	}{
		{name: "ownership refusal", err: `Error: cannot close bead-1: assignee is "dog-2", actor is "dog-1"; reclaim or use --force to override`, route: human},
		{name: "pinned refusal", err: "Error: cannot modify pinned issue bead-1 (use --force to override)", route: human},
		{name: "refusal beside an availability text", err: "warning: driver: bad connection (retried)\nError: cannot close bead-1: assignee is \"dog-2\", actor is \"dog-1\"; reclaim or use --force to override", route: human},
		{name: "store unreachable", err: "Error: dial tcp 127.0.0.1:51361: connect: connection refused", route: store},
		{name: "gate refusal", err: "Error: cannot close bead-1: gate condition not satisfied: expires in 4m59s (use --force to override)", route: closeFailed},
		{name: "blank error text", err: " ", route: closeFailed},
		{name: "no error text at all", err: "", route: closeFailed},
		{name: "template", err: "Error: cannot modify template bead-1: templates are read-only; use 'bd mol pour' to create a work item", route: closeFailed},
		{name: "unknown failure", err: "Error: something nobody anticipated", route: closeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closeErr := "GC_TEST_BD_CLOSE_ERR=" + tc.err
			if tc.err == "" {
				closeErr = "GC_TEST_BD_CLOSE_SILENT=1" // fail with zero bytes of output
			}
			log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
				scanJSON: staleDBCleanScan,
				dir:      t.TempDir(),
				env: []string{
					"GC_TEST_BD_NEEDS_STORE=1", closeErr, "GC_CITY_PATH=" + city,
					"GC_STORE_ERROR_RECIPIENT=platform-seat", "GC_MAINTENANCE_DONE_TARGET=health",
				},
			})
			if tc.err == "" && !strings.Contains(log, "failed, not an ownership refusal: no error text") {
				t.Fatalf("a silent close failure did not say so\nlog:\n%s", log)
			}
			if err == nil {
				t.Fatalf("rendered script exited successfully; want the unclosed bead to fail open\nlog:\n%s\noutput:\n%s", log, out)
			}
			if !strings.Contains(log, "gc runtime drain-ack") {
				t.Fatalf("no drain-ack\nlog:\n%s", log)
			}
			got := map[string]bool{
				human:       strings.Contains(log, "gc mail send human -s ESCALATION: stale-db terminal close refused for bead-1 [HIGH]"),
				store:       strings.Contains(log, "gc event emit mol-dog-stale-db.store-unresolved --message terminal close for bead-1 could not reach a bead store"),
				closeFailed: strings.Contains(log, "gc event emit mol-dog-stale-db.close-failed --message terminal close for bead-1 failed, not an ownership refusal: "),
			}
			for route, took := range got {
				if took != (route == tc.route) {
					t.Fatalf("routes taken %v; want only %q\nlog:\n%s\noutput:\n%s", got, tc.route, log, out)
				}
			}
			if tc.route == human {
				return
			}
			for _, forbidden := range []string{"[HIGH]", "mol-dog-stale-db.escalate", "--actor <assignee>"} {
				if strings.Contains(log, forbidden) {
					t.Fatalf("non-refusal close failure carried %q\nlog:\n%s", forbidden, log)
				}
			}
			if tc.route == closeFailed {
				for _, want := range []string{
					"gc mail send platform-seat -s stale-db: terminal close failed for bead-1",
					"gc session nudge health MAINTENANCE_WARN: stale-db terminal close for bead-1 failed, not an ownership refusal",
				} {
					if !strings.Contains(log, want) {
						t.Fatalf("close-failed route did not record %q\nlog:\n%s", want, log)
					}
				}
			}
		})
	}
	// With no store-error route, close-failed still tells someone: one plain
	// infrastructure mail to the escalation recipient, not a HIGH refusal.
	t.Run("close-failed with no store-error route", func(t *testing.T) {
		log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
			scanJSON: staleDBCleanScan,
			dir:      t.TempDir(),
			env: []string{
				"GC_TEST_BD_NEEDS_STORE=1", "GC_TEST_BD_CLOSE_ERR=Error: something nobody anticipated",
				"GC_CITY_PATH=" + city, "GC_ESCALATION_RECIPIENT=ops",
			},
		})
		if err == nil {
			t.Fatalf("rendered script exited successfully; want fail open\nlog:\n%s\noutput:\n%s", log, out)
		}
		mail := staleDBLogLine(log, "gc mail send ")
		if !strings.HasPrefix(mail, "gc mail send ops -s stale-db: terminal close failed for bead-1") ||
			!strings.Contains(mail, "an infrastructure failure, sent here because no store-error route") ||
			strings.Count(log, "gc mail send ") != 1 || strings.Contains(log, "[HIGH]") {
			t.Fatalf("no-route close-failed mail = %q; want one plain infrastructure mail to ops\nlog:\n%s", mail, log)
		}
	})
	// A notice that stalls (a store open, a recipient wake) is abandoned at
	// its bound, so the run still drain-acks and fails open (Astra's finding
	// on #370). Without the bound this case waits out the fake's 60 s sleep.
	t.Run("a stalled notice cannot hold the drain-ack", func(t *testing.T) {
		start := time.Now()
		log, out, err := runStaleDBFormulaFailureCase(t, staleDBFailureCase{
			scanJSON: staleDBCleanScan,
			dir:      t.TempDir(),
			env: []string{
				"GC_TEST_BD_NEEDS_STORE=1", "GC_TEST_BD_CLOSE_ERR=Error: something nobody anticipated",
				"GC_CITY_PATH=" + city, "GC_MAINTENANCE_DONE_TARGET=health",
				"GC_TEST_HANG_NOTICES=1", "GC_STALE_DB_NOTICE_TIMEOUT_SECS=1",
			},
		})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("rendered script exited successfully; want fail open\nlog:\n%s\noutput:\n%s", log, out)
		}
		// Three stalls (the completion nudge, the mail, the warning nudge) at a
		// 1 s bound plus the 2 s TERM grace: about 9 s, measured 21 s on a
		// loaded host. Unbounded, the fake's sleeps take 180 s. 90 s keeps
		// the two apart with room for a busy CI runner.
		if elapsed > 90*time.Second {
			t.Fatalf("run took %s with stalled notices; the bound did not hold\nlog:\n%s", elapsed, log)
		}
		for _, want := range []string{"gc mail send human -s stale-db: terminal close failed for bead-1", "gc session nudge health ", "gc runtime drain-ack"} {
			if !strings.Contains(log, want) {
				t.Fatalf("stalled-notice run did not record %q\nlog:\n%s\noutput:\n%s", want, log, out)
			}
		}
		if !strings.Contains(string(out), "notice abandoned after 1s: gc mail send") {
			t.Fatalf("stalled mail was not reported as abandoned\noutput:\n%s", out)
		}
	})
}

// staleDBRegularFile returns the path of a plain file, for a store-root
// variable that names something which is not a directory.
func staleDBRegularFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "not-a-dir")
	writeTestFile(t, path, "")
	return path
}

const staleDBCleanScan = `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[],"skipped":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`

// staleDBLogLine returns the first recorded command line starting with prefix,
// or "" when the fake binaries never logged one.
func staleDBLogLine(log, prefix string) string {
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

func runStaleDBFormulaFailureCase(t *testing.T, tc staleDBFailureCase) (string, []byte, error) {
	t.Helper()
	script := renderStaleDBFormulaShell(t)
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	logPath := filepath.Join(dir, "commands.log")
	scanPath := filepath.Join(dir, "scan.json")
	applyPath := filepath.Join(dir, "apply.json")
	if tc.applyJSON == "" {
		tc.applyJSON = `{"schema":"gc.dolt.cleanup.v1","dropped":{"count":0,"failed":[]},"purge":{"bytes_reclaimed":0},"reaped":{"count":0,"targets":[]},"summary":{"bytes_freed_disk":0,"bytes_freed_rss":0,"errors_total":0}}`
	}
	if tc.beadID == "" {
		tc.beadID = "bead-1"
	}
	writeTestFile(t, scanPath, tc.scanJSON)
	writeTestFile(t, applyPath, tc.applyJSON)
	writeTestFile(t, filepath.Join(binDir, "gc"), `#!/usr/bin/env bash
set -euo pipefail
maybe_fail() {
  local rendered="$1"
  if [ -n "${GC_TEST_FAIL_CONTAINS:-}" ] && [[ "$rendered" == *"$GC_TEST_FAIL_CONTAINS"* ]]; then
    # A refused close forwards bd's own ownership-guard words
    # (internal/validation/issue.go, bd 1.3.1-fleet.20261005.1).
    case "$rendered" in
      "gc bd close "*)
        local id
        id=$(printf '%s\n' "$rendered" | awk '{print $4}')
        echo "Error: cannot close ${id}: assignee is \"dog-2\", actor is \"dog-1\"; reclaim or use --force to override" >&2
        ;;
      "gc bd "*) echo "bd: ${rendered} failed" >&2 ;;
    esac
    exit "${GC_TEST_FAIL_EXIT:-70}"
  fi
}
# gc bd runs in the cwd; like the real one, it needs a store there when asked to.
bd_store_check() {
  if [ -n "${GC_TEST_BD_NEEDS_STORE:-}" ]; then
    echo "bd-cwd $(pwd -P)" >> "$GC_TEST_LOG"
    if [ ! -d .beads ]; then
      echo "Error: no beads database found" >&2
      exit 1
    fi
  fi
}
case "${1:-} ${2:-}" in
  "dolt-cleanup "*)
    echo "gc $*" >> "$GC_TEST_LOG"
    case " $* " in
      *" --force "*)
        cat "$GC_TEST_APPLY_JSON"
        if [ -n "${GC_TEST_APPLY_EXIT:-}" ]; then exit "$GC_TEST_APPLY_EXIT"; fi
        ;;
      *)
        cat "$GC_TEST_SCAN_JSON"
        if [ -n "${GC_TEST_SCAN_EXIT:-}" ]; then exit "$GC_TEST_SCAN_EXIT"; fi
        ;;
    esac
    ;;
  "bd update"|"bd close"|"event emit"|"session nudge"|"runtime drain-ack"|"mail send")
    rendered="gc $*"
    echo "$rendered" >> "$GC_TEST_LOG"
    # A close also records, on a line of its own, the BEADS_ACTOR it ran
    # under: the identity bd's ownership guard compares with the assignee.
    if [ "${1:-} ${2:-}" = "bd close" ]; then
      echo "close-env BEADS_ACTOR=${BEADS_ACTOR-}" >> "$GC_TEST_LOG"
    fi
    if [ "${1:-}" = bd ]; then bd_store_check; fi
    maybe_fail "$rendered"
    if [ "${1:-} ${2:-}" = "bd close" ]; then
      if [ -n "${GC_TEST_BD_CLOSE_SILENT:-}" ]; then
        exit 1
      fi
      if [ -n "${GC_TEST_BD_CLOSE_ERR:-}" ]; then
        echo "$GC_TEST_BD_CLOSE_ERR" >&2
        exit 1
      fi
      if [ -n "${GC_TEST_BD_NEEDS_STORE:-}" ]; then
        # Argument boundaries kept, and the close recorded in the store it ran in.
        printf 'bd-close-argv' >> "$GC_TEST_LOG"
        printf ' [%s]' "${@:2}" >> "$GC_TEST_LOG"
        printf '\n' >> "$GC_TEST_LOG"
        printf '%s\n' "${3:-}" >> .beads/closed
      fi
    fi
    if [ -n "${GC_TEST_HANG_NOTICES:-}" ] && { [ "${1:-} ${2:-}" = "mail send" ] || [ "${1:-} ${2:-}" = "session nudge" ]; }; then
      # Stall the way a send waiting on a store open or a recipient wake does,
      # and ignore TERM (an ignored signal survives exec), so only the bound's
      # KILL ends it. exec, so no orphan holds the test's output pipe open.
      trap '' TERM
      exec sleep 60
    fi
    ;;
  *)
    echo "unexpected gc command: $*" >&2
    exit 64
    ;;
esac
`, 0o755)
	writeTestFile(t, filepath.Join(binDir, "bd"), `#!/usr/bin/env bash
# The formula reaches the store through "gc bd" only.
echo "bd $*" >> "$GC_TEST_LOG"
echo "unexpected bare bd command: $*" >&2
exit 64
`, 0o755)

	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	cmd.Dir = tc.dir
	cmd.Env = append(staleDBFilteredEnv("GC_BEAD_ID", "PATH", "TMPDIR", "GC_TEST_LOG", "GC_TEST_SCAN_JSON", "GC_TEST_SCAN_EXIT", "GC_TEST_APPLY_JSON", "GC_TEST_APPLY_EXIT", "GC_TEST_FAIL_CONTAINS", "GC_TEST_FAIL_EXIT", "GC_TEST_BD_NEEDS_STORE", "GC_TEST_BD_CLOSE_ERR", "GC_TEST_BD_CLOSE_SILENT", "GC_TEST_HANG_NOTICES", "GC_STALE_DB_NOTICE_TIMEOUT_SECS"),
		"GC_BEAD_ID="+tc.beadID,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+dir,
		"GC_TEST_LOG="+logPath,
		"GC_TEST_SCAN_JSON="+scanPath,
		"GC_TEST_SCAN_EXIT="+tc.scanExit,
		"GC_TEST_APPLY_JSON="+applyPath,
		"GC_TEST_APPLY_EXIT="+tc.applyExit,
		"GC_TEST_FAIL_CONTAINS="+tc.failContains,
		"GC_TEST_FAIL_EXIT="+tc.failExit,
	)
	cmd.Env = append(cmd.Env, tc.env...)
	out, err := cmd.CombinedOutput()
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%s): %v\noutput:\n%s", logPath, readErr, out)
	}
	return string(logData), out, err
}

func renderStaleDBFormulaShell(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	f, err := formula.NewParser().ParseFile(filepath.Join(root, "formulas", "mol-dog-stale-db.toml"))
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if len(f.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(f.Steps))
	}

	vars := make(map[string]string, len(f.Vars))
	for name, def := range f.Vars {
		if def.Default != nil {
			vars[name] = *def.Default
		}
	}
	rendered := formula.Substitute(f.Steps[0].Description, vars)
	if residual := formula.CheckResidualVars(rendered); len(residual) != 0 {
		t.Fatalf("rendered formula has residual vars: %v", residual)
	}
	return extractFirstBashFence(t, rendered)
}

func writeTestFile(t *testing.T, path string, data string, perm ...os.FileMode) {
	t.Helper()
	mode := os.FileMode(0o644)
	if len(perm) > 0 {
		mode = perm[0]
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func extractFirstBashFence(t *testing.T, markdown string) string {
	t.Helper()
	start := strings.Index(markdown, "```bash\n")
	if start < 0 {
		t.Fatal("missing bash code fence")
	}
	start += len("```bash\n")
	end := strings.LastIndex(markdown, "\n```")
	if end < 0 {
		t.Fatal("missing closing code fence")
	}
	if end <= start {
		t.Fatal("closing code fence appears before bash body")
	}
	body := markdown[start:end]
	// Readers of the rendered step (the dog agent, or a regex that does not
	// anchor fences to line starts) end the fence at its first ```, not its
	// last. TOML basic-string escapes such as \n can put one inside the script,
	// which then runs truncated (gascity#7967).
	if i := strings.Index(body, "```"); i >= 0 {
		lineStart := strings.LastIndex(body[:i], "\n") + 1
		lineEnd := strings.IndexByte(body[i:], '\n')
		if lineEnd < 0 {
			lineEnd = len(body)
		} else {
			lineEnd += i
		}
		t.Fatalf("bash fence body contains ``` on line %q: readers end the fence there", body[lineStart:lineEnd])
	}
	return body
}

func TestStaleDBOrderUsesParsedFieldsOnly(t *testing.T) {
	root := repoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "orders", "mol-dog-stale-db.toml"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(data), "\n[vars]\n") {
		t.Fatal("order contains [vars], but order parsing ignores that table")
	}

	order, err := orders.Parse(data)
	if err != nil {
		t.Fatalf("orders.Parse: %v", err)
	}
	if err := orders.Validate(order); err != nil {
		t.Fatalf("orders.Validate: %v", err)
	}
	if order.Trigger != "cron" {
		t.Fatalf("Trigger = %q, want cron", order.Trigger)
	}
	if order.Schedule != "0 */4 * * *" {
		t.Fatalf("Schedule = %q, want 0 */4 * * *", order.Schedule)
	}
}
