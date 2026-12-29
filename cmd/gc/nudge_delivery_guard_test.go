package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/notify"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// startGuardTestSession creates and starts a claude session on a Fake
// provider and returns it with a poller target that reads idle.
func startGuardTestSession(t *testing.T, dir string, fake *runtime.Fake) (session.Info, nudgeTarget, worker.LiveObservation) {
	t.Helper()
	store := openNudgeBeadStore(dir)
	mgr := newSessionManagerWithConfig(dir, store, fake, nil)
	info, err := mgr.CreateSession(context.Background(), session.CreateOptions{Template: "worker", Title: "Worker", Command: "claude", WorkDir: dir, Provider: "claude", Env: nil, Resume: session.ProviderResume{}, Hints: runtime.Config{WorkDir: dir}, ExtraMeta: map[string]string{"session_origin": "manual"}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := mgr.Start(context.Background(), testOperatorIn(t, dir), info.ID, "", runtime.Config{WorkDir: dir}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	idleSince := time.Now().Add(-10 * time.Second)
	fake.Activity = map[string]time.Time{info.SessionName: idleSince}
	target := nudgeTarget{
		cityPath:    dir,
		agent:       config.Agent{Name: "worker"},
		sessionID:   info.ID,
		resolved:    &config.ResolvedProvider{Name: "claude"},
		sessionName: info.SessionName,
	}
	return info, target, worker.LiveObservation{Running: true, Alive: true, LastActivity: &idleSince}
}

// TestTryDeliverQueuedNudgesByPollerKeepsADeferredNudgeQueued is the queue half
// of ga-ubfc7j. When the runtime refuses to type because the pane holds a
// question dialog (ErrNudgeDeferredHumanPrompt), nothing reached the seat, so
// the item must stay pending, due now, WITHOUT spending one of its
// defaultQueuedNudgeMaxAttempts: a dialog left open for an hour would
// otherwise dead-letter every reminder queued behind it. Both passes -- the
// deferral and the later delivery -- must leave a record an answer can be
// matched against.
func TestTryDeliverQueuedNudgesByPollerKeepsADeferredNudgeQueued(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	item := newQueuedNudge("worker", "review the deploy logs", time.Now().Add(-time.Minute))
	if err := enqueueQueuedNudge(dir, item); err != nil {
		t.Fatalf("enqueueQueuedNudge: %v", err)
	}
	fake := runtime.NewFake()
	info, target, obs := startGuardTestSession(t, dir, fake)
	store := openNudgeBeadStore(dir).Store
	fake.NudgeErrors = map[string]error{info.SessionName: fmt.Errorf("worker nudge: %w", &tmux.NudgeDeferredError{
		Session: info.SessionName,
		Reason:  tmux.NudgeDeferReasonQuestionDialog,
		Stage:   "before_type",
	})}

	for pass := 1; pass <= defaultQueuedNudgeMaxAttempts+1; pass++ {
		delivered, err := tryDeliverQueuedNudgesByPoller(target, store, store, fake, 3*time.Second, obs)
		if err != nil {
			t.Fatalf("pass %d: tryDeliverQueuedNudgesByPoller: %v", pass, err)
		}
		if delivered {
			t.Fatalf("pass %d: delivered = true for a deferred nudge", pass)
		}
	}
	pending, inFlight, dead, err := listQueuedNudges(dir, "worker", time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 || len(inFlight) != 0 || len(dead) != 0 {
		t.Fatalf("pending/inFlight/dead = %d/%d/%d, want 1/0/0: a deferral must keep the item queued", len(pending), len(inFlight), len(dead))
	}
	if pending[0].Attempts != 0 {
		t.Fatalf("attempts = %d after %d deferrals, want 0: a deferral sent nothing and must not burn an attempt", pending[0].Attempts, defaultQueuedNudgeMaxAttempts+1)
	}

	// The dialog is answered; the next pass delivers.
	fake.NudgeErrors = nil
	delivered, err := tryDeliverQueuedNudgesByPoller(target, store, store, fake, 3*time.Second, obs)
	if err != nil || !delivered {
		t.Fatalf("after the dialog closed: delivered=%v err=%v, want true/nil", delivered, err)
	}

	recs, err := readNudgeDeliveryRecords(dir)
	if err != nil {
		t.Fatalf("readNudgeDeliveryRecords: %v", err)
	}
	var deferred, deliveredRecs []nudgeDeliveryRecord
	for _, r := range recs {
		switch r.Outcome {
		case "deferred":
			deferred = append(deferred, r)
		case "delivered":
			deliveredRecs = append(deliveredRecs, r)
		}
	}
	if len(deferred) == 0 {
		t.Fatalf("no deferred record in %s; records: %+v", nudgeDeliveryLogPath(dir), recs)
	}
	if len(deliveredRecs) != 1 {
		t.Fatalf("delivered records = %d, want 1; records: %+v", len(deliveredRecs), recs)
	}
	for _, r := range append(deferred[:1], deliveredRecs...) {
		if r.Session != info.SessionName || r.SessionID != info.ID || r.Agent != "worker" {
			t.Errorf("record %+v: want session %q id %q agent worker", r, info.SessionName, info.ID)
		}
		if len(r.ItemIDs) != 1 || r.ItemIDs[0] != item.ID {
			t.Errorf("record %+v: item ids = %v, want [%s]", r, r.ItemIDs, item.ID)
		}
		if len(r.MessageSHA256) != 64 {
			t.Errorf("record %+v: message hash %q is not a sha256 hex digest", r, r.MessageSHA256)
		}
		if r.Time.IsZero() {
			t.Errorf("record %+v: no timestamp", r)
		}
	}
	if deferred[0].Reason != tmux.NudgeDeferReasonQuestionDialog {
		t.Errorf("deferred reason = %q, want %q", deferred[0].Reason, tmux.NudgeDeferReasonQuestionDialog)
	}
	if deferred[0].MessageSHA256 != deliveredRecs[0].MessageSHA256 {
		t.Errorf("deferred and delivered hashes differ for the same item: %q vs %q", deferred[0].MessageSHA256, deliveredRecs[0].MessageSHA256)
	}
}

// TestTryDeliverQueuedNudgesByPollerRecordsAFailedDelivery: a genuine failure
// still spends an attempt, as before, and is recorded too.
func TestTryDeliverQueuedNudgesByPollerRecordsAFailedDelivery(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	if err := enqueueQueuedNudge(dir, newQueuedNudge("worker", "review the deploy logs", time.Now().Add(-time.Minute))); err != nil {
		t.Fatalf("enqueueQueuedNudge: %v", err)
	}
	fake := runtime.NewFake()
	info, target, obs := startGuardTestSession(t, dir, fake)
	store := openNudgeBeadStore(dir).Store
	fake.NudgeErrors = map[string]error{info.SessionName: tmux.ErrNudgeSubmitUnconfirmed}

	if delivered, err := tryDeliverQueuedNudgesByPoller(target, store, store, fake, 3*time.Second, obs); err != nil || delivered {
		t.Fatalf("delivered=%v err=%v, want false/nil", delivered, err)
	}
	pending, _, _, err := listQueuedNudges(dir, "worker", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("pending = %+v, want one item with 1 attempt (an unconfirmed submit still counts)", pending)
	}
	recs, err := readNudgeDeliveryRecords(dir)
	if err != nil {
		t.Fatalf("readNudgeDeliveryRecords: %v", err)
	}
	if len(recs) != 1 || recs[0].Outcome != "failed" || !strings.Contains(recs[0].Reason, "not confirmed") {
		t.Fatalf("records = %+v, want one failed record carrying the cause", recs)
	}
}

// TestDeliverSessionNudgeQueuesWhenThePaneHoldsAHumanPrompt: a direct
// `gc session nudge` that meets a question dialog must not fail and must not
// be lost: it is queued, and the dispatcher delivers it once the dialog is
// answered.
func TestDeliverSessionNudgeQueuesWhenThePaneHoldsAHumanPrompt(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	fake := runtime.NewFake()
	info, target, _ := startGuardTestSession(t, dir, fake)
	store := openNudgeBeadStore(dir).Store
	fake.NudgeErrors = map[string]error{info.SessionName: &tmux.NudgeDeferredError{
		Session: info.SessionName,
		Reason:  tmux.NudgeDeferReasonApprovalPrompt,
		Stage:   "before_type",
	}}

	var stdout, stderr bytes.Buffer
	code := deliverSessionNudgeKeyed(target, store, fake, "check deploy status", nudgeDeliveryImmediate, "", false, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("deliverSessionNudgeKeyed = %d, want 0 (queued); stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Queued nudge") {
		t.Fatalf("stdout = %q, want a queued result", stdout.String())
	}
	if !strings.Contains(stderr.String(), tmux.NudgeDeferReasonApprovalPrompt) {
		t.Fatalf("stderr = %q, want the deferral reason named", stderr.String())
	}
	pending, _, _, err := listQueuedNudges(dir, target.agentKey(), time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 || pending[0].Message != "check deploy status" {
		t.Fatalf("pending = %+v, want the nudge queued", pending)
	}
}

// TestTryDeliverQueuedNudgesByPollerRecordsAWithheldSubmit: a refusal at the
// submit comes after the text was typed. The log must say so rather than
// record a deferral that sent nothing.
func TestTryDeliverQueuedNudgesByPollerRecordsAWithheldSubmit(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	item := newQueuedNudge("worker", "review the deploy logs", time.Now().Add(-time.Minute))
	if err := enqueueQueuedNudge(dir, item); err != nil {
		t.Fatalf("enqueueQueuedNudge: %v", err)
	}
	fake := runtime.NewFake()
	info, target, obs := startGuardTestSession(t, dir, fake)
	store := openNudgeBeadStore(dir).Store
	fake.NudgeErrors = map[string]error{info.SessionName: &tmux.NudgeDeferredError{
		Session: info.SessionName,
		Reason:  tmux.NudgeDeferReasonQuestionDialog,
		Stage:   "before_submit",
	}}
	if _, err := tryDeliverQueuedNudgesByPoller(target, store, store, fake, 3*time.Second, obs); err != nil {
		t.Fatalf("tryDeliverQueuedNudgesByPoller: %v", err)
	}
	recs, err := readNudgeDeliveryRecords(dir)
	if err != nil {
		t.Fatalf("readNudgeDeliveryRecords: %v", err)
	}
	if len(recs) != 1 || recs[0].Outcome != nudgeDeliveryOutcomeSubmitWithheld || recs[0].Reason != tmux.NudgeDeferReasonQuestionDialog {
		t.Fatalf("records = %+v, want one submit_withheld/question_dialog", recs)
	}
}

// heldDraftError is what the tmux guard returns when an attached person's
// unsent draft sits in the composer, wrapped the way a caller layer might.
func heldDraftError(sessionName string) error {
	return fmt.Errorf("worker nudge: %w", &tmux.NudgeDeferredError{
		Session: sessionName,
		Reason:  tmux.NudgeDeferReasonHumanDraft,
		Stage:   "before_type",
	})
}

// startLiveMailSeat is startGuardTestSession for the mail notify path: env
// isolated, and the seat's idle wait succeeds so the live wake is attempted.
func startLiveMailSeat(t *testing.T) (string, *runtime.Fake, session.Info, nudgeTarget) {
	t.Helper()
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	clearInheritedCityRoutingEnv(t)
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	fake := runtime.NewFake()
	info, target, _ := startGuardTestSession(t, dir, fake)
	fake.WaitForIdleErrors[info.SessionName] = nil
	return dir, fake, info, target
}

// TestDeliverSessionNotificationReportsAHeldNudge is ga-8xlls0's transport
// half: a live wake the human-prompt guard refuses is still queued, exactly
// as before, but reported as queued_held with the guard's reason, not as the
// plain queued_local a sender cannot tell from a wake.
func TestDeliverSessionNotificationReportsAHeldNudge(t *testing.T) {
	dir, fake, info, target := startLiveMailSeat(t)
	store := openNudgeBeadStore(dir).Store
	fake.NudgeErrors = map[string]error{info.SessionName: heldDraftError(info.SessionName)}

	outcome, err := deliverSessionNotification(target, store, fake, notify.Notification{Kind: notify.KindMailArrival, Sender: "human", Ref: notifyBeadRefPrefix + "gc-mail-7"})
	if outcome != notify.OutcomeQueuedHeld {
		t.Fatalf("outcome = %q, want %q", outcome, notify.OutcomeQueuedHeld)
	}
	if !errors.Is(err, errMailNotifyHeld) {
		t.Fatalf("err = %v, want errMailNotifyHeld", err)
	}
	var held *mailNotifyHeldError
	if !errors.As(err, &held) || held.Reason != tmux.NudgeDeferReasonHumanDraft {
		t.Fatalf("err = %#v, want a *mailNotifyHeldError with reason %q", err, tmux.NudgeDeferReasonHumanDraft)
	}
	pending, _, _, err := listQueuedNudges(dir, target.agentKey(), time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 || pending[0].Message != "You have mail from human" {
		t.Fatalf("pending = %+v, want the held notice queued", pending)
	}
}

// TestDeliverSessionNotificationReportsAPermissionMenu: a permission menu
// never reaches the human-prompt guard. The look before the send sees it (the
// idle wait would only time out behind it), or the pre-send check refuses;
// either way the seat is held.
func TestDeliverSessionNotificationReportsAPermissionMenu(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*runtime.Fake, string)
		want string
		may  bool
	}{
		{"idle wait timed out behind it", func(f *runtime.Fake, s string) {
			f.WaitForIdleErrors[s] = errors.New("timed out waiting for idle")
			f.PendingInteractions[s] = &runtime.PendingInteraction{RequestID: "r1", Kind: "approval"}
		}, tmux.NudgeDeferReasonApprovalPrompt, false},
		{"idle wait timed out behind a question", func(f *runtime.Fake, s string) {
			f.WaitForIdleErrors[s] = errors.New("timed out waiting for idle")
			f.PendingInteractions[s] = &runtime.PendingInteraction{RequestID: "r1", Kind: "human-input"}
		}, tmux.NudgeDeferReasonSelectionPrompt, false},
		{"a question dialog is open", func(f *runtime.Fake, s string) {
			f.PendingInteractions[s] = &runtime.PendingInteraction{RequestID: "r1", Kind: "question"}
		}, tmux.NudgeDeferReasonQuestionDialog, false},
		{"refused at a check before typing or before Enter", func(f *runtime.Fake, s string) {
			f.NudgeErrors = map[string]error{s: fmt.Errorf("nudge: %w", runtime.ErrPendingInteraction)}
		}, tmux.NudgeDeferReasonApprovalPrompt, true},
		{"refused outright, nothing sent", func(f *runtime.Fake, s string) {
			f.NudgeErrors = map[string]error{s: fmt.Errorf("%w: %w", session.ErrPendingInteraction, runtime.ErrNudgeRefusedPendingInteraction)}
		}, tmux.NudgeDeferReasonApprovalPrompt, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, fake, info, target := startLiveMailSeat(t)
			tc.set(fake, info.SessionName)
			outcome, err := deliverSessionNotification(target, openNudgeBeadStore(dir).Store, fake, notify.Notification{Kind: notify.KindMailArrival, Sender: "human"})
			var held *mailNotifyHeldError
			if outcome != notify.OutcomeQueuedHeld || !errors.As(err, &held) || held.Reason != tc.want || held.MaybeTyped != tc.may {
				t.Fatalf("outcome, err = %q, %#v; want %q for %q, maybe typed %v", outcome, err, notify.OutcomeQueuedHeld, tc.want, tc.may)
			}
			if typed := fake.CountCalls("Nudge", info.SessionName) + fake.CountCalls("NudgeNow", info.SessionName); fake.PendingInteractions[info.SessionName] != nil && typed != 0 {
				t.Fatalf("%d nudge(s) sent into a seat with an open prompt, want none", typed)
			}
		})
	}
}

// menuAfterNudge shows its Fake's pending interactions only once a nudge was
// sent: the menu opens after the wake, so the look before the send sees none.
type menuAfterNudge struct{ *runtime.Fake }

func (m menuAfterNudge) Pending(name string) (*runtime.PendingInteraction, error) {
	if m.CountCalls("Nudge", name)+m.CountCalls("NudgeNow", name) == 0 {
		return nil, nil
	}
	return m.Fake.Pending(name)
}

// TestDeliverSessionNotificationAnUnconfirmedSubmitIsNotHeld: the wake may
// have landed, so a menu that is up afterwards does not make it "not
// delivered".
func TestDeliverSessionNotificationAnUnconfirmedSubmitIsNotHeld(t *testing.T) {
	dir, fake, info, target := startLiveMailSeat(t)
	fake.NudgeErrors = map[string]error{info.SessionName: fmt.Errorf("nudge: %w", tmux.ErrNudgeSubmitUnconfirmed)}
	fake.PendingInteractions[info.SessionName] = &runtime.PendingInteraction{RequestID: "r1", Kind: "approval"}
	outcome, err := deliverSessionNotification(target, openNudgeBeadStore(dir).Store, menuAfterNudge{fake}, notify.Notification{Kind: notify.KindMailArrival, Sender: "human"})
	if err != nil || outcome != notify.OutcomeQueuedLocal {
		t.Fatalf("outcome, err = %q, %v; want %q, nil", outcome, err, notify.OutcomeQueuedLocal)
	}
	if fake.CountCalls("Nudge", info.SessionName)+fake.CountCalls("NudgeNow", info.SessionName) == 0 {
		t.Fatal("no nudge was sent; the case proves nothing")
	}
}

// TestDeliverSessionNotificationABusySeatIsNotHeld is the control: the idle
// wait times out with no menu open, so the notice is plainly queued.
func TestDeliverSessionNotificationABusySeatIsNotHeld(t *testing.T) {
	dir, fake, info, target := startLiveMailSeat(t)
	fake.WaitForIdleErrors[info.SessionName] = errors.New("timed out waiting for idle")
	outcome, err := deliverSessionNotification(target, openNudgeBeadStore(dir).Store, fake, notify.Notification{Kind: notify.KindMailArrival, Sender: "human"})
	if err != nil || outcome != notify.OutcomeQueuedLocal {
		t.Fatalf("outcome, err = %q, %v; want %q, nil", outcome, err, notify.OutcomeQueuedLocal)
	}
}

// TestReportMailNotifyHeldSaysOnlyWhatWasSeen: a guard that could not read the
// box does not claim text in it, and a withheld submit admits the typed text.
func TestReportMailNotifyHeldSaysOnlyWhatWasSeen(t *testing.T) {
	for _, tc := range []struct {
		held      mailNotifyHeldError
		want, not string
	}{
		{mailNotifyHeldError{Reason: tmux.NudgeDeferReasonCaptureFailed}, "could not confirm that worker's input box was free (capture_failed)", "unsent text"},
		{mailNotifyHeldError{Reason: tmux.NudgeDeferReasonComposerNotFound}, "could not confirm", "unsent text"},
		{mailNotifyHeldError{Reason: tmux.NudgeDeferReasonHumanDraft}, "unsent text or a dialog (human_draft)", "not submitted"},
		{mailNotifyHeldError{Reason: tmux.NudgeDeferReasonHumanDraft, AfterTyping: true}, "reached the box and was not submitted", "could not confirm"},
		{mailNotifyHeldError{Reason: tmux.NudgeDeferReasonApprovalPrompt, MaybeTyped: true}, "may have reached the box", "could not confirm"},
	} {
		var stderr bytes.Buffer
		reportMailNotifyHeld(&stderr, "gc mail send", "worker", &tc.held)
		if got := stderr.String(); !strings.Contains(got, tc.want) || strings.Contains(got, tc.not) {
			t.Errorf("%+v: %q, want %q and not %q", tc.held, got, tc.want, tc.not)
		}
	}
}

// TestDeliverSessionNotificationDeliveredIsNotHeld is the control: with no
// guard refusal the same seat is woken live and nothing reads as held.
func TestDeliverSessionNotificationDeliveredIsNotHeld(t *testing.T) {
	dir, fake, _, target := startLiveMailSeat(t)
	store := openNudgeBeadStore(dir).Store

	outcome, err := deliverSessionNotification(target, store, fake, notify.Notification{Kind: notify.KindMailArrival, Sender: "human"})
	if err != nil || outcome != notify.OutcomeDelivered {
		t.Fatalf("outcome, err = %q, %v; want %q, nil", outcome, err, notify.OutcomeDelivered)
	}
}

// TestMailSendNotifyHeldTellsTheSender is ga-8xlls0's sender half, end to
// end from doMailSendJSON through the real session transport: the Sent line
// is unchanged and first, stderr carries the held line (not "nudge
// failed"), and --json says held with the reason and notified=false.
func TestMailSendNotifyHeldTellsTheSender(t *testing.T) {
	dir, fake, info, target := startLiveMailSeat(t)
	nudgeStore := openNudgeBeadStore(dir).Store
	fake.NudgeErrors = map[string]error{info.SessionName: heldDraftError(info.SessionName)}
	nf := func(_, messageID string) (string, error) {
		return sendMailNotifyWithOp(target, nudgeStore, fake, "human", messageID)
	}
	recipients := map[string]bool{"human": true, "worker": true}
	wantHeld := "gc mail send: held: worker's input box has unsent text or a dialog (human_draft); the notice is queued for its next safe boundary, not delivered now\n"

	var stdout, stderr bytes.Buffer
	if code := doMailSend(newTestBeadMail(beads.NewMemStore()), events.Discard, recipients, "human", []string{"worker", "urgent"}, nf, &stdout, &stderr); code != 0 {
		t.Fatalf("doMailSend = %d, want 0; stderr: %s", code, stderr.String())
	}
	if got := stdout.String(); got != "Sent message gc-1 to worker\n" {
		t.Fatalf("stdout = %q, want the unchanged Sent line", got)
	}
	if got := stderr.String(); got != wantHeld {
		t.Fatalf("stderr = %q, want %q", got, wantHeld)
	}

	stdout.Reset()
	stderr.Reset()
	if code := doMailSendJSON(newTestBeadMail(beads.NewMemStore()), events.Discard, recipients, "human", []string{"worker", "urgent"}, nf, "", true, &stdout, &stderr); code != 0 {
		t.Fatalf("doMailSendJSON = %d, want 0; stderr: %s", code, stderr.String())
	}
	if got := stderr.String(); got != wantHeld {
		t.Fatalf("json stderr = %q, want %q", got, wantHeld)
	}
	var res mailActionResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decoding %q: %v", stdout.String(), err)
	}
	if !res.OK || !res.Held || res.HeldReason != tmux.NudgeDeferReasonHumanDraft || res.Notified {
		t.Fatalf("result = %+v, want ok, held, held_reason human_draft, notified false", res)
	}
}

// TestMailSendNotifyDeliveredPrintsNoHeldLine is the control: a seat woken
// live (and a notify that returns no error) prints no held line and no
// held field.
func TestMailSendNotifyDeliveredPrintsNoHeldLine(t *testing.T) {
	dir, fake, _, target := startLiveMailSeat(t)
	nudgeStore := openNudgeBeadStore(dir).Store
	recipients := map[string]bool{"human": true, "worker": true}
	for _, tc := range []struct {
		name string
		nf   nudgeFunc
	}{
		{"delivered", func(_, messageID string) (string, error) {
			return sendMailNotifyWithOp(target, nudgeStore, fake, "human", messageID)
		}},
		{"notify-ok", func(_, _ string) (string, error) { return "", nil }},
	} {
		var stdout, stderr bytes.Buffer
		if code := doMailSendJSON(newTestBeadMail(beads.NewMemStore()), events.Discard, recipients, "human", []string{"worker", "fyi"}, tc.nf, "", true, &stdout, &stderr); code != 0 {
			t.Fatalf("%s: doMailSendJSON = %d; stderr: %s", tc.name, code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("%s: stderr = %q, want empty", tc.name, stderr.String())
		}
		if strings.Contains(stdout.String(), `"held`) {
			t.Fatalf("%s: json = %s, want no held field", tc.name, stdout.String())
		}
		var res mailActionResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || !res.Notified {
			t.Fatalf("%s: result = %+v (err %v), want notified", tc.name, res, err)
		}
	}
}

// TestMailSendAllNotifyHeldTellsTheSender: the --all broadcast prints the
// same held line for each held recipient and keeps its Sent lines.
func TestMailSendAllNotifyHeldTellsTheSender(t *testing.T) {
	nf := func(to, _ string) (string, error) {
		return "", &mailNotifyHeldError{Seat: to, Reason: tmux.NudgeDeferReasonQuestionDialog}
	}
	recipients := map[string]bool{"human": true, "worker": true}
	var stdout, stderr bytes.Buffer
	doMailSendAllJSON(newTestBeadMail(beads.NewMemStore()), events.Discard, recipients, "human", []string{"all hands"}, nf, false, &stdout, &stderr)
	if !strings.Contains(stdout.String(), "Sent message gc-1 to worker\n") {
		t.Fatalf("stdout = %q, want the Sent line", stdout.String())
	}
	want := "gc mail send: held: worker's input box has unsent text or a dialog (question_dialog); the notice is queued for its next safe boundary, not delivered now\n"
	if !strings.Contains(stderr.String(), want) || strings.Contains(stderr.String(), "nudge worker failed") {
		t.Fatalf("stderr = %q, want %q and no failure line", stderr.String(), want)
	}
}

// TestMailSendAllJSONNamesTheHeldRecipients: one recipient woken and one held
// is notified=true, so the held one is named beside it.
func TestMailSendAllJSONNamesTheHeldRecipients(t *testing.T) {
	nf := func(to, _ string) (string, error) {
		if to == "held" {
			return "", &mailNotifyHeldError{Seat: to, Reason: tmux.NudgeDeferReasonHumanDraft}
		}
		return "", nil
	}
	recipients := map[string]bool{"human": true, "held": true, "worker": true}
	var stdout, stderr bytes.Buffer
	doMailSendAllJSON(newTestBeadMail(beads.NewMemStore()), events.Discard, recipients, "human", []string{"all hands"}, nf, true, &stdout, &stderr)
	var res mailActionResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decoding %q: %v", stdout.String(), err)
	}
	if !res.Notified || len(res.HeldRecipients) != 1 || res.HeldRecipients[0] != "held" {
		t.Fatalf("notified, held_recipients = %v, %v; want true, [held]", res.Notified, res.HeldRecipients)
	}
}
