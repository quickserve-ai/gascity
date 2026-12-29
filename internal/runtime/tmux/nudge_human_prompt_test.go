package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// The fixtures below are the pane captures platform-lead took, one per key,
// while replaying gc's nudge key sequence against a Claude Code
// AskUserQuestion dialog on a scratch seat (ga-ngrme8, 00:45Z 9/29). Each
// Enter the nudge path sent SELECTED the highlighted option and advanced the
// dialog; the second delivery submitted it as "User answered Claude's
// questions" (ga-ubfc7j).

// questionDialogFixture is the dialog as it stood before the first key.
const questionDialogFixture = `other tool before it. Step 2: when it returns, print the raw answers you
received as a fenced JSON block, then stop.
────────────────────────────────────────────────────────────────────────────
──────────────────────────────────────────────────────────────────────────
←  ☐ Q1  ☐ Q2  ☐ Q3  ☐ Q4  ✔ Submit  →
Which approach would you prefer for this feature?
❯ 1. Alpha approach (Recommended)
2. Beta variant
3. Gamma variant
4. Type something.
────────────────────────────────────────────────────────────────────────────
──────────────────────────────────────────────────────────────────────────
5. Chat about this
Enter to select · Tab/Arrow keys to navigate · Esc to cancel`

// questionDialogAfterEnterFixture is the same dialog after one Enter: Q1 is
// answered (☒) and Q2 is up.
const questionDialogAfterEnterFixture = `other tool before it. Step 2: when it returns, print the raw answers you
received as a fenced JSON block, then stop.
────────────────────────────────────────────────────────────────────────────
──────────────────────────────────────────────────────────────────────────
←  ☒ Q1  ☐ Q2  ☐ Q3  ☐ Q4  ✔ Submit  →
How should we handle configuration?
❯ 1. Environment variables (Recommended)
2. Config file Beta
3. Command-line Gamma
4. Type something.
────────────────────────────────────────────────────────────────────────────
──────────────────────────────────────────────────────────────────────────
5. Chat about this
Enter to select · Tab/Arrow keys to navigate · Esc to cancel`

// questionReviewFixture is the dialog's review page: one Enter here submits
// every answer.
const questionReviewFixture = `Each question has three options; the FIRST option label of each ends with "
(Recommended)", the other two are "Beta" and "Gamma" variants. Do not ca
other tool before it. Step 2: when it returns, print the raw answers you
received as a fenced JSON block, then stop.
────────────────────────────────────────────────────────────────────────────
──────────────────────────────────────────────────────────────────────────
←  ☒ Q1  ☒ Q2  ☒ Q3  ☒ Q4  ✔ Submit  →
Review your answers
● Which approach would you prefer for this feature?
→ Alpha approach (Recommended)
● How should we handle configuration?
→ Environment variables (Recommended)
● Which testing strategy do you prefer?
→ Unit tests (Recommended)
● How should we structure the codebase?
→ Modular (Recommended)
Ready to submit your answers?
❯ 1. Submit answers
2. Cancel`

// approvalPromptFixture is Claude Code's current tool-permission prompt: no
// "This command requires approval" line, so parseApprovalPrompt alone does not
// see it.
const approvalPromptFixture = `⏺ Bash(rm -rf build/)
  ⎿  Running…

────────────────────────────────────────────────────────────────────────────
 Bash command

   rm -rf build/
   Remove the build directory

 Do you want to proceed?
 ❯ 1. Yes
   2. Yes, and don't ask again for rm commands in /repo
   3. No, and tell Claude what to do differently (esc)

 Esc to cancel · Tab to amend`

// legacyApprovalPromptFixture is the older layout parseApprovalPrompt reads
// (kept in step with interaction_test.go).
const legacyApprovalPromptFixture = `● Bash(bd list --assignee=$GC_AGENT --status=in_progress 2>&1)
  ⎿  Running…

────────────────────────────────────────────────────────────────────────────────
 Bash command

   bd list --assignee=$GC_AGENT --status=in_progress 2>&1
   Check for in-progress work (crash recovery)

 This command requires approval

 Do you want to proceed?
 ❯ 1. Yes
   2. Yes, and don't ask again for: bd list:*
   3. No

 Esc to cancel · Tab to amend · ctrl+e to explain`

// idleComposerFixture is an idle Claude pane: an empty composer, the status
// line below it.
const idleComposerFixture = `⏺ Done. The tests pass.
────────────────────────────────────────────────────────────────────────────
❯
────────────────────────────────────────────────────────────────────────────
  cherub@mac /repo (main)
  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)`

// humanDraftFixture is the composer holding a human's half-typed message (the
// canary's "I do" before gc's delivery landed in the middle of it).
const humanDraftFixture = `⏺ Done. The tests pass.
────────────────────────────────────────────────────────────────────────────
❯ I do
────────────────────────────────────────────────────────────────────────────
  cherub@mac /repo (main)
  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)`

// noBoxScrollbackFixture is a pane captured from a scratch tmux (ga-bz7eo5
// reproduction): Claude scrollback holding an echo of a past prompt, and no
// composer box anywhere. Before the fix the guard called the echo a person's
// draft (human_draft) and held the seat until a person pressed a key.
const noBoxScrollbackFixture = `❯ Run 'gc prime', check your hook and inbox, then execute what's assigned
⏺ Done. Two beads re-dated; mailed the mayor.
⏺ Bash(gc bd list --assignee krieger)
  ⎿  3 open
✻ Thinking…`

// busyFixture is the pane after a submitted turn started.
const busyFixture = `❯ <system-reminder> nudge
✽ Garnishing… (10s · ↓ 853 tokens)
────────────────────────────────────────────────────────────────────────────
❯
────────────────────────────────────────────────────────────────────────────
  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)`

// quotedDialogAboveComposerFixture is an idle pane whose SCROLLBACK quotes a
// question dialog (a seat reading these very captures). The live composer is
// below it, so nothing on screen is waiting for an answer.
const quotedDialogAboveComposerFixture = `⏺ The bead's pane capture reads:
  ←  ☐ Q1  ☐ Q2  ✔ Submit  →
  Which approach would you prefer for this feature?
  ❯ 1. Alpha approach (Recommended)
  2. Beta variant
  Enter to select · Tab/Arrow keys to navigate · Esc to cancel
  Do you want to proceed?
  ❯ 1. Yes
  2. No
────────────────────────────────────────────────────────────────────────────
❯
────────────────────────────────────────────────────────────────────────────
  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)`

// panePromptExecutor is a scripted Claude pane for driving NudgeSession end to
// end without a tmux server. capture-pane returns the current screen; an Enter
// may swap the screen (onEnter), which is how a test makes the pane go busy or
// raises a dialog after the first submit.
type panePromptExecutor struct {
	mu         sync.Mutex
	attached   bool
	screen     string
	captureErr error
	provider   string
	// styled answers capture-pane -e (the text-attribute read); empty means
	// the screen itself, which carries no attributes.
	styled    string
	styledErr error
	// clients overrides #{session_attached} (a client COUNT); empty means
	// "1" when attached, else "0".
	clients string
	// failLiteral makes the first N literal sends fail with tmux's transient
	// "not in a mode"; afterFail is the screen once one has failed.
	failLiteral int
	afterFail   string
	onEnter     func(n int) string
	// onType, when set, returns the screen once text has been typed (a
	// literal send-keys) or pasted (paste-buffer): what the composer shows
	// before the first Enter. Multi-line claude nudges take the paste path.
	onType func(text string) string
	// pasteBuf holds the text load-buffer read, for the paste-buffer after it.
	pasteBuf string
	// activity answers list-clients' "#{client_tty} #{client_activity}" lines
	// (one per attached client; a unix-second input mark each).
	// activityAfterText, when set, replaces it once text has gone in: a
	// person's keystroke after our paste, or a client joining or leaving.
	activity          string
	activityAfterText string
	// textCaptures, when set, scripts the plain captures taken once text
	// has gone in: the i-th returns textCaptures[i], the last repeating.
	textCaptures []string
	textIn       bool
	// afterDebounce, when set, is the screen plain captures show from 200ms
	// after text went in: a person acting during the paste debounce.
	afterDebounce string
	// cleared, when set, is the screen once a clearing press (C-u, sent with
	// C-k by the verified clear, upstream #6832) lands before any text went
	// in: the input box emptied.
	cleared  string
	textInAt time.Time
	captures int
	calls    [][]string
	enters   int
}

func (f *panePromptExecutor) execute(args []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string(nil), args...))
	if row, ok := fakeAgentPaneRow(args); ok {
		return row, nil
	}
	switch {
	case tmuxArgsContain(args, "capture-pane") && tmuxArgsContain(args, "-e"):
		if f.styledErr != nil {
			return "", f.styledErr
		}
		if f.styled != "" {
			return f.styled, nil
		}
		return f.screen, nil
	case tmuxArgsContain(args, "capture-pane"):
		if f.captureErr != nil {
			return "", f.captureErr
		}
		if f.afterDebounce != "" && f.textIn && time.Since(f.textInAt) >= 200*time.Millisecond {
			f.screen = f.afterDebounce
		}
		// Once an Enter has gone in and onEnter scripts the screen after it,
		// that screen wins: the scripted reads describe the composer BEFORE
		// the submit.
		if f.textIn && len(f.textCaptures) > 0 && (f.onEnter == nil || f.enters == 0) {
			f.screen = f.textCaptures[min(f.captures, len(f.textCaptures)-1)]
			f.captures++
		}
		return f.screen, nil
	case tmuxArgsContain(args, clientCountProbe):
		if f.clients != "" {
			return countAnswer(args, f.clients), nil
		}
		if f.attached {
			return countAnswer(args, "1"), nil
		}
		return countAnswer(args, "0"), nil
	case tmuxArgsContain(args, "list-clients"):
		// The session's input high-water mark (list-clients). Unset means
		// the read answers nothing, as a session with no client does.
		if f.textIn && f.activityAfterText != "" {
			return f.activityAfterText, nil
		}
		return f.activity, nil
	case tmuxArgsContain(args, "#{bracket_paste_flag}"):
		return "1", nil
	case tmuxArgsContain(args, "#{pane_pid}"):
		return "", nil
	case tmuxArgsContain(args, "list-panes"):
		return "%1\tclaude\t1", nil
	case tmuxArgsContain(args, "list-windows"):
		return "1700000000", nil
	case tmuxArgsContain(args, "show-environment"):
		if args[len(args)-1] == "GC_PROVIDER" {
			if f.provider != "" {
				return "GC_PROVIDER=" + f.provider, nil
			}
			return "GC_PROVIDER=claude", nil
		}
		return "", errors.New("unknown variable: " + args[len(args)-1])
	case tmuxArgsContain(args, "load-buffer"):
		// The paste's temp file is removed once the paste is done, so read
		// it now.
		data, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return "", err
		}
		f.pasteBuf = string(data)
	case tmuxArgsContain(args, "paste-buffer"):
		f.textIn = true
		f.textInAt = time.Now()
		if f.onType != nil {
			if next := f.onType(f.pasteBuf); next != "" {
				f.screen = next
			}
		}
	case tmuxArgsContain(args, "send-keys") && tmuxArgsContain(args, "-l") && f.failLiteral > 0:
		f.failLiteral--
		if f.afterFail != "" {
			f.screen = f.afterFail
		}
		return "", errors.New("not in a mode")
	case tmuxArgsContain(args, "send-keys"):
		if tmuxArgsContain(args, "-l") && !f.textIn {
			f.textIn, f.textInAt = true, time.Now()
		}
		if tmuxArgsContain(args, "-l") && f.onType != nil {
			if next := f.onType(args[len(args)-1]); next != "" {
				f.screen = next
			}
		}
		if !tmuxArgsContain(args, "-l") && !f.textIn && f.cleared != "" && tmuxArgsContain(args, "C-u") {
			f.screen = f.cleared
		}
		if !tmuxArgsContain(args, "-l") && args[len(args)-1] == "Enter" {
			f.enters++
			if f.onEnter != nil {
				if next := f.onEnter(f.enters); next != "" {
					f.screen = next
				}
			}
		}
	}
	return "", nil
}

func (f *panePromptExecutor) executeCtx(_ context.Context, args []string) (string, error) {
	return f.execute(args)
}

// keyCalls returns every call that put input into the pane: send-keys of any
// kind (C-u, literal text, Enter, a survey digit) and bracketed pastes.
func (f *panePromptExecutor) keyCalls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if tmuxArgsContain(c, "send-keys") || tmuxArgsContain(c, "paste-buffer") {
			out = append(out, c)
		}
	}
	return out
}

// sentKey reports whether a non-literal send-keys carried key. One call can
// carry several keys: the verified clear presses C-u C-k together (#6832).
func (f *panePromptExecutor) sentKey(key string) bool {
	for _, c := range f.keyCalls() {
		if tmuxArgsContain(c, "-l") {
			continue
		}
		for i := len(c) - 1; i >= 0 && c[i] != "-t"; i-- {
			if c[i] == key && i > 0 && c[i-1] != "-t" {
				return true
			}
		}
	}
	return false
}

// readInputBoxBeforeText reports whether the input box was read for the clear
// (a joined, styled capture: captureInputLines) before any text went in.
func (f *panePromptExecutor) readInputBoxBeforeText() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if tmuxArgsContain(c, "send-keys") && tmuxArgsContain(c, "-l") || tmuxArgsContain(c, "paste-buffer") {
			return false
		}
		if tmuxArgsContain(c, "capture-pane") && tmuxArgsContain(c, "-J") {
			return true
		}
	}
	return false
}

func (f *panePromptExecutor) typed() []string {
	var out []string
	for _, c := range f.keyCalls() {
		if tmuxArgsContain(c, "-l") {
			out = append(out, c[len(c)-1])
		}
	}
	return out
}

func (f *panePromptExecutor) enterCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enters
}

var guardSessionSeq atomic.Int64

// newGuardTestTmux returns a Tmux wired to fe and a session name unique to the
// test, so the package-level per-session nudge lock never serializes two tests.
func newGuardTestTmux(fe *panePromptExecutor) (*Tmux, string) {
	tm := NewTmuxWithConfig(DefaultConfig())
	tm.exec = fe
	return tm, fmt.Sprintf("guard-test-%d", guardSessionSeq.Add(1))
}

func TestSnapshotIdleHumanPrompts(t *testing.T) {
	for _, tt := range []struct {
		name     string
		screen   string
		styled   string
		provider string
		attached bool
		wantIdle bool
		// wantApproval: Pending reports the prompt as upstream's answerable
		// approval (#6832's parser reads this layout), not as a terminal-only
		// human-input interaction; Respond is upstream's answer by label.
		wantApproval bool
		// menu: a menu waits for a choice, so upstream's snapshot answers
		// neither idle nor busy but runtime.ErrIdleIndeterminate.
		menu bool
	}{
		{name: "detached question", screen: questionDialogFixture, menu: true},
		{name: "detached approval", screen: approvalPromptFixture, wantApproval: true, menu: true},
		{name: "human draft", screen: humanDraftFixture, attached: true},
		{name: "shell-mode draft below an echoed prompt", screen: "❯ an old prompt\n" + composerFixture(shellModeLine+"ls -la"), attached: true},
		// Unsent text on a DETACHED pane is not a human's draft to the
		// lifecycle paths: on such a pane it is far more often gc's own
		// (a dropped-Enter nudge, a cut paste), nothing could clear it, and
		// the hold would never expire. The nudge guard applies the same rule.
		{name: "detached draft does not hold", screen: humanDraftFixture, wantIdle: true},
		// A bare numbered chooser (Claude's usage-limit "Stop and wait /
		// Upgrade" has this shape) is not a question dialog: Pending reports
		// nothing for it. Upstream no longer calls such a pane idle.
		{name: "selection prompt does not hold", screen: "⏺ You've used your limit.\nPick one\n❯ 1. Stop and wait\n  2. Upgrade\n", wantIdle: true, menu: true},
		// ga-fu4dtk: a confirm dialog holds an ATTACHED Claude seat, as it did
		// before the change (its cursor row read as a person's draft then),
		// and a detached one does not, as before.
		{name: "attached folder-trust prompt holds", screen: readTrustFixture(t), attached: true},
		{name: "detached folder-trust prompt does not hold", screen: readTrustFixture(t), wantIdle: true},
		{name: "idle composer", screen: idleComposerFixture, wantIdle: true},
		{name: "quoted dialog", screen: quotedDialogAboveComposerFixture, wantIdle: true},
		{name: "other provider placeholder", screen: humanDraftFixture, provider: "codex", wantIdle: true},
		// ga-bz7eo5: an attached pane with no composer box and a prompt echo in
		// scrollback is not a person's draft, so the lifecycle paths do not
		// hold the seat on it (krieger was held 49 h this way).
		{name: "attached, no box, prompt echo does not hold", screen: strings.Replace(noBoxScrollbackFixture, "\n✻ Thinking…", "", 1), attached: true, wantIdle: true},
		{
			name: "faint placeholder", attached: true, wantIdle: true,
			screen: strings.Replace(idleComposerFixture, "❯\n", "❯ Try a question\n", 1),
			styled: strings.Replace(idleComposerFixture, "❯\n", "❯ \x1b[2mTry a question\x1b[0m\n", 1),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: tt.screen, styled: tt.styled, attached: tt.attached, provider: tt.provider}
			tm, session := newGuardTestTmux(fe)
			idle, err := tm.SnapshotIdle(session)
			switch {
			case tt.menu:
				if !errors.Is(err, runtime.ErrIdleIndeterminate) || idle {
					t.Fatalf("SnapshotIdle() = %v, %v; want ErrIdleIndeterminate for a waiting menu", idle, err)
				}
			case err != nil:
				t.Fatal(err)
			case idle != tt.wantIdle:
				t.Fatalf("SnapshotIdle() = %v, want %v", idle, tt.wantIdle)
			}
			pending, err := tm.Pending(session)
			if err != nil {
				t.Fatal(err)
			}
			if (pending == nil) != tt.wantIdle {
				t.Fatalf("Pending() = %+v, want pending=%v", pending, !tt.wantIdle)
			}
			if tt.wantApproval {
				// The terminal-only reading must not shadow an approval
				// upstream can answer: it is the fallback for what upstream's
				// parser does not read.
				if pending.Kind != "approval" || strings.HasPrefix(pending.RequestID, humanPromptRequestPrefix) {
					t.Fatalf("Pending() = %+v, want upstream's approval interaction", pending)
				}
				return
			}
			if pending != nil {
				err := tm.Respond(session, runtime.InteractionResponse{RequestID: pending.RequestID, Action: "approve"})
				if (!errors.Is(err, runtime.ErrInteractionUnsupported) && !errors.Is(err, runtime.ErrInteractionActionUnavailable)) || len(fe.keyCalls()) != 0 {
					t.Fatalf("terminal-only interaction response = %v, keys=%v", err, fe.keyCalls())
				}
			}
		})
	}
}

const guardTestNudge = "<system-reminder> You have a deferred reminder: check the queue </system-reminder>"

func assertDeferred(t *testing.T, err error, wantReason string) {
	t.Helper()
	if !errors.Is(err, ErrNudgeDeferredHumanPrompt) {
		t.Fatalf("NudgeSession() = %v, want ErrNudgeDeferredHumanPrompt", err)
	}
	if reason, _ := NudgeDeferredReason(err); reason != wantReason {
		t.Fatalf("deferral reason = %q, want %q (err: %v)", reason, wantReason, err)
	}
}

// TestNudgeSessionSendsNoKeysIntoAHumanPrompt is the ga-ubfc7j regression. A
// pane showing a question dialog, its review page or an approval prompt is
// quiet and shows no spinner, so the nudge path used to type into it and press
// Enter up to three times: each Enter picked the highlighted option. Now the
// nudge must send nothing at all -- not the C-u clear, not the survey digit,
// not the text, not Enter -- and say why.
func TestNudgeSessionSendsNoKeysIntoAHumanPrompt(t *testing.T) {
	tests := []struct {
		name       string
		screen     string
		attached   bool
		wantReason string
	}{
		{name: "question dialog, detached", screen: questionDialogFixture, wantReason: NudgeDeferReasonQuestionDialog},
		{name: "question dialog, attached", screen: questionDialogFixture, attached: true, wantReason: NudgeDeferReasonQuestionDialog},
		{name: "question dialog after one answer", screen: questionDialogAfterEnterFixture, wantReason: NudgeDeferReasonQuestionDialog},
		{name: "review your answers page", screen: questionReviewFixture, wantReason: NudgeDeferReasonQuestionDialog},
		{name: "approval prompt", screen: approvalPromptFixture, wantReason: NudgeDeferReasonApprovalPrompt},
		{name: "legacy approval prompt", screen: legacyApprovalPromptFixture, wantReason: NudgeDeferReasonApprovalPrompt},
		{name: "human draft on an attached session", screen: humanDraftFixture, attached: true, wantReason: NudgeDeferReasonHumanDraft},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: tt.screen, attached: tt.attached}
			tm, session := newGuardTestTmux(fe)

			err := tm.NudgeSession(session, guardTestNudge)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("NudgeSession sent %d key call(s) into a pane holding a human prompt: %q", len(keys), keys)
			}
			assertDeferred(t, err, tt.wantReason)
		})
	}
}

// TestNudgeSessionFailsClosedWhenThePaneCannotBeRead: if the guard cannot see
// the pane it cannot rule a dialog out, so it must not type.
func TestNudgeSessionFailsClosedWhenThePaneCannotBeRead(t *testing.T) {
	fe := &panePromptExecutor{screen: idleComposerFixture, captureErr: errors.New("capture-pane: transient")}
	tm, session := newGuardTestTmux(fe)

	err := tm.NudgeSession(session, guardTestNudge)
	if keys := fe.keyCalls(); len(keys) != 0 {
		t.Fatalf("NudgeSession typed into a pane it could not read: %q", keys)
	}
	assertDeferred(t, err, NudgeDeferReasonCaptureFailed)
}

// TestNudgeSessionDoesNotReEnterIntoADialogRaisedByTheFirstEnter: the first
// Enter submits the text this delivery typed, and the agent may answer it by
// raising a question dialog before a busy spinner is ever observed. The old
// retry loop then re-sent Enter twice more -- answering the dialog. A re-send
// is only allowed while the composer still holds the typed text.
func TestNudgeSessionDoesNotReEnterIntoADialogRaisedByTheFirstEnter(t *testing.T) {
	fe := &panePromptExecutor{screen: idleComposerFixture}
	fe.onEnter = func(n int) string {
		switch n {
		case 1:
			return questionDialogFixture
		default:
			return questionDialogAfterEnterFixture
		}
	}
	tm, session := newGuardTestTmux(fe)

	_ = tm.NudgeSession(session, guardTestNudge)
	if got := fe.enterCount(); got != 1 {
		t.Fatalf("Enter sent %d times; want exactly 1 -- every Enter after the first answered the dialog the agent raised", got)
	}
}

// TestNudgeSessionReEntersOnlyWhileTheTypedTextIsStillDrafted keeps the ga-bwm
// repair: a first Enter that was dropped leaves the typed text in the
// composer, and that (and only that) earns a re-send.
func TestNudgeSessionReEntersOnlyWhileTheTypedTextIsStillDrafted(t *testing.T) {
	drafted := composerFixture("❯ " + guardTestNudge)
	// The composer is empty until the nudge types; the verified clear before
	// it (#6832) checks a draft present before typing actually empties.
	fe := &panePromptExecutor{screen: idleComposerFixture}
	fe.onType = func(string) string { return drafted }
	fe.onEnter = func(n int) string {
		if n == 2 {
			return busyFixture
		}
		return ""
	}
	tm, session := newGuardTestTmux(fe)

	if err := tm.NudgeSession(session, guardTestNudge); err != nil {
		t.Fatalf("NudgeSession() = %v, want nil (the second Enter submitted)", err)
	}
	if got := fe.enterCount(); got != 2 {
		t.Fatalf("Enter sent %d times, want 2 (first dropped, one re-send while the text was still drafted)", got)
	}
}

// TestNudgeSessionDeliversIntoAnIdleComposer is the control: an ordinary idle
// pane still gets the detached clear, the text and one Enter, exactly as
// before. The clear is upstream's verified one (#6832): it reads the input box
// and, finding it empty, sends no key into it.
func TestNudgeSessionDeliversIntoAnIdleComposer(t *testing.T) {
	fe := &panePromptExecutor{screen: idleComposerFixture}
	fe.onEnter = func(int) string { return busyFixture }
	tm, session := newGuardTestTmux(fe)

	if err := tm.NudgeSession(session, guardTestNudge); err != nil {
		t.Fatalf("NudgeSession() = %v, want nil", err)
	}
	if !fe.readInputBoxBeforeText() {
		t.Fatal("no clear on a detached idle pane: the input box was not read before typing")
	}
	if typed := fe.typed(); len(typed) != 1 || typed[0] != guardTestNudge {
		t.Fatalf("typed = %q, want the nudge once", typed)
	}
	if got := fe.enterCount(); got != 1 {
		t.Fatalf("Enter sent %d times, want 1", got)
	}
}

// TestNudgeSessionClearsAStaleDraftOnADetachedSession pins why only an
// ATTACHED draft defers: with no client attached no human can be typing, so a
// draft on the line is an earlier nudge's lost submit (ga-bwm), and the C-u
// clear that replaces it is still right (ra-3x46cy).
func TestNudgeSessionClearsAStaleDraftOnADetachedSession(t *testing.T) {
	fe := &panePromptExecutor{screen: humanDraftFixture, cleared: idleComposerFixture}
	fe.onEnter = func(int) string { return busyFixture }
	tm, session := newGuardTestTmux(fe)

	if err := tm.NudgeSession(session, guardTestNudge); err != nil {
		t.Fatalf("NudgeSession() = %v, want nil", err)
	}
	if !fe.sentKey("C-u") {
		t.Fatal("no C-u clear before typing over a detached draft")
	}
	if typed := fe.typed(); len(typed) != 1 {
		t.Fatalf("typed = %q, want the nudge once", typed)
	}
}

// TestFeedbackSurveyDetectorNeverMatchesAQuestionDialog: the survey dismissal
// sends a DIGIT, and on a question dialog a digit selects an option.
func TestFeedbackSurveyDetectorNeverMatchesAQuestionDialog(t *testing.T) {
	for name, screen := range map[string]string{
		"question dialog":       questionDialogFixture,
		"question after answer": questionDialogAfterEnterFixture,
		"review page":           questionReviewFixture,
		"approval prompt":       approvalPromptFixture,
		"legacy approval":       legacyApprovalPromptFixture,
	} {
		if runtime.ContainsFeedbackSurveyModal(screen) {
			t.Errorf("%s: ContainsFeedbackSurveyModal = true; its dismissal would type a digit into the dialog", name)
		}
	}
}

// TestClassifyHumanPrompt pins the detector itself, including the screens it
// must NOT flag: a stalled seat is the cost of every false positive.
func TestClassifyHumanPrompt(t *testing.T) {
	tests := []struct {
		name     string
		screen   string
		attached bool
		want     string
	}{
		{name: "question dialog", screen: questionDialogFixture, want: NudgeDeferReasonQuestionDialog},
		{name: "review page", screen: questionReviewFixture, want: NudgeDeferReasonQuestionDialog},
		{name: "approval prompt", screen: approvalPromptFixture, want: NudgeDeferReasonApprovalPrompt},
		{name: "legacy approval prompt", screen: legacyApprovalPromptFixture, want: NudgeDeferReasonApprovalPrompt},
		{name: "attached human draft", screen: humanDraftFixture, attached: true, want: NudgeDeferReasonHumanDraft},
		{name: "detached draft", screen: humanDraftFixture, want: ""},
		{name: "idle composer", screen: idleComposerFixture, want: ""},
		{name: "idle composer, attached", screen: idleComposerFixture, attached: true, want: ""},
		{name: "busy pane", screen: busyFixture, want: ""},
		{name: "dialog quoted in scrollback above the live composer", screen: quotedDialogAboveComposerFixture, attached: true, want: ""},
		{name: "dialog quoted above a shell-mode box", screen: strings.Replace(quotedDialogAboveComposerFixture, "\n❯", "\n"+shellModeLine, 1), attached: true, want: NudgeDeferReasonShellMode},
		{name: "the same, drafts not judged", screen: strings.Replace(quotedDialogAboveComposerFixture, "\n❯", "\n"+shellModeLine, 1), want: NudgeDeferReasonQuestionDialog},
		{name: "feedback survey (its own dismissal handles it)", screen: feedbackSurveySessionFixture, want: ""},
		{name: "attached gc draft left by a lost submit", screen: composerFixture("❯ <system-reminder> earlier nudge </system-reminder>"), attached: true, want: ""},
		{name: "attached unclosed reminder: not only gc's (ga-da5vmz)", screen: composerFixture("❯ <system-reminder> earlier nudge"), attached: true, want: NudgeDeferReasonHumanDraft},
		{name: "attached boxed empty composer", screen: feedbackSurveySessionFixture, attached: true, want: ""},
		{name: "generic numbered selection", screen: "Pick one\n❯ 1. Red\n  2. Blue\n", want: NudgeDeferReasonSelectionPrompt},
		{name: "a numbered list with no cursor is prose", screen: "Plan:\n1. Red\n2. Blue\n❯ \n", want: ""},
		// ga-bz7eo5: no composer box, only a scrollback echo of a past prompt.
		// It is not a person's draft; the guard says it could not find the box.
		{name: "attached, no box, prompt echo in scrollback", screen: noBoxScrollbackFixture, attached: true, want: NudgeDeferReasonComposerNotFound},
		{name: "detached, no box, prompt echo in scrollback", screen: noBoxScrollbackFixture, want: ""},
		{name: "attached, no box, only gc's own reminder echoed", screen: "❯ <system-reminder> earlier nudge </system-reminder>\n⏺ Done.", attached: true, want: ""},
		{name: "attached, no box, no prompt line at all", screen: "⏺ Done.\n✻ Thinking…", attached: true, want: ""},
		{name: "attached, box, draft below an echoed prompt is still a human draft", screen: "❯ an old prompt\n" + composerFixture("❯ I do"), attached: true, want: NudgeDeferReasonHumanDraft},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHumanPrompt(strings.Split(tt.screen, "\n"), DefaultReadyPromptPrefix, tt.attached)
			if got != tt.want {
				t.Fatalf("classifyHumanPrompt() = %q, want %q", got, tt.want)
			}
		})
	}
}

// Per-caller refusals (scope correction, 9/29): every path that types into a
// seat's pane reaches the same chokepoint -- the text senders
// (sendKeysLiteralWithRetry / sendStartupKeysLiteralWithRetry) and the submit
// sender (sendNudgeSubmitSequence) -- so none of them can type into a
// question dialog. Callers 1 and 2 (NudgeSession detached / attached) are the
// "question dialog, detached/attached" cases of
// TestNudgeSessionSendsNoKeysIntoAHumanPrompt.

// Caller 3: Provider.Nudge waits for idle and then sends ANYWAY when the wait
// times out. The send-anyway must still be refused.
func TestProviderNudgeRefusesAQuestionDialogAfterItsIdleWait(t *testing.T) {
	fe := &panePromptExecutor{screen: questionDialogFixture}
	tm, session := newGuardTestTmux(fe)
	tm.cfg.NudgeIdleTimeout = 300 * time.Millisecond
	p := &Provider{tm: tm}

	err := p.Nudge(session, runtime.TextContent(guardTestNudge))
	if keys := fe.keyCalls(); len(keys) != 0 {
		t.Fatalf("Provider.Nudge sent %d key call(s) into a question dialog: %q", len(keys), keys)
	}
	assertDeferred(t, err, NudgeDeferReasonQuestionDialog)
}

// Caller 4: the startup nudge path (nudgeStartupSession, driven by the
// 2/4/6/8 s ladder in sendStartupNudgeWithRetry).
func TestStartupNudgeSendsNoKeysIntoAQuestionDialog(t *testing.T) {
	fe := &panePromptExecutor{screen: questionDialogFixture}
	tm, session := newGuardTestTmux(fe)

	err := tm.nudgeStartupSession(session, "startup role prompt")
	if keys := fe.keyCalls(); len(keys) != 0 {
		t.Fatalf("startup nudge sent %d key call(s) into a question dialog: %q", len(keys), keys)
	}
	assertDeferred(t, err, NudgeDeferReasonQuestionDialog)
}

// NudgePane, the pane-addressed sibling of NudgeSession.
func TestNudgePaneSendsNoKeysIntoAQuestionDialog(t *testing.T) {
	fe := &panePromptExecutor{screen: questionDialogFixture}
	tm, _ := newGuardTestTmux(fe)

	err := tm.NudgePane("%1", guardTestNudge)
	if keys := fe.keyCalls(); len(keys) != 0 {
		t.Fatalf("NudgePane sent %d key call(s) into a question dialog: %q", len(keys), keys)
	}
	assertDeferred(t, err, NudgeDeferReasonQuestionDialog)
}

// The chokepoint itself: each sender refuses on its own, whoever calls it.
func TestNudgeKeySendersRefuseAQuestionDialog(t *testing.T) {
	senders := map[string]func(tm *Tmux) error{
		"sendKeysLiteralWithRetry": func(tm *Tmux) error {
			return tm.sendKeysLiteralWithRetry(context.Background(), "%1", guardTestNudge, time.Second)
		},
		"sendStartupKeysLiteralWithRetry": func(tm *Tmux) error {
			return tm.sendStartupKeysLiteralWithRetry(context.Background(), "%1", guardTestNudge, "claude", time.Second)
		},
		"sendNudgeSubmitSequence": func(tm *Tmux) error {
			return tm.sendNudgeSubmitSequence(context.Background(), "%1", []string{"Enter"})
		},
	}
	for name, send := range senders {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: questionDialogFixture}
			tm, _ := newGuardTestTmux(fe)
			err := send(tm)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("%s sent %d key call(s) into a question dialog: %q", name, len(keys), keys)
			}
			assertDeferred(t, err, NudgeDeferReasonQuestionDialog)
		})
	}
}

// TestStartupNudgeRefusedByTheGuardDoesNotFailTheStart pins what caller 4's
// ladder does with the refusal. Nothing was typed, and the session itself is
// verified alive, so -- like an unconfirmed startup submit -- the start
// proceeds with a warning and a durable artifact rather than being torn down
// (a teardown would kill the pane a person may be answering). The ladder does
// not retry it: the prompt on screen needs a human, not a timer.
func TestStartupNudgeRefusedByTheGuardDoesNotFailTheStart(t *testing.T) {
	ops := &fakeStartOps{
		hasSessionResult:           true,
		sendKeysErr:                &NudgeDeferredError{Session: "test", Reason: NudgeDeferReasonQuestionDialog, Stage: nudgeGuardStageBeforeType},
		recordUnconfirmedNudgePath: "/city/.gc/sessions/test/startup-nudge-unconfirmed.log",
	}
	cfg := runtime.Config{Command: "claude", Nudge: "startup prompt"}

	if err := doStartSession(context.Background(), ops, "test", cfg, DefaultConfig().SetupTimeout); err != nil {
		t.Fatalf("doStartSession = %v, want nil: a startup nudge refused by the human-prompt guard sent nothing and must not tear the session down", err)
	}
	callsByMethod(t, ops, "sendKeys", 1)
	callsByMethod(t, ops, "recordUnconfirmedNudge", 1)
}

// Claude's empty composer on a fresh session, captured with and without text
// attributes (capture-pane -e) from a live Claude Code pane on 2026-09-29:
// the prompt glyph is drawn plain and the placeholder faint (SGR 2).
const placeholderComposerFixture = `⏺ Done. The tests pass.
────────────────────────────────────────────────────────────────────────────
❯ Try "how does <filepath> work?"
────────────────────────────────────────────────────────────────────────────
  cherub@mac /repo (main)
  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)`

const placeholderComposerStyledFixture = "⏺ Done. The tests pass.\n" +
	"\x1b[38;5;244m────────────────────────────────────────────────────────────────────────────\n" +
	"\x1b[39m❯\u00a0\x1b[2mTry\x1b[0m \x1b[2m\"how\x1b[0m \x1b[2mdoes\x1b[0m \x1b[2m<filepath>\x1b[0m \x1b[2mwork?\"\x1b[0m\n" +
	"\x1b[38;5;244m────────────────────────────────────────────────────────────────────────────\n" +
	"\x1b[39m  \x1b[32mcherub@mac\x1b[38;5;246m \x1b[34m/repo (main)\x1b[39m\n" +
	"  \x1b[38;5;246m--\x1b[39m \x1b[38;5;246mINSERT\x1b[39m \x1b[38;5;246m--\x1b[39m ⏵⏵ bypass permissions on (shift+tab to cycle)"

// humanDraftAfterPlaceholderStyledFixture: the person typed "I do" and the
// rest of the line is still faint; the typed part is a draft.
const humanDraftAfterPlaceholderStyledFixture = "⏺ Done. The tests pass.\n" +
	"\x1b[38;5;244m────────────────────────────────────────────────────────────────────────────\n" +
	"\x1b[39m❯\u00a0I do \x1b[2mmore\x1b[0m\n" +
	"\x1b[38;5;244m────────────────────────────────────────────────────────────────────────────\n" +
	"\x1b[39m  cherub@mac /repo (main)\n" +
	"  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)"

func TestStripTerminalStyle(t *testing.T) {
	tests := []struct {
		name, in, want string
		dropFaint      bool
	}{
		{name: "placeholder kept", in: "\x1b[39m❯ \x1b[2mTry\x1b[0m \x1b[2mit\x1b[0m", want: "❯ Try it"},
		{name: "placeholder dropped", in: "\x1b[39m❯ \x1b[2mTry\x1b[0m \x1b[2mit\x1b[0m", dropFaint: true, want: "❯  "},
		{name: "22 ends faint", in: "\x1b[2mghost\x1b[22mtyped", dropFaint: true, want: "typed"},
		{name: "empty SGR ends faint", in: "\x1b[2mghost\x1b[mtyped", dropFaint: true, want: "typed"},
		{name: "color index 2 is not faint", in: "\x1b[38;5;2mgreen\x1b[39m", dropFaint: true, want: "green"},
		{name: "truecolor args skipped", in: "\x1b[38;2;2;2;2mgrey", dropFaint: true, want: "grey"},
		{name: "faint combined with color", in: "\x1b[2;38;5;246mdim\x1b[0m", dropFaint: true, want: ""},
		{name: "hyperlink OSC stripped", in: "\x1b]8;id=x;https://e.x/\x1b\\link\x1b]8;;\x07", want: "link"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripTerminalStyle(tt.in, tt.dropFaint); got != tt.want {
				t.Fatalf("stripTerminalStyle(%q, %v) = %q, want %q", tt.in, tt.dropFaint, got, tt.want)
			}
		})
	}
}

// TestNudgeSessionTreatsFaintPlaceholderAsAnEmptyComposer: on an attached
// Claude seat the empty composer shows faint placeholder text, which a plain
// capture reads as a human's draft. Deferring on it would hold every nudge to
// an attached seat until the person typed and submitted, so the guard re-reads
// the composer's text attributes and discounts faint runs, and only those.
func TestNudgeSessionTreatsFaintPlaceholderAsAnEmptyComposer(t *testing.T) {
	t.Run("placeholder only: delivers", func(t *testing.T) {
		fe := &panePromptExecutor{screen: placeholderComposerFixture, styled: placeholderComposerStyledFixture, attached: true}
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)
		if err := tm.NudgeSession(session, guardTestNudge); errors.Is(err, ErrNudgeDeferredHumanPrompt) {
			t.Fatalf("NudgeSession() deferred on a faint placeholder: %v", err)
		}
		if len(fe.keyCalls()) == 0 {
			t.Fatal("NudgeSession sent no keys into an empty composer showing a placeholder")
		}
	})
	t.Run("typed text before the faint tail: defers", func(t *testing.T) {
		fe := &panePromptExecutor{screen: humanDraftFixture, styled: humanDraftAfterPlaceholderStyledFixture, attached: true}
		tm, session := newGuardTestTmux(fe)
		err := tm.NudgeSession(session, guardTestNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("NudgeSession typed into a human draft: %q", keys)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("attribute read fails: defers", func(t *testing.T) {
		fe := &panePromptExecutor{screen: placeholderComposerFixture, styledErr: errors.New("capture-pane: transient"), attached: true}
		tm, session := newGuardTestTmux(fe)
		err := tm.NudgeSession(session, guardTestNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("NudgeSession typed with the attribute read failing: %q", keys)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	// ga-bz7eo5 review: with no box drawn, a faint placeholder is still an
	// empty composer and delivers; a failed attribute read still defers.
	noBox := func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(s, rule+"\n", ""), "\x1b[38;5;244m"+rule+"\n", "")
	}
	t.Run("no box, placeholder only: delivers", func(t *testing.T) {
		fe := &panePromptExecutor{screen: noBox(placeholderComposerFixture), styled: noBox(placeholderComposerStyledFixture), attached: true}
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)
		if err := tm.NudgeSession(session, guardTestNudge); errors.Is(err, ErrNudgeDeferredHumanPrompt) {
			t.Fatalf("NudgeSession() deferred on a faint placeholder with no box: %v", err)
		}
		if len(fe.keyCalls()) == 0 {
			t.Fatal("NudgeSession sent no keys into an empty no-box composer showing a placeholder")
		}
	})
	t.Run("no box, attribute read fails: defers as composer_not_found", func(t *testing.T) {
		fe := &panePromptExecutor{screen: noBox(placeholderComposerFixture), styledErr: errors.New("capture-pane: transient"), attached: true}
		tm, session := newGuardTestTmux(fe)
		err := tm.NudgeSession(session, guardTestNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("NudgeSession typed with no box and the attribute read failing: %q", keys)
		}
		assertDeferred(t, err, NudgeDeferReasonComposerNotFound)
	})
}

const rule = "────────────────────────────────────────────────────────────────────────────"

// composerFixture draws Claude's composer box holding body, with scrollback
// above and the status line below.
func composerFixture(body string) string {
	return "⏺ Done. The tests pass.\n" + rule + "\n" + body + "\n" + rule + "\n" +
		"  cherub@mac /repo (main)\n  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)"
}

// shellModeLine opens Claude's composer in shell mode: "!" and a no-break
// space (pane bytes 21 c2 a0, captured from a scratch v2.1.353 on 2026-12-19).
const shellModeLine = "!\u00a0"

// TestNudgeSessionNeverTypesIntoShellMode (ga-o96ljt): text typed into an
// empty shell-mode composer would be submitted as a command, so the nudge
// types nothing. It is named shell_mode: nobody has written a draft.
func TestNudgeSessionNeverTypesIntoShellMode(t *testing.T) {
	for name, screen := range map[string]string{
		"no earlier prompt on screen": composerFixture(shellModeLine),
		"an earlier prompt above it":  "❯ an old prompt\n" + composerFixture(shellModeLine),
		"an indented marker":          composerFixture(" " + shellModeLine),
	} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: screen, attached: true}
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("NudgeSession typed into shell mode: %q", keys)
			}
			assertDeferred(t, err, NudgeDeferReasonShellMode)
		})
	}
}

// TestReadComposerBoxScrollbackIsNotTheLiveInput: the box is the last two
// rules. An older box or shell line in scrollback, joined to the output under
// it, must never read as the live input: that would hold a seat deaf on a
// false human_draft (ga-bz7eo5; #408 review rounds 2-4).
func TestReadComposerBoxScrollbackIsNotTheLiveInput(t *testing.T) {
	ruleLine := strings.Repeat("─", 12)
	for name, lines := range map[string][]string{
		"an older prompt box above later output":  {ruleLine, "❯ old draft", ruleLine, "ordinary output", ruleLine, "❯ "},
		"an older shell line above a live prompt": {ruleLine, shellModeLine + "pwd", ruleLine, "first output", ruleLine, "second output", ruleLine, "third output", ruleLine, "❯ "},
		"an older shell line under a newer box":   {ruleLine, shellModeLine + "pwd", ruleLine, "output", ruleLine, "❯ ", ruleLine, "more output", ruleLine, "  status line"},
	} {
		t.Run(name, func(t *testing.T) {
			if box, ok := readComposerBox(lines, "❯ "); ok {
				t.Fatalf("readComposerBox = %+v, want no box", box)
			}
			if reason := classifyHumanPrompt(lines, "❯ ", true); reason == NudgeDeferReasonHumanDraft || reason == NudgeDeferReasonShellMode {
				t.Fatalf("classified as %s; scrollback is not the live input", reason)
			}
		})
	}
}

// TestNudgeSessionWithholdsEnterInShellMode: a person opens shell mode after
// the guard's read, so the nudge lands in that box. Enter would run it.
func TestNudgeSessionWithholdsEnterInShellMode(t *testing.T) {
	for name, after := range map[string]string{
		"the nudge is in the box": composerFixture(shellModeLine + guardTestNudge),
		"the box reads empty":     composerFixture(shellModeLine),
	} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
			fe.onType = func(string) string { return after }
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			if n := fe.enterCount(); n != 0 {
				t.Fatalf("sent %d Enter(s) into shell mode", n)
			}
			assertDeferred(t, err, NudgeDeferReasonShellMode)
			if !NudgeDeferredAfterTyping(err) {
				t.Fatalf("NudgeDeferredAfterTyping(%v) = false, want true", err)
			}
		})
	}
}

// TestFaintTextReReadNeverClearsIntoShellMode: the plain capture shows a
// placeholder, the newer styled one an empty shell-mode box.
func TestFaintTextReReadNeverClearsIntoShellMode(t *testing.T) {
	fe := &panePromptExecutor{
		screen:   strings.Replace(idleComposerFixture, "❯\n", "❯ Try a question\n", 1),
		styled:   composerFixture(shellModeLine),
		attached: true,
	}
	tm, session := newGuardTestTmux(fe)
	err := tm.NudgeSession(session, guardTestNudge)
	if keys := fe.keyCalls(); len(keys) != 0 {
		t.Fatalf("NudgeSession typed into shell mode: %q", keys)
	}
	assertDeferred(t, err, NudgeDeferReasonHumanDraft)
}

// TestShellModeReviewRound5 pins the #408 round-5 fixes: a faint "!" marker
// is still shell mode, and a prompt below a shell box makes the box
// scrollback. (A chooser in scrollback over a live shell draft still clears
// the lifecycle hold, as on the base: an accepted residual, ga-2yhwic.)
func TestShellModeReviewRound5(t *testing.T) {
	t.Run("a faint marker over an older empty prompt is not typed into", func(t *testing.T) {
		fe := &panePromptExecutor{
			screen:   "❯\n" + composerFixture(shellModeLine+"pwd"),
			styled:   "❯\n" + composerFixture("\x1b[2m"+shellModeLine+"\x1b[0mpwd"),
			attached: true,
		}
		tm, session := newGuardTestTmux(fe)
		err := tm.NudgeSession(session, guardTestNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("NudgeSession typed into a faint-marked shell draft: %q", keys)
		}
		if _, deferred := NudgeDeferredReason(err); !deferred {
			t.Fatalf("NudgeSession = %v, want a deferral", err)
		}
	})
	t.Run("a prompt below a shell box makes it scrollback", func(t *testing.T) {
		for name, body := range map[string]string{"with text": shellModeLine + "pwd", "empty": shellModeLine} {
			lines := []string{rule, body, rule, "ordinary output", "❯"}
			if box, ok := readComposerBox(lines, "❯ "); ok {
				t.Errorf("%s: readComposerBox = %+v, want no box", name, box)
			}
			if reason := classifyHumanPrompt(lines, "❯ ", true); reason != "" {
				t.Errorf("%s: classified as %q, want no veto", name, reason)
			}
		}
	})
	t.Run("lifecycle: an empty shell box on the re-read clears the hold, as on the base", func(t *testing.T) {
		// #408 review, round 7: the plain capture holds a placeholder, the newer
		// styled one an empty shell box. The base found the older empty prompt
		// and cleared; an empty shell box holds nothing on this path.
		screen := rule + "\n❯ Try a question\n" + rule
		fe := &panePromptExecutor{screen: screen, styled: "❯\n" + rule + "\n" + shellModeLine + "\n" + rule, attached: true}
		tm, session := newGuardTestTmux(fe)
		if got := tm.classifyLifecycleHumanPrompt(session, session, strings.Split(screen, "\n"), "❯ "); got != "" {
			t.Fatalf("classifyLifecycleHumanPrompt = %q, want no hold", got)
		}
	})
	t.Run("lifecycle: an empty shell box with a faint marker clears too", func(t *testing.T) {
		screen := rule + "\n❯ Try a question\n" + rule
		fe := &panePromptExecutor{screen: screen, styled: "❯\n" + rule + "\n\x1b[2m" + shellModeLine + "\x1b[0m\n" + rule, attached: true}
		tm, session := newGuardTestTmux(fe)
		if got := tm.classifyLifecycleHumanPrompt(session, session, strings.Split(screen, "\n"), "❯ "); got != "" {
			t.Fatalf("classifyLifecycleHumanPrompt = %q, want no hold", got)
		}
	})
	t.Run("lifecycle: a faint bottom rule still ends the empty shell box", func(t *testing.T) {
		screen := rule + "\n❯ Try a question\n" + rule
		fe := &panePromptExecutor{screen: screen, styled: "❯\n" + rule + "\n" + shellModeLine + "\n\x1b[2m" + rule + "\x1b[0m\n  cherub@mac /repo (main)", attached: true}
		tm, session := newGuardTestTmux(fe)
		if got := tm.classifyLifecycleHumanPrompt(session, session, strings.Split(screen, "\n"), "❯ "); got != "" {
			t.Fatalf("classifyLifecycleHumanPrompt = %q, want no hold", got)
		}
	})
	t.Run("lifecycle: a shell box with faint marker and real text still holds", func(t *testing.T) {
		screen := rule + "\n❯ Try a question\n" + rule
		fe := &panePromptExecutor{screen: screen, styled: "❯\n" + rule + "\n\x1b[2m" + shellModeLine + "\x1b[0mpwd\n" + rule, attached: true}
		tm, session := newGuardTestTmux(fe)
		if got := tm.classifyLifecycleHumanPrompt(session, session, strings.Split(screen, "\n"), "❯ "); got == "" {
			t.Fatalf("classifyLifecycleHumanPrompt cleared a shell draft holding text")
		}
	})
	t.Run("nudge: the same re-read still vetoes", func(t *testing.T) {
		screen := rule + "\n❯ Try a question\n" + rule
		fe := &panePromptExecutor{screen: screen, styled: "❯\n" + rule + "\n" + shellModeLine + "\n" + rule, attached: true}
		tm, session := newGuardTestTmux(fe)
		_ = tm.NudgeSession(session, guardTestNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("NudgeSession typed into an empty shell box: %q", keys)
		}
	})
	t.Run("a status row like a prompt glyph does not hide a live shell box", func(t *testing.T) {
		lines := strings.Split(rule+"\n"+shellModeLine+"ls\n"+rule+"\n  ❯main", "\n")
		if box, ok := readComposerBox(lines, "❯ "); !ok || !box.shell {
			t.Fatalf("readComposerBox = %+v, %v; want the live shell box", box, ok)
		}
	})
}

// TestNudgeSessionDefersOnEveryShapeOfHumanDraft: the draft is the whole
// composer box, not its first line. A draft whose prompt line is empty and
// whose text is on the next line, and a draft that begins "1." (which the
// dialog anchor skips as an option row), are both a person's unsent message.
func TestNudgeSessionDefersOnEveryShapeOfHumanDraft(t *testing.T) {
	for name, screen := range map[string]string{
		"text on a continuation line": composerFixture("❯ \n  and then I thought"),
		"wrapped over two lines":      composerFixture("❯ first half of a long\n  second half"),
		"starts like a list item":     composerFixture("❯ 1. rename the column"),
		"shell mode":                  composerFixture(shellModeLine + "ls -la"),
		"shell mode, wrapped":         composerFixture(shellModeLine + "echo first half\n  second half"),
		"shell mode, a gc reminder":   composerFixture(shellModeLine + "<system-reminder> earlier nudge </system-reminder>"),
		"a # note":                    composerFixture("❯\u00a0# remember this"),
	} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: screen, attached: true}
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("NudgeSession typed into a human draft: %q", keys)
			}
			assertDeferred(t, err, NudgeDeferReasonHumanDraft)
		})
	}
}

// TestNudgeSessionNamesAMissingComposerBox (ga-bz7eo5): on an attached claude
// pane with no composer box, the nudge types nothing and defers as
// composer_not_found, never as a person's draft.
func TestNudgeSessionNamesAMissingComposerBox(t *testing.T) {
	fe := &panePromptExecutor{screen: noBoxScrollbackFixture, attached: true}
	tm, session := newGuardTestTmux(fe)
	err := tm.NudgeSession(session, guardTestNudge)
	if keys := fe.keyCalls(); len(keys) != 0 {
		t.Fatalf("NudgeSession typed into a pane with no composer box: %q", keys)
	}
	assertDeferred(t, err, NudgeDeferReasonComposerNotFound)
}

// TestComposerHoldsHumanDraftOnlyInsideTheBox: the evidence rule. A draft is
// text read inside the composer box; the no-box fallback line is not one.
func TestComposerHoldsHumanDraftOnlyInsideTheBox(t *testing.T) {
	for _, tt := range []struct {
		name, screen        string
		draft, notFoundText bool
	}{
		{name: "boxed draft", screen: humanDraftFixture, draft: true},
		{name: "boxed empty", screen: idleComposerFixture},
		{name: "no box, echoed prompt", screen: noBoxScrollbackFixture, notFoundText: true},
		{name: "no box, nothing prompt-like", screen: "⏺ Done."},
		{name: "boxed shell mode with text", screen: composerFixture(shellModeLine + "ls"), draft: true},
		{name: "boxed shell mode, empty", screen: "❯ an old prompt\n" + composerFixture(shellModeLine)},
		{name: "printed line between two rules", screen: "❯ an old prompt\n" + composerFixture("! not a composer"), notFoundText: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lines := strings.Split(tt.screen, "\n")
			if got := composerHoldsHumanDraft(lines, DefaultReadyPromptPrefix); got != tt.draft {
				t.Fatalf("composerHoldsHumanDraft() = %v, want %v", got, tt.draft)
			}
			if got := composerNotFoundOverText(lines, DefaultReadyPromptPrefix); got != tt.notFoundText {
				t.Fatalf("composerNotFoundOverText() = %v, want %v", got, tt.notFoundText)
			}
		})
	}
}

// TestNudgeSessionCountsEveryAttachedClient: #{session_attached} is a count.
// gc's hidden attach client plus a person reads "2"; treating only "1" as
// attached let the nudge C-u a person's draft away and submit over it.
func TestNudgeSessionCountsEveryAttachedClient(t *testing.T) {
	t.Run("two clients, human draft: defers, no C-u", func(t *testing.T) {
		fe := &panePromptExecutor{screen: humanDraftFixture, clients: "2"}
		tm, session := newGuardTestTmux(fe)
		err := tm.NudgeSession(session, guardTestNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("NudgeSession sent keys over a draft with two clients attached: %q", keys)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("two clients, idle: delivers without C-u", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, clients: "2"}
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)
		if err := tm.NudgeSession(session, guardTestNudge); err != nil {
			t.Fatalf("NudgeSession() = %v, want nil", err)
		}
		if fe.sentKey("C-u") {
			t.Fatal("C-u sent with two clients attached")
		}
	})
}

// TestNudgeSessionDoesNotReEnterOnSomeoneElsesPaste: a re-sent Enter needs the
// composer to show exactly what it showed before the first Enter. If the first
// submit landed unobserved and a person then pasted their own text, the
// composer holds a DIFFERENT paste placeholder, and re-sending would submit it.
func TestNudgeSessionDoesNotReEnterOnSomeoneElsesPaste(t *testing.T) {
	ours := composerFixture("❯ [Pasted text #1 +3 lines]")
	theirs := composerFixture("❯ [Pasted text #2 +7 lines]")
	// Ours shows once the nudge types (the composer was empty before it).
	fe := &panePromptExecutor{screen: idleComposerFixture}
	fe.onType = func(string) string { return ours }
	fe.onEnter = func(n int) string {
		if n == 1 {
			return theirs
		}
		return busyFixture
	}
	tm, session := newGuardTestTmux(fe)
	_ = tm.NudgeSession(session, guardTestNudge)
	if got := fe.enterCount(); got != 1 {
		t.Fatalf("Enter sent %d times, want 1: the composer held another paste after the first Enter", got)
	}
}

func TestComposerDraft(t *testing.T) {
	tests := []struct {
		name, screen string
		found        bool
		want         string
	}{
		{name: "empty box", screen: idleComposerFixture, found: true, want: ""},
		{name: "one line", screen: humanDraftFixture, found: true, want: "I do"},
		{name: "continuation", screen: composerFixture("❯ \n  later"), found: true, want: "later"},
		{name: "list item", screen: composerFixture("❯ 1. x"), found: true, want: "1. x"},
		{name: "no box falls back to the last prompt line", screen: "output\n❯ typed", found: true, want: "typed"},
		{name: "box without a prompt falls back", screen: rule + "\nnot a composer\n" + rule + "\n❯ typed", found: true, want: "typed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			found, got := composerDraft(strings.Split(tt.screen, "\n"), "❯ ")
			if found != tt.found || got != tt.want {
				t.Fatalf("composerDraft() = (%v, %q), want (%v, %q)", found, got, tt.found, tt.want)
			}
		})
	}
}

// TestNudgeTextRetryReChecksThePane: a transient send failure is retried after
// a backoff, and the pane can change in that time. The retry must not reuse
// the first attempt's check.
func TestNudgeTextRetryReChecksThePane(t *testing.T) {
	for name, tt := range map[string]struct {
		after    string
		attached bool
		want     string
	}{
		"dialog raised during the backoff": {after: questionDialogFixture, want: NudgeDeferReasonQuestionDialog},
		"person started a draft":           {after: humanDraftFixture, attached: true, want: NudgeDeferReasonHumanDraft},
	} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: idleComposerFixture, attached: tt.attached, failLiteral: 1, afterFail: tt.after}
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			// One literal send: the attempt that failed. The retry must not
			// happen.
			if typed := fe.typed(); len(typed) != 1 {
				t.Fatalf("literal sends = %q, want only the failed first attempt", typed)
			}
			if got := fe.enterCount(); got != 0 {
				t.Fatalf("Enter sent %d times", got)
			}
			assertDeferred(t, err, tt.want)
		})
	}
}

// TestModelSwitchDismissLeavesAPersonsPromptAlone: the model-switch matcher
// finds its strings anywhere in the capture, scrollback included; its
// Down+Enter must not land on a question dialog or approval prompt.
func TestModelSwitchDismissLeavesAPersonsPromptAlone(t *testing.T) {
	scrollback := "Switch to gpt-5.4-mini for lower credit usage?\n  2. Keep current model\n"
	for name, screen := range map[string]string{
		"question dialog": scrollback + questionDialogFixture,
		"approval prompt": scrollback + approvalPromptFixture,
	} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: screen}
			tm, session := newGuardTestTmux(fe)
			tm.DismissModelSwitchModalIfPresent(session)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("model-switch dismiss sent %q into a person's prompt", keys)
			}
		})
	}
	t.Run("strings only in scrollback, attached draft", func(t *testing.T) {
		fe := &panePromptExecutor{screen: scrollback + humanDraftFixture, attached: true}
		tm, session := newGuardTestTmux(fe)
		tm.DismissModelSwitchModalIfPresent(session)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("model-switch dismiss sent %q over a person's draft", keys)
		}
	})
	t.Run("strings only in scrollback, idle composer", func(t *testing.T) {
		fe := &panePromptExecutor{screen: scrollback + idleComposerFixture}
		tm, session := newGuardTestTmux(fe)
		tm.DismissModelSwitchModalIfPresent(session)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("model-switch dismiss sent %q with no live modal", keys)
		}
	})
	t.Run("the modal itself is still dismissed", func(t *testing.T) {
		fe := &panePromptExecutor{screen: "Approaching rate limits\nSwitch to gpt-5.4-mini for lower credit usage?\n› 1. Switch to gpt-5.4-mini\n  2. Keep current model\n  3. Keep current model (never show again)\nPress enter to confirm or esc to go back"}
		tm, session := newGuardTestTmux(fe)
		tm.DismissModelSwitchModalIfPresent(session)
		if !fe.sentKey("Down") || fe.enterCount() != 1 {
			t.Fatalf("modal not dismissed: key calls %q", fe.keyCalls())
		}
	})
}

func TestNudgeDeferredAfterTyping(t *testing.T) {
	before := &NudgeDeferredError{Reason: NudgeDeferReasonQuestionDialog, Stage: nudgeGuardStageBeforeType}
	submit := &NudgeDeferredError{Reason: NudgeDeferReasonQuestionDialog, Stage: nudgeGuardStageBeforeSubmit}
	if NudgeDeferredAfterTyping(before) {
		t.Fatal("a before_type deferral reported as after typing")
	}
	if !NudgeDeferredAfterTyping(fmt.Errorf("wrapped: %w", submit)) {
		t.Fatal("a before_submit deferral not reported as after typing")
	}
	if !NudgeDeferredAfterTyping(fmt.Errorf("%w after 2 chunks: %w", errPartialPasteDelivery, before)) {
		t.Fatal("a cut-off chunked paste not reported as after typing")
	}
}

// ompAskBoxFixture is omp's Ask box as a live omp pane drew it on 2026-09-29
// (the box a Codex-model pool worker raised on pl-022h): the tool-call echo in
// scrollback, then the live box, with no composer below it. Its cursor row
// starts with the same ❯ as Claude's composer.
const ompAskBoxFixture = `├─── [option] · options:2 ─────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────┤
│  Which option?                                                                                                                                               │
│  ○ Alpha                                                                                                                                                     │
│  ○ Beta                                                                                                                                                      │
╰──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────╯
 2026-09-28 22:30:04  ⤵ 24K  ⤴ 76  ⏱ 2.2s  ⚡ 17.5/s
 Fallback succeeded on openai-codex/gpt-6-astra
  ⎋ Presenting requested canary choice                                                                                             Choose Between Alpha and Beta
╭─ Ask ────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────╮
│ Which option?                                                                                                                                                │
├──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────┤
│ ❯ ○ Alpha (Recommended)                                                                                                                                      │
│   ○ Beta                                                                                                                                                     │
│   ○ Other (type your own)                                                                                                                                    │
│                                                                                                                                                              │
│                                                                                                                                                              │
│                                                                                                                                                              │
├──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────┤
│ Enter select · n note · ↑/↓ move · Esc cancel                                                                                                                │
╰──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────╯`

// TestNudgeSessionSendsNoKeysIntoAnOmpAskBox: the phantom-answer mechanism
// fired live on omp (pl-022h), where the dialog has unnumbered radio rows and
// its own footer. Detached or attached, nothing may be typed.
func TestNudgeSessionSendsNoKeysIntoAnOmpAskBox(t *testing.T) {
	for _, attached := range []bool{false, true} {
		fe := &panePromptExecutor{screen: ompAskBoxFixture, attached: attached}
		tm, session := newGuardTestTmux(fe)
		err := tm.NudgeSession(session, guardTestNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("attached=%v: NudgeSession sent %q into an omp Ask box", attached, keys)
		}
		assertDeferred(t, err, NudgeDeferReasonQuestionDialog)
	}
}

func TestClassifyOmpAskBox(t *testing.T) {
	lines := strings.Split(ompAskBoxFixture, "\n")
	if got := classifyHumanPrompt(lines, "❯ ", false); got != NudgeDeferReasonQuestionDialog {
		t.Fatalf("omp Ask box classified %q, want question_dialog", got)
	}
	var noFooter []string
	for _, l := range lines {
		if !strings.Contains(l, "Enter select") {
			noFooter = append(noFooter, l)
		}
	}
	if got := classifyHumanPrompt(noFooter, "❯ ", false); got == "" {
		t.Fatal("radio rows under a cursor, footer cut off: classified safe")
	}
	// Control: the same box quoted in scrollback above a live, idle composer
	// is history, not a prompt.
	quoted := strings.Split(ompAskBoxFixture+"\n"+idleComposerFixture, "\n")
	if got := classifyHumanPrompt(quoted, "❯ ", false); got != "" {
		t.Fatalf("an Ask box in scrollback above an idle composer classified %q, want safe", got)
	}
}

// ga-da5vmz (gap 1): on an ATTACHED claude pane the composer is empty at the
// before_type check, gc types the nudge and waits out its paste debounce, and
// in that time a person clears it and types their own message. The first
// Enter used to submit the PERSON's text. It must not go out; the nudge
// defers after typing, without spending a queue attempt.
func TestNudgeSessionDefersWhenAPersonReplacesTheTypedNudgeBeforeTheFirstEnter(t *testing.T) {
	fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
	fe.onType = func(string) string { return composerFixture("❯ actually, stop and rebase first") }
	fe.onEnter = func(int) string { return busyFixture }
	tm, session := newGuardTestTmux(fe)

	err := tm.NudgeSession(session, guardTestNudge)
	if got := fe.enterCount(); got != 0 {
		t.Fatalf("Enter sent %d time(s) onto a person's text that replaced the nudge", got)
	}
	assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	if !NudgeDeferredAfterTyping(err) {
		t.Fatalf("NudgeDeferredAfterTyping(%v) = false, want true: the text was typed, only the submit was withheld", err)
	}
}

// Re-sync #7: a deferral on a permission prompt is also
// runtime.ErrPendingInteraction (NudgeDeferredError.Is), which upstream's look
// refusal handling matches too. When the submit chokepoint, not the look just
// before it, is the read that sees the prompt, the nudge must still report
// the chokepoint's deferral (before_submit), which the queue releases without
// spending an attempt -- not an unconfirmed submit, which spends one.
func TestNudgeSessionApprovalAtTheSubmitChokepointStaysADeferral(t *testing.T) {
	ours := composerFixture("❯ " + guardTestNudge)
	fe := &panePromptExecutor{screen: idleComposerFixture}
	// Plain reads once the text is in: provenance, busy baseline, the resend
	// gate's, the permission look before the submit -- all ours -- then the
	// chokepoint's, which shows the prompt.
	fe.textCaptures = []string{ours, ours, ours, ours, approvalPromptFixture}
	fe.onEnter = func(int) string { return busyFixture }
	tm, session := newGuardTestTmux(fe)

	err := tm.NudgeSession(session, guardTestNudge)
	if got := fe.enterCount(); got != 0 {
		t.Fatalf("Enter sent %d time(s) onto a permission prompt", got)
	}
	assertDeferred(t, err, NudgeDeferReasonApprovalPrompt)
	if !NudgeDeferredAfterTyping(err) || errors.Is(err, ErrNudgeSubmitUnconfirmed) {
		t.Fatalf("NudgeSession() = %v, want the before_submit deferral, not an unconfirmed submit", err)
	}
}

// guardTestQueuedNudge is a queued nudge in the shape the queue delivers to a
// tmux pane (formatNudgeInjectOutput in cmd/gc): multi-line, so on a claude
// pane it is PASTED (paste-buffer), not typed.
const guardTestQueuedNudge = "<system-reminder>\nYou have a deferred reminder that was queued until a safe boundary:\n\n- [session:mayor] check the queue\n\nHandle them after this turn.\n</system-reminder>\n"

// assertDeliveredBy fails unless the nudge reached the pane by the send path
// its shape takes: a multi-line claude nudge by paste-buffer, others by
// literal send-keys. The ownership gate must be exercised on the path a
// real delivery uses.
func assertDeliveredBy(t *testing.T, fe *panePromptExecutor, message string) {
	t.Helper()
	pasted := false
	for _, c := range fe.keyCalls() {
		pasted = pasted || tmuxArgsContain(c, "paste-buffer")
	}
	if want := strings.Contains(message, "\n"); pasted != want {
		t.Fatalf("paste-buffer used = %v, want %v for this message", pasted, want)
	}
}

// The first-submit ownership check accepts every way the composer shows the
// nudge this delivery typed, and applies only to an attached claude pane: a
// false "not ours" would leave the reminder unsent.
func TestNudgeSessionFirstEnterAcceptsItsOwnDraft(t *testing.T) {
	tests := []struct {
		name      string
		message   string // "" means guardTestNudge
		afterType string // "" leaves the screen unchanged (an empty composer)
		attached  bool
	}{
		{name: "the typed text", afterType: composerFixture("❯ " + guardTestNudge), attached: true},
		{name: "the typed text wrapped at a narrow width", afterType: composerFixture("❯ <system-reminder> You have a\n  deferred reminder: check the queue\n  </system-reminder>"), attached: true},
		{name: "a paste placeholder", afterType: composerFixture("❯ [Pasted text #1 +3 lines]"), attached: true},
		{name: "a partially rendered paste of 24 runes", afterType: composerFixture("❯ <system-reminder> You have a"), attached: true},
		{name: "the scrolled tail of the nudge", afterType: composerFixture("❯ queue </system-reminder>"), attached: true},
		{name: "on top of an earlier gc draft", afterType: composerFixture("❯ <system-reminder> older reminder </system-reminder>" + guardTestNudge), attached: true},
		{name: "an earlier gc draft, the nudge not yet rendered", afterType: composerFixture("❯ <system-reminder> older reminder </system-reminder>"), attached: true},
		{name: "an earlier gc draft, then the nudge's opening", afterType: composerFixture("❯ <system-reminder> older reminder </system-reminder><system-reminder> You have a"), attached: true},
		{name: "an empty composer, as today", afterType: "", attached: true},
		{name: "foreign text on a DETACHED pane, as today", afterType: composerFixture("❯ actually, stop and rebase first"), attached: false},
		{name: "a short raw nudge, whole", message: "check your mail", afterType: composerFixture("❯ check your mail"), attached: true},
		{name: "pasted: shown in full", message: guardTestQueuedNudge, afterType: composerFixture("❯ <system-reminder>\n  You have a deferred reminder that was queued until a safe boundary:\n\n  - [session:mayor] check the queue\n\n  Handle them after this turn.\n  </system-reminder>"), attached: true},
		{name: "pasted: a placeholder", message: guardTestQueuedNudge, afterType: composerFixture("❯ [Pasted text #4 +6 lines]"), attached: true},
		{name: "pasted: an earlier gc draft, then a placeholder", message: guardTestQueuedNudge, afterType: composerFixture("❯ <system-reminder> older reminder </system-reminder>[Pasted text #4 +6 lines]"), attached: true},
		{name: "pasted: the scrolled tail", message: guardTestQueuedNudge, afterType: composerFixture("❯ after this turn.\n  </system-reminder>"), attached: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message := tt.message
			if message == "" {
				message = guardTestNudge
			}
			fe := &panePromptExecutor{screen: idleComposerFixture, attached: tt.attached}
			fe.onType = func(string) string { return tt.afterType }
			fe.onEnter = func(int) string { return busyFixture }
			tm, session := newGuardTestTmux(fe)

			if err := tm.NudgeSession(session, message); err != nil {
				t.Fatalf("NudgeSession() = %v, want nil", err)
			}
			assertDeliveredBy(t, fe, message)
			if got := fe.enterCount(); got != 1 {
				t.Fatalf("Enter sent %d times, want 1", got)
			}
		})
	}
}

// ga-da5vmz round 1 (findings 1, 2): a draft is ours only when, once complete
// leading gc reminders are set aside, what remains is empty, the opening of
// THIS nudge (24 runes, or the whole of a shorter one), its visible tail (16
// runes, or the whole), or Claude's paste placeholder alone. Containing the
// nudge is not enough: each draft below holds a person's words too, and the
// first Enter would submit them. Each must defer after typing, with no Enter.
func TestNudgeSessionFirstEnterRefusesADraftThatIsNotOnlyOurs(t *testing.T) {
	tests := []struct {
		name    string
		message string // "" means guardTestNudge
		draft   string
	}{
		{name: "our nudge with a person's words after it", draft: "❯ " + guardTestNudge + "actually s"},
		{name: "a person's character before our nudge", draft: "❯ x" + guardTestNudge},
		{name: "a person's sentence quoting the nudge's opening", draft: "❯ why does <system-reminder> You have a deferred reminder keep showing up"},
		{name: "a run from the middle of the nudge", draft: "❯ deferred reminder: check the queue"},
		{name: "a 12-rune opening", draft: "❯ <system-remi"},
		{name: "a stale gc reminder with a person's words after it", draft: "❯ <system-reminder> older reminder </system-reminder> actually s"},
		{name: "a stale reminder, a person's words, then our nudge", draft: "❯ <system-reminder> older reminder </system-reminder> actually s " + guardTestNudge},
		{name: "an unclosed reminder holding a person's words", draft: "❯ <system-reminder> actually s <system-reminder> older </system-reminder>"},
		{name: "a short raw nudge inside a person's sentence", message: "check your mail", draft: "❯ don't check your mail yet"},
		{name: "a 2-rune prefix of a raw nudge", message: "You have mail waiting", draft: "❯ Yo"},
		{name: "pasted: a placeholder with a person's words after it", message: guardTestQueuedNudge, draft: "❯ [Pasted text #3 +6 lines]actually s"},
		{name: "pasted: a person's character before the placeholder", message: guardTestQueuedNudge, draft: "❯ x[Pasted text #3 +6 lines]"},
		{name: "pasted: two placeholders", message: guardTestQueuedNudge, draft: "❯ [Pasted text #3 +6 lines][Pasted text #4 +2 lines]"},
		{name: "pasted: a stale reminder, then a person's words", message: guardTestQueuedNudge, draft: "❯ <system-reminder> older reminder </system-reminder> actually s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message := tt.message
			if message == "" {
				message = guardTestNudge
			}
			fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
			fe.onType = func(string) string { return composerFixture(tt.draft) }
			fe.onEnter = func(int) string { return busyFixture }
			tm, session := newGuardTestTmux(fe)

			err := tm.NudgeSession(session, message)
			assertDeliveredBy(t, fe, message)
			if got := fe.enterCount(); got != 0 {
				t.Fatalf("Enter sent %d time(s) onto a draft holding a person's words", got)
			}
			assertDeferred(t, err, NudgeDeferReasonHumanDraft)
			if !NudgeDeferredAfterTyping(err) {
				t.Fatalf("NudgeDeferredAfterTyping(%v) = false, want true", err)
			}
		})
	}
}

// ga-da5vmz round 1 (finding 7): a draft that is not ours on the plain read is
// let through only when the attribute re-read shows it was a faint
// placeholder. That second read is a new capture, so it gets the same
// ownership rule: our nudge rendered by then is delivered, a person's text
// by then is not.
func TestNudgeSessionFirstEnterAppliesTheOwnershipRuleToTheDimReRead(t *testing.T) {
	placeholder := composerFixture("❯ Try \"how does <filepath> work?\"")
	t.Run("our nudge rendered by the re-read: delivered", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, styled: composerFixture("❯ " + guardTestNudge)}
		fe.onType = func(string) string { return placeholder }
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		if err := tm.NudgeSession(session, guardTestNudge); err != nil {
			t.Fatalf("NudgeSession() = %v, want nil", err)
		}
		if got := fe.enterCount(); got != 1 {
			t.Fatalf("Enter sent %d times, want 1", got)
		}
	})
	t.Run("a person's text on the re-read: deferred", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, styled: composerFixture("❯ actually s")}
		fe.onType = func(string) string { return placeholder }
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) onto a person's text", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
}

// ga-da5vmz round 2 (A): the ownership check must read the screen the first
// Enter lands on. The composer shows our nudge at the resend gate's capture,
// and a person's text by the chokepoint's capture just before the key; the
// Enter must not go out. Both send paths.
func TestNudgeSessionFirstEnterChecksOwnershipOnTheLastCaptureBeforeTheKey(t *testing.T) {
	for name, message := range map[string]string{"typed": guardTestNudge, "pasted": guardTestQueuedNudge} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
			fe.textCaptures = []string{composerFixture("❯ [Pasted text #4 +6 lines]"), composerFixture("❯ actually, stop and rebase first")}
			fe.onEnter = func(int) string { return busyFixture }
			tm, session := newGuardTestTmux(fe)

			err := tm.NudgeSession(session, message)
			assertDeliveredBy(t, fe, message)
			if got := fe.enterCount(); got != 0 {
				t.Fatalf("Enter sent %d time(s) onto a person's text that replaced the nudge after the resend gate's read", got)
			}
			assertDeferred(t, err, NudgeDeferReasonHumanDraft)
		})
	}
}

// ga-da5vmz round 2 (B): a draft that starts with a gc reminder but carries a
// person's words after it is the person's draft. The pre-type guard used to
// call it gc's, so every queue pass pasted another copy into it, and a live
// survey's "0" and Enter could submit it. Neither may happen.
func TestAStaleReminderWithAPersonsWordsIsTheirDraft(t *testing.T) {
	draft := "❯ <system-reminder> older reminder </system-reminder> actually s"
	t.Run("the nudge sends no keys", func(t *testing.T) {
		fe := &panePromptExecutor{screen: composerFixture(draft), attached: true}
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("NudgeSession sent keys into a person's draft behind a stale reminder: %q", keys)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("the survey dismisser sends no keys", func(t *testing.T) {
		screen := "● How is Claude doing this session? (optional)\n  1: Bad    2: Fine   3: Good   0: Dismiss\n" +
			rule + "\n" + draft + "\n" + rule + "\n  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)"
		if !runtime.ContainsFeedbackSurveyModal(screen) {
			t.Fatal("fixture: the survey must be on screen, or the test cannot see the dismisser's keys")
		}
		fe := &panePromptExecutor{screen: screen, attached: true}
		tm, session := newGuardTestTmux(fe)

		// Declining types nothing, so there is no digit whose fate is
		// unknown: the dismisser must return nil, not an error.
		if err := tm.DismissFeedbackSurveyModalIfPresent(session); err != nil {
			t.Fatalf("DismissFeedbackSurveyModalIfPresent() = %v, want nil when it sends no keys", err)
		}
		if keys := fe.keyCalls(); len(keys) != 0 {
			t.Fatalf("the survey dismisser sent keys onto a person's draft behind a stale reminder: %q", keys)
		}
	})
	t.Run("control: a complete stale reminder alone is still gc's", func(t *testing.T) {
		fe := &panePromptExecutor{screen: composerFixture("❯ <system-reminder> older reminder </system-reminder>"), attached: true}
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		if err := tm.NudgeSession(session, guardTestNudge); err != nil {
			t.Fatalf("NudgeSession() = %v, want nil", err)
		}
	})
}

// ga-da5vmz round 3 (1): a paste placeholder is ours only when it is the one
// the composer showed for OUR paste, at the resend gate's read right after
// it. A person who clears our paste and pastes their own gets the next #N;
// the first Enter must not submit theirs. A placeholder that appears when our
// paste had rendered inline is not ours either.
func TestNudgeSessionFirstEnterOwnsOnlyItsOwnPastePlaceholder(t *testing.T) {
	// Reads once the text is in: the provenance read, the busy baseline
	// (upstream #5977), the gate's, the permission-prompt look before the
	// submit (#6832), then the chokepoint's (the last repeats).
	theirs := composerFixture("❯ [Pasted text #5 +2 lines]")
	for name, reads := range map[string][]string{
		"a different paste number":      {composerFixture("❯ [Pasted text #4 +6 lines]"), theirs},
		"our paste had rendered inline": {composerFixture("❯ <system-reminder> You have a deferred reminder that was queued"), theirs},
		"no placeholder at either read": {composerFixture("❯ "), composerFixture("❯ "), composerFixture("❯ "), theirs},
	} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
			fe.textCaptures = reads
			fe.onEnter = func(int) string { return busyFixture }
			tm, session := newGuardTestTmux(fe)

			err := tm.NudgeSession(session, guardTestQueuedNudge)
			assertDeliveredBy(t, fe, guardTestQueuedNudge)
			if got := fe.enterCount(); got != 0 {
				t.Fatalf("Enter sent %d time(s) onto a paste placeholder that is not ours", got)
			}
			assertDeferred(t, err, NudgeDeferReasonHumanDraft)
		})
	}
}

// ga-ib2ffp: a long paste renders inline for a moment and then collapses to a
// "[Pasted text #N +M lines]" placeholder the provenance read never saw. On
// 2026-10-09 that left six seats deaf behind their own nudge: the first Enter
// was withheld as a human draft and every later delivery deferred on the
// leftover. A bare placeholder of our message's line count (exact, or one
// less) is taken as ours when the pre-type guard saw the composer empty, no
// placeholder of ours was recorded, and the sampled client marks show no
// input since our text went in (#{client_activity} unchanged, same clients).
// Input the sampled marks can see, a count outside that range, or a read
// that cannot tell, still withholds the Enter; a client present only between
// the two reads is the stated residual.
func TestNudgeSessionOwnsItsCollapsedPasteWhenNoOneTyped(t *testing.T) {
	// Reads once the text is in: the provenance read shows the paste inline,
	// every later read shows the placeholder Claude Code collapsed it to.
	// guardTestQueuedNudge has 7 line breaks, so its placeholder reads "+7".
	reads := []string{
		composerFixture("❯ <system-reminder> You have a deferred reminder that was queued"),
		composerFixture("❯ [Pasted text #23 +7 lines]"),
	}
	t.Run("no input since the paste: submits", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385"}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		if err := tm.NudgeSession(session, guardTestQueuedNudge); err != nil {
			t.Fatalf("NudgeSession() = %v, want nil: the collapsed paste is ours, nobody typed", err)
		}
		assertDeliveredBy(t, fe, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 1 {
			t.Fatalf("Enter sent %d time(s), want 1", got)
		}
	})
	t.Run("a keystroke after the paste: withholds", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385", activityAfterText: "/dev/ttys000 1791558390"}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) after a person's input landed on the composer", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("a keystroke in the same second as the pre-type read: withholds", func(t *testing.T) {
		// A mark equal to the current second cannot tell input before the
		// read from input after it, so the owner claims nothing.
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: fmt.Sprintf("/dev/ttys000 %d", time.Now().Unix()+2)}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) on an ambiguous same-second mark", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("a client left after the paste, the rest quiet: withholds", func(t *testing.T) {
		// The client that typed may be the one that disconnected; its input
		// is not in the second read, so membership must match.
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385\n/dev/ttys003 1791558300", activityAfterText: "/dev/ttys000 1791558385"}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) after a client left", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("two quiet clients: submits", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385\n/dev/ttys003 1791558300"}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		if err := tm.NudgeSession(session, guardTestQueuedNudge); err != nil {
			t.Fatalf("NudgeSession() = %v, want nil", err)
		}
		if got := fe.enterCount(); got != 1 {
			t.Fatalf("Enter sent %d time(s), want 1", got)
		}
	})
	t.Run("a dialog on the styled re-read, clients quiet: withholds", func(t *testing.T) {
		// An agent can raise a question with nobody typing; the quiet marks
		// never override the dialog veto.
		styled := "⏺ Done.\n" + rule + "\n❯ [Pasted text #23 +12 lines]\n" + rule + "\nWhich approach would you prefer?\n❯ 1. Alpha approach\n  2. Beta variant\nEnter to select · Tab/Arrow keys to navigate · Esc to cancel"
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385", styled: styled}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) into a dialog because the clients were quiet", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("visible text that is not ours, clients quiet: withholds", func(t *testing.T) {
		// A client can attach, replace the draft and detach between the two
		// reads; quiet marks never override text the guard can see.
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385"}
		fe.textCaptures = []string{reads[0], composerFixture("❯ actually, stop and rebase first")}
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) onto visible foreign text because the clients were quiet", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("two rows for one tty: withholds", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385", activityAfterText: "/dev/ttys000 1791558390\n/dev/ttys000 1791558385"}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) on an ambiguous duplicate-tty read", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("our placeholder was recorded and a different one shows, clients quiet: withholds", func(t *testing.T) {
		// Provenance already names #5 as someone else's paste (ours was #4);
		// quiet marks do not reopen that.
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385"}
		fe.textCaptures = []string{composerFixture("❯ [Pasted text #4 +7 lines]"), composerFixture("❯ [Pasted text #5 +7 lines]")}
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) onto a paste placeholder provenance had already ruled out", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("a placeholder of another size after our inline render, clients quiet: withholds", func(t *testing.T) {
		// Our paste was recorded inline (no placeholder of ours), then a
		// placeholder appears that is not our message's size: someone
		// else's paste, whoever's marks are quiet.
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, activity: "/dev/ttys000 1791558385"}
		fe.textCaptures = []string{reads[0], composerFixture("❯ [Pasted text #23 +12 lines]")}
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) onto a placeholder of another paste's size", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
	t.Run("the activity read answers nothing: withholds", func(t *testing.T) {
		fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
		fe.textCaptures = reads
		fe.onEnter = func(int) string { return busyFixture }
		tm, session := newGuardTestTmux(fe)

		err := tm.NudgeSession(session, guardTestQueuedNudge)
		if got := fe.enterCount(); got != 0 {
			t.Fatalf("Enter sent %d time(s) with no evidence that nobody typed", got)
		}
		assertDeferred(t, err, NudgeDeferReasonHumanDraft)
	})
}

// ga-da5vmz round 3 (2): a RE-sent Enter gets the same last-capture ownership
// check as the first. The first Enter is dropped, the resend gate's read still
// shows our draft, and by the chokepoint's read just before the re-sent key a
// person has replaced it: no second Enter.
func TestNudgeSessionReSentEnterChecksOwnershipOnTheLastCapture(t *testing.T) {
	ours := composerFixture("❯ " + guardTestNudge)
	// Plain captures once the text is in: for the first Enter the provenance
	// read, the busy baseline (upstream #5977), the gate's, the permission-
	// prompt look (#6832) and the chokepoint's; then the confirm polls, the
	// busy re-check, the resend gate's read and the look before the re-send
	// -- all ours -- then the chokepoint's read for the re-send.
	reads := make([]string, 0, submitConfirmPollsPerSend+9)
	for range submitConfirmPollsPerSend + 8 {
		reads = append(reads, ours)
	}
	reads = append(reads, composerFixture("❯ actually, stop and rebase first"))
	fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
	fe.textCaptures = reads
	tm, session := newGuardTestTmux(fe)

	err := tm.NudgeSession(session, guardTestNudge)
	if got := fe.enterCount(); got != 1 {
		t.Fatalf("Enter sent %d times, want 1: the re-send must not land on a person's text", got)
	}
	assertDeferred(t, err, NudgeDeferReasonHumanDraft)
}

// ga-da5vmz round 3 (3): the attribute re-read that clears a faint
// placeholder is a newer capture; a dialog drawn on it must stop the Enter as
// it would on the plain read.
func TestNudgeSessionFirstEnterClassifiesTheDimReRead(t *testing.T) {
	styled := "⏺ Done.\n" + rule + "\n❯\n" + rule + "\nWhich approach would you prefer?\n❯ 1. Alpha approach\n  2. Beta variant\nEnter to select · Tab/Arrow keys to navigate · Esc to cancel"
	fe := &panePromptExecutor{screen: idleComposerFixture, attached: true, styled: styled}
	fe.onType = func(string) string { return composerFixture("❯ Try \"how does <filepath> work?\"") }
	fe.onEnter = func(int) string { return busyFixture }
	tm, session := newGuardTestTmux(fe)

	err := tm.NudgeSession(session, guardTestNudge)
	if got := fe.enterCount(); got != 0 {
		t.Fatalf("Enter sent %d time(s) with a question dialog on the attribute re-read", got)
	}
	assertDeferred(t, err, NudgeDeferReasonHumanDraft)
}

// ga-da5vmz round 4 (F1): our placeholder is the one shown the moment the
// paste returns; a person's paste during the debounce (the next #N) is not.
func TestNudgeSessionTakesPlaceholderProvenanceBeforeTheDebounce(t *testing.T) {
	fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
	fe.onType = func(string) string { return composerFixture("❯ [Pasted text #4 +6 lines]") }
	fe.afterDebounce = composerFixture("❯ [Pasted text #5 +2 lines]")
	fe.onEnter = func(int) string { return busyFixture }
	tm, session := newGuardTestTmux(fe)

	err := tm.NudgeSession(session, guardTestQueuedNudge)
	assertDeliveredBy(t, fe, guardTestQueuedNudge)
	if got := fe.enterCount(); got != 0 {
		t.Fatalf("Enter sent %d time(s) onto a person's paste made during the debounce", got)
	}
	assertDeferred(t, err, NudgeDeferReasonHumanDraft)
}

// ga-da5vmz round 4 (N1): bytes captured from Claude Code 2.1.288 (private
// tmux socket, capture-pane -e, 2026-10-02). The paste placeholder is NOT
// faint, so the faint-dropping re-read keeps it; the suggestion is (SGR 2).
func TestClaudePastePlaceholderIsNotFaint(t *testing.T) {
	const placeholder = "\x1b[39m❯\u00a0[Pasted text #1 +10 lines]"
	const suggestion = "\x1b[39m❯\u00a0\x1b[2mTry \"create a util logging.py that...\""
	if got := stripTerminalStyle(placeholder, true); got != "❯\u00a0[Pasted text #1 +10 lines]" {
		t.Fatalf("faint-dropped placeholder line = %q, want the placeholder kept", got)
	}
	if got := stripTerminalStyle(suggestion, true); got != "❯\u00a0" {
		t.Fatalf("faint-dropped suggestion line = %q, want only the prompt", got)
	}
}

// ga-da5vmz round 4 (3): NudgePane's submit is owner-checked too.
func TestNudgePaneDoesNotSubmitAPersonsReplacement(t *testing.T) {
	fe := &panePromptExecutor{screen: idleComposerFixture, attached: true}
	fe.onType = func(string) string { return composerFixture("❯ actually, stop and rebase first") }
	fe.onEnter = func(int) string { return busyFixture }
	tm, _ := newGuardTestTmux(fe)

	err := tm.NudgePane("%1", guardTestNudge)
	if got := fe.enterCount(); got != 0 {
		t.Fatalf("NudgePane sent Enter %d time(s) onto a person's text", got)
	}
	assertDeferred(t, err, NudgeDeferReasonHumanDraft)
}

// clientCountProbe is the attach probe's format (#{session_name} echoed
// beside the #{session_attached} count), which the nudge path's client count
// reads since re-sync #7; a fake answers it with countAnswer.
const clientCountProbe = "#{session_name}|#{session_attached}"

// countAnswer is the attach probe's answer for args: the probed session's name
// (from the -t target) and count.
func countAnswer(args []string, count string) string {
	name := "s"
	for i, a := range args {
		if a == "-t" && i+1 < len(args) {
			target := strings.TrimPrefix(args[i+1], "=")
			if n, _, ok := strings.Cut(target, ":"); ok {
				name = n
			} else if target != "" {
				name = target
			}
		}
	}
	return name + "|" + count
}

// ga-fu4dtk: unnumbered confirm dialogs. Claude Code draws some dialogs as a
// cursor row and plain option rows over an "Enter to confirm" footer, with no
// number or radio mark for selectionOption to see. Before this change the
// cursor row read as the composer, nothing below it matched, and a nudge's
// Enter picked the highlighted option.

// chromePromptFixture is the Chrome-extension prompt's shape as recorded on
// ga-fu4dtk (2026-09-29, Claude Code 2.x): no live capture of it exists.
const chromePromptFixture = `Claude in Chrome extension detected

 Use the browser tools in this session?

 ❯ No, keep browser tools off
   Yes, turn on browser tools

 Enter to confirm · Esc to cancel
`

// spendLimitModalFixture is Claude's spend-limit modal (the runtime package's
// claudeSpendLimitModalPane): the pre-selected row raises the spend limit.
const spendLimitModalFixture = `What do you want to do?
Usage credit balance: $573.37
❯ Adjust monthly spend limit: $1503.19
  Wait for limit to reset      Resets Jul 12 at 11pm (America/Los_Angeles)
Enter to confirm · Esc to cancel
`

// resumeSelectorFixture is the token-ceiling resume selector, which the nudge
// path dismisses itself (runtime.midSessionDialogs, "claude-resume").
const resumeSelectorFixture = `Resume previous conversation?
❯ Resume from summary
  Resume full session as-is
Enter to confirm · Esc to cancel
`

func readTrustFixture(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "claude-trust", "folder-trust-v2.1.330.txt"))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return string(data)
}

func TestClassifyHumanPrompt_UnnumberedConfirmDialogs(t *testing.T) {
	trust := readTrustFixture(t)
	if !strings.Contains(trust, "❯ No, exit") || !strings.Contains(trust, "Enter to confirm") {
		t.Fatalf("trust fixture is not the folder-trust prompt:\n%s", trust)
	}
	tests := []struct {
		name     string
		screen   string
		attached bool
		want     string
	}{
		{name: "folder-trust prompt, live capture v2.1.330", screen: trust, want: NudgeDeferReasonConfirmDialog},
		{name: "folder-trust prompt, attached", screen: trust, attached: true, want: NudgeDeferReasonConfirmDialog},
		{name: "Chrome-extension prompt", screen: chromePromptFixture, want: NudgeDeferReasonConfirmDialog},
		{name: "spend-limit modal: Enter would raise the limit", screen: spendLimitModalFixture, want: NudgeDeferReasonConfirmDialog},
		{name: "trust prompt below a scrollback echo of an old prompt", screen: "❯ fix the build\n⏺ done\n" + trust, want: NudgeDeferReasonConfirmDialog},
		// Controls: what must keep delivering.
		{name: "resume selector stays with its own dismissal", screen: resumeSelectorFixture, want: ""},
		{name: "idle composer", screen: idleComposerFixture, want: ""},
		{name: "idle composer, attached", screen: idleComposerFixture, attached: true, want: ""},
		{name: "a confirm dialog quoted in scrollback above the live composer", screen: chromePromptFixture + "⏺ That was the Chrome prompt.\n" + idleComposerFixture, want: ""},
		{name: "a cursor row with no confirm footer is not a dialog", screen: "❯ No, exit\n  Yes, I trust this folder\n", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHumanPrompt(strings.Split(tt.screen, "\n"), DefaultReadyPromptPrefix, tt.attached)
			if got != tt.want {
				t.Fatalf("classifyHumanPrompt() = %q, want %q\nscreen:\n%s", got, tt.want, tt.screen)
			}
		})
	}
}

// Review on #376: the confirm-dialog check reads only the pane's bottom block
// and changes nothing else. lastComposerLine, which the model-switch
// dismisser, draft detection and lifecycle reads also use, is as on carry.
func TestClassifyHumanPrompt_ConfirmDialogIsTheBottomBlockOnly(t *testing.T) {
	trust := readTrustFixture(t)
	gcDraftQuotingFooter := "⏺ Done.\n" +
		"────────────────────────────────────────────────────────────────────────────\n" +
		"❯ <system-reminder> Investigate this footer:\n" +
		"  Enter to confirm · Esc to cancel\n" +
		"  </system-reminder>\n" +
		"────────────────────────────────────────────────────────────────────────────\n" +
		"  cherub@mac /repo (main)\n" +
		"  -- INSERT -- ⏵⏵ bypass permissions on (shift+tab to cycle)"
	tests := []struct {
		name     string
		screen   string
		attached bool
		want     string
	}{
		// F1: a stale resume selector above a live trust prompt does not exempt it.
		{name: "stale resume selector above a live trust prompt", screen: resumeSelectorFixture + trust, want: NudgeDeferReasonConfirmDialog},
		{name: "stale resume selector above a short live confirm", screen: resumeSelectorFixture + "Proceed?\n❯ No, exit\n  Yes, continue\nEnter to confirm · Esc to cancel\n", want: NudgeDeferReasonConfirmDialog},
		// F3: a quoted question dialog in history does not stall a real resume
		// selector below it: the old rules run, and they read the selector's
		// cursor row as the composer, as before this change.
		{name: "quoted question footer above a real resume selector", screen: "❯ 1. Alpha\n  2. Beta\nEnter to select · Esc to cancel\n" + resumeSelectorFixture, want: ""},
		// P2: footer text quoted inside a composer is not a dialog.
		{name: "gc draft quoting the footer, detached", screen: gcDraftQuotingFooter, want: ""},
		{name: "gc draft quoting the footer, attached", screen: gcDraftQuotingFooter, attached: true, want: ""},
		// A confirm dialog above later output and the live composer is
		// history: the composer box's rule ends the footer scan.
		{name: "a confirm dialog above later output and the composer", screen: chromePromptFixture + "⏺ Chose No.\n" + idleComposerFixture, want: ""},
		// With no composer below, lines under a footer cannot be told from a
		// status line drawn under a live dialog, so it is refused (fail closed).
		{name: "a confirm dialog with lines under it and no composer", screen: chromePromptFixture + "⏺ Chose No.\n", want: NudgeDeferReasonConfirmDialog},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHumanPrompt(strings.Split(tt.screen, "\n"), DefaultReadyPromptPrefix, tt.attached)
			if got != tt.want {
				t.Fatalf("classifyHumanPrompt() = %q, want %q\nscreen:\n%s", got, tt.want, tt.screen)
			}
		})
	}
	// lastComposerLine is unchanged: the trust prompt's cursor row still reads
	// as a composer line to it, exactly as on carry.
	if idx, _ := lastComposerLine(strings.Split(trust, "\n"), DefaultReadyPromptPrefix); idx < 0 {
		t.Fatalf("lastComposerLine changed behavior on the trust prompt")
	}
}

// F2 on #376: model-switch keywords in scrollback above a live trust prompt
// must not make the model-switch dismisser answer the trust prompt.
func TestModelSwitchDismissLeavesATrustPromptAlone(t *testing.T) {
	scrollback := "Switch to gpt-5.4-mini for lower credit usage?\n  2. Keep current model\n"
	fe := &panePromptExecutor{screen: scrollback + readTrustFixture(t)}
	tm, session := newGuardTestTmux(fe)
	tm.DismissModelSwitchModalIfPresent(session)
	if keys := fe.keyCalls(); len(keys) != 0 {
		t.Fatalf("model-switch dismiss sent %q into the folder-trust prompt", keys)
	}
}

// ga-fu4dtk, end to end: every guarded path sends no keys into an unnumbered
// confirm dialog and returns a deferral (the CLI's nudge queue keeps such a
// message; the startup path records a diagnostic instead). On the
// folder-trust prompt a nudge's Enter used to pick its default, "No, exit",
// and end the session.
func TestNudgePathsSendNoKeysIntoAnUnnumberedConfirmDialog(t *testing.T) {
	screens := map[string]string{
		"folder-trust prompt (live capture)": readTrustFixture(t),
		"Chrome-extension prompt":            chromePromptFixture,
		"spend-limit modal":                  spendLimitModalFixture,
	}
	for name, screen := range screens {
		for _, attached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, attached=%v, NudgeSession", name, attached), func(t *testing.T) {
				fe := &panePromptExecutor{screen: screen, attached: attached}
				tm, session := newGuardTestTmux(fe)
				err := tm.NudgeSession(session, guardTestNudge)
				if keys := fe.keyCalls(); len(keys) != 0 {
					t.Fatalf("NudgeSession sent %d key call(s) into the dialog: %q", len(keys), keys)
				}
				assertDeferred(t, err, NudgeDeferReasonConfirmDialog)
			})
		}
		// Startup: the startup ladder accepts the dialogs it knows (the trust
		// prompt among them) before the prompt is typed. One it does not know
		// is refused like any other, and the start goes on with the warning
		// and durable record TestStartupNudgeRefusedByTheGuardDoesNotFailTheStart
		// pins, rather than answering the dialog by accident.
		t.Run(name+", startup prompt", func(t *testing.T) {
			fe := &panePromptExecutor{screen: screen}
			tm, session := newGuardTestTmux(fe)
			err := tm.nudgeStartupSession(session, "startup role prompt")
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("startup nudge sent %d key call(s) into the dialog: %q", len(keys), keys)
			}
			assertDeferred(t, err, NudgeDeferReasonConfirmDialog)
		})
		t.Run(name+", NudgePane", func(t *testing.T) {
			fe := &panePromptExecutor{screen: screen}
			tm, _ := newGuardTestTmux(fe)
			err := tm.NudgePane("%1", guardTestNudge)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("NudgePane sent %d key call(s) into the dialog: %q", len(keys), keys)
			}
			assertDeferred(t, err, NudgeDeferReasonConfirmDialog)
		})
	}
}

// Second review on #376: the resume-selector exemption is structural. A stale
// selector directly above a live confirm (no heading between) and a person's
// dialog that only QUOTES the selector's labels are refused, and no path sends
// a key into them; the real selector still goes to its own dismissal.
func TestResumeSelectorExemptionIsStructural(t *testing.T) {
	staleAboveLive := resumeSelectorFixture + "❯ No, exit\n  Yes, continue\nEnter to confirm · Esc to cancel\n"
	quotesTheLabels := "Delete saved “Resume from summary” and “Resume full session as-is”?\n" +
		"❯ Delete permanently\n  Keep both\nEnter to confirm · Esc to cancel\n"
	for name, screen := range map[string]string{
		"stale selector directly above a live confirm":  staleAboveLive,
		"a dialog quoting the selector's labels":        quotesTheLabels,
		"selector labels in scrollback above a confirm": "Resume previous conversation?\n" + "❯ Delete permanently\n  Resume full session as-is\nEnter to confirm · Esc to cancel\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := classifyHumanPrompt(strings.Split(screen, "\n"), DefaultReadyPromptPrefix, false); got != NudgeDeferReasonConfirmDialog {
				t.Fatalf("classifyHumanPrompt() = %q, want %q", got, NudgeDeferReasonConfirmDialog)
			}
			fe := &panePromptExecutor{screen: screen}
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("NudgeSession sent %d key call(s): %q", len(keys), keys)
			}
			assertDeferred(t, err, NudgeDeferReasonConfirmDialog)
		})
	}
	if !isClaudeResumeSelectorBlock(strings.Split(strings.TrimSpace(resumeSelectorFixture), "\n")) {
		t.Fatalf("the real resume selector is not recognized")
	}
}

// Third and fourth reviews on #376: the resume selector is recognized by its
// exact rows; blank padding under the heading is the only variation allowed.
// The guard classifies it as nothing (the existing dismissal handles it).
// Decorated or extended rows are refused: a look-alike must never reach the
// dismissal, and an unrecognized real selector only makes the seat wait.
func TestResumeSelectorRecognisedExactly(t *testing.T) {
	padded := "Resume previous conversation?\n\n\n\n❯ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel\n"
	if got := classifyHumanPrompt(strings.Split(padded, "\n"), DefaultReadyPromptPrefix, false); got != "" {
		t.Fatalf("blank-padded resume selector: classifyHumanPrompt() = %q, want \"\"", got)
	}
	for name, screen := range map[string]string{
		"extended heading":                     "Resume previous conversation? This will publish it publicly. Proceed?\n❯ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel\n",
		"extended label":                       "Resume previous conversation?\n❯ Resume from summary and permanently delete the original session\n  Resume full session as-is\nEnter to confirm · Esc to cancel\n",
		"decorated label":                      "Resume previous conversation?\n❯ Resume from summary (recommended)\n  Resume full session as-is\nEnter to confirm · Esc to cancel\n",
		"wrapped decoration":                   "Resume previous conversation?\n❯ Resume from summary\n  (recommended)\n  Resume full session as-is\nEnter to confirm · Esc to cancel\n",
		"extended footer":                      "Resume previous conversation?\n❯ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel · This will publish it publicly.\n",
		"other cursor glyph":                   "Resume previous conversation?\n▶ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel\n",
		"cursor on the other option":           "Resume previous conversation?\n  Resume from summary\n❯ Resume full session as-is\nEnter to confirm · Esc to cancel\n",
		"boxed":                                "│ Resume previous conversation? │\n│ ❯ Resume from summary │\n│   Resume full session as-is │\n│ Enter to confirm · Esc to cancel │\n",
		"status line under the footer":         "Resume previous conversation?\n❯ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel · This will publish it publicly.\nStatus: awaiting confirmation\n",
		"warning line under an exact selector": "Resume previous conversation?\n❯ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel\nWarning: Enter to confirm publishes this conversation publicly.\n",
		"status line under an exact selector":  "Resume previous conversation?\n❯ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel\nStatus: awaiting confirmation\n",
		"trust prompt with a hint under it":    "Do you trust the files in this folder?\n❯ No, exit\n  Yes, I trust this folder\nEnter to confirm · Esc to cancel\n(press ? for help)\n",
	} {
		t.Run(name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: screen}
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("NudgeSession sent %d key call(s) into a look-alike: %q", len(keys), keys)
			}
			assertDeferred(t, err, NudgeDeferReasonConfirmDialog)
		})
	}
}

// The startup warning says what happened: refused before typing, typed but
// Enter withheld, or the pane unreadable.
func TestStartupDeferralWarning(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&NudgeDeferredError{Reason: NudgeDeferReasonConfirmDialog, Stage: nudgeGuardStageBeforeType}, "nothing was typed"},
		{&NudgeDeferredError{Reason: NudgeDeferReasonConfirmDialog, Stage: nudgeGuardStageBeforeSubmit}, "typed but not submitted"},
		{&NudgeDeferredError{Reason: NudgeDeferReasonCaptureFailed, Stage: nudgeGuardStageBeforeType}, "could not be read"},
		{&NudgeDeferredError{Reason: NudgeDeferReasonCaptureFailed, Stage: nudgeGuardStageBeforeSubmit}, "could not be read before Enter"},
	}
	for _, c := range cases {
		if got := startupDeferralWarning(c.err); !strings.Contains(got, c.want) {
			t.Errorf("startupDeferralWarning(%v) = %q, want it to say %q", c.err, got, c.want)
		}
	}
}

// TestComposerBoxLabeledTopRule pins the hold-only labeled shell check
// (ga-hx6d39): on a named session Claude draws the composer's TOP rule with a
// label ("──── <name> ─", 15 of 16 live seats on 2026-12-20), which
// readComposerBox does not read. labeledShellBox only ever adds a hold where
// readComposerBox found no box; each case below names the answer of the base
// (0f0dd1b8ca) so a change toward "safe" shows.
func TestComposerBoxLabeledTopRule(t *testing.T) {
	rule := strings.Repeat("─", 80)
	labeled := strings.Repeat("─", 72) + " katya ─"
	status := []string{"  >>  model * xx · ctx 12%", "  ⏵⏵ bypass permissions on · 1 shell"}
	withStatus := func(lines ...string) []string { return append(lines, status...) }
	for _, tc := range []struct {
		name      string
		lines     []string
		wantShell bool
		want      string // classifyHumanPrompt with checkDraft
		base      string // the base's answer, for the record
	}{
		// The fix: holds the base did not have.
		{"labeled top, empty shell mode", withStatus("⏺ done.", "", labeled, shellModeLine, rule), true, NudgeDeferReasonShellMode, ""},
		{"labeled top, shell-mode draft", withStatus("⏺ done.", "", labeled, shellModeLine+"ls -la", rule), true, NudgeDeferReasonShellMode, ""},
		{"labeled shell draft under a stale empty prompt", withStatus("❯\u00a0", "", labeled, shellModeLine+"pwd", rule), true, NudgeDeferReasonShellMode, ""},
		{"narrow pane, short label, empty shell mode", withStatus("", "── katya ─", shellModeLine, "──────────"), true, NudgeDeferReasonShellMode, ""},
		{"trailing blank rows under the status block", append(withStatus("", labeled, shellModeLine, rule), "", "", "", "", "", "", "", "", "", ""), true, NudgeDeferReasonShellMode, ""},
		// Unchanged from the base.
		{"labeled top, person's draft (held as before)", withStatus("⏺ done.", "", labeled, "❯\u00a0half a sentence", rule), false, NudgeDeferReasonComposerNotFound, NudgeDeferReasonComposerNotFound},
		{"labeled top, empty prompt box (safe as before)", withStatus("⏺ done.", "", labeled, "❯\u00a0", rule), false, "", ""},
		{"plain rules, empty shell mode", withStatus("⏺ done.", "", rule, shellModeLine, rule), false, NudgeDeferReasonShellMode, NudgeDeferReasonShellMode},
		{"a labeled-looking row inside a plain-framed shell draft", []string{rule, shellModeLine + "echo", labeled, rule}, false, NudgeDeferReasonHumanDraft, NudgeDeferReasonHumanDraft},
		{"labeled box above a newer draft", []string{labeled, "❯\u00a0", rule, "❯\u00a0my draft"}, false, NudgeDeferReasonComposerNotFound, NudgeDeferReasonComposerNotFound},
		{"labeled box with old text above an empty prompt", []string{labeled, "❯\u00a0old draft", rule, "❯\u00a0"}, false, "", ""},
		{
			"a labeled box pasted into a labeled draft", withStatus(labeled, "❯\u00a0my unfinished draft", labeled, "❯\u00a0<system-reminder>", "example", "</system-reminder>", rule),
			false, NudgeDeferReasonComposerNotFound, NudgeDeferReasonComposerNotFound,
		},
		{
			"a live draft closing a reminder quoted above it", withStatus(labeled, "❯\u00a0<system-reminder>", labeled, "❯\u00a0my draft ends with </system-reminder>", rule),
			false, NudgeDeferReasonComposerNotFound, NudgeDeferReasonComposerNotFound,
		},
		{"a labeled shell box quoted in output with a reply under it", []string{"⏺ The captured pane was:", labeled, shellModeLine, rule, "⏺ Done."}, false, "", ""},
		{"more than eight rows under the bottom rule", []string{labeled, shellModeLine, rule, "  1", "  2", "  3", "  4", "  5", "  6", "  7", "  8", "  9"}, false, "", ""},
		{"a plain rule between the label and the bottom", []string{"⏺ quoted:", labeled, shellModeLine, rule, "text", rule}, false, "", ""},
		{"a labeled line is never a bottom rule", withStatus("⏺ done.", "", rule, "❯\u00a0text", labeled), false, NudgeDeferReasonComposerNotFound, NudgeDeferReasonComposerNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, boxed := readComposerBox(tc.lines, DefaultReadyPromptPrefix); boxed && tc.wantShell {
				t.Fatalf("readComposerBox read a box; the labeled check would not run")
			}
			if shell := labeledShellBox(tc.lines, DefaultReadyPromptPrefix); shell != tc.wantShell {
				t.Fatalf("labeledShellBox = %v, want %v", shell, tc.wantShell)
			}
			got := classifyHumanPrompt(tc.lines, DefaultReadyPromptPrefix, true)
			if got != tc.want {
				t.Fatalf("classifyHumanPrompt = %q, want %q (base %q)", got, tc.want, tc.base)
			}
			if tc.base != "" && got == "" {
				t.Fatalf("safe where the base held (%q)", tc.base)
			}
		})
	}
	// The same decisions at their callers: no text key into a labeled
	// shell-mode box, and no Enter once one appears after typing, on an
	// attached pane and on a detached one.
	labeledComposer := func(body string) string {
		return "⏺ Done. The tests pass.\n" + labeled + "\n" + body + "\n" + rule + "\n" + strings.Join(status, "\n")
	}
	for name, screen := range map[string]string{
		"empty shell mode":                     labeledComposer(shellModeLine),
		"a shell command typed":                labeledComposer(shellModeLine + "pwd"),
		"a shell command under a stale prompt": "❯\u00a0\n" + labeledComposer(shellModeLine+"pwd"),
	} {
		t.Run("guard types nothing: "+name, func(t *testing.T) {
			fe := &panePromptExecutor{screen: screen, attached: true}
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			if keys := fe.keyCalls(); len(keys) != 0 {
				t.Fatalf("NudgeSession typed into a labeled shell-mode box: %q", keys)
			}
			assertDeferred(t, err, NudgeDeferReasonShellMode)
		})
	}
	for _, attached := range []bool{true, false} {
		t.Run(fmt.Sprintf("no Enter when shell mode opens after typing (attached=%v)", attached), func(t *testing.T) {
			fe := &panePromptExecutor{screen: idleComposerFixture, attached: attached}
			fe.onType = func(string) string { return labeledComposer(shellModeLine + guardTestNudge) }
			tm, session := newGuardTestTmux(fe)
			err := tm.NudgeSession(session, guardTestNudge)
			if n := fe.enterCount(); n != 0 {
				t.Fatalf("sent %d Enter(s) into a labeled shell-mode box", n)
			}
			assertDeferred(t, err, NudgeDeferReasonShellMode)
		})
	}
	for _, tc := range []struct {
		line string
		want bool
	}{
		{labeled, true},
		{"── katya ─", true},
		{"  " + labeled, true},
		{rule, false},
		{"─ katya ──────", false},
		{"── a ─", false},
		{strings.Repeat("─", 72) + " note", false},
		{"note " + strings.Repeat("─", 72), false},
		{strings.Repeat("─", 72) + " a ─ b ─", false},
		{strings.Repeat("─", 72) + "   ─", false},
		{strings.Repeat("─", 72) + "katya─", false},
	} {
		if got := isLabeledRule(tc.line); got != tc.want {
			t.Errorf("isLabeledRule(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}
