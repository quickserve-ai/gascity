package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// TestReconcileSessionBeads_ExistingRowStartFailuresRecordTheirCause pins
// ga-plp2mk: a seat that already has a session row (no pending create) and
// whose every start fails must say so and must back off. The wake-failure lane
// keeps no cause, and its attempt counter returns to zero whenever its
// quarantine expires, so a refused account was retried in bursts of
// defaultMaxWakeAttempts all day. The startup-health episode carries the count
// and the last error for this lane too, holds the retries to one per
// quarantine, and is cleared by a successful start.
func TestReconcileSessionBeads_ExistingRowStartFailuresRecordTheirCause(t *testing.T) {
	env := newReconcilerTestEnv(t)
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "helper", StartCommand: "true"}},
		NamedSessions: []config.NamedSession{{Template: "helper", Mode: "always"}},
	}
	name := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "helper")
	const cause = "advisor bills to usage credits"
	env.sp.StartErrors = map[string]error{name: errors.New(cause)}
	env.desiredState[name] = TemplateParams{Command: "test-cmd", SessionName: name, TemplateName: "helper"}
	session := env.createSessionBead(name, "helper")
	env.setSessionMetadata(&session, map[string]string{
		"session_name_explicit":      "true",
		"state":                      "asleep",
		"continuation_epoch":         "1",
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "helper",
		namedSessionModeMetadata:     "always",
	})

	starts := func() int {
		n := 0
		for _, c := range env.sp.Calls {
			if c.Method == "Start" && c.Name == name {
				n++
			}
		}
		return n
	}
	begin, seen, current := env.clk.Now(), 0, session
	var last time.Time
	tick := func() {
		t.Helper()
		env.reconcileWithPoolDesiredAndDrainOps([]beads.Bead{current}, nil, nil)
		if n := starts(); n != seen {
			seen = n
			now := env.clk.Now()
			t.Logf("start %d at +%s", n, now.Sub(begin))
			if gap := now.Sub(last); n > defaultMaxWakeAttempts && gap < defaultQuarantineDuration {
				t.Errorf("start %d came %s after the last, want at least %s once %d starts in a row have failed", n, gap, defaultQuarantineDuration, defaultMaxWakeAttempts)
			}
			last = now
		}
		// Not a divisor of the quarantine: a tick exactly at its expiry
		// starts the row before the expired timer is healed, which hides the
		// counter reset.
		env.clk.Advance(31 * time.Second)
		var err error
		if current, err = env.store.Get(session.ID); err != nil {
			t.Fatalf("Get(%s): %v", session.ID, err)
		}
	}
	for i := 0; i < 60; i++ { // about 30 minutes
		tick()
	}
	t.Logf("row: wake_attempts=%q quarantined_until=%q sleep_reason=%q state=%q",
		current.Metadata["wake_attempts"], current.Metadata["quarantined_until"], current.Metadata["sleep_reason"], current.Metadata["state"])

	episode, err := sessionFrontDoor(env.store).LoadStartupHealthEpisode(name)
	if err != nil {
		t.Fatalf("LoadStartupHealthEpisode: %v", err)
	}
	if episode.ConsecutiveCount != seen || seen < defaultMaxWakeAttempts+3 {
		t.Errorf("episode ConsecutiveCount = %d after %d failed starts, want them equal and at least %d (retries go on, one per quarantine)", episode.ConsecutiveCount, seen, defaultMaxWakeAttempts+3)
	}
	if !strings.Contains(episode.LastDetail, cause) {
		t.Errorf("episode LastDetail = %q, want the start error %q", episode.LastDetail, cause)
	}
	reason := func() string {
		return sessionpkg.LifecycleDisplayReasonWithLivenessInfo(sessionInfoFromBead(current), env.clk.Now(), env.sp.IsRunning)
	}
	if got, want := reason(), fmt.Sprintf("start-failed(%d)", seen); got != want {
		t.Errorf("session list reason = %q, want %q", got, want)
	}

	// An operator's wake buys one start inside the quarantine, no more.
	before := seen
	last = time.Time{} // the spacing check does not bind the requested start
	if _, err := sessionFrontDoor(env.store).WakeSession(session.ID, env.clk.Now(), sessionpkg.WakeOpts{}); err != nil {
		t.Fatalf("WakeSession: %v", err)
	}
	if current, err = env.store.Get(session.ID); err != nil {
		t.Fatalf("Get(%s): %v", session.ID, err)
	}
	for i := 0; i < 4; i++ {
		tick()
	}
	if seen != before+1 {
		t.Errorf("starts after an explicit wake = %d, want 1", seen-before)
	}

	delete(env.sp.StartErrors, name)
	for i := 0; i < 15 && !env.sp.IsRunning(name); i++ {
		tick()
	}
	if !env.sp.IsRunning(name) {
		t.Fatalf("seat not running after its starts stopped failing")
	}
	if episode, err = sessionFrontDoor(env.store).LoadStartupHealthEpisode(name); err != nil || episode.ConsecutiveCount != 0 || episode.LastDetail != "" {
		t.Errorf("episode after a successful start = %+v (err %v), want cleared", episode, err)
	}
	if got := reason(); got != "" {
		t.Errorf("session list reason after a successful start = %q, want none", got)
	}
}

// TestReconcileSessionBeads_LiveRowClearsStartFailuresOnlyWhenStartedByHand: a
// person's attach starts a seat without the reconciler's start commit, so the
// failed-start record must end on the next pass over the live seat. A live row
// whose last_woke_at is set is the reconciler's own start, possibly one that is
// about to die, and must keep its count.
func TestReconcileSessionBeads_LiveRowClearsStartFailuresOnlyWhenStartedByHand(t *testing.T) {
	for _, c := range []struct {
		name   string
		woke   bool
		failed time.Duration // since the last failed start
		count  int
	}{
		{"started by hand", false, 10 * time.Minute, 0},
		{"up, but a start failed a minute ago", false, time.Minute, 6},
		{"reconciler's start in flight", true, 10 * time.Minute, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newReconcilerTestEnv(t)
			env.cfg = &config.City{
				Workspace: config.Workspace{Name: "test-city"},
				Agents:    []config.Agent{{Name: "helper", StartCommand: "true"}},
			}
			env.addDesired("helper", "helper", true)
			session := env.createSessionBead("helper", "helper")
			woke := ""
			if c.woke {
				woke = env.clk.Now().Add(-40 * time.Second).UTC().Format(time.RFC3339)
			}
			env.setSessionMetadata(&session, map[string]string{
				"state":                             "active",
				"last_woke_at":                      woke,
				startupHealthActiveCountMetadataKey: "6",
				startupHealthActiveKindMetadataKey:  "other",
			})
			front := sessionFrontDoor(env.store)
			if err := front.SaveStartupHealthEpisode(sessionpkg.StartupHealthEpisode{SessionName: "helper", ConsecutiveCount: 6, LastDetail: "refused", LastFailureAt: env.clk.Now().Add(-c.failed)}); err != nil {
				t.Fatalf("SaveStartupHealthEpisode: %v", err)
			}

			env.reconcile([]beads.Bead{session})

			episode, err := front.LoadStartupHealthEpisode("helper")
			if err != nil || episode.ConsecutiveCount != c.count {
				t.Errorf("episode count = %d (err %v), want %d", episode.ConsecutiveCount, err, c.count)
			}
			row, err := env.store.Get(session.ID)
			if err != nil {
				t.Fatalf("Get(%s): %v", session.ID, err)
			}
			if got := sessionpkg.StartFailureCount(row.Metadata[startupHealthActiveCountMetadataKey]); got != c.count {
				t.Errorf("row count = %d, want %d", got, c.count)
			}
		})
	}
}

func TestStartFailureCounts(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("died"), true},
		{fmt.Errorf("start: %w", context.DeadlineExceeded), true},
		{fmt.Errorf("start: %w", context.Canceled), false},
		{fmt.Errorf("start: %w", runtime.ErrSessionExists), false},
		{errors.Join(errors.New("invalid handshake response"), context.Canceled), true},
		{fmt.Errorf("start: %w", errors.Join(context.Canceled, runtime.ErrSessionExists)), false},
	} {
		if got := startFailureCounts(c.err); got != c.want {
			t.Errorf("startFailureCounts(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestWakeOverridesStartEpisode(t *testing.T) {
	failed := time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return failed.Add(d).Format(time.RFC3339) }
	explicit := string(sessionpkg.WakeCauseExplicit)
	for _, c := range []struct {
		name string
		info sessionpkg.Info
		want bool
	}{
		{"no request", sessionpkg.Info{}, false},
		{"asked for since the last failure", sessionpkg.Info{WakeRequest: explicit, WakeRequestedAt: at(time.Second)}, true},
		{"already tried", sessionpkg.Info{WakeRequest: explicit, WakeRequestedAt: at(0)}, false},
		{"undated request", sessionpkg.Info{WakeRequest: explicit}, false},
		{"pending create", sessionpkg.Info{WakeRequest: explicit, WakeRequestedAt: at(time.Second), PendingCreateClaimMetadata: "true"}, false},
	} {
		if got := wakeOverridesStartEpisode(c.info, sessionpkg.StartupHealthEpisode{LastFailureAt: failed}); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
