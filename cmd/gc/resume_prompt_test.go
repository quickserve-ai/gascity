package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
	"github.com/gastownhall/gascity/internal/sessionlog"
)

const (
	resumePromptBody  = "# Role\n\nDo the work.\n\n---\n\nRun `gc hook`.\n"
	resumePromptNudge = "Check your hook."
)

// resumePromptAt is the start prompt of the test's agent, rendered at hour.
func resumePromptAt(hour int) string {
	beacon := runtime.FormatBeaconAt("city", "rig/worker", false, time.Date(2026, 1, 2, hour, 0, 0, 0, time.UTC))
	return beacon + "\n\n" + resumePromptBody
}

// conversation builds a claude transcript, each entry the child of the last.
type conversation struct {
	t     *testing.T
	lines []string
	last  string
}

func (c *conversation) add(fields map[string]any) *conversation {
	c.t.Helper()
	uuid := "u-" + string(rune('a'+len(c.lines)))
	entry := map[string]any{"uuid": uuid, "parentUuid": c.last}
	maps.Copy(entry, fields)
	line, err := json.Marshal(entry)
	if err != nil {
		c.t.Fatal(err)
	}
	c.lines, c.last = append(c.lines, string(line)), uuid
	return c
}

// prompt is a message sent to claude.
func (c *conversation) prompt(content any) *conversation {
	return c.add(map[string]any{
		"type": "user", "promptSource": "typed", "origin": map[string]string{"kind": "human"},
		"message": map[string]any{"role": "user", "content": content},
	})
}

// paste is a prompt claude recorded as one whole paste, as gc's nudges are.
func (c *conversation) paste(text string) *conversation {
	return c.prompt("\n\n<pasted_content id=\"a1b2\">\n" + strings.TrimSpace(text) + "\n</pasted_content id=\"a1b2\">\n")
}

func (c *conversation) reply() *conversation {
	return c.add(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": "ok"}})
}

func (c *conversation) toolResult(text string) *conversation {
	return c.add(map[string]any{"type": "user", "message": map[string]any{
		"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "t", "content": text}},
	}})
}

func (c *conversation) compact() *conversation {
	c.last = ""
	return c.add(map[string]any{"type": "system", "subtype": "compact_boundary"}).
		add(map[string]any{"type": "user", "isCompactSummary": true, "message": map[string]any{"role": "user", "content": "summary"}})
}

func (c *conversation) text() string { return strings.Join(c.lines, "\n") + "\n" }

// resumePromptCase is one wake of a claude session whose conversation k-1 is
// kept under its own account folder.
type resumePromptCase struct {
	workDir, account, file string
	prompt                 string
	provider               *config.ResolvedProvider
	runtime                string
	observed               []string
	meta                   map[string]string
	adopting, relaunching  bool
	cityRuntime            string
}

func newResumePromptCase(t *testing.T, transcript string) *resumePromptCase {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GC_SESSION", "")
	workDir, account := t.TempDir(), t.TempDir()
	dir := filepath.Join(account, "projects", sessionlog.ProjectSlug(workDir))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "k-1.jsonl")
	if err := os.WriteFile(file, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	return &resumePromptCase{
		workDir: workDir, account: account, file: file, prompt: resumePromptAt(9), provider: claudeResumeProvider(),
		meta: map[string]string{
			"session_name": "worker", "template": "worker", "state": "asleep", "work_dir": workDir,
			"session_key": "k-1", "started_config_hash": "h-1",
		},
	}
}

// prepare prepares the wake and returns it with what it logged.
func (c *resumePromptCase) prepare(t *testing.T) (*preparedStart, string) {
	t.Helper()
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(prev)

	store := beads.NewMemStore()
	row, err := store.Create(beads.Bead{Title: "worker", Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: c.meta})
	if err != nil {
		t.Fatal(err)
	}
	account := map[string]string{"CLAUDE_CONFIG_DIR": c.account}
	tp := TemplateParams{
		TemplateName: "worker", SessionName: "worker", Command: c.provider.Command, WorkDir: c.workDir, Prompt: c.prompt,
		ResolvedProvider: c.provider, Env: maps.Clone(account), OperatorEnv: account, EffectiveSessionProvider: c.runtime,
	}
	tp.Hints.Nudge = resumePromptNudge
	prepared, _, err := buildPreparedStart(startCandidate{info: sessiontest.SeedBead(t, row), tp: tp, adoptingLive: c.adopting, relaunching: c.relaunching}, &config.City{
		Daemon: config.DaemonConfig{ObservePaths: c.observed}, Session: config.SessionConfig{Provider: c.cityRuntime},
	}, store)
	if err != nil {
		t.Fatalf("buildPreparedStart: %v", err)
	}
	return prepared, logged.String()
}

func (c *resumePromptCase) wantFull(t *testing.T, reason resumePromptReason) {
	t.Helper()
	prepared, logged := c.prepare(t)
	if want := c.prompt + startupPromptNudgeSeparator + resumePromptNudge; prepared.cfg.Nudge != want {
		t.Errorf("nudge = %q, want the full prompt", prepared.cfg.Nudge)
	}
	if prepared.cfg.FreshNudge != "" {
		t.Errorf("FreshNudge = %q, want none beside a full prompt", prepared.cfg.FreshNudge)
	}
	c.checkLog(t, logged, "full", reason)
}

func (c *resumePromptCase) wantShort(t *testing.T) *preparedStart {
	t.Helper()
	prepared, logged := c.prepare(t)
	beacon, _, _ := strings.Cut(c.prompt, "\n")
	// The words are spelled out here, not taken from heldPromptNotice: they are
	// all the seat is told, so a change to them must be seen.
	want := beacon + "\n\nCheck your hook.\n\n" +
		"You already hold your start prompt. Run your resume check.\n\n" +
		"To read the prompt again, capture it to a file and read that file in parts: " +
		"`f=$(mktemp \"${TMPDIR:-/tmp}/prime.XXXXXX\") && gc prime > \"$f\" && echo \"$f\"`"
	if prepared.cfg.Nudge != want {
		t.Errorf("nudge = %q, want the short line %q", prepared.cfg.Nudge, want)
	}
	if want := c.prompt + startupPromptNudgeSeparator + resumePromptNudge; prepared.cfg.FreshNudge != want {
		t.Errorf("FreshNudge = %q, want the full prompt for a retry that starts fresh", prepared.cfg.FreshNudge)
	}
	if prepared.cfg.PromptSuffix != "" || prepared.cfg.Env[startupPromptDeliveredEnv] != "1" || !prepared.resumed {
		t.Errorf("suffix %q, delivered %q, resumed %v; want a resume whose hook does not print the prompt either",
			prepared.cfg.PromptSuffix, prepared.cfg.Env[startupPromptDeliveredEnv], prepared.resumed)
	}
	c.checkLog(t, logged, "short", resumePromptHeld)
	return prepared
}

func (c *resumePromptCase) checkLog(t *testing.T, logged, choice string, reason resumePromptReason) {
	t.Helper()
	if n := strings.Count(logged, `msg="resume start prompt chosen" session=worker `); n != 1 || !strings.Contains(logged, "choice="+choice+" reason="+string(reason)+" ") {
		t.Errorf("logged %d decisions: %q; want one, choice=%s reason=%s", n, logged, choice, reason)
	}
	if strings.Contains(logged, "Do the work") {
		t.Errorf("log carries prompt text: %q", logged)
	}
}

func TestResumePromptShortWhenConversationHoldsIt(t *testing.T) {
	start := resumePromptAt(1)
	replay := start + startupPromptNudgeSeparator + resumePromptNudge
	shortLine := shortWakeLine(start, resumePromptNudge)
	for name, build := range map[string]func(*conversation){
		"start message":                    func(c *conversation) { c.prompt(start).reply() },
		"replay with its nudge":            func(c *conversation) { c.paste(replay).reply() },
		"replay after a compaction":        func(c *conversation) { c.prompt(start).compact().paste(replay).reply() },
		"changed, then sent again":         func(c *conversation) { c.prompt(start + "Old rule.\n").reply().paste(replay).reply() },
		"already woken by a short line":    func(c *conversation) { c.prompt(start).reply().paste(shortLine).reply().paste(shortLine) },
		"quoted after it was really given": func(c *conversation) { c.prompt(start).toolResult(start).prompt("why does it say\n" + start) },
	} {
		t.Run(name, func(t *testing.T) {
			c := &conversation{t: t}
			build(c)
			newResumePromptCase(t, c.text()).wantShort(t)
		})
	}
}

func TestResumePromptShortAfterStartWithInitialMessage(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)+"\n\n---\n\nUser message:\nFirst task.").text())
	c.meta["template_overrides"] = `{"initial_message":"First task."}`
	c.wantShort(t)
}

func TestResumePromptFullWhenConversationDoesNotHoldIt(t *testing.T) {
	start := resumePromptAt(1)
	half := start[:len(start)-len("Run `gc hook`.\n")]
	other := strings.Replace(start, "rig/worker", "rig/other", 1)
	for name, tc := range map[string]struct {
		build  func(*conversation)
		reason resumePromptReason
	}{
		"compacted since":     {func(c *conversation) { c.prompt(start).reply().compact().reply() }, resumePromptCompacted},
		"text changed":        {func(c *conversation) { c.prompt(start + "Old rule.\n").reply() }, resumePromptChanged},
		"changed, then back":  {func(c *conversation) { c.prompt(start).paste(start + "New rule.\n").reply() }, resumePromptChanged},
		"other nudge":         {func(c *conversation) { c.paste(start + startupPromptNudgeSeparator + "Old nudge.").reply() }, resumePromptChanged},
		"section was cut off": {func(c *conversation) { c.prompt(strings.TrimSuffix(half, "\n\n---\n\n")).reply() }, resumePromptChanged},
		"tool printed it":     {func(c *conversation) { c.prompt("hi").toolResult(start).reply() }, resumePromptAbsent},
		"prompt file was read": {func(c *conversation) {
			c.prompt("hi").toolResult("     1\t" + strings.ReplaceAll(start, "\n", "\n     2\t"))
		}, resumePromptAbsent},
		"search hit":           {func(c *conversation) { c.prompt("hi").toolResult("worker.md:3:Do the work.") }, resumePromptAbsent},
		"user quoted a part":   {func(c *conversation) { c.prompt("what does this mean?\nDo the work.") }, resumePromptAbsent},
		"user quoted it whole": {func(c *conversation) { c.prompt("what does this mean?\n" + start) }, resumePromptAbsent},
		"user pasted a part":   {func(c *conversation) { c.paste(half) }, resumePromptChanged},
		"another agent's":      {func(c *conversation) { c.prompt(other).reply() }, resumePromptAbsent},
	} {
		t.Run(name, func(t *testing.T) {
			c := &conversation{t: t}
			tc.build(c)
			newResumePromptCase(t, c.text()).wantFull(t, tc.reason)
		})
	}
}

func TestResumePromptFullWhenFileMissing(t *testing.T) {
	c := newResumePromptCase(t, "")
	if err := os.Remove(c.file); err != nil {
		t.Fatal(err)
	}
	// The stale-key probe finds it, so the launch still resumes; the lookup
	// does not.
	prev := staleResumeKeyProbe
	staleResumeKeyProbe = func([]string, string, string, string) (bool, bool) { return true, true }
	t.Cleanup(func() { staleResumeKeyProbe = prev })
	c.wantFull(t, resumePromptFileMissing)
}

func TestResumePromptFullWhenFileUnreadable(t *testing.T) {
	held := (&conversation{t: t}).prompt(resumePromptAt(1)).text()
	t.Run("torn", func(t *testing.T) {
		newResumePromptCase(t, held+`{"uuid":"torn","parentUuid":"u-a","type":"user","message":"Do the work`).wantFull(t, resumePromptUnreadable)
	})
	t.Run("not a file", func(t *testing.T) {
		// A link to itself: present to no reader, and an error rather than
		// "does not exist", for every user the tests may run as.
		c := newResumePromptCase(t, held)
		if err := os.Remove(c.file); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(c.file, c.file); err != nil {
			t.Fatal(err)
		}
		prev := staleResumeKeyProbe
		staleResumeKeyProbe = func([]string, string, string, string) (bool, bool) { return true, true }
		t.Cleanup(func() { staleResumeKeyProbe = prev })
		c.wantFull(t, resumePromptUnreadable)
	})
}

// The prompt is at the start of a file far too large to read back to within
// the limit, so the wake goes on with the full prompt.
func TestResumePromptFullPastLookupLimit(t *testing.T) {
	prev := resumePromptLookupLimit
	resumePromptLookupLimit = time.Millisecond
	t.Cleanup(func() { resumePromptLookupLimit = prev })

	conv := (&conversation{t: t}).prompt(resumePromptAt(1)).reply()
	c := newResumePromptCase(t, conv.lines[0]+"\n")
	f, err := os.OpenFile(c.file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()                                                              //nolint:errcheck // test file
	if _, err := f.WriteAt([]byte("\n"+conv.lines[1]+"\n"), 1<<30); err != nil { // a hole, so the size costs no disk
		t.Fatal(err)
	}
	c.wantFull(t, resumePromptTimeLimit)
}

// moveAccount moves the seat to another account folder, one that shares the
// old one's projects, so its conversation is still found there.
func (c *resumePromptCase) moveAccount(t *testing.T) {
	t.Helper()
	moved := t.TempDir()
	if err := os.Symlink(filepath.Join(c.account, "projects"), filepath.Join(moved, "projects")); err != nil {
		t.Fatal(err)
	}
	c.account = moved
}

// A row from before logins were recorded does not show the move, so its
// conversation is resumed, and it holds the prompt.
func TestResumePromptShortAfterAccountMoveWithNoRecordedLogin(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).reply().text())
	c.moveAccount(t)
	c.wantShort(t)
}

// Every committed start records its login. Claude refuses to resume a
// conversation of another login, so the start is fresh and gets the full prompt
// though the file is found and holds it.
func TestResumePromptFullAfterAccountMoveWithRecordedLogin(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).reply().text())
	c.meta[loginKeyMetadata] = sessionpkg.LaunchLoginKey(c.account) + "/k-1"
	c.wantShort(t) // the same login

	c.moveAccount(t)
	c.wantFreshStart(t)
}

// A second, different copy of the conversation under any known root is
// refused: a provider wrapper may point the launch at it.
func TestResumePromptFullWhenCopiesDiffer(t *testing.T) {
	held := (&conversation{t: t}).prompt(resumePromptAt(1)).text()
	c := newResumePromptCase(t, held)
	link := filepath.Join(t.TempDir(), "projects")
	if err := os.Symlink(filepath.Join(c.account, "projects"), link); err != nil {
		t.Fatal(err)
	}
	c.observed = []string{link}
	c.wantShort(t) // a second path to the same file is no second copy

	other := newResumePromptCase(t, held)
	dir := filepath.Join(other.account, "projects", sessionlog.ProjectSlug(c.workDir))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "k-1.jsonl"), []byte(held), 0o600); err != nil {
		t.Fatal(err)
	}
	c.observed = []string{filepath.Join(other.account, "projects")}
	c.wantFull(t, resumePromptFileAmbiguous)
}

// After a rewind past the replayed prompt, the branch a resume continues may
// not hold it.
func TestResumePromptFullWhenABranchLacksIt(t *testing.T) {
	conv := (&conversation{t: t}).prompt("hi")
	before := conv.last
	conv.paste(resumePromptAt(1)).reply()
	conv.last = before
	conv.prompt("rewound")
	newResumePromptCase(t, conv.text()).wantFull(t, resumePromptBranched)
}

// A resume command that names no conversation may resume another one.
func TestResumePromptFullWhenCommandDoesNotNameConversation(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).text())
	for _, c.provider.ResumeCommand = range []string{
		"claude --continue", "claude --continue --name {{.SessionKey}}", "claude --name {{.SessionKey}} --resume other",
		// The words "--resume K" inside another option's value.
		"claude --append-system-prompt 'previous command: --resume {{.SessionKey}}'",
		`claude --append-system-prompt "previous command: --resume {{.SessionKey}} now"`,
		`claude --append-system-prompt previous\ --resume\ {{.SessionKey}}`,
		"claude -- --resume {{.SessionKey}}",
		// A shell's own script: the words after it are the script's arguments.
		"bash -lc 'exec claude --resume other' --resume {{.SessionKey}}",
		"/bin/sh -c 'exec claude --resume other' --resume {{.SessionKey}}",
		// Another program than the provider's.
		"resume-seat --resume {{.SessionKey}}",
		// Not one plain command: what it runs is not known.
		"claude --resume '{{.SessionKey}}",
		`claude --resume "{{.SessionKey}}`,
		`claude --resume {{.SessionKey}} \`,
		"claude --resume other; echo --resume {{.SessionKey}}",
		"claude --resume other\necho --resume {{.SessionKey}}",
		"claude $EXTRA --resume {{.SessionKey}}",
		"claude \"$(cat extra)\" --resume {{.SessionKey}}",
		"claude # --resume {{.SessionKey}}",
	} {
		t.Run(c.provider.ResumeCommand, func(t *testing.T) { c.wantFull(t, resumePromptNotResumed) })
	}
	for _, c.provider.ResumeCommand = range []string{
		"claude --resume {{.SessionKey}}", "claude --resume={{.SessionKey}} --model opus",
		`claude --model 'opus[1m]' --settings "/a b/it's.json" --resume '{{.SessionKey}}' --name "rig/worker"`,
		`claude --append-system-prompt 'cost: $5; "--continue"' --resume {{.SessionKey}}`,
	} {
		t.Run(c.provider.ResumeCommand, func(t *testing.T) { c.wantShort(t) })
	}
}

func TestResumePromptByRuntime(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).text())
	for _, c.runtime = range []string{"", "tmux"} {
		c.wantShort(t)
	}
	for _, c.runtime = range []string{"t3bridge", "k8s", "hybrid", "herdr", "custom"} {
		c.wantFull(t, resumePromptRuntime)
	}
	c.runtime, c.cityRuntime = "tmux", "t3bridge" // the city's own runtime can win over the agent's
	c.wantFull(t, resumePromptRuntime)
	c.cityRuntime = ""
	t.Setenv("GC_SESSION", "k8s") // provider construction honors it before the config
	c.wantFull(t, resumePromptRuntime)
}

// An agent respawned in its warm box may still be writing to its conversation
// while the relaunch is prepared.
func TestResumePromptFullOnRelaunch(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).text())
	c.relaunching = true
	c.wantFull(t, resumePromptStillRunning)
}

// A fresh start and a handoff open a new conversation: they get the full
// prompt whatever the old conversation holds, and no choice is made.
func TestResumePromptFreshStartAndHandoffGetFullPrompt(t *testing.T) {
	handoff := sessionpkg.RestartRequestPatch("k-2", time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC))
	for name, change := range map[string]map[string]string{
		"first start":    {"session_key": "", "started_config_hash": ""},
		"wake_mode":      {"wake_mode": "fresh"},
		"handoff":        handoff,
		"handoff no key": sessionpkg.RestartRequestPatch("", time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)),
	} {
		t.Run(name, func(t *testing.T) {
			c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).text())
			maps.Copy(c.meta, change)
			if name == "handoff no key" {
				c.meta["session_key"] = ""
			}
			c.wantFreshStart(t)
		})
	}
}

// wantFreshStart checks for a start that resumes nothing: the full prompt on
// the command line, the plain nudge, and no choice made or logged.
func (c *resumePromptCase) wantFreshStart(t *testing.T) {
	t.Helper()
	prepared, logged := c.prepare(t)
	got, err := singleShellArgValue(prepared.cfg.PromptSuffix)
	if err != nil || got != c.prompt || prepared.cfg.Nudge != resumePromptNudge {
		t.Errorf("suffix %q (%v), nudge %q; want the full prompt and the plain nudge", got, err, prepared.cfg.Nudge)
	}
	if prepared.resumed || strings.Contains(prepared.cfg.Command, "--resume") {
		t.Errorf("command %q, resumed %v; want a fresh start", prepared.cfg.Command, prepared.resumed)
	}
	if prepared.cfg.FreshNudge != "" || logged != "" {
		t.Errorf("FreshNudge %q, log %q; want no choice made", prepared.cfg.FreshNudge, logged)
	}
}

func TestResumePromptNonClaudeUnchanged(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).text())
	for _, c.provider = range []*config.ResolvedProvider{
		{Name: "codex", Command: "codex", ResumeFlag: "resume", ResumeStyle: "subcommand"},
		{Name: "custom", Command: "claude-migration", SessionIDFlag: "--session-id", ResumeFlag: "--resume", ResumeStyle: "flag"},
	} {
		prepared, logged := c.prepare(t)
		if want := c.prompt + startupPromptNudgeSeparator + resumePromptNudge; prepared.cfg.Nudge != want || prepared.cfg.FreshNudge != "" {
			t.Errorf("%s: nudge %q, FreshNudge %q; want the full prompt as before", c.provider.Command, prepared.cfg.Nudge, prepared.cfg.FreshNudge)
		}
		if logged != "" {
			t.Errorf("%s: logged %q, want no choice for a provider it is not made for", c.provider.Command, logged)
		}
	}
}

// Adopting a running process sends nothing, so it makes and logs no choice.
func TestResumePromptAdoptionMakesNoChoice(t *testing.T) {
	c := newResumePromptCase(t, (&conversation{t: t}).prompt(resumePromptAt(1)).text())
	c.adopting = true
	if prepared, logged := c.prepare(t); prepared.cfg.FreshNudge != "" || logged != "" {
		t.Errorf("FreshNudge %q, log %q; want no choice made", prepared.cfg.FreshNudge, logged)
	}
}

// A slot that is already up may be in another conversation than the one its
// row names, so work bound to it brings the full text, not the short line.
func TestResumePromptWarmSlotGetsFullText(t *testing.T) {
	sp := runtime.NewFake()
	if err := sp.Start(t.Context(), "worker-1", runtime.Config{Command: "claude"}); err != nil {
		t.Fatal(err)
	}
	slot := warmBindPoolSession()
	store := beads.NewMemStoreFrom(0, []beads.Bead{*slot}, nil)
	item := preparedStart{
		candidate: startCandidate{info: sessionpkg.Info{ID: slot.ID, SessionName: "worker-1", SessionNameMetadata: "worker-1"}, tp: TemplateParams{TemplateName: "worker"}},
		cfg:       runtime.Config{Command: "claude --resume k-1", Nudge: "short line", FreshNudge: "full prompt"},
	}
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(prev)
	// The second start finds the claim nudge already sent, and sends nothing.
	for range 2 {
		started, err := startPreparedStartCandidate(t.Context(), item, t.TempDir(), store, sp, nil, nil, nil, alwaysUnclaimed)
		if err != nil || started {
			t.Fatalf("started %v, err %v; want the live slot reused", started, err)
		}
	}
	if n, last := countNudges(sp); n != 1 || last != "full prompt" {
		t.Fatalf("sent %d nudges, last %q; want the full text once", n, last)
	}
	if n := strings.Count(logged.String(), `msg="resume start prompt replaced" session=worker-1 `); n != 1 {
		t.Fatalf("logged %d replacements, want one for the one nudge sent: %q", n, logged.String())
	}
}
