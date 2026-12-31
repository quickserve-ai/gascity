package session

import (
	"context"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

const (
	testLoginDirA = "/accounts/login-a"
	testLoginDirB = "/accounts/login-b"
)

func TestRecordedLoginMoved(t *testing.T) {
	a, b := LaunchLoginKey(testLoginDirA), LaunchLoginKey(testLoginDirB)
	if a == "" || b == "" || a == b {
		t.Fatalf("LaunchLoginKey must hash distinct absolute dirs distinctly, got %q and %q", a, b)
	}
	for _, tc := range []struct {
		name, recorded, key, launch string
		want                        bool
	}{
		{"same login", a + "/k-1", "k-1", a, false},
		{"other login", a + "/k-1", "k-1", b, true},
		{"recorded none, launch names one", "none/k-1", "k-1", a, true},
		{"recorded one, launch names none", a + "/k-1", "k-1", "", true},
		{"both none", "none/k-1", "k-1", "", false},
		{"unrecorded", "", "k-1", b, false},
		{"recorded for another key", a + "/k-0", "k-1", b, false},
		{"malformed record", a, "k-1", b, false},
		{"no key on the row", a + "/k-1", "", b, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RecordedLoginMoved(tc.recorded, tc.key, tc.launch); got != tc.want {
				t.Errorf("RecordedLoginMoved(%q, %q, %q) = %v, want %v", tc.recorded, tc.key, tc.launch, got, tc.want)
			}
		})
	}
}

func TestLaunchLoginKeyIgnoresRelativeAndTilde(t *testing.T) {
	for _, dir := range []string{"", "  ", "relative/dir", "~/.claude"} {
		if got := LaunchLoginKey(dir); got != "" {
			t.Errorf("LaunchLoginKey(%q) = %q, want \"\"", dir, got)
		}
	}
	if LaunchLoginKey(testLoginDirA+"/") != LaunchLoginKey(testLoginDirA) {
		t.Error("LaunchLoginKey must clean the path before hashing")
	}
}

func TestStartCrossesLogin(t *testing.T) {
	recorded := LaunchLoginKey(testLoginDirA) + "/k-1"
	row := func(provider string) map[string]string {
		return map[string]string{"provider": provider, "session_key": "k-1", "started_login_key": recorded}
	}
	for _, tc := range []struct {
		name string
		meta map[string]string
		env  map[string]string
		want bool
	}{
		{"claude, other login", row("claude"), map[string]string{claudeConfigDirEnvKey: testLoginDirB}, true},
		{"claude, same login", row("claude"), map[string]string{claudeConfigDirEnvKey: testLoginDirA}, false},
		{"claude, env names none", row("claude"), map[string]string{claudeConfigDirEnvKey: ""}, true},
		{"claude, env does not set it", row("claude"), map[string]string{"OTHER": "x"}, false},
		{"claude, nil env", row("claude"), nil, false},
		{"not claude", row("codex"), map[string]string{claudeConfigDirEnvKey: testLoginDirB}, false},
		{"no session key", map[string]string{"provider": "claude", "started_login_key": recorded}, map[string]string{claudeConfigDirEnvKey: testLoginDirB}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := startCrossesLogin(tc.meta, tc.env); got != tc.want {
				t.Errorf("startCrossesLogin = %v, want %v", got, tc.want)
			}
		})
	}
}

// newStoppedLoginSession creates a suspended, resume-capable Claude session
// whose session_key is kept, and records started_login_key as recorded
// (with "%k" replaced by that key; "" leaves it unrecorded).
func newStoppedLoginSession(t *testing.T, recorded string) (*Manager, *recordingStartupDeathProvider, Info, string) {
	t.Helper()
	store := beads.NewMemStore()
	sp := &recordingStartupDeathProvider{Fake: runtime.NewFake()}
	mgr := newTestManager(t, store, sp, WithStaleKeyDetectionWaiter(immediateStaleKeyDetectionWaiter))
	info, err := mgr.CreateSession(context.Background(), CreateOptions{
		Template:  "worker",
		Command:   "claude --dangerously",
		WorkDir:   "/tmp",
		Provider:  "claude",
		Resume:    ProviderResume{ResumeFlag: "--resume", SessionIDFlag: "--session-id"},
		ExtraMeta: map[string]string{"session_origin": "manual"},
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := mgr.Suspend(context.Background(), testActor(mgr, ActorOperator), info.ID, false); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	b, err := store.Get(info.ID)
	if err != nil {
		t.Fatalf("Get bead: %v", err)
	}
	key := b.Metadata["session_key"]
	if key == "" {
		t.Fatal("expected a session_key after CreateSession with ResumeFlag")
	}
	if recorded != "" {
		if err := store.SetMetadata(info.ID, "started_login_key", strings.ReplaceAll(recorded, "%k", key)); err != nil {
			t.Fatalf("recording started_login_key: %v", err)
		}
	}
	sp.commands = nil
	return mgr, sp, info, key
}

func loginEnv(dir string) runtime.Config {
	return runtime.Config{WorkDir: "/tmp", Env: map[string]string{claudeConfigDirEnvKey: dir}}
}

// TestSendStartsFreshAcrossLoginMove: a message that wakes a stopped row whose
// conversation was started under login A, launching under login B, starts it
// fresh (no --resume, key cleared, prior key stamped) instead of resuming a
// conversation Claude refuses (ga-r5zcs8).
func TestSendStartsFreshAcrossLoginMove(t *testing.T) {
	mgr, sp, info, key := newStoppedLoginSession(t, LaunchLoginKey(testLoginDirA)+"/%k")
	resumeCmd := "claude --dangerously --resume " + key
	hints := loginEnv(testLoginDirB)
	hints.Nudge, hints.FreshNudge = "short line", "full prompt"
	logged := captureSlog(t, func() {
		if _, err := mgr.Send(context.Background(), testActor(mgr, ActorOperator), info.ID, "hello", resumeCmd, hints); err != nil {
			t.Fatalf("Send: %v", err)
		}
	})
	if n := strings.Count(logged, `msg="resume start prompt replaced" session=`+info.SessionName+" "); n != 1 {
		t.Errorf("logged %d replacements for %s, want 1: %q", n, info.SessionName, logged)
	}
	if len(sp.commands) != 1 {
		t.Fatalf("expected exactly one launch, got %q", sp.commands)
	}
	if got := sp.nudges[len(sp.nudges)-1]; got != "full prompt" {
		t.Errorf("nudge = %q, want the one for a fresh conversation", got)
	}
	if got := sp.commands[0]; got != "claude --dangerously" {
		t.Errorf("launch = %q, want the fresh start %q", got, "claude --dangerously")
	}
	b, err := mgr.store.Get(info.ID)
	if err != nil {
		t.Fatalf("Get bead: %v", err)
	}
	if got := b.Metadata["session_key"]; got == key {
		t.Errorf("session_key must not stay %q after a login move", key)
	}
	if got := b.Metadata[PriorSessionKeyMetadata]; got != key {
		t.Errorf("%s = %q, want the moved conversation's key %q", PriorSessionKeyMetadata, got, key)
	}
}

// TestAttachStartsFreshAcrossLoginMove is the same through an operator attach.
func TestAttachStartsFreshAcrossLoginMove(t *testing.T) {
	mgr, sp, info, key := newStoppedLoginSession(t, LaunchLoginKey(testLoginDirA)+"/%k")
	resumeCmd := "claude --dangerously --resume " + key
	if err := mgr.Attach(context.Background(), testActor(mgr, ActorOperator), info.ID, resumeCmd, loginEnv(testLoginDirB)); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if len(sp.commands) != 1 || strings.Contains(sp.commands[0], "--resume") || strings.Contains(sp.commands[0], key) {
		t.Fatalf("attach across a login move must launch fresh, got %q", sp.commands)
	}
}

// TestSendResumesWithoutLoginMove: same login, an unrecorded login, a record
// bound to another key, and an env that does not set CLAUDE_CONFIG_DIR all
// resume as before.
func TestSendResumesWithoutLoginMove(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded string
		hints    runtime.Config
	}{
		{"same login", LaunchLoginKey(testLoginDirA) + "/%k", loginEnv(testLoginDirA)},
		{"unrecorded", "", loginEnv(testLoginDirB)},
		{"recorded for another key", LaunchLoginKey(testLoginDirA) + "/old-key", loginEnv(testLoginDirB)},
		{"env does not set the login", LaunchLoginKey(testLoginDirA) + "/%k", runtime.Config{WorkDir: "/tmp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, sp, info, key := newStoppedLoginSession(t, tc.recorded)
			resumeCmd := "claude --dangerously --resume " + key
			if _, err := mgr.Send(context.Background(), testActor(mgr, ActorOperator), info.ID, "hello", resumeCmd, tc.hints); err != nil {
				t.Fatalf("Send: %v", err)
			}
			if len(sp.commands) != 1 || sp.commands[0] != resumeCmd {
				t.Fatalf("launch = %q, want the resume command %q", sp.commands, resumeCmd)
			}
			b, err := mgr.store.Get(info.ID)
			if err != nil {
				t.Fatalf("Get bead: %v", err)
			}
			if got := b.Metadata["session_key"]; got != key {
				t.Errorf("session_key = %q, want it kept as %q", got, key)
			}
		})
	}
}
