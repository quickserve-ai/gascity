package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
)

// A managed Dolt server that is alive and still holds its port is SLOW, not
// down. Recovery used to stop it whenever one 5 s query probe failed, and on
// a loaded host that probe fails for a healthy server: the stop drops every
// connection, the replacement starts cold into the same load, and the next
// failed probe stops it again. One laptop city logged seven such exits on
// 2026-12-15 and 2026-12-18, at host loads of 150 to 700: six recovery stops
// and one kill of a just-started server (ga-do3sk7).
//
// So recovery declines to stop a live server for a grace period. The grace
// runs from the first declined recovery of an episode, and an episode lasts
// while declines keep coming less than managedDoltRecoverSlowEpisodeGap apart.
// It measures how long recovery has been asked for, NOT continuous failure:
// queries may succeed in between, and no one calls recovery while they do. So
// at the end of the grace recovery probes again (managedDoltRecoverReprobes)
// and restarts only a server that fails every one. A dead server, one whose
// port is refused or held by another process, or a read-only one is
// recovered at once, exactly as before.
//
// Two bounds keep the grace from running forever (ga-do3sk7.1). Callers
// spaced more than the episode gap apart start a new episode each time, so
// the marker also keeps a pid-level start that survives those resets: once it
// is managedDoltRecoverSlowPIDCap old, the grace ends into the same re-probes.
// It resets only after managedDoltRecoverSlowPIDGap with no decline, so a
// slowdown hours after the last one still gets its full grace. And a wall
// clock that steps back moves the marker's times back by the step, so the
// time already waited is kept rather than stretched.

const (
	// managedDoltRecoverSlowGrace is how long recovery keeps declining to
	// stop a live, listening server before treating it as wedged.
	managedDoltRecoverSlowGrace = 10 * time.Minute
	// managedDoltRecoverSlowEpisodeGap ends an episode: a decline that comes
	// this long after the previous one starts a new grace period instead of
	// inheriting an old one.
	managedDoltRecoverSlowEpisodeGap = 5 * time.Minute
	managedDoltRecoverSlowMarkerName = "dolt-recover-slow.json"
	// managedDoltRecoverDecisionsName is the record of every decision the
	// slow-server logic makes (ga-do3sk7.2), one JSON line each, beside the
	// marker. The marker is removed when an episode ends and the log lines
	// print only with gc debug on, so without this file a decline and "recovery
	// was never called" read the same afterwards.
	managedDoltRecoverDecisionsName = "dolt-recover-decisions.jsonl"
	// managedDoltRecoverDecisionsMax bounds the file: past it, the file moves
	// to <name>.1 (replacing an older .1) and a new one starts.
	managedDoltRecoverDecisionsMax = 1 << 20
	// managedDoltRecoverReprobes is how many more probes a server past its
	// grace gets before the restart; one success ends the episode instead.
	managedDoltRecoverReprobes = 2
	// managedDoltRecoverSlowPIDCap bounds the declines for one pid across
	// episode resets, so callers spaced past the episode gap cannot keep a
	// wedged server declined forever.
	managedDoltRecoverSlowPIDCap = 30 * time.Minute
	// managedDoltRecoverSlowPIDGap resets the pid-level start: a decline this
	// long after the previous one begins a new count toward the cap. Callers
	// spaced further apart than this are the remaining unbounded case.
	managedDoltRecoverSlowPIDGap = 30 * time.Minute
)

// managedDoltLiveness is what recovery can tell about the managed server.
type managedDoltLiveness int

const (
	// managedDoltNotLive: no live managed pid, or its port is refused or held
	// by another process. Recovered as before.
	managedDoltNotLive managedDoltLiveness = iota
	// managedDoltLive: alive, owned, and the port holder.
	managedDoltLive
	// managedDoltLivenessUnknown: the managed pid is alive but ownership or
	// the port holder could not be read (lsof has a 2 s limit and times out
	// on a loaded host) and the port does not refuse a connection. Treated
	// as live: "could not tell" must not switch this off under the load it is
	// for. ManagedOwned=false also covers a pid read as belonging to another
	// config; holding our port, that is classed unknown too and declined for
	// the grace. Stop would not have touched it either, so the cost is a
	// later error, not a wrong kill.
	managedDoltLivenessUnknown
)

func (l managedDoltLiveness) String() string {
	switch l {
	case managedDoltLive:
		return "live"
	case managedDoltLivenessUnknown:
		return "unknown"
	default:
		return "not live"
	}
}

// managedDoltRecoverReprobeDelay spaces the end-of-grace probes; tests zero it.
var managedDoltRecoverReprobeDelay = 2 * time.Second

// managedDoltRecoverWriteMarker writes the grace marker; tests replace it.
var managedDoltRecoverWriteMarker = writeManagedDoltRecoverSlowMarker

// managedDoltPortRefusesFn reports whether a TCP connect to the port is
// refused (nothing listening); tests replace it.
var managedDoltPortRefusesFn = managedDoltPortRefuses

// managedDoltRecoverNow is the clock the slow-server grace reads; tests pin it.
var managedDoltRecoverNow = time.Now

type managedDoltRecoverSlowMarker struct {
	PID       int   `json:"pid"`
	FirstUnix int64 `json:"first_unix"`
	LastUnix  int64 `json:"last_unix"`
	// PIDFirstUnix is the first decline for PID since the last pid-level
	// reset; it survives episode resets. Zero in a marker written before
	// ga-do3sk7.1, which reads it as FirstUnix.
	PIDFirstUnix int64 `json:"pid_first_unix,omitempty"`
}

// advanceManagedDoltRecoverSlowMarker applies one decline at now to the
// marker read from disk and returns the marker to write.
func advanceManagedDoltRecoverSlowMarker(marker managedDoltRecoverSlowMarker, pid int, now time.Time) managedDoltRecoverSlowMarker {
	nowUnix := now.Unix()
	if marker.PID != pid || marker.FirstUnix <= 0 {
		return managedDoltRecoverSlowMarker{PID: pid, FirstUnix: nowUnix, LastUnix: nowUnix, PIDFirstUnix: nowUnix}
	}
	if marker.PIDFirstUnix <= 0 || marker.PIDFirstUnix > marker.FirstUnix {
		marker.PIDFirstUnix = marker.FirstUnix
	}
	if step := marker.LastUnix - nowUnix; step > 0 {
		// The clock stepped back: move every time back by the step, so the
		// time already waited is neither lost nor stretched.
		marker.FirstUnix -= step
		marker.PIDFirstUnix -= step
		marker.LastUnix = nowUnix
	}
	gap := time.Duration(nowUnix-marker.LastUnix) * time.Second
	if gap > managedDoltRecoverSlowPIDGap {
		marker.PIDFirstUnix = nowUnix
	}
	if gap > managedDoltRecoverSlowEpisodeGap {
		marker.FirstUnix = nowUnix
	}
	marker.LastUnix = nowUnix
	return marker
}

// defaultManagedDoltLiveListener classifies the managed server. Live: the
// managed pid is alive, owned by this city's data dir, and holds the port.
// Not live: no live managed pid, another process holds the port, or the port
// refuses a connection. Anything else is unknown, with the pid alive.
func defaultManagedDoltLiveListener(cityPath, host, port string) (int, managedDoltLiveness) {
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		return 0, managedDoltNotLive
	}
	info := inspectManagedDoltProcessWithLayout(layout, port, false)
	return classifyManagedDoltLiveness(info, func() bool { return managedDoltPortRefusesFn(host, port) })
}

func classifyManagedDoltLiveness(info managedDoltProcessInspection, portRefuses func() bool) (int, managedDoltLiveness) {
	pid := info.ManagedPID
	switch {
	case pid <= 0:
		return 0, managedDoltNotLive
	case info.PortHolderPID > 0 && info.PortHolderPID != pid:
		return pid, managedDoltNotLive
	case info.ManagedOwned && info.PortHolderPID == pid:
		return pid, managedDoltLive
	case portRefuses():
		return pid, managedDoltNotLive
	default:
		return pid, managedDoltLivenessUnknown
	}
}

// managedDoltPortRefuses is true only when a connect is actively refused. A
// connect that succeeds or times out is not evidence that the server is gone.
func managedDoltPortRefuses(host, port string) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(managedDoltConnectHost(host), port), time.Second)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

func managedDoltRecoverSlowMarkerPath(cityPath string) string {
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil || layout.PackStateDir == "" {
		return ""
	}
	return filepath.Join(layout.PackStateDir, managedDoltRecoverSlowMarkerName)
}

// The decisions written to dolt-recover-decisions.jsonl.
const (
	managedDoltDecisionDeclined          = "declined"               // live or unknown, inside the grace: left running
	managedDoltDecisionDeclinedReprobe   = "declined_after_reprobe" // past the grace, a re-probe answered: left running
	managedDoltDecisionRestartAfterGrace = "restart_after_grace"    // past the grace, every re-probe failed: restarted
	managedDoltDecisionNotLive           = "not_live"               // dead, port refused or held by another: restarted
	managedDoltDecisionMarkerUnwritten   = "not_declined_marker_unwritten"
	managedDoltDecisionKeptSlowNew       = "kept_slow_new"       // new server failed its first health check, kept
	managedDoltDecisionNewNotKept        = "new_server_not_kept" // new server failed its first health check, cleaned up
)

// managedDoltRecoverDecision is one line of dolt-recover-decisions.jsonl.
// PID is the server the decision is about; ObservedPID is the managed pid the
// liveness read found, which Liveness describes (they differ only when a new
// server is not the managed one). WaitedS and PIDWaitedS appear only on the
// decisions that measured them from the grace marker.
type managedDoltRecoverDecision struct {
	Time        string `json:"time"`
	Decision    string `json:"decision"`
	PID         int    `json:"pid"`
	Port        string `json:"port"`
	ObservedPID int    `json:"observed_pid"`
	Liveness    string `json:"liveness"`
	WaitedS     *int64 `json:"waited_s,omitempty"`
	PIDWaitedS  *int64 `json:"pid_waited_s,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// managedDoltLivenessWord spells liveness the way the decision words are
// spelled (not_live, not "not live"), so one grep finds both.
func managedDoltLivenessWord(l managedDoltLiveness) string {
	return strings.ReplaceAll(l.String(), " ", "_")
}

func managedDoltSeconds(d time.Duration) *int64 {
	s := int64(d / time.Second)
	return &s
}

func managedDoltRecoverDecisionsPath(cityPath string) string {
	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil || layout.PackStateDir == "" {
		return ""
	}
	return filepath.Join(layout.PackStateDir, managedDoltRecoverDecisionsName)
}

// recordManagedDoltRecoverDecision appends one decision line. It never changes
// the decision: a failed write is logged under gc debug and dropped.
func recordManagedDoltRecoverDecision(cityPath string, d managedDoltRecoverDecision) {
	path := managedDoltRecoverDecisionsPath(cityPath)
	if path == "" {
		return
	}
	d.Time = managedDoltRecoverNow().UTC().Format(time.RFC3339)
	line, err := json.Marshal(d)
	if err != nil {
		managedDoltCleanupLogf("recovery decision %s not recorded: %v", d.Decision, err)
		return
	}
	if info, err := os.Lstat(path); err == nil {
		// Only a regular file: opening a FIFO with no reader would block
		// recovery while it holds the lifecycle lock.
		if !info.Mode().IsRegular() {
			managedDoltCleanupLogf("recovery decision %s not recorded: %s is not a regular file", d.Decision, path)
			return
		}
		if info.Size() >= managedDoltRecoverDecisionsMax {
			// The bound holds even when rotation fails: no rotation, no append.
			if err := os.Rename(path, path+".1"); err != nil {
				managedDoltCleanupLogf("recovery decision %s not recorded: rotate: %v", d.Decision, err)
				return
			}
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		managedDoltCleanupLogf("recovery decision %s not recorded: %v", d.Decision, err)
		return
	}
	defer f.Close() //nolint:errcheck // the write error below is the one that matters
	// A write cut short (a full disk) leaves a line with no newline; start on a
	// fresh line so this decision does not join it. A tail that cannot be read
	// drops the record rather than risk joining a damaged line.
	info, err := f.Stat()
	if err != nil {
		managedDoltCleanupLogf("recovery decision %s not recorded: stat: %v", d.Decision, err)
		return
	}
	if info.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, info.Size()-1); err != nil {
			managedDoltCleanupLogf("recovery decision %s not recorded: read tail: %v", d.Decision, err)
			return
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		managedDoltCleanupLogf("recovery decision %s not recorded: %v", d.Decision, err)
	}
}

// recoverManagedDoltDeclineSlowServer decides whether recovery leaves the
// current server running: true while a live listener is inside its grace,
// false when recovery should go on to stop and restart.
//
// A decline is a SUCCESSFUL recovery (exit 0, report.DeclinedSlow): the
// server is up, and the bd caller's single retry after recovery
// (bdCommandRunnerWithManagedRetryErr) should run against it. Returned as an
// error, it would fail that caller at once with no retry.
func recoverManagedDoltDeclineSlowServer(cityPath, host, port, user string, ops managedDoltRecoveryOps, report *managedDoltRecoverReport) bool {
	if ops.liveListener == nil {
		return false
	}
	pid, liveness := ops.liveListener(cityPath, host, port)
	decision := func(word, detail string) managedDoltRecoverDecision {
		return managedDoltRecoverDecision{
			Decision: word, PID: pid, Port: port, ObservedPID: pid,
			Liveness: managedDoltLivenessWord(liveness), Detail: detail,
		}
	}
	if liveness == managedDoltNotLive {
		clearManagedDoltRecoverSlowMarker(cityPath)
		recordManagedDoltRecoverDecision(cityPath, decision(managedDoltDecisionNotLive, ""))
		return false
	}
	now := managedDoltRecoverNow()
	path := managedDoltRecoverSlowMarkerPath(cityPath)
	if path == "" {
		return false // no marker, no bounded grace: recover as before
	}
	marker := advanceManagedDoltRecoverSlowMarker(readManagedDoltRecoverSlowMarker(path), pid, now)
	waited := now.Sub(time.Unix(marker.FirstUnix, 0))
	pidWaited := now.Sub(time.Unix(marker.PIDFirstUnix, 0))
	record := func(word, detail string) {
		d := decision(word, detail)
		d.WaitedS, d.PIDWaitedS = managedDoltSeconds(waited), managedDoltSeconds(pidWaited)
		recordManagedDoltRecoverDecision(cityPath, d)
	}
	if waited >= managedDoltRecoverSlowGrace || pidWaited >= managedDoltRecoverSlowPIDCap {
		clearManagedDoltRecoverSlowMarker(cityPath)
		// The grace counts recovery calls, not continuous failure, so probe
		// again before treating the server as wedged. One answer ends the
		// episode: the server is slow, not stuck.
		for i := 0; i < managedDoltRecoverReprobes; i++ {
			time.Sleep(managedDoltRecoverReprobeDelay)
			if ops.queryProbe(host, port, user) == nil {
				managedDoltCleanupLogf("recovery declined at the end of the grace: pid %d on port %s answered a re-probe", pid, port)
				record(managedDoltDecisionDeclinedReprobe, fmt.Sprintf("re-probe %d of %d answered", i+1, managedDoltRecoverReprobes))
				if report != nil {
					report.HadPID = true
					report.PID = pid
					report.DeclinedSlow = true
				}
				return true
			}
		}
		record(managedDoltDecisionRestartAfterGrace, fmt.Sprintf("%d re-probes failed", managedDoltRecoverReprobes))
		return false // wedged: restart
	}
	// Decline only with the marker on disk. Without it every attempt would
	// start a fresh grace, and a wedged server would never be restarted.
	if err := managedDoltRecoverWriteMarker(path, marker); err != nil {
		managedDoltCleanupLogf("recovery not declined for pid %d: grace marker not written: %v", pid, err)
		record(managedDoltDecisionMarkerUnwritten, err.Error())
		return false
	}
	managedDoltCleanupLogf("recovery declined: pid %d on port %s is %s; slow for %s of %s",
		pid, port, liveness, waited.Truncate(time.Second), managedDoltRecoverSlowGrace)
	record(managedDoltDecisionDeclined, "")
	if report != nil {
		report.HadPID = true
		report.PID = pid
		report.DeclinedSlow = true
	}
	return true
}

func readManagedDoltRecoverSlowMarker(path string) managedDoltRecoverSlowMarker {
	var marker managedDoltRecoverSlowMarker
	if path == "" {
		return marker
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return marker
	}
	if json.Unmarshal(data, &marker) != nil {
		return managedDoltRecoverSlowMarker{}
	}
	return marker
}

func writeManagedDoltRecoverSlowMarker(path string, marker managedDoltRecoverSlowMarker) error {
	if path == "" {
		return fmt.Errorf("no marker path")
	}
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	return fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644)
}

func clearManagedDoltRecoverSlowMarker(cityPath string) {
	if path := managedDoltRecoverSlowMarkerPath(cityPath); path != "" {
		_ = os.Remove(path)
	}
}

// recoverManagedDoltKeepSlowNewServer keeps a just-started server that failed
// its post-start health check, when it is alive and holds the port. Killing
// it left the data plane down until the next controller tick, on a host whose
// load is the reason the check failed (ga-do3sk7: 26 s after a recovery
// restart). The state is published so callers find it, and recovery succeeds
// (report.KeptSlowNew) so the caller's retry runs. A dead server, a different
// pid, or a failed publish falls back to the cleanup, as before.
func recoverManagedDoltKeepSlowNewServer(cityPath, host string, ops managedDoltRecoveryOps, report *managedDoltRecoverReport, cause error) bool {
	if ops.liveListener == nil || report == nil {
		return false
	}
	if report.PID <= 0 || report.Port <= 0 {
		recordManagedDoltRecoverDecision(cityPath, managedDoltRecoverDecision{
			Decision: managedDoltDecisionNewNotKept, PID: report.PID, Port: strconv.Itoa(report.Port),
			Liveness: "unread", Detail: fmt.Sprintf("start report has no pid or port; first health check: %v", cause),
		})
		return false
	}
	port := strconv.Itoa(report.Port)
	pid, liveness := ops.liveListener(cityPath, host, port)
	record := func(word, detail string) {
		recordManagedDoltRecoverDecision(cityPath, managedDoltRecoverDecision{
			Decision: word, PID: report.PID, Port: port, ObservedPID: pid,
			Liveness: managedDoltLivenessWord(liveness), Detail: detail,
		})
	}
	if liveness == managedDoltNotLive {
		record(managedDoltDecisionNewNotKept, fmt.Sprintf("not live; first health check: %v", cause))
		return false
	}
	if pid != report.PID {
		record(managedDoltDecisionNewNotKept, fmt.Sprintf("managed pid is %d; first health check: %v", pid, cause))
		return false
	}
	if err := ops.publish(cityPath); err != nil {
		record(managedDoltDecisionNewNotKept, fmt.Sprintf("publish failed: %v; first health check: %v", err, cause))
		return false
	}
	managedDoltCleanupLogf("recovery kept new pid %d on port %d: alive and holds its port, first health check failed: %v",
		pid, report.Port, cause)
	record(managedDoltDecisionKeptSlowNew, fmt.Sprintf("first health check: %v", cause))
	report.Healthy = false
	report.KeptSlowNew = true
	return true
}
