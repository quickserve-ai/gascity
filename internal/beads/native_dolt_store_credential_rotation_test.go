package beads

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

// These tests cover a credential rotated under an open store. The rotated
// password reaches a fresh pool only through the reopen hook, which re-resolves
// auth, so a MySQL 1045 on a store that has a hook reconnects once and reissues
// the read. A 1045 that survives that one reconnect is a wrong password and stays
// terminal.

const accessDenied1045 = "Error 1045 (28000): Access denied for user 'root'@'localhost' (using password: YES)"

func TestNativeDoltStoreReadReconnectsOnceAfterPasswordRotation(t *testing.T) {
	var reopens int32
	fresh := healthySearchStorage(&beadslib.Issue{
		ID: "gc-1", Title: "after rotation", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2,
	})
	store := storeWithReopen(deadSearchStorage(errors.New(accessDenied1045)), fresh, &reopens)

	got, err := store.Get("gc-1")
	if err != nil {
		t.Fatalf("Get after a password rotation: %v", err)
	}
	if got.Title != "after rotation" {
		t.Fatalf("Get.Title = %q, want the row read through the reopened pool", got.Title)
	}
	if n := atomic.LoadInt32(&reopens); n != 1 {
		t.Fatalf("reopens = %d, want exactly one reconnect", n)
	}
}

func TestNativeDoltStoreWrongPasswordFailsTerminallyAfterOneReconnect(t *testing.T) {
	var reopens int32
	// The reopened pool still presents a refused credential: a wrong password,
	// not a rotation.
	store := storeWithReopen(deadSearchStorage(errors.New(accessDenied1045)), deadSearchStorage(errors.New(accessDenied1045)), &reopens)

	_, err := store.Get("gc-1")
	if err == nil || !errContains(err, "1045") {
		t.Fatalf("Get error = %v, want the 1045 returned", err)
	}
	if n := atomic.LoadInt32(&reopens); n != 1 {
		t.Fatalf("reopens = %d, want exactly one reconnect before the terminal answer", n)
	}
}

func TestNativeDoltStoreAccessDeniedReopenFailureIsTerminal(t *testing.T) {
	var reopens int32
	store := newNativeDoltStoreForTest(deadSearchStorage(errors.New(accessDenied1045)))
	store.proxiedReadVerdicts = true
	store.reopen = func(context.Context) (beadslib.Storage, error) {
		atomic.AddInt32(&reopens, 1)
		return nil, errors.New(accessDenied1045)
	}

	_, err := store.Get("gc-1")
	if verdict, ok := ProxiedVerdictOf(err); !ok || verdict.Verdict != ProxiedVerdictAccessDenied || !verdict.Verdict.Terminal() {
		t.Fatalf("Get error = %v, want a terminal access-denied verdict", err)
	}
	if n := atomic.LoadInt32(&reopens); n != 1 {
		t.Fatalf("reopens = %d, want exactly one reconnect attempt", n)
	}
}

func TestNativeDoltStoreAccessDeniedWithoutReopenHookFailsFast(t *testing.T) {
	store := newNativeDoltStoreForTest(deadSearchStorage(errors.New(accessDenied1045)))

	if _, err := store.Get("gc-1"); err == nil || !errContains(err, "1045") {
		t.Fatalf("Get error = %v, want the 1045 returned as-is (fail fast)", err)
	}
}

// Writes have no retry chain for any error class: a write that meets a refused
// credential returns it and is not reissued. The next read reconnects through
// the hook, which re-points the shared handle, so the write after it carries the
// re-resolved credential.
func TestNativeDoltStoreWriteAfterRotationHealsThroughTheNextRead(t *testing.T) {
	var reopens int32
	fresh := healthySearchStorage(&beadslib.Issue{
		ID: "gc-1", Title: "after rotation", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2,
	})
	fresh.createIssue = func(_ context.Context, issue *beadslib.Issue, _ string) error {
		issue.ID = "gc-created"
		return nil
	}
	fresh.getIssue = func(_ context.Context, id string) (*beadslib.Issue, error) {
		return &beadslib.Issue{ID: id, Title: "created", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2}, nil
	}
	dead := deadSearchStorage(errors.New(accessDenied1045))
	dead.createIssue = func(context.Context, *beadslib.Issue, string) error {
		return errors.New(accessDenied1045)
	}
	store := storeWithReopen(dead, fresh, &reopens)

	if _, err := store.Create(Bead{Title: "before the read", Type: "task"}); err == nil || !errContains(err, "1045") {
		t.Fatalf("Create on the stale credential: err = %v, want the 1045 returned, not reissued", err)
	}
	if n := atomic.LoadInt32(&reopens); n != 0 {
		t.Fatalf("reopens after a write = %d, want 0 (writes do not reconnect)", n)
	}
	if _, err := store.Get("gc-1"); err != nil {
		t.Fatalf("Get after rotation: %v", err)
	}
	created, err := store.Create(Bead{Title: "after the read", Type: "task"})
	if err != nil {
		t.Fatalf("Create after the read reconnected: %v", err)
	}
	if created.ID != "gc-created" {
		t.Fatalf("Create.ID = %q, want gc-created from the reopened pool", created.ID)
	}
}

// The error contracts the reconnect must keep (cross-family read of #385).

func TestNativeDoltStoreWrongPasswordCarriesTheAccessDeniedVerdict(t *testing.T) {
	var reopens int32
	store := storeWithReopen(deadSearchStorage(errors.New(accessDenied1045)), deadSearchStorage(errors.New(accessDenied1045)), &reopens)
	store.proxiedReadVerdicts = true

	_, err := store.Get("gc-1")
	verdict, ok := ProxiedVerdictOf(err)
	if !ok || verdict.Verdict != ProxiedVerdictAccessDenied {
		t.Fatalf("Get err = %v, want a typed access-denied verdict", err)
	}
	if n := atomic.LoadInt32(&reopens); n != 1 {
		t.Fatalf("reopens = %d, want 1", n)
	}
}

func TestNativeDoltStoreAccessDeniedReopenKeepsBothCauses(t *testing.T) {
	errResolve := errors.New("resolving the password file: permission denied")
	errRefused := errors.New(accessDenied1045)
	store := newNativeDoltStoreForTest(deadSearchStorage(errRefused))
	store.proxiedReadVerdicts = true
	store.reopen = func(context.Context) (beadslib.Storage, error) {
		return nil, errResolve
	}

	_, err := store.Get("gc-1")
	if !errors.Is(err, errResolve) {
		t.Fatalf("Get err = %v, want the reopen cause preserved for errors.Is", err)
	}
	if !errors.Is(err, errRefused) {
		t.Fatalf("Get err = %v, want the original 1045 preserved for errors.Is", err)
	}
	if verdict, ok := ProxiedVerdictOf(err); !ok || verdict.Verdict != ProxiedVerdictAccessDenied {
		t.Fatalf("Get err = %v, want the access-denied verdict", err)
	}
}

func TestNativeDoltStoreAccessDeniedReopenVerdictIsNotMasked(t *testing.T) {
	store := newNativeDoltStoreForTest(deadSearchStorage(errors.New(accessDenied1045)))
	store.proxiedReadVerdicts = true
	store.reopen = func(context.Context) (beadslib.Storage, error) {
		return nil, fmt.Errorf("re-admitting the proxy: %w",
			NewSchemaSkewVerdictError(ProxiedSkewLaneMain, ProxiedSkewDirAhead, "database main=67, binary pins 66"))
	}

	_, err := store.Get("gc-1")
	verdict, ok := ProxiedVerdictOf(err)
	if !ok || verdict.Verdict != ProxiedVerdictSchemaSkew {
		t.Fatalf("Get err = %v, want the reopen hook's schema-skew verdict, not access-denied", err)
	}
}

func TestNativeDoltStoreAccessDeniedReconnectPastTheBudgetKeepsItsCause(t *testing.T) {
	errResolve := errors.New("resolving the password file: stalled")
	errRefused := errors.New(accessDenied1045)
	store := newNativeDoltStoreForTest(deadSearchStorage(errRefused))
	store.proxiedReadVerdicts = true
	store.readRetryBudgetOverride = 200 * time.Millisecond
	store.reopen = func(ctx context.Context) (beadslib.Storage, error) {
		<-ctx.Done()
		// Only the reconnect's own cause: the deadline identity must come from
		// the read's wrapping, not from the hook.
		return nil, errResolve
	}

	_, err := store.Get("gc-1")
	verdict, ok := ProxiedVerdictOf(err)
	if !ok || verdict.Verdict != ProxiedVerdictBudgetExhausted {
		t.Fatalf("Get err = %v, want the budget_exhausted verdict, not a terminal access-denied", err)
	}
	if verdict.Verdict.Terminal() {
		t.Fatalf("budget_exhausted must be non-terminal")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Get err = %v, want the deadline identity", err)
	}
	if !errors.Is(err, errResolve) || !errors.Is(err, errRefused) {
		t.Fatalf("Get err = %v, want both the reconnect cause and the 1045 preserved", err)
	}
}

func TestNativeDoltStoreAccessDeniedReopenNonTerminalVerdictSurvivesTheBudget(t *testing.T) {
	store := newNativeDoltStoreForTest(deadSearchStorage(errors.New(accessDenied1045)))
	store.proxiedReadVerdicts = true
	store.readRetryBudgetOverride = 200 * time.Millisecond
	store.reopen = func(ctx context.Context) (beadslib.Storage, error) {
		<-ctx.Done()
		return nil, NewProxiedVerdictError(ProxiedVerdictDraining, "re-admitting the proxy", errors.New("proxy is draining"))
	}

	_, err := store.Get("gc-1")
	verdict, ok := ProxiedVerdictOf(err)
	if !ok || verdict.Verdict != ProxiedVerdictDraining {
		t.Fatalf("Get err = %v, want the reopen hook's draining verdict", err)
	}
	if verdict.Verdict.Terminal() {
		t.Fatalf("draining must stay non-terminal")
	}
}

func TestNativeDoltStoreSingleReadRepointsWithoutReissue(t *testing.T) {
	var reopens, freshReads int32
	fresh := healthySearchStorage()
	fresh.searchIssues = func(context.Context, string, beadslib.IssueFilter) ([]*beadslib.Issue, error) {
		atomic.AddInt32(&freshReads, 1)
		return nil, nil
	}
	store := storeWithReopen(deadSearchStorage(errors.New(accessDenied1045)), fresh, &reopens)

	_, err := store.List(ListQuery{AllowScan: true, SingleReadBudget: time.Second})
	if err == nil || !errContains(err, "1045") {
		t.Fatalf("single List err = %v, want the 1045 (not reissued)", err)
	}
	if n := atomic.LoadInt32(&reopens); n != 1 {
		t.Fatalf("reopens = %d, want the handle re-pointed once", n)
	}
	if n := atomic.LoadInt32(&freshReads); n != 0 {
		t.Fatalf("fresh reads = %d, want 0: a single read is not reissued", n)
	}
	if _, err := store.List(ListQuery{AllowScan: true}); err != nil {
		t.Fatalf("next List after the re-point: %v", err)
	}
}
