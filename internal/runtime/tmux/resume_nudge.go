package tmux

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/gastownhall/gascity/internal/runtime"
)

// nudgeMessage is the text of one nudge, chosen when it is typed.
//
// A startup nudge of a resumed Claude session may carry two texts, because the
// conversation in the pane can change until the nudge is submitted: Claude's
// resume menu offers a summary in place of the whole of it, and anyone's Enter,
// the nudge's own included, answers that menu. While the start is watched
// (watchPane), every read of the pane, by whatever step, passes sawPane, so no
// frame that shows the menu goes unnoticed.
type nudgeMessage struct {
	// whole is for the whole of the conversation the launch resumed.
	whole string
	// other is for any other conversation, such as a summary of that one.
	// Empty means whole serves every conversation.
	other string
	// maybeOther is set once the pane may not hold the whole conversation. It is
	// never cleared: no later read tells what was chosen.
	maybeOther atomic.Bool
	// typed and submitted are the texts last typed, and last sent a submit key.
	typed, submitted string
}

// text is the text for the conversation the pane is known to hold.
func (m *nudgeMessage) text() string {
	if m.other != "" && m.maybeOther.Load() {
		return m.other
	}
	return m.whole
}

// sawPane takes in one read of the pane. One that failed may have shown the
// menu.
func (m *nudgeMessage) sawPane(content string, err error) {
	if err != nil || runtime.ShowsClaudeResumeMenu(content) {
		m.maybeOther.Store(true)
	}
}

// errResumeMenuUp withholds a key of a startup nudge that would answer Claude's
// resume menu, or submit a text that may no longer be the right one.
var errResumeMenuUp = errors.New("claude's resume menu may have been up")

// mayKey refuses the next key when screen, the caller's own last read of the
// pane, ends at the resume selector, where an Enter resumes from the summary;
// or when typed, the text the key would submit ("" before the paste), is no
// longer the one to send.
func (m *nudgeMessage) mayKey(screen, typed string) error {
	if m.other != "" && (runtime.MidSessionDialogOnScreen(screen) == runtime.ClaudeResumeDialog || typed != "" && typed != m.text()) {
		return errResumeMenuUp
	}
	return nil
}

// resumeMenuRetypes bounds how often a startup nudge starts over within one
// attempt. Each time, it dismisses the menu, clears its own draft and types the
// text that is right by then; the text changes once at most.
const resumeMenuRetypes = 3

// retypeAfterResumeMenu runs nudge, and again while it withholds a key because
// of the resume menu. Nothing it withheld was delivered, so it starts over at
// once rather than leaving that to the startup ladder, which takes a busy pane
// for a delivery.
func retypeAfterResumeMenu(nudge func() error) error {
	var err error
	for range resumeMenuRetypes {
		if err = nudge(); !errors.Is(err, errResumeMenuUp) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrNudgeSubmitUnconfirmed, err)
}

// watchPane has message take in every read of session's agent pane until stop
// is called. A message with one text for every conversation needs none.
func (t *Tmux) watchPane(session string, message *nudgeMessage) (stop func()) {
	if message.other == "" {
		return func() {}
	}
	t.paneWatches.Store(session, message)
	return func() { t.paneWatches.CompareAndDelete(session, message) }
}

// notePaneRead passes the result of a tmux command to the watch on its pane, if
// the command read one.
func (t *Tmux) notePaneRead(args []string, out string, err error) {
	if !slices.Contains(args, "capture-pane") {
		return
	}
	i := slices.Index(args, "-t")
	if i < 0 || i+1 >= len(args) {
		return
	}
	session, _, _ := strings.Cut(strings.TrimPrefix(args[i+1], "="), ":")
	watch, ok := t.paneWatches.Load(session)
	if !ok {
		return
	}
	if slices.Contains(args, "-e") {
		lines := strings.Split(out, "\n")
		for i := range lines {
			lines[i] = stripTerminalStyle(lines[i], false)
		}
		out = strings.Join(lines, "\n")
	}
	watch.(*nudgeMessage).sawPane(out, err)
}
