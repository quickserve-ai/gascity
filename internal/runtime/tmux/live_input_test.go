package tmux

import (
	"errors"
	"strings"
	"testing"
)

const (
	liTyped    = "  ────────────" // a rule typed in a draft: an indented row
	liStatus   = "  ⏵⏵ bypass permissions on (shift+tab to cycle)"
	liCutLabel = " qcore/oversight.project-le…  ─" // captured on a 30-column seat, 2026-12-22
)

var (
	liRule   = strings.Repeat("─", 40)
	liRule30 = strings.Repeat("─", 30)
)

func liTop(label string) string {
	return "── " + label + " " + strings.Repeat("─", 36-len([]rune(label)))
}

func liScreen(rows ...string) string { return strings.Join(rows, "\n") }

// TestLiveInputHoldsBeforeTyping: screens the frame reader lets a nudge type
// over are held, also when the attribute re-read fails.
func TestLiveInputHoldsBeforeTyping(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rows   []string
		reason string
	}{
		{"rule typed under an empty opener", []string{liRule, "❯", liTyped, liRule, liStatus}, NudgeDeferReasonHumanDraft},
		{"rule typed as the draft's last row", []string{liRule, "❯", "  keep this", liTyped, liRule, liStatus}, NudgeDeferReasonHumanDraft},
		{"rule typed in a shell-mode box", []string{liRule, shellModeMarker, liTyped, liRule, liStatus}, NudgeDeferReasonShellMode},
		{"old empty box over newer input", []string{liRule, "❯", liRule, "⏺ output", "❯ my newer draft"}, NudgeDeferReasonComposerNotFound},
		{"old empty box over a newer numbered line", []string{liRule, "❯", liRule, "⏺ output", "❯ 1. buy milk"}, NudgeDeferReasonComposerNotFound},
		{"old empty box over a newer shell box", []string{liRule, "❯", liRule, "⏺ output", shellModeMarker + "ls"}, NudgeDeferReasonShellMode},
		{"short label on the top rule", []string{liTop("a"), "❯", "  half a sentence", liRule, liStatus}, NudgeDeferReasonHumanDraft},
		{"long label on the top rule", []string{liTop(strings.Repeat("x", 30)), "❯", "  half a sentence", liRule, liStatus}, NudgeDeferReasonHumanDraft},
		{"wide emoji in the label", []string{"── 🚀 " + strings.Repeat("─", 34), "❯", "  mine", liRule, liStatus}, NudgeDeferReasonHumanDraft},
		{"label wrapped over two rows", []string{"── abcdefghi", "j ──────────", "❯", "  mine", "────────────"}, NudgeDeferReasonHumanDraft},
		{"label cut to fit a narrow pane", []string{liCutLabel, "❯", "  mine", liRule30, "  ⏵⏵ bypass permissions on"}, NudgeDeferReasonHumanDraft},
		{"draft row wrapped to column 0", []string{liTop("a"), "❯", "  abcdefghij", "k", liRule}, NudgeDeferReasonHumanDraft},
		{"a lone border character below an old box", []string{liRule, "❯", liRule, "⏺ Done.", "❯ │"}, NudgeDeferReasonComposerNotFound},
		{"frame shorter than a rule", []string{"───────", "❯", "  mine", "───────"}, NudgeDeferReasonHumanDraft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			screen := liScreen(tc.rows...)
			tm, s := newGuardTestTmux(&panePromptExecutor{screen: screen, attached: true})
			if got := tm.classifyPaneLines(s, s, tc.rows, true); got != "" {
				t.Fatalf("the frame reader already holds (%s): not a case for this read", got)
			}
			assertDeferred(t, tm.humanPromptGuard(s, s, nudgeGuardStageBeforeType, true), tc.reason)

			failed, fs := newGuardTestTmux(&panePromptExecutor{screen: screen, attached: true, styledErr: errors.New("server busy")})
			assertDeferred(t, failed.humanPromptGuard(fs, fs, nudgeGuardStageBeforeType, true), tc.reason)
		})
	}
}

// TestLiveInputAddsNoHold: idle boxes, and every pane and boundary outside
// this read's scope, answer as they did before it.
func TestLiveInputAddsNoHold(t *testing.T) {
	draft := liScreen(liRule, "❯", liTyped, liRule, liStatus)
	for _, tc := range []struct {
		name string
		fe   *panePromptExecutor
	}{
		{"plain empty box", &panePromptExecutor{screen: liScreen(liRule, "❯", liRule, liStatus)}},
		{"labeled empty box", &panePromptExecutor{screen: liScreen(liTop("katya"), "❯", liRule, liStatus)}},
		{"cut label, empty box", &panePromptExecutor{screen: liScreen(liCutLabel, "❯", liRule30, "  ⏵⏵ bypass")}},
		{"empty prompt over status lines, no rule", &panePromptExecutor{screen: liScreen("⏺ Done.", "❯", liStatus)}},
		{"a sent message and a quoted box above the live box", &panePromptExecutor{screen: liScreen(
			"❯ do the thing", "  and this", "⏺ It shows:", "  "+liRule, "  ❯ quoted", "  "+liRule, liTop("a"), "❯", liRule, liStatus)}},
		{"an old shell command above the live box", &panePromptExecutor{screen: liScreen(
			shellModeMarker+"ls", "  ⎿ a.txt", liTop("a"), "❯", liRule, liStatus)}},
		{"a status row wrapped onto the glyph", &panePromptExecutor{screen: liScreen(liRule, "❯", liRule, "  branch", "❯main")}},
		{"gc's own reminder left in the box", &panePromptExecutor{screen: liScreen(
			liTop("a"), "❯", "  <system-reminder>x</system-reminder>", liRule, liStatus)}},
		{"faint placeholder", &panePromptExecutor{
			screen: liScreen(liTop("a"), `❯ Try "fix lint"`, liRule, liStatus),
			styled: liScreen(liTop("a"), "❯ \x1b[2mTry \"fix lint\"\x1b[0m", liRule, liStatus),
		}},
		{"another provider", &panePromptExecutor{screen: draft, provider: "codex"}},
		{"nobody attached", &panePromptExecutor{screen: draft, clients: "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.fe.attached = true
			tm, s := newGuardTestTmux(tc.fe)
			if err := tm.humanPromptGuard(s, s, nudgeGuardStageBeforeType, true); err != nil {
				t.Fatalf("guard = %v, want nil", err)
			}
		})
	}
	t.Run("drafts not judged, and before Enter", func(t *testing.T) {
		tm, s := newGuardTestTmux(&panePromptExecutor{screen: draft, attached: true})
		if err := tm.humanPromptGuard(s, s, nudgeGuardStageBeforeType, false); err != nil {
			t.Fatalf("before typing, drafts not judged: guard = %v, want nil", err)
		}
		if err := tm.humanPromptGuard(s, s, nudgeGuardStageBeforeSubmit, true); err != nil {
			t.Fatalf("before Enter: guard = %v, want nil", err)
		}
	})
}
