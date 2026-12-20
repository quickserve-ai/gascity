package tmux

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/sessionlog"
)

// Clearing Claude Code's input box.
//
// Claude Code 2.1.288 deletes one wrapped row of its input box per Ctrl-U, so
// a single Ctrl-U leaves most of a long draft behind. That matters after an
// interrupt that lands before Claude's first response chunk: Claude puts the
// interrupted prompt back into the input box, and the next message pasted
// after one Ctrl-U is sent glued to what is left of the old one.
//
// Ctrl-U deletes only from the cursor back to the start of the cursor's
// wrapped row, so with the cursor at the start of the draft it deletes nothing.
// Ctrl-K deletes from the cursor to the end of its row (on an empty line it
// joins the next line). Each press here is the pair Ctrl-U Ctrl-K, which
// removes text wherever the cursor is; on Claude Code 2.1.289 it emptied
// single- and multi-line drafts with the cursor at the end, the start and the
// middle, and on an empty input box it does nothing. Moving the cursor first
// is not an option: End and Ctrl-E stop at the end of the current line, and Up
// or Down at the edge of the input box recalls prompt history into it.
//
// These helpers press the pair until the input box reads empty, and fail
// loudly when it will not. They never press Ctrl-C: on an empty input box it
// arms "press Ctrl-C again to exit".

var (
	// inputRedrawPoll is the pause between captures while waiting for the
	// input box to show the effect of a Ctrl-U.
	inputRedrawPoll = 50 * time.Millisecond
	// inputRedrawWait bounds how long one Ctrl-U may take to show.
	inputRedrawWait = 750 * time.Millisecond
	// inputRestorePoll is the pause between captures while waiting for
	// Claude to put an interrupted prompt back into the input box.
	inputRestorePoll = 100 * time.Millisecond
)

const (
	// inputMaxCtrlU caps the presses spent on one draft. Every press that
	// deletes something is progress; this only stops a runaway loop.
	inputMaxCtrlU = 200
	// inputStalledCtrlU is how many presses in a row may leave the input box
	// unchanged before the clear is declared failed. One press can delete
	// only an invisible line break.
	inputStalledCtrlU = 2
)

// claudeInput is the text of Claude Code's live input box, one entry per
// displayed row, with the prompt glyph and continuation indent removed.
type claudeInput struct {
	rows []string
}

func (in claudeInput) empty() bool {
	for _, row := range in.rows {
		if strings.TrimSpace(row) != "" {
			return false
		}
	}
	return true
}

func (in claudeInput) text() string {
	var parts []string
	for _, row := range in.rows {
		if row = strings.TrimSpace(row); row != "" {
			parts = append(parts, row)
		}
	}
	return strings.Join(parts, " ")
}

func (in claudeInput) equal(other claudeInput) bool {
	if len(in.rows) != len(other.rows) {
		return false
	}
	for i := range in.rows {
		if in.rows[i] != other.rows[i] {
			return false
		}
	}
	return true
}

// readClaudeInput finds Claude Code's live input box in a pane capture: the
// last ready-prompt row directly under a full-width rule, the wrapped rows
// below it, and the rule that closes it. Rows of the transcript start with the
// same glyph but are not framed by rules, and neither is the "❯ 1. Yes" cursor
// of a permission menu. Text drawn dim (the "Try ..." placeholder, prompt
// suggestions) and the runtime's red error text must already have been
// removed (see stripDimText). It reports false when no framed input box is on
// screen.
func readClaudeInput(lines []string) (claudeInput, bool) {
	for i := len(lines) - 1; i >= 1; i-- {
		if !isDialogRule(lines[i-1]) || !matchesPromptPrefix(lines[i], DefaultReadyPromptPrefix) {
			continue
		}
		first, ok := lastComposerRemainder(lines[i:i+1], DefaultReadyPromptPrefix)
		if !ok {
			continue
		}
		rows := []string{strings.TrimSpace(first)}
		for _, line := range lines[i+1:] {
			if isDialogRule(line) {
				return claudeInput{rows: rows}, true
			}
			rows = append(rows, strings.TrimSpace(line))
		}
		return claudeInput{}, false
	}
	return claudeInput{}, false
}

// stripDimText removes the escape sequences from a line captured with
// capture-pane -e, and with them every character drawn with the dim (faint)
// attribute or in the terminal's basic red. Claude Code draws its input
// placeholder ("Try \"write a test for <filepath>\"") and prompt suggestions
// dim; they are not a draft, and Ctrl-U cannot delete them. On an empty input
// box the cursor sits on the placeholder's first character, which is drawn
// reverse video rather than dim ("Press up to edit queued messages" while a
// message waits behind a running turn): a single reverse-video cell followed
// directly by dim text is that cursor and goes with the placeholder. A
// reverse-video run followed by anything else, or longer than one cell, is the
// cursor on or after typed text, or highlighted text, and stays.
//
// Basic red (SGR 31) is the color Bun, the runtime Claude Code ships on, writes
// its own errors in, straight to the terminal: a response whose gzip body will
// not decompress prints "Decompression error: ZlibError" at the cursor, which
// Claude Code parks in its empty input box. Claude Code never drew those cells,
// so no key changes them, and they stay until it next repaints the row
// (ga-c2zv71a2). Claude Code's default themes draw every color, typed text
// included, as 256-color or RGB codes. Its ANSI themes use basic red for
// errors and for some letters of a highlighted keyword, whose other letters
// still read. Other colors stay: Claude Code colors typed text too (a
// highlighted keyword, a slash command).
func stripDimText(line string) string {
	var b strings.Builder
	var attrs sgrAttrs
	// cursor holds a reverse-video run until the next visible character
	// shows whether a dim placeholder follows it.
	var cursor strings.Builder
	settle := func(beforeDim bool) {
		if !beforeDim || utf8.RuneCountInString(cursor.String()) != 1 {
			b.WriteString(cursor.String())
		}
		cursor.Reset()
	}
	for i := 0; i < len(line); {
		if line[i] != 0x1b {
			switch {
			case attrs.dim:
				settle(true)
			case attrs.red:
				settle(false)
			case attrs.reverse:
				cursor.WriteByte(line[i])
			default:
				settle(false)
				b.WriteByte(line[i])
			}
			i++
			continue
		}
		if i+1 >= len(line) {
			break
		}
		switch line[i+1] {
		case '[': // CSI: parameters, then a final byte in 0x40-0x7e.
			j := i + 2
			for j < len(line) && (line[j] < 0x40 || line[j] > 0x7e) {
				j++
			}
			if j < len(line) && line[j] == 'm' {
				attrs = attrs.apply(line[i+2 : j])
			}
			i = j + 1
		case ']': // OSC (e.g. a hyperlink): ends with BEL or ESC \.
			j := i + 2
			for j < len(line) && line[j] != 0x07 && !strings.HasPrefix(line[j:], "\x1b\\") {
				j++
			}
			if j < len(line) && line[j] == 0x1b {
				j++
			}
			i = j + 1
		default:
			i += 2
		}
	}
	settle(false)
	return b.String()
}

// sgrAttrs are the SGR attributes stripDimText tracks.
type sgrAttrs struct {
	dim     bool // SGR 2, cleared by 22
	reverse bool // SGR 7, cleared by 27
	red     bool // foreground SGR 31, cleared by 39 or any other foreground
}

// apply returns a after the SGR parameters params; an empty list resets.
func (a sgrAttrs) apply(params string) sgrAttrs {
	if params == "" {
		return sgrAttrs{}
	}
	parts := strings.Split(params, ";")
	for k := 0; k < len(parts); k++ {
		switch parts[k] {
		case "", "0":
			a = sgrAttrs{}
		case "2":
			a.dim = true
		case "22":
			a.dim = false
		case "7":
			a.reverse = true
		case "27":
			a.reverse = false
		case "31":
			a.red = true
		case "30", "32", "33", "34", "35", "36", "37", "39",
			"90", "91", "92", "93", "94", "95", "96", "97":
			a.red = false
		case "38", "48", "58": // extended color: 5;n or 2;r;g;b
			if parts[k] == "38" {
				a.red = false
			}
			if k+1 < len(parts) {
				switch parts[k+1] {
				case "5":
					k += 2
				case "2":
					k += 4
				}
			}
		}
	}
	return a
}

// readInput captures target and reads its input box.
func (t *Tmux) readInput(target string) (claudeInput, bool, error) {
	lines, err := t.captureInputLines(target)
	if err != nil {
		return claudeInput{}, false, err
	}
	in, ok := readClaudeInput(lines)
	return in, ok, nil
}

// captureInputLines captures the last promptObservationLines rows of target
// for callers that read the input box. It differs from CapturePaneLines in
// three ways: -e keeps the escape sequences, so dim and red text can be told
// apart; -J joins a row tmux wrapped with the row it continues on, so a long
// draft reads as one line rather than one per pane row; and stripDimText then
// removes the escape sequences along with the dim and red text.
func (t *Tmux) captureInputLines(target string) ([]string, error) {
	out, err := t.run("capture-pane", "-p", "-e", "-J", "-t", paneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines))
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		lines[i] = stripDimText(line)
	}
	return lines, nil
}

// inputClearKeys is one clearing press: Ctrl-U then Ctrl-K, sent in one
// send-keys (see the comment at the top of this file).
var inputClearKeys = []string{"C-u", "C-k"}

// emptyClaudeInput presses Ctrl-U Ctrl-K until the input box reads empty,
// starting from in. After each press it waits for the input box to redraw. It
// fails when the input box stops changing while it still holds text, when it
// can no longer be read, when press fails, or after inputMaxCtrlU presses.
func emptyClaudeInput(in claudeInput, read func() (claudeInput, bool, error), press func() error, sleep func(time.Duration)) error {
	stalled := 0
	for presses := 0; !in.empty(); presses++ {
		if presses >= inputMaxCtrlU || stalled >= inputStalledCtrlU {
			return fmt.Errorf("input box still holds %q after %d Ctrl-U Ctrl-K", firstNRunes(in.text(), 80), presses)
		}
		if err := press(); err != nil {
			return fmt.Errorf("clearing input box: %w", err)
		}
		before := in
		changed := false
		for waited := time.Duration(0); waited < inputRedrawWait; waited += inputRedrawPoll {
			sleep(inputRedrawPoll)
			next, ok, err := read()
			if err != nil {
				return fmt.Errorf("reading input box while clearing it: %w", err)
			}
			if !ok {
				return fmt.Errorf("input box disappeared while clearing %q", firstNRunes(before.text(), 80))
			}
			in = next
			if !in.equal(before) {
				changed = true
				break
			}
		}
		if changed {
			stalled = 0
		} else {
			stalled++
		}
	}
	return nil
}

// isClaudeTarget reports whether target runs Claude Code.
func (t *Tmux) isClaudeTarget(target string) bool {
	if provider := t.providerEnv(target); provider != "" {
		return sessionlog.ProviderFamily(provider) == "claude"
	}
	return t.targetLooksLikeProvider(target, "claude")
}

// clearInputBeforePaste empties the input box of session's pane target before
// a nudge pastes into it. The caller holds the nudge lock and has checked that
// no client is attached. look runs before every key the clear sends, and its
// error stops the clear: a permission prompt or question dialog that opened
// since the caller's last look owns the pane's input, and the clear's keys
// would reach it instead of the input box (#8150). For Claude it clears the
// whole draft and verifies it, checking before every key that no client has
// attached since: a human who attaches mid-clear stops it with an error
// wrapping runtime.ErrInputClearSkipped, and the nudge must not paste onto
// what is left of the draft (#5192). When the input box cannot be read, and
// for other providers, it sends the single Ctrl-U it always has.
//
// A Claude input box left in shell mode (a person typed "!" and detached) is
// first taken out of that mode by leaveShellMode, or the nudge is deferred:
// text submitted there runs as a shell command (ga-ty5vno).
func (t *Tmux) clearInputBeforePaste(ctx context.Context, session, target string, look func() error) error {
	if t.isClaudeTarget(target) {
		mayType := func() error {
			if err := t.noClientAttached(session); err != nil {
				return err
			}
			return look()
		}
		// Whether the box is in shell mode must be read before any key: a
		// Ctrl-U does not leave shell mode, and text typed there is one Enter
		// from running. A read that fails is tried again, so one failed
		// capture does not stop delivery; a pane that cannot be read at all
		// defers as capture_failed, as the guard does on the same failure
		// (ga-ty5vno review round 3).
		var lastErr error
		for try := 0; try < clearReadTries; try++ {
			if try > 0 {
				time.Sleep(inputRedrawPoll)
			}
			st, err := t.readShellBox(target)
			if err == nil {
				return t.clearClaudeBox(ctx, session, target, st, mayType, look)
			}
			lastErr = err
		}
		return &NudgeDeferredError{Session: session, Reason: NudgeDeferReasonCaptureFailed, Stage: nudgeGuardStageBeforeType, Err: lastErr}
	}
	if err := look(); err != nil {
		return err
	}
	if _, err := t.runCtx(ctx, "send-keys", "-t", paneTarget(target), "C-u"); err != nil {
		return err
	}
	time.Sleep(50 * time.Millisecond)
	return nil
}

// clearClaudeBox is clearInputBeforePaste for a Claude box it could read: it
// takes the box out of shell mode first (leaveShellMode), then empties it.
// When no framed box is found it sends the single Ctrl-U, as before.
func (t *Tmux) clearClaudeBox(ctx context.Context, session, target string, st shellBox, mayType, look func() error) error {
	if st.shell {
		if err := t.leaveShellMode(ctx, session, target, st, mayType); err != nil {
			return err
		}
		var err error
		if st, err = t.readShellBox(target); err != nil {
			return &NudgeDeferredError{Session: session, Reason: NudgeDeferReasonCaptureFailed, Stage: nudgeGuardStageBeforeType, Err: err}
		}
		if st.shell {
			return &NudgeDeferredError{Session: session, Reason: NudgeDeferReasonShellMode, Stage: nudgeGuardStageBeforeType}
		}
	}
	if in, ok := readClaudeInput(st.undimmed); ok {
		return t.emptyInput(ctx, target, in, mayType)
	}
	if err := look(); err != nil {
		return err
	}
	if _, err := t.runCtx(ctx, "send-keys", "-t", paneTarget(target), "C-u"); err != nil {
		return err
	}
	time.Sleep(50 * time.Millisecond)
	return nil
}

// clearHeldDraft empties target's composer of the message a nudge typed
// before a running turn held its interrupting submit back for the whole
// confirm window (see nudgeSession). The draft is gc's own, but nudgeSession
// clears it only with no client attached, since a person attached may be
// composing in the same composer (ga-ubfc7j). Codex's Ctrl-U deletes one line
// of a draft at a time (the cursor's line, or the line break before an empty
// one), so it presses Ctrl-U until the composer reads empty (see
// emptyComposer). mayType runs before every press and stops the clear with its
// error.
func (t *Tmux) clearHeldDraft(ctx context.Context, target string, mayType func() error) error {
	read := func() ([]string, error) { return t.captureInputLines(target) }
	press := func() error {
		if err := mayType(); err != nil {
			return err
		}
		_, err := t.runCtx(ctx, "send-keys", "-t", paneTarget(target), "C-u")
		return err
	}
	return emptyComposer(read, press, time.Sleep)
}

// emptyComposer presses Ctrl-U until the live composer in read's capture
// reads empty (paneShowsDrainedComposer). After each press it waits for the
// composer to redraw. It fails when no composer is on screen, when two
// presses in a row leave the composer unchanged while it still holds text,
// when the pane can no longer be read, when press fails, or after
// inputMaxCtrlU presses.
func emptyComposer(read func() ([]string, error), press func() error, sleep func(time.Duration)) error {
	lines, err := read()
	if err != nil {
		return fmt.Errorf("reading the composer: %w", err)
	}
	stalled := 0
	for presses := 0; !paneShowsDrainedComposer(lines); presses++ {
		before, ok := liveComposerRows(lines)
		if !ok {
			return errors.New("no composer on screen to clear")
		}
		if presses >= inputMaxCtrlU || stalled >= inputStalledCtrlU {
			return fmt.Errorf("composer still holds %q after %d Ctrl-U", firstNRunes(strings.Join(before, " "), 80), presses)
		}
		if err := press(); err != nil {
			return fmt.Errorf("clearing the composer: %w", err)
		}
		changed := false
		for waited := time.Duration(0); waited < inputRedrawWait; waited += inputRedrawPoll {
			sleep(inputRedrawPoll)
			if lines, err = read(); err != nil {
				return fmt.Errorf("reading the composer while clearing it: %w", err)
			}
			if after, _ := liveComposerRows(lines); !slices.Equal(after, before) {
				changed = true
				break
			}
		}
		if changed {
			stalled = 0
		} else {
			stalled++
		}
	}
	return nil
}

// liveComposerRows returns lines from the live composer, the last row that
// starts with a known family's composer prompt (stagedDraftMarkers), to the
// end, and whether there is one. Rows above it are the transcript and the
// turn's status, which redraw on their own while a turn runs.
func liveComposerRows(lines []string) ([]string, bool) {
	live := -1
	for i, line := range lines {
		for _, marker := range stagedDraftMarkers {
			if matchesPromptPrefix(line, marker.promptPrefix) {
				live = i
			}
		}
	}
	if live < 0 {
		return nil, false
	}
	return lines[live:], true
}

// emptyInput clears in from target's input box. mayType, when set, runs
// before every press and stops the clear with its error.
func (t *Tmux) emptyInput(ctx context.Context, target string, in claudeInput, mayType func() error) error {
	read := func() (claudeInput, bool, error) { return t.readInput(target) }
	press := func() error {
		if mayType != nil {
			if err := mayType(); err != nil {
				return err
			}
		}
		args := append([]string{"send-keys", "-t", paneTarget(target)}, inputClearKeys...)
		_, err := t.runCtx(ctx, args...)
		return err
	}
	return emptyClaudeInput(in, read, press, time.Sleep)
}

// noClientAttached returns an error wrapping runtime.ErrInputClearSkipped when
// a client is attached to session, or when the probe cannot tell: a human may
// be typing in the input box (#5192).
func (t *Tmux) noClientAttached(session string) error {
	attached, err := t.SessionAttachedWithError(session)
	if err != nil {
		return fmt.Errorf("%w (attachment probe failed: %w)", runtime.ErrInputClearSkipped, err)
	}
	if attached {
		return fmt.Errorf("%w: a client is attached to session %q", runtime.ErrInputClearSkipped, session)
	}
	return nil
}

// ClearInput implements [runtime.InputClearProvider] for Claude Code panes. It
// watches the input box for up to restoreWindow; as soon as it holds text it
// is cleared and verified empty. An input box that stays empty, or cannot be
// read, gets no keys. When a client is attached, or the attachment probe
// cannot tell, it sends no keys and returns an error wrapping
// runtime.ErrInputClearSkipped; it checks before every key it sends. Other
// providers return runtime.ErrInteractionUnsupported.
func (t *Tmux) ClearInput(ctx context.Context, session string, restoreWindow time.Duration) error {
	if !acquireNudgeLock(session, t.cfg.NudgeLockTimeout) {
		return fmt.Errorf("nudge lock timeout for session %q: previous nudge may be hung: %w", session, ErrNudgeLockBusy)
	}
	defer releaseNudgeLock(session)

	target, err := t.agentInputTarget(session)
	if err != nil {
		return err
	}
	if !t.isClaudeTarget(target) {
		return runtime.ErrInteractionUnsupported
	}
	// A detached pane may not have redrawn since the interrupt.
	t.WakePaneIfDetached(session, target)

	mayType := func() error { return t.noClientAttached(session) }
	deadline := time.Now().Add(restoreWindow)
	for {
		if err := mayType(); err != nil {
			return err
		}
		in, ok, err := t.readInput(target)
		if err != nil {
			return fmt.Errorf("reading input box: %w", err)
		}
		if ok && !in.empty() {
			return t.emptyInput(ctx, target, in, mayType)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		if err := sleepWithContext(ctx, min(remaining, inputRestorePoll)); err != nil {
			return err
		}
	}
}

// shellModeExitKey leaves Claude's shell mode when the input box is empty:
// Backspace, read from a scratch Claude Code 2.1.353 pane on 2026-12-20 in
// vim INSERT and NORMAL mode alike (ga-ty5vno). It never submits or runs the
// text, and on an empty prompt box it does nothing. Ctrl-U Ctrl-K empties a
// shell-mode box without leaving the mode, so the box is emptied first.
const shellModeExitKey = "BSpace"

// clearReadTries is how many captures the clear before a paste tries before
// it defers as capture_failed.
const clearReadTries = 3

// shellBox is one read of a Claude pane for leaveShellMode: whether the live
// input box is in shell mode, the text in it with faint runs dropped, and the
// capture with faint runs dropped (what readClaudeInput reads).
type shellBox struct {
	shell    bool
	text     string
	row      int // the row the box opens on, when shell
	undimmed []string
}

// readShellBox captures target once. The box is looked for before faint runs
// are dropped as well as after, because the "!" marker may be drawn faint,
// as the guard's undimmedComposerDraft does (#408 review, round 5); its text
// is read with them dropped, so a faint placeholder is not text.
func (t *Tmux) readShellBox(target string) (shellBox, error) {
	out, err := t.run("capture-pane", "-p", "-e", "-J", "-t", paneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines))
	if err != nil {
		return shellBox{}, err
	}
	var styled []string
	if out != "" {
		styled = strings.Split(out, "\n")
	}
	plain := make([]string, len(styled))
	undimmed := make([]string, len(styled))
	for i, line := range styled {
		plain[i] = stripTerminalStyle(line, false)
		undimmed[i] = stripDimText(line)
	}
	st := shellBox{undimmed: undimmed}
	for _, view := range [][]string{plain, undimmed} {
		if box, ok := readComposerBox(view, DefaultReadyPromptPrefix); ok && box.shell {
			st.shell, st.text, st.row = true, shellBoxRowsText(view, undimmed, box.row), box.row
			break
		}
	}
	return st, nil
}

// shellBoxRowsText returns the text of the shell-mode box that opens on row
// of found, read from lines (faint runs dropped): the opener row without its
// marker, and every row after it up to the box's bottom rule on found.
func shellBoxRowsText(found, lines []string, row int) string {
	var parts []string
	for i := row; i < len(lines) && i < len(found); i++ {
		if i > row && isHorizontalRule(found[i]) {
			break
		}
		s := stripLeadingBoxBorder(lines[i])
		if i == row {
			s = strings.TrimPrefix(strings.TrimLeft(s, " "), shellModeMarker)
			s = strings.TrimPrefix(s, "!")
		}
		if s = strings.TrimSpace(normalizePaneLine(s)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " ")
}

// leaveShellMode takes target's input box out of shell mode before a nudge
// types into it (ga-ty5vno); st is the shell-mode read the caller just made.
// It presses Ctrl-U Ctrl-K at least once (a box of spaces with the cursor at
// its start reads empty, and Backspace there does nothing) and until the box
// is empty, presses shellModeExitKey once, and waits for the live box to be a
// prompt box again. Whenever it cannot get there it returns a
// *NudgeDeferredError with reason shell_mode, carrying none of the box's
// text (a shell draft can hold a key), and nothing is typed; the next nudge
// tries again, each try clearing more, so no detached pane is held for good.
// mayType runs before every key.
func (t *Tmux) leaveShellMode(ctx context.Context, session, target string, st shellBox, mayType func() error) error {
	deferred := func(reason string, err error) error {
		return &NudgeDeferredError{Session: session, Reason: reason, Stage: nudgeGuardStageBeforeType, Err: err}
	}
	key := func(keys ...string) error {
		if err := mayType(); err != nil {
			return err
		}
		_, err := t.runCtx(ctx, append([]string{"send-keys", "-t", paneTarget(target)}, keys...)...)
		return err
	}
	// row is where the live shell box last opened. The box is drawn from the
	// bottom, so emptying a multi-row draft moves it; it is followed on every
	// read that shows it. A read that shows a prompt box anywhere else, or no
	// framed box at all, says nothing about the live box: one frame of a
	// redraw can show it with no frame, and a framed box above it is an older
	// one in scrollback (ga-ty5vno review rounds 3 and 4). Such reads are
	// waited out, never taken as "left shell mode".
	row := st.row
	promptAtRow := func(b shellBox) bool {
		box, ok := readComposerBox(b.undimmed, DefaultReadyPromptPrefix)
		return !b.shell && ok && !box.shell && box.row == row
	}
	// settle waits for a read that shows the live box (in shell mode, or a
	// prompt box on its row) and differs from before; on timeout it returns
	// before unchanged, which counts as a stalled press.
	settle := func(before shellBox) (shellBox, error) {
		for waited := time.Duration(0); waited < inputRedrawWait; waited += inputRedrawPoll {
			time.Sleep(inputRedrawPoll)
			next, err := t.readShellBox(target)
			if err != nil {
				return shellBox{}, err
			}
			if !next.shell && !promptAtRow(next) {
				continue
			}
			if next.shell != before.shell || next.text != before.text {
				return next, nil
			}
		}
		return before, nil
	}
	stalled := 0
	for presses := 0; st.shell && (presses == 0 || st.text != ""); presses++ {
		if presses >= inputMaxCtrlU || stalled >= inputStalledCtrlU {
			return deferred(NudgeDeferReasonShellMode, nil)
		}
		if err := key(inputClearKeys...); err != nil {
			return err
		}
		before := st
		next, err := settle(before)
		if err != nil {
			return deferred(NudgeDeferReasonCaptureFailed, err)
		}
		if next.text == before.text && next.shell == before.shell && presses > 0 {
			stalled++
		} else {
			stalled = 0
		}
		st = next
		if st.shell {
			row = st.row
		}
	}
	if st.shell {
		if err := key(shellModeExitKey); err != nil {
			return err
		}
	}
	// The live box must read as a prompt box on row, not in shell mode, on
	// two reads in a row.
	confirmed := 0
	var lastErr error
	for waited := time.Duration(0); ; waited += inputRedrawPoll {
		next, err := t.readShellBox(target)
		lastErr = err
		if err == nil && promptAtRow(next) {
			if confirmed++; confirmed >= 2 {
				return nil
			}
		} else {
			confirmed = 0
		}
		if waited >= inputRedrawWait {
			if lastErr != nil {
				return deferred(NudgeDeferReasonCaptureFailed, lastErr)
			}
			return deferred(NudgeDeferReasonShellMode, nil)
		}
		time.Sleep(inputRedrawPoll)
	}
}
