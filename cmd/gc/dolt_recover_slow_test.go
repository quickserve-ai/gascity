package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// slowRecoveryOps records every lifecycle call. Every query probe fails, as it
// does for a slow server on a loaded host, unless probeOK says otherwise; live
// says what liveListener reports.
func slowRecoveryOps(gotOps *[]string, live func(port string) (int, managedDoltLiveness), probeOK func(n int) bool, health managedDoltSQLHealthReport, healthErr error) managedDoltRecoveryOps {
	probes := 0
	return managedDoltRecoveryOps{
		queryProbe: func(_, _, _ string) error {
			*gotOps = append(*gotOps, "query")
			probes++
			if probeOK != nil && probeOK(probes) {
				return nil
			}
			return errors.New("context deadline exceeded")
		},
		healthCheck: func(_, port, _ string) (managedDoltSQLHealthReport, error) {
			*gotOps = append(*gotOps, "health port="+port)
			return health, healthErr
		},
		stop: func(_, _ string) (managedDoltStopReport, error) {
			*gotOps = append(*gotOps, "stop")
			return managedDoltStopReport{HadPID: true, PID: 111}, nil
		},
		preflightCleanup: func(_ string) error {
			*gotOps = append(*gotOps, "preflight")
			return nil
		},
		start: func(_, _, _, _, _ string, _ time.Duration) (managedDoltStartReport, error) {
			*gotOps = append(*gotOps, "start")
			return managedDoltStartReport{Ready: true, PID: 222, Port: 3306}, nil
		},
		publish: func(_ string) error {
			*gotOps = append(*gotOps, "publish")
			return nil
		},
		failedCleanup: func(_ string, pid, _ int, cause error) error {
			*gotOps = append(*gotOps, fmt.Sprintf("cleanup pid=%d", pid))
			return cause
		},
		liveListener: func(_, _, port string) (int, managedDoltLiveness) {
			*gotOps = append(*gotOps, "live port="+port)
			return live(port)
		},
	}
}

// pinSlowRecovery pins the grace clock and removes the re-probe wait.
func pinSlowRecovery(t *testing.T, now time.Time) {
	t.Helper()
	oldNow, oldDelay := managedDoltRecoverNow, managedDoltRecoverReprobeDelay
	managedDoltRecoverNow = func() time.Time { return now }
	managedDoltRecoverReprobeDelay = 0
	t.Cleanup(func() {
		managedDoltRecoverNow = oldNow
		managedDoltRecoverReprobeDelay = oldDelay
	})
}

func livenessIs(pid int, l managedDoltLiveness) func(string) (int, managedDoltLiveness) {
	return func(string) (int, managedDoltLiveness) { return pid, l }
}

func TestRecoverManagedDolt_SlowServer(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 42, 8, 0, time.UTC)
	healthy := managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"}
	restart := []string{"stop", "preflight", "start", "health port=3306", "publish"}
	declined := []string{"query", "live port=3306"}
	reprobes := make([]string, managedDoltRecoverReprobes)
	for i := range reprobes {
		reprobes[i] = "query"
	}
	pastGrace := &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Add(-11 * time.Minute).Unix(), LastUnix: now.Add(-time.Minute).Unix()}
	fresh := &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Unix(), LastUnix: now.Unix(), PIDFirstUnix: now.Unix()}
	at := func(d time.Duration) int64 { return now.Add(d).Unix() }

	tests := []struct {
		name       string
		marker     *managedDoltRecoverSlowMarker
		live       func(string) (int, managedDoltLiveness)
		probeOK    func(n int) bool
		writeErr   error
		wantOps    []string
		wantDecl   bool
		wantMarker *managedDoltRecoverSlowMarker // nil: no marker left
	}{
		{
			name:       "live: declined, server left running",
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: fresh,
		},
		{
			name:       "unknown (lsof timed out, port not refused): declined like live",
			live:       livenessIs(111, managedDoltLivenessUnknown),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: fresh,
		},
		{
			name:    "not live (dead, port refused or held by another): restarted as before",
			live:    livenessIs(0, managedDoltNotLive),
			wantOps: append(append([]string{}, declined...), restart...),
		},
		{
			name:     "marker cannot be written: restarted as before, never an endless grace",
			live:     livenessIs(111, managedDoltLive),
			writeErr: errors.New("permission denied"),
			wantOps:  append(append([]string{}, declined...), restart...),
		},
		{
			name:    "past the grace and every re-probe fails: wedged, restarted",
			marker:  pastGrace,
			live:    livenessIs(111, managedDoltLive),
			wantOps: append(append(append([]string{}, declined...), reprobes...), restart...),
		},
		{
			name:     "past the grace but a re-probe answers: declined, episode ended",
			marker:   pastGrace,
			live:     livenessIs(111, managedDoltLive),
			probeOK:  func(n int) bool { return n == 2 },
			wantOps:  []string{"query", "live port=3306", "query"},
			wantDecl: true,
		},
		{
			name:     "inside the grace: still declined, episode start kept",
			marker:   &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Add(-9 * time.Minute).Unix(), LastUnix: now.Add(-time.Minute).Unix()},
			live:     livenessIs(111, managedDoltLive),
			wantOps:  declined,
			wantDecl: true,
			// A marker written before ga-do3sk7.1 has no pid-level start; it
			// reads as the episode start.
			wantMarker: &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-9 * time.Minute), LastUnix: now.Unix(), PIDFirstUnix: at(-9 * time.Minute)},
		},
		{
			name:    "sparse callers: an episode reset under the pid cap does not reset the cap, so a wedged server is restarted",
			marker:  &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-6 * time.Minute), LastUnix: at(-6 * time.Minute), PIDFirstUnix: at(-31 * time.Minute)},
			live:    livenessIs(111, managedDoltLive),
			wantOps: append(append(append([]string{}, declined...), reprobes...), restart...),
		},
		{
			name:       "an episode reset under the pid cap still starts a fresh grace",
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-20 * time.Minute), LastUnix: at(-6 * time.Minute), PIDFirstUnix: at(-20 * time.Minute)},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Unix(), LastUnix: now.Unix(), PIDFirstUnix: at(-20 * time.Minute)},
		},
		{
			name:       "a clock stepped back an hour keeps the time already waited (8 of 10 min)",
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(51 * time.Minute), LastUnix: at(59 * time.Minute), PIDFirstUnix: at(51 * time.Minute)},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-8 * time.Minute), LastUnix: now.Unix(), PIDFirstUnix: at(-8 * time.Minute)},
		},
		{
			name:    "a clock stepped back does not stretch a grace already spent: re-probed, then restarted",
			marker:  &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(49 * time.Minute), LastUnix: at(59 * time.Minute), PIDFirstUnix: at(49 * time.Minute)},
			live:    livenessIs(111, managedDoltLive),
			wantOps: append(append(append([]string{}, declined...), reprobes...), restart...),
		},
		{
			name:       "an old episode does not count toward the grace",
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Add(-3 * time.Hour).Unix(), LastUnix: now.Add(-2 * time.Hour).Unix()},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: fresh,
		},
		{
			name:       "another server generation does not inherit the grace",
			marker:     &managedDoltRecoverSlowMarker{PID: 99, FirstUnix: now.Add(-11 * time.Minute).Unix(), LastUnix: now.Add(-time.Minute).Unix()},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: fresh,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cityPath := setupRecoveryTestCity(t)
			pinSlowRecovery(t, now)
			path := managedDoltRecoverSlowMarkerPath(cityPath)
			if path == "" {
				t.Fatal("no marker path for the test city")
			}
			if tt.marker != nil {
				if err := writeManagedDoltRecoverSlowMarker(path, *tt.marker); err != nil {
					t.Fatalf("seed marker: %v", err)
				}
			}
			if tt.writeErr != nil {
				old := managedDoltRecoverWriteMarker
				managedDoltRecoverWriteMarker = func(string, managedDoltRecoverSlowMarker) error { return tt.writeErr }
				t.Cleanup(func() { managedDoltRecoverWriteMarker = old })
			}
			var gotOps []string
			report, err := recoverManagedDoltProcessWithOps(cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second,
				slowRecoveryOps(&gotOps, tt.live, tt.probeOK, healthy, nil))
			if strings.Join(gotOps, "\n") != strings.Join(tt.wantOps, "\n") {
				t.Errorf("operations:\n%s\nwant:\n%s", strings.Join(gotOps, "\n"), strings.Join(tt.wantOps, "\n"))
			}
			// A decline is a successful recovery, so the bd caller retries.
			if err != nil {
				t.Errorf("error = %v, want nil", err)
			}
			if report.DeclinedSlow != tt.wantDecl {
				t.Errorf("report.DeclinedSlow = %v, want %v", report.DeclinedSlow, tt.wantDecl)
			}
			if tt.wantDecl && (report.Restarted || report.PID != 111 || report.Port != 3306) {
				t.Errorf("declined report = %+v, want pid 111 on port 3306, not restarted", report)
			}
			got := readManagedDoltRecoverSlowMarker(path)
			switch {
			case tt.wantMarker == nil && got != (managedDoltRecoverSlowMarker{}):
				t.Errorf("marker = %+v, want none", got)
			case tt.wantMarker != nil && got != *tt.wantMarker:
				t.Errorf("marker = %+v, want %+v", got, *tt.wantMarker)
			}
		})
	}
}

func TestClassifyManagedDoltLiveness(t *testing.T) {
	refused := func() bool { return true }
	answers := func() bool { return false }
	tests := []struct {
		name    string
		info    managedDoltProcessInspection
		refuses func() bool
		wantPID int
		want    managedDoltLiveness
	}{
		{"no managed pid", managedDoltProcessInspection{}, answers, 0, managedDoltNotLive},
		{"another process holds the port", managedDoltProcessInspection{ManagedPID: 111, ManagedOwned: true, PortHolderPID: 999}, answers, 111, managedDoltNotLive},
		{"owned port holder", managedDoltProcessInspection{ManagedPID: 111, ManagedOwned: true, PortHolderPID: 111}, refused, 111, managedDoltLive},
		{"holder unread (lsof timed out), port refused", managedDoltProcessInspection{ManagedPID: 111, ManagedOwned: true}, refused, 111, managedDoltNotLive},
		{"holder unread (lsof timed out), port not refused", managedDoltProcessInspection{ManagedPID: 111, ManagedOwned: true}, answers, 111, managedDoltLivenessUnknown},
		{"ownership unread, holds the port", managedDoltProcessInspection{ManagedPID: 111, PortHolderPID: 111}, answers, 111, managedDoltLivenessUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pid, got := classifyManagedDoltLiveness(tt.info, tt.refuses)
			if pid != tt.wantPID || got != tt.want {
				t.Errorf("classify = (%d, %v), want (%d, %v)", pid, got, tt.wantPID, tt.want)
			}
		})
	}
}

func TestRecoverManagedDolt_ReadOnlyIsRestartedEvenWhenAlive(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, time.Date(2026, 12, 18, 10, 42, 8, 0, time.UTC))
	var gotOps []string
	ops := slowRecoveryOps(&gotOps, livenessIs(111, managedDoltLive), func(int) bool { return true },
		managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"}, nil)
	first := true
	ops.healthCheck = func(_, port, _ string) (managedDoltSQLHealthReport, error) {
		gotOps = append(gotOps, "health port="+port)
		if first {
			first = false
			return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "true"}, nil
		}
		return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"}, nil
	}
	report, err := recoverManagedDoltProcessWithOps(cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second, ops)
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	if !report.DiagnosedReadOnly || !report.Restarted {
		t.Errorf("report = %+v, want DiagnosedReadOnly and Restarted", report)
	}
	for _, op := range gotOps {
		if strings.HasPrefix(op, "live") {
			t.Errorf("read-only server consulted the slow-server grace: %v", gotOps)
		}
	}
}

func TestRecoverManagedDolt_SlowNewServerIsKept(t *testing.T) {
	healthErr := errors.New("context deadline exceeded")
	tests := []struct {
		name      string
		live      func(string) (int, managedDoltLiveness)
		health    managedDoltSQLHealthReport
		healthErr error
		wantTail  []string
		wantKept  bool
		wantErrIs error // nil: recovery succeeds
	}{
		{
			name:      "health check errors, new server live: kept and published",
			live:      livenessIs(222, managedDoltLive),
			healthErr: healthErr,
			wantTail:  []string{"health port=3306", "live port=3306", "publish"},
			wantKept:  true,
		},
		{
			name:      "health check errors, new server unknown: kept and published",
			live:      livenessIs(222, managedDoltLivenessUnknown),
			healthErr: healthErr,
			wantTail:  []string{"health port=3306", "live port=3306", "publish"},
			wantKept:  true,
		},
		{
			name:     "not query-ready, new server live: kept and published",
			live:     livenessIs(222, managedDoltLive),
			health:   managedDoltSQLHealthReport{QueryReady: false, ReadOnly: "false"},
			wantTail: []string{"health port=3306", "live port=3306", "publish"},
			wantKept: true,
		},
		{
			name:      "health check errors, new server not live: cleaned up as before",
			live:      livenessIs(0, managedDoltNotLive),
			healthErr: healthErr,
			wantTail:  []string{"health port=3306", "live port=3306", "cleanup pid=222"},
			wantErrIs: healthErr,
		},
		{
			name:      "health check errors, a different pid is the managed one: cleaned up",
			live:      livenessIs(333, managedDoltLive),
			healthErr: healthErr,
			wantTail:  []string{"health port=3306", "live port=3306", "cleanup pid=222"},
			wantErrIs: healthErr,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cityPath := setupRecoveryTestCity(t)
			now := time.Date(2026, 12, 18, 10, 42, 8, 0, time.UTC)
			pinSlowRecovery(t, now)
			// The old server is not live, so recovery restarts it and the
			// new server's first health check is what is tested here.
			calls := 0
			liveFor := func(port string) (int, managedDoltLiveness) {
				calls++
				if calls == 1 {
					return 0, managedDoltNotLive
				}
				return tt.live(port)
			}
			var gotOps []string
			report, err := recoverManagedDoltProcessWithOps(cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second,
				slowRecoveryOps(&gotOps, liveFor, nil, tt.health, tt.healthErr))
			switch {
			case tt.wantErrIs == nil && err != nil:
				t.Errorf("error = %v, want nil", err)
			case tt.wantErrIs != nil && !errors.Is(err, tt.wantErrIs):
				t.Errorf("error = %v, want errors.Is(_, %v)", err, tt.wantErrIs)
			}
			if report.KeptSlowNew != tt.wantKept {
				t.Errorf("report.KeptSlowNew = %v, want %v", report.KeptSlowNew, tt.wantKept)
			}
			if len(gotOps) < len(tt.wantTail) {
				t.Fatalf("operations = %v, want tail %v", gotOps, tt.wantTail)
			}
			tail := gotOps[len(gotOps)-len(tt.wantTail):]
			if strings.Join(tail, "\n") != strings.Join(tt.wantTail, "\n") {
				t.Errorf("operations:\n%s\nwant tail:\n%s", strings.Join(gotOps, "\n"), strings.Join(tt.wantTail, "\n"))
			}
			if report.Healthy {
				t.Errorf("report.Healthy = true for a server that failed its health check")
			}
		})
	}
}

// A wedged server whose callers come 6 min apart (past the 5 min episode gap)
// used to be declined forever, because each call started a new grace. The
// pid-level cap restarts it once 30 min have passed since its first decline
// (ga-do3sk7.1).
func TestRecoverManagedDolt_SparseCallersReachThePIDCap(t *testing.T) {
	start := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)
	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, start)
	healthy := managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"}
	for i := 0; ; i++ {
		at := start.Add(time.Duration(i) * 6 * time.Minute)
		managedDoltRecoverNow = func() time.Time { return at }
		var gotOps []string
		report, err := recoverManagedDoltProcessWithOps(cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second,
			slowRecoveryOps(&gotOps, livenessIs(111, managedDoltLive), nil, healthy, nil))
		if err != nil {
			t.Fatalf("call at +%s: error = %v", at.Sub(start), err)
		}
		elapsed := at.Sub(start)
		if elapsed < managedDoltRecoverSlowPIDCap {
			if !report.DeclinedSlow || report.Restarted {
				t.Fatalf("call at +%s: report = %+v, want declined (inside the pid cap)", elapsed, report)
			}
			continue
		}
		if report.DeclinedSlow || !report.Restarted {
			t.Fatalf("call at +%s: report = %+v, want restarted at the pid cap; ops:\n%s", elapsed, report, strings.Join(gotOps, "\n"))
		}
		return
	}
}
