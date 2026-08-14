package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestDoHookFiltersDeferredBeads(t *testing.T) {
	future := "2099-01-01T00:00:00Z"
	runner := func(_, _ string) (string, error) {
		return `[
			{"id":"yijh.3","status":"open","defer_until":"` + future + `"},
			{"id":"ready-1","status":"open"}
		]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "yijh.3") {
		t.Errorf("future-deferred bead surfaced in hook output: %s", out)
	}
	if !strings.Contains(out, "ready-1") {
		t.Errorf("ready bead missing from hook output: %s", out)
	}
}

// TestDoHookFiltersStoreDeferredBeads pins issue #6207 on the hook's defensive
// filter: a row bd records deferred is not work while the store still records
// it so, with or without a date and whether the date has passed. A raw-open row
// with an elapsed date stays (TestDoHookKeepsPastDeferredAndClosedBlockers).
func TestDoHookFiltersStoreDeferredBeads(t *testing.T) {
	past := "2000-01-01T00:00:00Z"
	future := "2099-01-01T00:00:00Z"
	runner := func(_, _ string) (string, error) {
		return `[
			{"id":"deferred-elapsed","status":"deferred","defer_until":"` + past + `"},
			{"id":"deferred-future","status":"deferred","defer_until":"` + future + `"},
			{"id":"deferred-dateless","status":"deferred"},
			{"id":"ready-3","status":"open"}
		]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, id := range []string{"deferred-elapsed", "deferred-future", "deferred-dateless"} {
		if strings.Contains(out, id) {
			t.Errorf("store-deferred bead %q surfaced in hook output: %s", id, out)
		}
	}
	if !strings.Contains(out, "ready-3") {
		t.Errorf("ready bead missing from hook output: %s", out)
	}
}

// TestDoHookFiltersFailedPartialMoleculeBeads is the ga-033u0e regression at
// the shared hook chokepoint. When instantiation aborts partway it marks the
// beads it already wrote molecule_failed AND clears their gc.instantiating
// fence — the exact shape asserted here — so the failure path used to hand
// unworkable steps to whichever agent's hook ran next. Each such step can only
// fail on its missing root and mail an escalation.
func TestDoHookFiltersFailedPartialMoleculeBeads(t *testing.T) {
	runner := func(_, _ string) (string, error) {
		return `[
			{"id":"partial-step","status":"open","metadata":{"molecule_failed":"true","gc.instantiating":""}},
			{"id":"healthy-1","status":"open","metadata":{"gc.kind":"run"}}
		]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "partial-step") {
		t.Errorf("step of a partially-instantiated workflow surfaced as claimable work: %s", out)
	}
	if !strings.Contains(out, "healthy-1") {
		t.Errorf("healthy bead missing from hook output: %s", out)
	}
}

// TestDoHookEmptyResultExplainsItself pins the other half of ga-3upjic: exit 1
// means both "no ready work" and "the hook failed", and a silent empty exit is
// indistinguishable from a crash to a caller or an agent reading its own output.
func TestDoHookEmptyResultExplainsItself(t *testing.T) {
	runner := func(_, _ string) (string, error) { return `[]`, nil }

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 1 {
		t.Fatalf("doHook() = %d, want 1 for an empty queue", code)
	}
	if !strings.Contains(stderr.String(), "no ready work") {
		t.Errorf("empty exit 1 is silent — it must say it means empty, not failed; stderr=%q", stderr.String())
	}
}

func TestDoHookFiltersDepBlockedBeads(t *testing.T) {
	runner := func(_, _ string) (string, error) {
		return `[
			{"id":"a4b8.6.11","status":"open","blocked_by":[{"id":"a4b8.6.10","status":"open"}]},
			{"id":"clear-1","status":"open"}
		]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "a4b8.6.11") {
		t.Errorf("dep-blocked bead surfaced in hook output: %s", out)
	}
	if !strings.Contains(out, "clear-1") {
		t.Errorf("clear bead missing from hook output: %s", out)
	}
}

func TestDoHookFiltersIsBlockedBeads(t *testing.T) {
	runner := func(_, _ string) (string, error) {
		return `[
			{"id":"blocked-head","status":"open","is_blocked":true},
			{"id":"ready-behind","status":"open","is_blocked":false}
		]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "blocked-head") {
		t.Errorf("is_blocked bead surfaced in hook output: %s", out)
	}
	if !strings.Contains(out, "ready-behind") {
		t.Errorf("ready bead behind blocked head missing from hook output: %s", out)
	}
}

func TestDoHookFiltersStatusBlockedBeads(t *testing.T) {
	runner := func(_, _ string) (string, error) {
		return `[
			{"id":"status-blocked","status":"blocked"},
			{"id":"clear-2","status":"open"}
		]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "status-blocked") {
		t.Errorf("status=blocked bead surfaced in hook output: %s", out)
	}
	if !strings.Contains(out, "clear-2") {
		t.Errorf("ready bead missing from hook output: %s", out)
	}
}

func TestDoHookKeepsAbsentIsBlocked(t *testing.T) {
	runner := func(_, _ string) (string, error) {
		return `[{"id":"no-is-blocked-field","status":"open"}]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "no-is-blocked-field") {
		t.Errorf("bead with absent is_blocked treated as blocked: %s", stdout.String())
	}
}

func TestDoHookKeepsPastDeferredAndClosedBlockers(t *testing.T) {
	past := "2000-01-01T00:00:00Z"
	runner := func(_, _ string) (string, error) {
		return `[
			{"id":"past-deferred","status":"open","defer_until":"` + past + `"},
			{"id":"closed-blocker","status":"open","blocked_by":[{"id":"blocker-1","status":"closed"}]}
		]`, nil
	}

	var stdout, stderr bytes.Buffer
	code := doHook("bd ready", ".", false, runner, &stdout, &stderr, hookVisibility{})
	if code != 0 {
		t.Fatalf("doHook() = %d, want 0; stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"past-deferred", "closed-blocker"} {
		if !strings.Contains(out, want) {
			t.Errorf("ready bead %q missing from hook output: %s", want, out)
		}
	}
}
