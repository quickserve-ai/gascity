package configedit_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/configedit"
	"github.com/gastownhall/gascity/internal/fsys"
)

// seatAgentToml is shaped like a real seat's agent.toml (ga-x5p20y): leading
// comment history, PRIOR VALUE rollback lines (one of them naming suspended),
// inline comments, a multi-line string holding lines that look like a table
// header and a suspended key, and a table after the top-level keys.
const seatAgentToml = `# seat — platform-team named seat. Moved off the pack seat per the operator.
# PRIOR HOME for rollback: [[patches.agent]] dir = "qcore" name = "seat"
scope = "city"
wake_mode = "fresh" # kept fresh on purpose
# PRIOR VALUE for rollback: suspended = true
# PRIOR VALUE for rollback: provider = "claude-old"
provider = "claude"
append_fragments = ["a", "b"]
nudge = """
Read your mail.
[not a table]
suspended = true
"""
idle_timeout = "4h"

[env]
# rollback note inside a table
FOO = "bar"
`

// setupConventionAgent builds a schema-2 city with a convention agent
// "worker" whose agents/worker/agent.toml holds body. It returns the
// city.toml path and the agent.toml path.
func setupConventionAgent(t *testing.T, body string) (cityTOML, agentToml string) {
	t.Helper()
	dir := t.TempDir()
	cityTOML = writeTOML(t, dir, "[workspace]\nname = \"test-city\"\n")
	if err := os.WriteFile(filepath.Join(dir, "pack.toml"), []byte("[pack]\nname = \"test-city\"\nschema = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(dir, "agents", "worker")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "prompt.template.md"), []byte("You are the worker.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentToml = filepath.Join(agentDir, "agent.toml")
	if body != "" {
		if err := os.WriteFile(agentToml, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return cityTOML, agentToml
}

// lineDiff returns the lines of after that are not at the same place in
// before, by a longest-common-subsequence walk: removed and added lines.
func lineDiff(before, after string) (removed, added []string) {
	a, b := strings.Split(before, "\n"), strings.Split(after, "\n")
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			switch {
			case a[i] == b[j]:
				lcs[i][j] = lcs[i+1][j+1] + 1
			case lcs[i+1][j] >= lcs[i][j+1]:
				lcs[i][j] = lcs[i+1][j]
			default:
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			i, j = i+1, j+1
		case lcs[i+1][j] >= lcs[i][j+1]:
			removed = append(removed, a[i])
			i++
		default:
			added = append(added, b[j])
			j++
		}
	}
	removed = append(removed, a[i:]...)
	added = append(added, b[j:]...)
	return removed, added
}

// TestSuspendResume_ConventionAgentToml_RoundTripIsOneLine pins ga-x5p20y:
// suspend adds exactly one line to a commented agent.toml, and resume
// restores the original bytes.
func TestSuspendResume_ConventionAgentToml_RoundTripIsOneLine(t *testing.T) {
	cityTOML, agentToml := setupConventionAgent(t, seatAgentToml)
	ed := configedit.NewEditor(fsys.OSFS{}, cityTOML)

	if err := ed.SuspendAgent("worker"); err != nil {
		t.Fatalf("SuspendAgent: %v", err)
	}
	suspendedBody := string(mustReadFile(t, agentToml))
	removed, added := lineDiff(seatAgentToml, suspendedBody)
	if len(removed) != 0 || len(added) != 1 || added[0] != "suspended = true" {
		t.Fatalf("suspend diff: removed %q, added %q; want only +\"suspended = true\"\n%s", removed, added, suspendedBody)
	}
	if !findAgent(t, readExpandedTOML(t, cityTOML), "worker").Suspended {
		t.Fatal("worker should be suspended in expanded config")
	}
	// The new line sits with the top-level keys, before the [env] table.
	if !strings.Contains(suspendedBody, "suspended = true\n\n[env]") {
		t.Fatalf("suspended line not placed after the last top-level key:\n%s", suspendedBody)
	}

	if err := ed.ResumeAgent("worker"); err != nil {
		t.Fatalf("ResumeAgent: %v", err)
	}
	if got := string(mustReadFile(t, agentToml)); got != seatAgentToml {
		removed, added := lineDiff(seatAgentToml, got)
		t.Fatalf("resume did not restore the original bytes: removed %q, added %q", removed, added)
	}
	worker := findAgent(t, readExpandedTOML(t, cityTOML), "worker")
	if worker.Suspended {
		t.Fatal("worker should not be suspended after resume")
	}
	if worker.Provider != "claude" {
		t.Fatalf("worker.Provider = %q, want claude", worker.Provider)
	}
}

// TestSuspendAgent_ConventionAgentToml_FlipsExistingLineInPlace: an existing
// suspended = false line is flipped where it stands, its inline comment kept.
func TestSuspendAgent_ConventionAgentToml_FlipsExistingLineInPlace(t *testing.T) {
	body := "# history\nprovider = \"codex\"\nsuspended = false # set by hand\n# trailing note\n"
	cityTOML, agentToml := setupConventionAgent(t, body)
	if err := configedit.NewEditor(fsys.OSFS{}, cityTOML).SuspendAgent("worker"); err != nil {
		t.Fatalf("SuspendAgent: %v", err)
	}
	want := "# history\nprovider = \"codex\"\nsuspended = true # set by hand\n# trailing note\n"
	if got := string(mustReadFile(t, agentToml)); got != want {
		t.Fatalf("agent.toml = %q, want %q", got, want)
	}
}

// TestSuspendAgent_ConventionAgentToml_AlreadySuspendedIsNotRewritten: a file
// that already says suspended = true is left byte-identical.
func TestSuspendAgent_ConventionAgentToml_AlreadySuspendedIsNotRewritten(t *testing.T) {
	body := "provider = \"codex\"   # odd spacing kept\nsuspended   =   true\n"
	cityTOML, agentToml := setupConventionAgent(t, body)
	if err := configedit.NewEditor(fsys.OSFS{}, cityTOML).SuspendAgent("worker"); err != nil {
		t.Fatalf("SuspendAgent: %v", err)
	}
	if got := string(mustReadFile(t, agentToml)); got != body {
		t.Fatalf("agent.toml = %q, want it untouched %q", got, body)
	}
}

// TestSuspendAgent_ConventionAgentToml_CreatesFileWhenMissing keeps the old
// behavior for an agent with no agent.toml yet.
func TestSuspendAgent_ConventionAgentToml_CreatesFileWhenMissing(t *testing.T) {
	cityTOML, agentToml := setupConventionAgent(t, "")
	if err := configedit.NewEditor(fsys.OSFS{}, cityTOML).SuspendAgent("worker"); err != nil {
		t.Fatalf("SuspendAgent: %v", err)
	}
	if got := string(mustReadFile(t, agentToml)); got != "suspended = true\n" {
		t.Fatalf("agent.toml = %q, want %q", got, "suspended = true\n")
	}
}

// TestResumeAgent_ConventionAgentToml_KeepsCommentsWhenOnlySuspendedWasSet:
// resuming a file whose only value was suspended keeps its comments rather
// than deleting the file; a file holding nothing else is still cleared.
func TestResumeAgent_ConventionAgentToml_KeepsCommentsWhenOnlySuspendedWasSet(t *testing.T) {
	cityTOML, agentToml := setupConventionAgent(t, "# suspended for the host incident\nsuspended = true\n")
	if err := configedit.NewEditor(fsys.OSFS{}, cityTOML).ResumeAgent("worker"); err != nil {
		t.Fatalf("ResumeAgent: %v", err)
	}
	if got := string(mustReadFile(t, agentToml)); got != "# suspended for the host incident\n" {
		t.Fatalf("agent.toml = %q, want only the comment kept", got)
	}

	cityTOML, agentToml = setupConventionAgent(t, "suspended = true\n")
	if err := configedit.NewEditor(fsys.OSFS{}, cityTOML).ResumeAgent("worker"); err != nil {
		t.Fatalf("ResumeAgent: %v", err)
	}
	if _, err := os.Stat(agentToml); !os.IsNotExist(err) {
		t.Fatalf("agent.toml holding only suspended should be cleared on resume; stat err = %v", err)
	}
}

// TestResumeAgent_ConventionAgentToml_KeepsCommentOnSuspendedLine: a comment
// written on the suspended line itself survives resume as its own line.
func TestResumeAgent_ConventionAgentToml_KeepsCommentOnSuspendedLine(t *testing.T) {
	cityTOML, agentToml := setupConventionAgent(t, "provider = \"codex\"\n  suspended = true # PRIOR VALUE for rollback: unset\n")
	if err := configedit.NewEditor(fsys.OSFS{}, cityTOML).ResumeAgent("worker"); err != nil {
		t.Fatalf("ResumeAgent: %v", err)
	}
	want := "provider = \"codex\"\n  # PRIOR VALUE for rollback: unset\n"
	if got := string(mustReadFile(t, agentToml)); got != want {
		t.Fatalf("agent.toml = %q, want %q", got, want)
	}
}

// TestSuspendAgent_ConventionAgentToml_KeepsCRLF: a CRLF file gets a CRLF
// suspended line, not a lone LF.
func TestSuspendAgent_ConventionAgentToml_KeepsCRLF(t *testing.T) {
	cityTOML, agentToml := setupConventionAgent(t, "# crlf\r\nprovider = \"codex\"\r\n\r\n[env]\r\nA = \"1\"\r\n")
	if err := configedit.NewEditor(fsys.OSFS{}, cityTOML).SuspendAgent("worker"); err != nil {
		t.Fatalf("SuspendAgent: %v", err)
	}
	want := "# crlf\r\nprovider = \"codex\"\r\nsuspended = true\r\n\r\n[env]\r\nA = \"1\"\r\n"
	if got := string(mustReadFile(t, agentToml)); got != want {
		t.Fatalf("agent.toml = %q, want %q", got, want)
	}
}

// TestSuspendResume_ConventionAgentToml_RefusesWhatItCannotPlace: a suspended
// key the line editor cannot place is refused, never re-encoded, and the file
// is left as it was.
func TestSuspendResume_ConventionAgentToml_RefusesWhatItCannotPlace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		suspend bool
	}{
		{name: "quoted key on resume", body: "# keep me\n\"suspended\" = true\n", suspend: false},
		{name: "quoted key false on suspend", body: "# keep me\n\"suspended\" = false\n", suspend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityTOML, agentToml := setupConventionAgent(t, tc.body)
			ed := configedit.NewEditor(fsys.OSFS{}, cityTOML)
			var err error
			if tc.suspend {
				err = ed.SuspendAgent("worker")
			} else {
				err = ed.ResumeAgent("worker")
			}
			if !errors.Is(err, configedit.ErrAgentTomlInPlaceEditUnsupported) {
				t.Fatalf("err = %v, want ErrAgentTomlInPlaceEditUnsupported", err)
			}
			if got := string(mustReadFile(t, agentToml)); got != tc.body {
				t.Fatalf("agent.toml = %q, want it untouched %q", got, tc.body)
			}
		})
	}
}
