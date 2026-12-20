package main

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"

	"github.com/gastownhall/gascity/internal/config"
)

func loginTP(dir string) TemplateParams {
	tp := TemplateParams{OperatorEnv: map[string]string{}}
	if dir != "" {
		tp.OperatorEnv["CLAUDE_CONFIG_DIR"] = dir
	}
	return tp
}

func TestLaunchLoginKey(t *testing.T) {
	if launchLoginKey(loginTP("")) != "" || launchLoginKey(loginTP("~/x")) != "" || launchLoginKey(loginTP("rel")) != "" {
		t.Fatal("want no login key for an absent, ~ or relative CLAUDE_CONFIG_DIR")
	}
	if launchLoginKey(loginTP("/a/b")) != launchLoginKey(loginTP("/a/b/")) {
		t.Fatal("want the cleaned path to hash the same")
	}
	if launchLoginKey(loginTP("/a/b")) == launchLoginKey(loginTP("/a/c")) {
		t.Fatal("want different logins to hash differently")
	}
}

// Kills ga-sr0lhb at the session-start path: after a move to another Claude
// login whose projects folder is SHARED with the old one (a symlink, as on
// the box where it hit), the old conversation's transcript is present under
// the new login, so the stale-key probe alone resumed it and Claude refused
// it as another account's. The recorded login decides: moved starts fresh;
// the same login, or a row from before the field, resumes as before.
func TestBuildPreparedStartFreshAcrossALoginMove(t *testing.T) {
	workDir := t.TempDir()
	root := observedTranscript(t, workDir) // k-1's transcript, in the old login's projects
	oldLogin := filepath.Dir(root)
	newLogin := t.TempDir()
	if err := os.Symlink(root, filepath.Join(newLogin, "projects")); err != nil { // the shared projects folder
		t.Fatal(err)
	}
	keyOf := func(dir string) string { // the login recorded for k-1 at its commit under dir
		return recordedLogin(TemplateParams{OperatorEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir}}, "k-1")
	}
	for _, c := range []struct {
		name    string
		launch  string // the operator's CLAUDE_CONFIG_DIR now
		started string // the row's started_login_key
		resumed bool
	}{
		{"same login resumes", oldLogin, keyOf(oldLogin), true},
		{"moved to a login sharing the projects folder starts fresh", newLogin, keyOf(oldLogin), false},
		{"a row from before the field resumes as before", newLogin, "", true},
		{"a running runtime's recovery never judges the login", newLogin, keyOf(oldLogin), true},
		{"reopened (hash cleared, key kept) after a move starts fresh", newLogin, keyOf(oldLogin), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := beads.NewMemStore()
			meta := map[string]string{
				"session_name": "worker", "template": "worker", "state": "asleep", "provider": "claude", "work_dir": workDir,
				"session_key": "k-1", "started_config_hash": "h-1",
			}
			if strings.HasPrefix(c.name, "reopened") {
				delete(meta, "started_config_hash") // the stopped-reopen batch clears it and keeps the key
			}
			if c.started != "" {
				meta[loginKeyMetadata] = c.started
			}
			row, err := store.Create(beads.Bead{Title: "worker", Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: meta})
			if err != nil {
				t.Fatal(err)
			}
			operator := map[string]string{"CLAUDE_CONFIG_DIR": c.launch}
			candidate := startCandidate{adoptingLive: strings.HasPrefix(c.name, "a running runtime"), info: sessiontest.SeedBead(t, row), tp: TemplateParams{
				TemplateName: "worker", SessionName: "worker", Command: "claude", WorkDir: workDir, ResolvedProvider: claudeResumeProvider(),
				Env: maps.Clone(operator), OperatorEnv: operator,
			}}
			prepared, _, err := buildPreparedStart(candidate, &config.City{}, store)
			if err != nil {
				t.Fatalf("buildPreparedStart: %v", err)
			}
			got, _ := store.Get(row.ID)
			key, cmd := got.Metadata["session_key"], prepared.cfg.Command
			if c.resumed {
				if key != "k-1" || !strings.Contains(cmd, "--resume k-1") {
					t.Fatalf("stored key %q, command %q; want k-1 kept and resumed", key, cmd)
				}
				return
			}
			// Fresh: the key replaced by a new one (not merely cleared), the old
			// one kept findable, and the launch naming the new key, never k-1.
			if key == "" || key == "k-1" {
				t.Fatalf("stored key %q; want a fresh minted key", key)
			}
			if !strings.Contains(cmd, "--session-id "+key) || strings.Contains(cmd, "k-1") {
				t.Fatalf("command %q; want --session-id %s and no k-1", cmd, key)
			}
			if want := recordedLogin(candidate.tp, key); prepared.loginKey != want {
				t.Fatalf("prepared login key %q; want %q, the launch's login bound to the new key", prepared.loginKey, want)
			}
		})
	}
}

// TestRecoveryKeepsTheKeyOfARunningRuntime (ga-b6v4xy): pending-create
// recovery adopts a process that is already running. The template now names a
// CLAUDE_CONFIG_DIR whose projects do not hold its transcript, so the
// stale-resume probe reads absent; clearing the key there would leave the row
// naming a conversation the process is not in.
func TestRecoveryKeepsTheKeyOfARunningRuntime(t *testing.T) {
	workDir := t.TempDir()
	observedTranscript(t, workDir) // k-1's transcript, under the login it launched with
	moved := t.TempDir()
	if err := os.MkdirAll(filepath.Join(moved, "projects"), 0o755); err != nil { // the new one holds nothing
		t.Fatal(err)
	}
	store := beads.NewMemStore()
	row, err := store.Create(beads.Bead{Title: "worker", Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: map[string]string{
		"session_name": "worker", "template": "worker", "provider": "claude", "work_dir": workDir,
		"state": "active", "state_reason": "creation_complete", "pending_create_claim": "true",
		"session_key": "k-1", "started_config_hash": "h-1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CLAUDE_CONFIG_DIR": moved}
	tp := TemplateParams{
		TemplateName: "worker", SessionName: "worker", Command: "claude", WorkDir: workDir, ResolvedProvider: claudeResumeProvider(),
		Prompt: "you are worker", Env: maps.Clone(env), OperatorEnv: env,
	}
	cfg := &config.City{Agents: []config.Agent{{Name: "worker"}}}

	// The control: a start, not an adoption, does clear this key.
	if present, probeable := staleResumeKeyProbe(launchTranscriptRoots(cfg, tp), "claude", workDir, "k-1"); present || !probeable {
		t.Fatalf("probe = present %v, probeable %v; want the transcript read as absent", present, probeable)
	}

	if _, delivery, err := templateParamsToConfigWithDelivery(tp); err != nil || !delivery.Delivered {
		t.Fatalf("delivery = %+v, %v; want a prompt a first start would deliver, or primed_at below proves nothing", delivery, err)
	}

	clk := &clock.Fake{Time: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	if ok, _ := recoverRunningPendingCreate(t.TempDir(), sessiontest.SeedBead(t, row), tp, cfg, store, nil, clk, io.Discard, nil); !ok {
		t.Fatal("recovery did not heal the row")
	}
	meta := mustGetBead(t, store, row.ID).Metadata
	if meta["session_key"] != "k-1" || meta["pending_create_claim"] != "" || meta["started_config_hash"] == "" {
		t.Fatalf("row after the recovery = %v; want k-1 kept, the claim cleared, a committed hash", meta)
	}
	for k, v := range meta {
		if k != "session_key" && strings.Contains(v, "k-1") {
			t.Errorf("%s = %q; want no prior-key stamp", k, v)
		}
	}
	if primed := meta["primed_at"]; primed != "" {
		t.Errorf("primed_at = %q; want none: nobody saw this process get its prompt", primed)
	}
}

// Kills loginMoved judging what it cannot: only a Claude-family launch whose
// row recorded its login at a committed start; a non-Claude provider's key is
// never cleared by a CLAUDE_CONFIG_DIR change (review finding 2).
func TestLoginMoved(t *testing.T) {
	a, b := "/acct/a", "/acct/b"
	claude := func(dir string) TemplateParams {
		return TemplateParams{OperatorEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir}, ResolvedProvider: claudeResumeProvider()}
	}
	other := func(name, dir string) TemplateParams {
		return TemplateParams{OperatorEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir}, ResolvedProvider: &config.ResolvedProvider{Name: name, Command: name}}
	}
	rec := func(tp TemplateParams, key string) session.Info { // a row whose login was recorded for k-1
		return session.Info{SessionKey: key, StartedConfigHash: "h-1", StartedLoginKey: recordedLogin(tp, "k-1")}
	}
	for _, c := range []struct {
		name  string
		row   session.Info
		tp    TemplateParams
		moved bool
	}{
		{"claude, same login", rec(claude(a), "k-1"), claude(a), false},
		{"claude, moved", rec(claude(a), "k-1"), claude(b), true},
		{"claude, moved to no named login", rec(claude(a), "k-1"), claude(""), true},
		{"claude, from no named login to one", rec(claude(""), "k-1"), claude(b), true},
		{"claude, unrecorded", session.Info{SessionKey: "k-1", StartedConfigHash: "h-1"}, claude(b), false},
		{"claude, rotated key: the record is another conversation's", rec(claude(a), "k-2"), claude(b), false},
		{"claude, reopened (hash cleared, key kept): still judged", session.Info{SessionKey: "k-1", StartedLoginKey: recordedLogin(claude(a), "k-1")}, claude(b), true},
		{"another provider, moved dir", rec(claude(a), "k-1"), other("codex", b), false},
		{"a provider merely named like claude, moved dir", rec(claude(a), "k-1"), other("claude-migrate", b), false},
	} {
		if got := loginMoved(c.row, c.tp); got != c.moved {
			t.Errorf("%s: loginMoved %v, want %v", c.name, got, c.moved)
		}
	}
}

// Kills ga-sr0lhb on v2 (review finding 1): v2's start hands transcriptOf's
// state to prepare, so the login must be read there too. With the projects
// folder shared between logins the transcript is present under both; a row
// started under the old login reads absent under the new one (so PreWake
// resets the key), and present under its own.
func TestV2TranscriptOfReadsALoginMove(t *testing.T) {
	workDir := t.TempDir()
	root := observedTranscript(t, workDir)
	oldLogin := filepath.Dir(root)
	newLogin := t.TempDir()
	if err := os.Symlink(root, filepath.Join(newLogin, "projects")); err != nil {
		t.Fatal(err)
	}
	keyOf := func(dir string) string { // the login recorded for k-1 at its commit under dir
		return recordedLogin(TemplateParams{OperatorEnv: map[string]string{"CLAUDE_CONFIG_DIR": dir}}, "k-1")
	}
	for _, c := range []struct {
		name    string
		launch  string
		started string
		want    sessTranscriptState
	}{
		{"same login", oldLogin, keyOf(oldLogin), sessTranscriptPresent},
		{"moved, shared projects", newLogin, keyOf(oldLogin), sessTranscriptAbsent},
		{"unrecorded, shared projects", newLogin, "", sessTranscriptPresent},
		{"reopened (hash cleared, key kept), moved", newLogin, keyOf(oldLogin), sessTranscriptAbsent},
	} {
		k := startKit(t, intentStart, "creating")
		kv := []string{
			"generation", "4", "instance_token", "tok-4", "provider", "claude", "work_dir", workDir,
			"session_key", "k-1", "wake_attempts", "0",
		}
		if !strings.HasPrefix(c.name, "reopened") {
			kv = append(kv, "started_config_hash", "h-1")
		}
		if c.started != "" {
			kv = append(kv, loginKeyMetadata, c.started)
		}
		row := poolRow("gc-1", "worker", 1, "creating", kv...)
		tp := TemplateParams{
			TemplateName: "worker", Command: "claude", WorkDir: workDir, ResolvedProvider: claudeResumeProvider(),
			OperatorEnv: map[string]string{"CLAUDE_CONFIG_DIR": c.launch},
		}
		if got := transcriptOf(effectReads{}, k.p.World, sessionInfoFromBead(row), tp); got != c.want {
			t.Errorf("%s: transcriptOf = %v, want %v", c.name, got, c.want)
		}
	}
}
