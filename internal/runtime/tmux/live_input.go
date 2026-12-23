package tmux

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The live-input read (ga-xcado0): a second look, taken only before gc types
// into an attached Claude pane and only once every other rule has passed. It
// can add a hold and never clears one.
//
// readComposerBox finds the input box by its frame, the last two plain rules.
// That misses a box whose top rule carries a session label, takes a rule typed
// inside a draft for the frame, and prefers an old box in scrollback to newer
// input. This read ignores the top frame: Claude draws the row an input opens
// on from column 0 ("❯", or "!"+NBSP in shell mode) and indents every row a
// draft continues on, as it does its own output and status lines (measured
// on panes 30 to 98 columns wide). So the LAST row that opens at column 0 is
// the live input, and its text runs to the next plain rule at column 0.

// liveInputReason returns why the live input must not be typed over, or "".
// Rows are found on plain; text is read from the same rows of undimmed (faint
// placeholder text dropped).
//
// Rows below the opener count only when a rule closes them: with none, they
// may be Claude's status lines, and an empty prompt over those is an idle box.
func liveInputReason(plain, undimmed []string, promptPrefix string) string {
	glyph := strings.TrimSpace(strings.ReplaceAll(promptPrefix, "\u00a0", " "))
	if glyph == "" {
		return ""
	}
	row, shell := -1, false
	for i, line := range plain {
		switch {
		case strings.HasPrefix(line, shellModeMarker):
			row, shell = i, true
		case opensPrompt(line, glyph):
			row, shell = i, false
		}
	}
	if row < 0 {
		return ""
	}
	if shell {
		return NudgeDeferReasonShellMode
	}
	end := row + 1
	for end < len(plain) && !plainRuleAtColumnZero(plain[end]) {
		end++
	}
	closed := end < len(plain)
	parts := []string{strings.TrimPrefix(undimmed[row], glyph)}
	if closed {
		parts = append(parts, undimmed[row+1:end]...)
	}
	draft := strings.TrimSpace(strings.Join(parts, "\n"))
	switch {
	case draft == "" || isGCNudgeDraft(draft):
		return ""
	case closed:
		return NudgeDeferReasonHumanDraft
	}
	return NudgeDeferReasonComposerNotFound
}

// opensPrompt reports whether a row is an input's opening row: the prompt
// glyph at column 0, then nothing or a space. Text run onto the glyph is not
// one.
func opensPrompt(line, glyph string) bool {
	rest, ok := strings.CutPrefix(line, glyph)
	r, _ := utf8.DecodeRuneInString(rest)
	return ok && (rest == "" || unicode.IsSpace(r))
}

// plainRuleAtColumnZero reports a row of nothing but rule characters that
// starts at column 0, of any length: a narrow pane's frame can be shorter
// than isHorizontalRule accepts.
func plainRuleAtColumnZero(line string) bool {
	s := strings.TrimRight(line, " ")
	return s != "" && strings.Trim(s, "─━") == ""
}

// liveInputHold is liveInputReason for an attached Claude pane whose capture
// is lines. A hold is checked again on a capture with text attributes, because
// an empty box draws a faint placeholder the plain capture cannot tell from a
// draft. It is dropped only when both faint-text readers find no draft there;
// a capture that fails, or that now shows a dialog, leaves it standing.
func (t *Tmux) liveInputHold(session, target string, lines []string) string {
	prefix := t.resolveIdlePromptPrefix(session)
	reason := liveInputReason(lines, lines, prefix)
	if reason == "" || t.sessionClientCount(session) == 0 || !t.paneIsClaudeFamily(target) {
		return ""
	}
	out, err := t.run("capture-pane", "-p", "-e", "-t", paneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines))
	if err != nil || out == "" {
		return reason
	}
	styled := strings.Split(out, "\n")
	plain := make([]string, len(styled))
	faint := make([]string, len(styled))
	dim := make([]string, len(styled))
	for i, line := range styled {
		plain[i] = stripTerminalStyle(line, false)
		faint[i] = stripTerminalStyle(line, true)
		dim[i] = stripDimText(line)
	}
	if classifyHumanPrompt(plain, prefix, false) != "" {
		return reason
	}
	if r := liveInputReason(plain, faint, prefix); r != "" {
		return r
	}
	return liveInputReason(plain, dim, prefix)
}
