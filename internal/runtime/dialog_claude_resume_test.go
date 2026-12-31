package runtime

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// claudeResumeMenuPane is the bottom of a real pane: Claude Code 2.1.356
// resuming a day-old session that has a saved summary (captured 2026-12-22,
// ga-y0sarb).
const claudeResumeMenuPane = `✻ Worked for 27m 7s · done Monday 2:29 PM

────────────────────────────────────────────────────────────
  This session is 1d old and 350.1k tokens.

  Resuming the full session uses a lot of your usage limits. Resuming from a summary uses less.

  ❯ 1. Resume from summary (instant, recommended)
    2. Resume full session as-is
    3. Don't ask again

  enter to confirm · esc to cancel

`

// claudeResumeTranscriptPane is a frame a resumed session can paint just
// before the menu: its transcript over an empty composer.
const claudeResumeTranscriptPane = "✻ Worked for 27m 7s\n────────────\n❯ \n────────────\n  ⏵⏵ bypass permissions on"

// resumePane plays frames against the stepped clock: before menuAt it shows
// the transcript, then menu until enters Enter keys have arrived.
type resumePane struct {
	clock  *steppedDialogClock
	start  time.Time
	menuAt time.Duration
	menu   string
	enters int
	sent   []string
}

func (p *resumePane) peek(int) (string, error) {
	if p.clock.Now().Sub(p.start) < p.menuAt || (p.enters > 0 && len(p.sent) >= p.enters) {
		return claudeResumeTranscriptPane, nil
	}
	return p.menu, nil
}

func (p *resumePane) sendKeys(keys ...string) error {
	p.sent = append(p.sent, keys...)
	return nil
}

func newResumePane(t *testing.T, menu string) *resumePane {
	t.Helper()
	clock := useSteppedDialogClock(t)
	return &resumePane{clock: clock, start: clock.Now(), menu: menu, enters: 1}
}

func (p *resumePane) accept(opts ...StartupDialogOption) error {
	return AcceptStartupDialogs(context.Background(), p.peek, p.sendKeys, opts...)
}

func TestClaudeResumeMenuIsAnsweredWithTheSummary(t *testing.T) {
	for name, menu := range map[string]string{
		"wide pane": claudeResumeMenuPane,
		// Seat panes are 64 to 80 columns: the usage notice wraps.
		"narrow pane":                            strings.Replace(claudeResumeMenuPane, "usage limits. Resuming", "usage\n  limits. Resuming", 1),
		"below transcript quoting other dialogs": "Bypass Permissions mode\nChoose the text style with /theme\n" + claudeResumeMenuPane,
	} {
		t.Run(name, func(t *testing.T) {
			pane := newResumePane(t, menu)
			if err := pane.accept(); err != nil {
				t.Fatalf("AcceptStartupDialogs() error = %v", err)
			}
			if want := []string{"Enter"}; !reflect.DeepEqual(pane.sent, want) {
				t.Fatalf("sent keys = %v, want %v", pane.sent, want)
			}
		})
	}
}

// A stream never answers the menu from a frame, which can be older than the
// screen: it reports itself inconclusive so the caller reads the pane.
func TestClaudeResumeMenuFromStreamIsLeftToLiveReads(t *testing.T) {
	withZeroDialogTimings(t)
	for name, frames := range map[string][]string{
		"menu on the summary":                {claudeResumeMenuPane},
		"menu replaced by a later frame":     {claudeResumeMenuPane, "Do you want to proceed?\n❯ 1. Yes\n  2. No"},
		"cursor on another row, then closed": {strings.Replace(claudeResumeMenuPane, "❯ 1.", "  1.", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			snapshots := make(chan string, len(frames))
			for _, f := range frames {
				snapshots <- f
			}
			close(snapshots)
			var sent []string
			observed, err := AcceptStartupDialogsFromStreamWithStatus(context.Background(), time.Second, snapshots,
				func(keys ...string) error { sent = append(sent, keys...); return nil })
			if err != nil || observed || len(sent) != 0 {
				t.Fatalf("observed = %v, sent = %v, error = %v; want false, none, nil", observed, sent, err)
			}
		})
	}
}

func TestDismissMidSessionDialogsLeavesResumeMenuOffTheSummary(t *testing.T) {
	for _, pane := range []string{
		"Resume from summary\nResume full session as-is\n❯ Don't ask me again\nEnter to confirm · Esc to cancel",
		"❯ 1. Resume from summary\n  2. Resume full session as-is\nEnter to confirm",
	} {
		if got := MidSessionDialogOnScreen(pane); got != "" {
			t.Errorf("MidSessionDialogOnScreen(%q) = %q, want none", pane, got)
		}
	}
}

// A slow Claude can still show the menu while the Enter is queued; a second
// one would answer the next screen.
func TestClaudeResumeMenuGetsOneEnter(t *testing.T) {
	stuck := newResumePane(t, claudeResumeMenuPane)
	stuck.enters = 100
	if err := stuck.accept(); !errors.Is(err, ErrClaudeResumeUnanswered) {
		t.Fatalf("AcceptStartupDialogs() error = %v, want ErrClaudeResumeUnanswered", err)
	}
	if want := []string{"Enter"}; !reflect.DeepEqual(stuck.sent, want) {
		t.Fatalf("sent keys = %v, want %v", stuck.sent, want)
	}
}

// A provider runs the dialogs twice per start. The two passes share one Enter:
// the key from the first can still be queued when the second begins.
func TestClaudeResumeMenuGetsOneEnterAcrossPasses(t *testing.T) {
	stuck := newResumePane(t, claudeResumeMenuPane)
	stuck.enters = 100
	var answered bool
	for pass := 1; pass <= 2; pass++ {
		if err := stuck.accept(WithResumeMenuAnswered(&answered)); !errors.Is(err, ErrClaudeResumeUnanswered) {
			t.Fatalf("pass %d: error = %v, want ErrClaudeResumeUnanswered", pass, err)
		}
	}
	if want := []string{"Enter"}; !reflect.DeepEqual(stuck.sent, want) {
		t.Fatalf("sent keys = %v, want %v", stuck.sent, want)
	}

	// A menu that only the second pass sees is still answered.
	late := newResumePane(t, claudeResumeMenuPane)
	late.menuAt = 900 * time.Millisecond
	answered = false
	if err := late.accept(WithResumeMenuAnswered(&answered)); err != nil || len(late.sent) != 0 {
		t.Fatalf("first pass: sent = %v, error = %v; want none, nil", late.sent, err)
	}
	if err := late.accept(WithResumeMenuAnswered(&answered), WithResumeMenuGrace(ResumeMenuGrace)); err != nil {
		t.Fatalf("second pass: error = %v", err)
	}
	if want := []string{"Enter"}; !reflect.DeepEqual(late.sent, want) {
		t.Fatalf("sent keys = %v, want %v", late.sent, want)
	}
}

// Whoever answers the menu, and whichever row they choose, a pass reports that
// it was up; and it never takes the report back.
func TestResumeMenuSeenReportsAnyFrameThatShowsIt(t *testing.T) {
	const selector = "Resume previous conversation?\n❯ Resume from summary\n  Resume full session as-is\nEnter to confirm · Esc to cancel"
	onFull := strings.Replace(strings.Replace(claudeResumeMenuPane, "❯ 1.", "  1.", 1), "  2.", "❯ 2.", 1)
	for name, tc := range map[string]struct {
		frames []string
		want   bool
	}{
		"no menu":                         {[]string{claudeResumeTranscriptPane}, false},
		"answered by this pass":           {[]string{claudeResumeMenuPane, claudeResumeTranscriptPane}, true},
		"answered by a person":            {[]string{onFull, claudeResumeTranscriptPane}, true},
		"unnumbered, answered by someone": {[]string{selector, claudeResumeTranscriptPane}, true},
	} {
		t.Run(name, func(t *testing.T) {
			useSteppedDialogClock(t)
			next := 0
			peek := func(int) (string, error) {
				frame := tc.frames[min(next, len(tc.frames)-1)]
				next++
				return frame, nil
			}
			var seen bool
			for pass := 1; pass <= 2; pass++ {
				if err := AcceptStartupDialogs(context.Background(), peek, func(...string) error { return nil }, WithResumeMenuSeen(&seen)); err != nil {
					t.Fatalf("pass %d: %v", pass, err)
				}
				if seen != tc.want {
					t.Fatalf("pass %d: seen = %v, want %v", pass, seen, tc.want)
				}
			}
		})
	}
}

// A pass that inherits the spent Enter still watches out the grace, so a menu
// drawn late is reported even though it can no longer be answered.
func TestClaudeResumeMenuAfterASpentEnterIsReported(t *testing.T) {
	late := newResumePane(t, claudeResumeMenuPane)
	late.menuAt, late.enters = 900*time.Millisecond, 100
	answered := true
	err := late.accept(WithResumeMenuAnswered(&answered), WithResumeMenuGrace(ResumeMenuGrace))
	if !errors.Is(err, ErrClaudeResumeUnanswered) || len(late.sent) != 0 {
		t.Fatalf("sent = %v, error = %v; want none, ErrClaudeResumeUnanswered", late.sent, err)
	}
}

// A failed send is reported as a menu left waiting, not as a bare tmux error.
func TestClaudeResumeMenuFailedEnterIsReported(t *testing.T) {
	pane := newResumePane(t, claudeResumeMenuPane)
	failed := errors.New("tmux: no server")
	err := AcceptStartupDialogs(context.Background(), pane.peek, func(...string) error { return failed })
	if !errors.Is(err, ErrClaudeResumeUnanswered) || !errors.Is(err, failed) {
		t.Fatalf("error = %v, want ErrClaudeResumeUnanswered and the send error", err)
	}
}

// Prose above another numbered dialog is not a resume menu.
func TestClaudeResumeProseLeavesTheBypassDialogAlone(t *testing.T) {
	if resemblesClaudeResumeMenu("This session is one day old and uses cached tokens.\nBypass Permissions mode\n❯ 1. Exit\n2. Accept") {
		t.Fatal("bypass dialog read as the resume menu")
	}
}

// A resumed start keeps looking after the first prompt-like frame; a start
// without the grace returns there, and misses the menu.
func TestClaudeResumeMenuDrawnAfterThePromptIsAnswered(t *testing.T) {
	late := newResumePane(t, claudeResumeMenuPane)
	late.menuAt = 900 * time.Millisecond
	if err := late.accept(WithResumeMenuGrace(ResumeMenuGrace)); err != nil {
		t.Fatalf("AcceptStartupDialogs() error = %v", err)
	}
	if want := []string{"Enter"}; !reflect.DeepEqual(late.sent, want) {
		t.Fatalf("sent keys = %v, want %v", late.sent, want)
	}

	fresh := newResumePane(t, claudeResumeMenuPane)
	fresh.menuAt = 900 * time.Millisecond
	if err := fresh.accept(); err != nil {
		t.Fatalf("AcceptStartupDialogs() error = %v", err)
	}
	if len(fresh.sent) != 0 {
		t.Fatalf("sent keys = %v, want none", fresh.sent)
	}
}

// No key goes to a menu that is not exactly the known one with the cursor on
// "Resume from summary", and the start reports it.
func TestClaudeResumeMenuGetsNoKeyUnlessExact(t *testing.T) {
	moveCursor := func(row string) string {
		s := strings.Replace(claudeResumeMenuPane, "❯ 1.", "  1.", 1)
		return strings.Replace(s, "  "+row, "❯ "+row, 1)
	}
	for name, menu := range map[string]string{
		"cursor on don't ask again":  moveCursor("3. Don't ask again"),
		"cursor on the full session": moveCursor("2. Resume full session as-is"),
		"no cursor":                  strings.Replace(claudeResumeMenuPane, "❯ 1.", "  1.", 1),
		"unknown first row":          strings.Replace(claudeResumeMenuPane, "(instant, recommended)", "and delete the original", 1),
		"unknown footer":             strings.Replace(claudeResumeMenuPane, "enter to confirm", "enter to delete", 1),
		"option above the cursor":    strings.Replace(claudeResumeMenuPane, "  ❯ 1.", "    0. Delete it\n  ❯ 1.", 1),
		"reworded choices": strings.NewReplacer("Resume from summary", "Continue from summary",
			"Resume full session", "Continue full session").Replace(claudeResumeMenuPane),
		"changed notice": strings.Replace(claudeResumeMenuPane, "Resuming the full session uses a lot of your usage limits. Resuming from a summary uses less.",
			"Do you want to allow this action?", 1),
		"reworded heading": strings.Replace(claudeResumeMenuPane, "is 1d old and 350.1k tokens.", "is old and will delete saved tokens.", 1),
		"unknown age unit": strings.Replace(claudeResumeMenuPane, "is 1d old", "is 1banana old", 1),
		"unknown age unit and choices": strings.NewReplacer("is 1d old", "is 1banana old", "Resume from summary", "Use saved summary",
			"Resume full session as-is", "Load entire conversation").Replace(claudeResumeMenuPane),
		"other numbering":          strings.Replace(claudeResumeMenuPane, "2. Resume", "2) Resume", 1),
		"no heading":               strings.Replace(claudeResumeMenuPane, "This session is", "That session was", 1),
		"reworded full session":    strings.Replace(claudeResumeMenuPane, "full session as-is", "full conversation as-is", 1),
		"theme text in transcript": "Choose the text style with /theme\n" + moveCursor("3. Don't ask again"),
		"extra option":             strings.Replace(claudeResumeMenuPane, "    3. Don't", "    3. Start over\n    4. Don't", 1),
		"text under the footer":    strings.TrimRight(claudeResumeMenuPane, "\n") + "\n  Resuming deletes the transcript",
	} {
		t.Run(name, func(t *testing.T) {
			if menu == claudeResumeMenuPane {
				t.Fatal("the case does not change the menu")
			}
			pane := newResumePane(t, menu)
			pane.enters = 100
			if err := pane.accept(); !errors.Is(err, ErrClaudeResumeUnanswered) {
				t.Errorf("AcceptStartupDialogs() error = %v, want ErrClaudeResumeUnanswered", err)
			}
			if len(pane.sent) != 0 {
				t.Errorf("sent keys = %v, want none", pane.sent)
			}
		})
	}
}

// Screens that are not the resume menu get no key and no report.
func TestClaudeResumeMenuLookalikesGetNoKey(t *testing.T) {
	for name, content := range map[string]string{
		"permission prompt": "Bash command\n\n  rm -rf build\n\nDo you want to proceed?\n❯ 1. Yes\n  2. Yes, and don't ask again for rm commands\n  3. No\n\nEsc to cancel · Tab to amend",
		"menu quoted above a live composer": strings.TrimRight(claudeResumeMenuPane, "\n") +
			"\n────────────\n❯ \n────────────\n  user@mac ~/repo (main)\n  [seat] Opus 5.6\n  -- INSERT -- ⏵⏵ bypass permissions on",
		"one quoted option above a composer": "  1. Resume from summary\n────────────\n❯ \n────────────\n  status",
	} {
		t.Run(name, func(t *testing.T) {
			pane := newResumePane(t, content)
			pane.enters = 100
			if err := pane.accept(WithResumeMenuGrace(ResumeMenuGrace)); err != nil {
				t.Errorf("AcceptStartupDialogs() error = %v", err)
			}
			if len(pane.sent) != 0 {
				t.Errorf("sent keys = %v, want none", pane.sent)
			}
		})
	}
}

// A transcript line that quotes one resume option must not keep the trust
// dialog below it from being answered.
func TestQuotedResumeOptionDoesNotBlockTheTrustDialog(t *testing.T) {
	trust := "  1. Resume from summary\n  This session is 1d old and 350.1k tokens.\n\nQuick safety check: Is this a project you created or one you trust?\n\n" +
		"❯ 1. Yes, I trust this folder\n  2. No, exit\n\nEnter to confirm · Esc to cancel"
	if resemblesClaudeResumeMenu(trust) {
		t.Fatal("resemblesClaudeResumeMenu() = true for the trust dialog")
	}
}
