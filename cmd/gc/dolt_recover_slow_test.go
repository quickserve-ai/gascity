package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// recordedDecisions reads dolt-recover-decisions.jsonl as decision words
// (ga-do3sk7.2); a missing file is no decisions.
func recordedDecisions(t *testing.T, cityPath string) []string {
	t.Helper()
	path := managedDoltRecoverDecisionsPath(cityPath)
	if path == "" {
		t.Fatal("no decisions path for the test city")
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read decisions: %v", err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var d managedDoltRecoverDecision
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatalf("decision line %q: %v", line, err)
		}
		if d.Time == "" || d.Port == "" || d.Liveness == "" {
			t.Errorf("decision line %q lacks time, port or liveness", line)
		}
		got = append(got, d.Decision)
	}
	return got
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
		// wantRecord is the one line dolt-recover-decisions.jsonl must hold.
		wantRecord string
	}{
		{
			name:       "live: declined, server left running",
			wantRecord: managedDoltDecisionDeclined,
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: fresh,
		},
		{
			name:       "unknown (lsof timed out, port not refused): declined like live",
			wantRecord: managedDoltDecisionDeclined,
			live:       livenessIs(111, managedDoltLivenessUnknown),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: fresh,
		},
		{
			name:       "not live (dead, port refused or held by another): restarted as before",
			wantRecord: managedDoltDecisionNotLive,
			live:       livenessIs(0, managedDoltNotLive),
			wantOps:    append(append([]string{}, declined...), restart...),
		},
		{
			name:       "marker cannot be written: restarted as before, never an endless grace",
			wantRecord: managedDoltDecisionMarkerUnwritten,
			live:       livenessIs(111, managedDoltLive),
			writeErr:   errors.New("permission denied"),
			wantOps:    append(append([]string{}, declined...), restart...),
		},
		{
			name:       "past the grace and every re-probe fails: wedged, restarted",
			wantRecord: managedDoltDecisionRestartAfterGrace,
			marker:     pastGrace,
			live:       livenessIs(111, managedDoltLive),
			wantOps:    append(append(append([]string{}, declined...), reprobes...), restart...),
		},
		{
			name:       "past the grace but a re-probe answers: declined, episode ended",
			wantRecord: managedDoltDecisionDeclinedReprobe,
			marker:     pastGrace,
			live:       livenessIs(111, managedDoltLive),
			probeOK:    func(n int) bool { return n == 2 },
			wantOps:    []string{"query", "live port=3306", "query"},
			wantDecl:   true,
		},
		{
			name:       "inside the grace: still declined, episode start kept",
			wantRecord: managedDoltDecisionDeclined,
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Add(-9 * time.Minute).Unix(), LastUnix: now.Add(-time.Minute).Unix()},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			// A marker written before ga-do3sk7.1 has no pid-level start; it
			// reads as the episode start.
			wantMarker: &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-9 * time.Minute), LastUnix: now.Unix(), PIDFirstUnix: at(-9 * time.Minute)},
		},
		{
			name:       "sparse callers: an episode reset under the pid cap does not reset the cap, so a wedged server is restarted",
			wantRecord: managedDoltDecisionRestartAfterGrace,
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-6 * time.Minute), LastUnix: at(-6 * time.Minute), PIDFirstUnix: at(-31 * time.Minute)},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    append(append(append([]string{}, declined...), reprobes...), restart...),
		},
		{
			name:       "an episode reset under the pid cap still starts a fresh grace",
			wantRecord: managedDoltDecisionDeclined,
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-20 * time.Minute), LastUnix: at(-6 * time.Minute), PIDFirstUnix: at(-20 * time.Minute)},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Unix(), LastUnix: now.Unix(), PIDFirstUnix: at(-20 * time.Minute)},
		},
		{
			name:       "a clock stepped back an hour keeps the time already waited (8 of 10 min)",
			wantRecord: managedDoltDecisionDeclined,
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(51 * time.Minute), LastUnix: at(59 * time.Minute), PIDFirstUnix: at(51 * time.Minute)},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(-8 * time.Minute), LastUnix: now.Unix(), PIDFirstUnix: at(-8 * time.Minute)},
		},
		{
			name:       "a clock stepped back does not stretch a grace already spent: re-probed, then restarted",
			wantRecord: managedDoltDecisionRestartAfterGrace,
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: at(49 * time.Minute), LastUnix: at(59 * time.Minute), PIDFirstUnix: at(49 * time.Minute)},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    append(append(append([]string{}, declined...), reprobes...), restart...),
		},
		{
			name:       "an old episode does not count toward the grace",
			wantRecord: managedDoltDecisionDeclined,
			marker:     &managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Add(-3 * time.Hour).Unix(), LastUnix: now.Add(-2 * time.Hour).Unix()},
			live:       livenessIs(111, managedDoltLive),
			wantOps:    declined,
			wantDecl:   true,
			wantMarker: fresh,
		},
		{
			name:       "another server generation does not inherit the grace",
			wantRecord: managedDoltDecisionDeclined,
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
			if got := recordedDecisions(t, cityPath); strings.Join(got, ",") != tt.wantRecord {
				t.Errorf("recorded decisions = %v, want [%s]", got, tt.wantRecord)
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
		// wantRecord follows the not_live line the old server writes.
		wantRecord string
	}{
		{
			name:       "health check errors, new server live: kept and published",
			wantRecord: managedDoltDecisionKeptSlowNew,
			live:       livenessIs(222, managedDoltLive),
			healthErr:  healthErr,
			wantTail:   []string{"health port=3306", "live port=3306", "publish"},
			wantKept:   true,
		},
		{
			name:       "health check errors, new server unknown: kept and published",
			wantRecord: managedDoltDecisionKeptSlowNew,
			live:       livenessIs(222, managedDoltLivenessUnknown),
			healthErr:  healthErr,
			wantTail:   []string{"health port=3306", "live port=3306", "publish"},
			wantKept:   true,
		},
		{
			name:       "not query-ready, new server live: kept and published",
			wantRecord: managedDoltDecisionKeptSlowNew,
			live:       livenessIs(222, managedDoltLive),
			health:     managedDoltSQLHealthReport{QueryReady: false, ReadOnly: "false"},
			wantTail:   []string{"health port=3306", "live port=3306", "publish"},
			wantKept:   true,
		},
		{
			name:       "health check errors, new server not live: cleaned up as before",
			wantRecord: managedDoltDecisionNewNotKept,
			live:       livenessIs(0, managedDoltNotLive),
			healthErr:  healthErr,
			wantTail:   []string{"health port=3306", "live port=3306", "cleanup pid=222"},
			wantErrIs:  healthErr,
		},
		{
			name:       "health check errors, a different pid is the managed one: cleaned up",
			wantRecord: managedDoltDecisionNewNotKept,
			live:       livenessIs(333, managedDoltLive),
			healthErr:  healthErr,
			wantTail:   []string{"health port=3306", "live port=3306", "cleanup pid=222"},
			wantErrIs:  healthErr,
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
			want := managedDoltDecisionNotLive + "," + tt.wantRecord
			if got := recordedDecisions(t, cityPath); strings.Join(got, ",") != want {
				t.Errorf("recorded decisions = %v, want [%s]", got, want)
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

// The decisions file is bounded: past managedDoltRecoverDecisionsMax it moves
// to .1 and a new file starts (ga-do3sk7.2).
func TestRecordManagedDoltRecoverDecision_Rotates(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC))
	path := managedDoltRecoverDecisionsPath(cityPath)
	if err := os.WriteFile(path, []byte(strings.Repeat("x", managedDoltRecoverDecisionsMax)), 0o644); err != nil {
		t.Fatal(err)
	}
	recordManagedDoltRecoverDecision(cityPath, managedDoltRecoverDecision{Decision: managedDoltDecisionDeclined, PID: 111, Port: "3306", Liveness: "live"})
	if got := recordedDecisions(t, cityPath); strings.Join(got, ",") != managedDoltDecisionDeclined {
		t.Errorf("after rotation the file holds %v, want [declined]", got)
	}
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != managedDoltRecoverDecisionsMax {
		t.Errorf("rotated file: %v, %v; want the old %d bytes", info, err, managedDoltRecoverDecisionsMax)
	}
}

func readDecisionLines(t *testing.T, cityPath string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(managedDoltRecoverDecisionsPath(cityPath))
	if err != nil {
		t.Fatalf("read decisions: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("decision line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// Each field on a line is one the writing code observed (ga-do3sk7.2 review):
// a not_live line carries no wait it never measured, a decline carries the
// marker's wait, and liveness spells not_live as the decision word does.
func TestRecoverManagedDolt_DecisionFieldsAreObserved(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 42, 8, 0, time.UTC)
	healthy := managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"}

	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, now)
	var ops []string
	if _, err := recoverManagedDoltProcessWithOps(cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second,
		slowRecoveryOps(&ops, livenessIs(0, managedDoltNotLive), nil, healthy, nil)); err != nil {
		t.Fatal(err)
	}
	line := readDecisionLines(t, cityPath)[0]
	if _, ok := line["waited_s"]; ok {
		t.Errorf("not_live line carries waited_s it never measured: %v", line)
	}
	if line["liveness"] != "not_live" {
		t.Errorf("liveness = %v, want not_live", line["liveness"])
	}

	cityPath = setupRecoveryTestCity(t)
	path := managedDoltRecoverSlowMarkerPath(cityPath)
	if err := writeManagedDoltRecoverSlowMarker(path, managedDoltRecoverSlowMarker{PID: 111, FirstUnix: now.Add(-4 * time.Minute).Unix(), LastUnix: now.Add(-time.Minute).Unix(), PIDFirstUnix: now.Add(-4 * time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	if _, err := recoverManagedDoltProcessWithOps(cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second,
		slowRecoveryOps(&ops, livenessIs(111, managedDoltLive), nil, healthy, nil)); err != nil {
		t.Fatal(err)
	}
	line = readDecisionLines(t, cityPath)[0]
	if line["decision"] != managedDoltDecisionDeclined || line["waited_s"] != float64(240) || line["pid_waited_s"] != float64(240) {
		t.Errorf("declined line = %v, want waited_s 240 and pid_waited_s 240", line)
	}
}

// A new server that is not the managed pid: the line names the new server as
// pid and the pid the liveness read found as observed_pid.
func TestRecoverManagedDolt_NotKeptLineNamesTheObservedPID(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, time.Date(2026, 12, 18, 10, 42, 8, 0, time.UTC))
	calls := 0
	live := func(string) (int, managedDoltLiveness) {
		calls++
		if calls == 1 {
			return 0, managedDoltNotLive
		}
		return 333, managedDoltLive
	}
	var ops []string
	_, _ = recoverManagedDoltProcessWithOps(cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second,
		slowRecoveryOps(&ops, live, nil, managedDoltSQLHealthReport{}, errors.New("context deadline exceeded")))
	lines := readDecisionLines(t, cityPath)
	last := lines[len(lines)-1]
	if last["decision"] != managedDoltDecisionNewNotKept || last["pid"] != float64(222) || last["observed_pid"] != float64(333) || last["liveness"] != "live" {
		t.Errorf("not-kept line = %v, want pid 222, observed_pid 333, liveness live", last)
	}
}

// A line cut short (a full disk) does not swallow the next decision.
func TestRecordManagedDoltRecoverDecision_StartsAfterAPartialLine(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC))
	path := managedDoltRecoverDecisionsPath(cityPath)
	if err := os.WriteFile(path, []byte(`{"decision":"declined","pid":1`), 0o644); err != nil {
		t.Fatal(err)
	}
	recordManagedDoltRecoverDecision(cityPath, managedDoltRecoverDecision{Decision: managedDoltDecisionDeclined, PID: 111, Port: "3306", Liveness: "live"})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("file = %q, want the partial line and the new one on separate lines", data)
	}
	var d managedDoltRecoverDecision
	if err := json.Unmarshal([]byte(lines[1]), &d); err != nil || d.PID != 111 {
		t.Errorf("new line %q: %v", lines[1], err)
	}
}

// When rotation fails the bound still holds: no append.
func TestRecordManagedDoltRecoverDecision_RotationFailureDoesNotGrowTheFile(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC))
	path := managedDoltRecoverDecisionsPath(cityPath)
	if err := os.WriteFile(path, []byte(strings.Repeat("x", managedDoltRecoverDecisionsMax)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path+".1", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	recordManagedDoltRecoverDecision(cityPath, managedDoltRecoverDecision{Decision: managedDoltDecisionDeclined, PID: 111, Port: "3306", Liveness: "live"})
	if info, err := os.Stat(path); err != nil || info.Size() != managedDoltRecoverDecisionsMax {
		t.Errorf("file after a failed rotation: %v, %v; want unchanged at %d bytes", info, err, managedDoltRecoverDecisionsMax)
	}
}

// A FIFO at the path is skipped, not opened: opening one with no reader
// would block recovery while it holds the lifecycle lock.
func TestRecordManagedDoltRecoverDecision_SkipsANonRegularFile(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	pinSlowRecovery(t, time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC))
	path := managedDoltRecoverDecisionsPath(cityPath)
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() {
		recordManagedDoltRecoverDecision(cityPath, managedDoltRecoverDecision{Decision: managedDoltDecisionDeclined, PID: 111, Port: "3306", Liveness: "live"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recording blocked on a FIFO")
	}
}
