package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/execenv"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TriggerResult holds the outcome of a trigger check.
type TriggerResult struct {
	// Due is true if the trigger condition is satisfied and the order should run.
	Due bool
	// Reason explains why the trigger is or isn't due.
	Reason string
	// TimedOut is true only when a condition check was killed by its check_timeout deadline.
	TimedOut bool
	// ReadFailed is true only when an event check could not read the event
	// log: Due is then false because the read failed, not because no event
	// matched.
	ReadFailed bool
	// LastRun is the last execution time (zero if never run).
	LastRun time.Time
	// Late is set on a Due result when the fire is materially behind its own
	// cadence — a cooldown fire at >= lateFireFactor x its interval, or a
	// cron catch-up landing >= lateCronThreshold past its scheduled minute.
	// The dispatcher logs Late fires so silently skipped cycles leave a
	// durable record instead of vanishing into coalesced ticker deliveries
	// (ga-44iyd: a 2h patrol hole was only reconstructable from run-history
	// gaps a day later). Never set on a "never run" first fire.
	Late bool
}

// LastRunFunc returns the last run time for a named order.
// Returns zero time and nil error if never run.
type LastRunFunc func(name string) (time.Time, error)

// CursorFunc returns the event cursor (highest seq) for a named order.
// Returns 0 if no cursor exists.
type CursorFunc func(orderName string) uint64

// TriggerOptions carries execution context for triggers that run subprocesses.
type TriggerOptions struct {
	// ConditionCtx is the parent context for the condition-check subprocess.
	// When non-nil, canceling it — a controller shutdown, a config reload, or a
	// canceled dispatch tick — interrupts a running check promptly instead of
	// letting a raised check_timeout keep the process alive for the full
	// deadline. Bare callers (the API GET /v0/orders/check evaluator and the
	// storeless CLI check) may leave it nil; checkCondition then falls back to
	// context.Background(), preserving the timeout-only behavior for those
	// one-shot evaluators.
	ConditionCtx     context.Context
	ConditionDir     string
	ConditionEnv     []string
	ConditionTimeout time.Duration
}

var (
	// conditionCheckPostCancelWaitDelay is os/exec's pipe-close wait after
	// Cancel returns; the TERM and KILL waits each use conditionCheckSignalGrace.
	conditionCheckPostCancelWaitDelay = 2 * time.Second
	conditionCheckSignalGrace         = 2 * time.Second
)

// ConditionCheckTimedOutMarker is the substring embedded in a condition
// trigger's TriggerResult.Reason when the check command is killed by its
// check_timeout deadline. It is only the human-readable text in Reason;
// callers that need to detect a timeout must branch on TriggerResult.TimedOut,
// since stderr excerpts appended to Reason can contain the same words.
const ConditionCheckTimedOutMarker = "timed out"

const (
	conditionCheckStderrTailBytes    = 4096
	conditionCheckStderrExcerptRunes = 300
)

type boundedTailWriter struct {
	buf     []byte
	limit   int
	dropped bool
	written int
}

func newBoundedTailWriter(limit int) *boundedTailWriter {
	return &boundedTailWriter{buf: make([]byte, 0, limit), limit: limit}
}

func (w *boundedTailWriter) Write(p []byte) (int, error) {
	n := len(p)
	w.written += n
	if len(w.buf)+n > w.limit {
		w.dropped = true
	}
	if n >= w.limit {
		w.buf = w.buf[:w.limit]
		copy(w.buf, p[n-w.limit:])
		return n, nil
	}
	if overflow := len(w.buf) + n - w.limit; overflow > 0 {
		copy(w.buf, w.buf[overflow:])
		w.buf = w.buf[:len(w.buf)-overflow]
	}
	w.buf = append(w.buf, p...)
	return n, nil
}

func (w *boundedTailWriter) String() string {
	return string(w.buf)
}

// ConditionProbeErrorMarker prefixes a condition trigger's Reason when the
// check command errored in a way that is NOT the exit-1 "condition not met"
// convention — a nonzero exit >= 2 (127 for a missing binary), or a spawn
// failure. The dispatcher matches on it to warn that the probe itself is
// broken and the order can never fire; exit 1 stays a quiet "not due".
const ConditionProbeErrorMarker = "check command failed"

// Late-fire thresholds. A cooldown order firing at twice its own interval
// has silently skipped at least one full cycle; a cron catch-up more than
// five minutes past its scheduled minute is beyond anything the
// controller's normal eval cadence (seconds to ~1 minute between ticks)
// explains. Deliberately coarse: the signal exists to make missed cycles
// visible, not to police jitter.
const (
	lateFireFactor    = 2
	lateCronThreshold = 5 * time.Minute
)

// CheckTrigger evaluates an order's trigger condition and returns whether it's due.
// ep is an events Provider used by event triggers to query events; may be nil for
// non-event triggers.
// cursorFn returns the last-processed event seq for event triggers; may be nil for
// non-event triggers.
func CheckTrigger(a Order, now time.Time, lastRunFn LastRunFunc, ep events.Provider, cursorFn CursorFunc) TriggerResult {
	return CheckTriggerWithOptions(a, now, lastRunFn, ep, cursorFn, TriggerOptions{})
}

// CheckTriggerWithOptions evaluates an order trigger using explicit execution
// context for condition checks.
func CheckTriggerWithOptions(a Order, now time.Time, lastRunFn LastRunFunc, ep events.Provider, cursorFn CursorFunc, opts TriggerOptions) TriggerResult {
	switch a.Trigger {
	case "cooldown":
		return checkCooldown(a, now, lastRunFn)
	case "cron":
		return checkCron(a, now, lastRunFn)
	case "condition":
		return checkCondition(a, opts)
	case "event":
		return checkEvent(a, ep, cursorFn)
	case "manual":
		return TriggerResult{Due: false, Reason: "manual trigger — use gc order run"}
	case "webhook":
		// Webhook-triggered orders are dispatched only by the supervisor webhook
		// receiver; like manual, they are never tick-fired.
		return TriggerResult{Due: false, Reason: "webhook trigger — dispatched by the webhook receiver"}
	default:
		return TriggerResult{Due: false, Reason: fmt.Sprintf("unknown trigger %q", a.Trigger)}
	}
}

// checkCooldown checks if enough time has elapsed since the last run.
func checkCooldown(a Order, now time.Time, lastRunFn LastRunFunc) TriggerResult {
	interval, err := time.ParseDuration(a.Interval)
	if err != nil {
		return TriggerResult{Due: false, Reason: fmt.Sprintf("bad interval: %v", err)}
	}
	interval = clock.Backstop(interval)

	last, err := lastRunFn(a.ScopedName())
	if err != nil {
		return TriggerResult{Due: false, Reason: fmt.Sprintf("error querying last run: %v", err)}
	}

	if last.IsZero() {
		return TriggerResult{Due: true, Reason: "never run", LastRun: last}
	}

	elapsed := now.Sub(last)
	if elapsed >= interval {
		result := TriggerResult{
			Due:     true,
			Reason:  fmt.Sprintf("elapsed %s >= interval %s", elapsed.Round(time.Second), interval),
			LastRun: last,
		}
		if elapsed >= time.Duration(lateFireFactor)*interval {
			result.Late = true
			result.Reason = fmt.Sprintf("%s (late: %.1fx the interval)", result.Reason, float64(elapsed)/float64(interval))
		}
		return result
	}

	remaining := interval - elapsed
	return TriggerResult{
		Due:     false,
		Reason:  fmt.Sprintf("cooldown: %s remaining", remaining.Round(time.Second)),
		LastRun: last,
	}
}

// resolveOrderLocation returns the single explicit location in which an
// order's cron fields are evaluated: the order's tz (authored in the order
// file, or the city-wide [workspace] timezone stamped onto the order at scan
// time), falling back to `now`'s location when no tz is configured. For the
// live dispatcher `now` is time.Now(), so the fallback is the process-local
// zone — the pre-fix live-match semantics — while callers that fabricate
// times in an explicit location (tests, replay) stay deterministic
// regardless of the host zone. A bad tz is a hard error — order validation
// rejects it at load; this guard keeps an unvalidated Order from silently
// evaluating in the wrong zone.
func resolveOrderLocation(a Order, now time.Time) (*time.Location, error) {
	if a.TZ == "" {
		return now.Location(), nil
	}
	loc, err := time.LoadLocation(a.TZ)
	if err != nil {
		return nil, fmt.Errorf("order %q: invalid tz %q: %w", a.ScopedName(), a.TZ, err)
	}
	return loc, nil
}

// wallMinuteLayout renders a wall-clock reading to minute granularity.
// Two instants with the same rendering occupy the same wall-clock slot —
// including the DST fall-back hour, where two distinct instants share one
// wall-clock reading and must count as a single cron slot.
const wallMinuteLayout = "2006-01-02 15:04"

// checkCron uses minute-granularity matching against the schedule, WITH
// catch-up. A scheduled occurrence fires if either (a) the current minute
// matches, or (b) a scheduled minute elapsed since the last run without the
// controller evaluating during that exact minute. Catch-up mirrors cooldown's
// elapsed-based behavior: without it, a cron order silently drops a slot
// whenever no evaluation lands in its matching minute, which made a
// "0 */4 * * *" order miss every boundary (gastown td-4kziysy) because the
// controller's eval cadence rarely coincides with a once-per-4h minute.
// Schedule format: "minute hour day-of-month month day-of-week" (5 fields).
//
// All cron-field evaluation happens in ONE explicit location (see
// resolveOrderLocation). Callers and the last-run store may hand us times in
// different locations — the doltlite store always returns UTC-located times
// (parseTimeString) while `now` carries the process zone — so both are
// normalized here before any field is read. Without this, the catch-up scan
// evaluated cron fields against the store's UTC wall clock and fired
// zone-anchored orders at the UTC reading, then again at the real local slot.
//
// DST policy (in the resolved location):
//   - Fall-back: the repeated hour yields two instants with the same
//     wall-clock reading; an order fires at most once per wall-clock slot
//     (dedupe by wall-clock date+HH:MM against lastRun).
//   - Spring-forward: schedule minutes inside the nonexistent hour cannot
//     match a real instant; the catch-up scan detects the gap and fires the
//     order once at the first real minute after the jump.
func checkCron(a Order, now time.Time, lastRunFn LastRunFunc) TriggerResult {
	if err := ValidateCronSchedule(a.Schedule); err != nil {
		return TriggerResult{Due: false, Reason: fmt.Sprintf("bad cron schedule: %v", err)}
	}
	fields := strings.Fields(a.Schedule)

	loc, err := resolveOrderLocation(a, now)
	if err != nil {
		return TriggerResult{Due: false, Reason: fmt.Sprintf("bad tz: %v", err)}
	}
	now = now.In(loc)

	// The schedule was validated above, so no parse error can reach here; a
	// non-match is the safe reading if one ever did.
	matchesAt := func(t time.Time) bool {
		matched, err := CronScheduleMatchesAt(fields, t)
		return err == nil && matched
	}

	last, err := lastRunFn(a.ScopedName())
	if err != nil {
		return TriggerResult{Due: false, Reason: fmt.Sprintf("error querying last run: %v", err)}
	}
	last = last.In(loc) // same instant, evaluator's wall clock (IsZero is instant-based, unaffected)

	// (a) Current minute matches — fire unless already run this wall-clock
	// slot (wall-minute equality also covers the DST fall-back repeat, where
	// two instants an hour apart share one wall-clock reading).
	if matchesAt(now) {
		if !last.IsZero() && sameCronWallMinute(last, now) {
			return TriggerResult{Due: false, Reason: "cron: already run this minute", LastRun: last}
		}
		return TriggerResult{Due: true, Reason: "cron: schedule matched", LastRun: last}
	}

	// (b) Catch-up: the current minute does not match, but a scheduled minute
	// may have elapsed since lastRun without an evaluation landing on it. Scan
	// minute-by-minute from just after lastRun up to now; any match is a missed
	// occurrence that is now due. Bounded lookback so a very old lastRun cannot
	// spin (it is overdue regardless).
	//
	// A never-run order (lastRun zero) gets the same scan bounded to a much
	// shorter lookback instead of being skipped entirely: without it, a
	// narrow-window order (e.g. one specific minute/day) that never happens to
	// be evaluated on its exact scheduled minute could never fire at all — no
	// lastRun exists to catch up from, and no restart recovers it (#3947, a
	// residual cold-start gap in the warm-order catch-up above). The short
	// floor keeps a freshly-enabled order from firing for an occurrence that
	// elapsed long before it existed, unlike the year-long lookback a warm
	// order's lastRun-anchored catch-up gets.
	const maxCatchupLookback = 366 * 24 * time.Hour
	const neverRunCatchupLookback = 25 * time.Hour
	lookback := maxCatchupLookback
	start := last.Truncate(time.Minute).Add(time.Minute)
	if last.IsZero() {
		lookback = neverRunCatchupLookback
		start = now.Add(-neverRunCatchupLookback).Truncate(time.Minute)
	}
	if floor := now.Add(-lookback).Truncate(time.Minute); start.Before(floor) {
		start = floor
	}
	if t, springForward, found := scanCronCatchup(matchesAt, last, start, now); found {
		if springForward {
			result := TriggerResult{Due: true, Reason: "cron: caught up occurrence skipped by DST spring-forward", LastRun: last}
			result.Late = now.Sub(t) >= lateCronThreshold
			return result
		}
		result := TriggerResult{Due: true, Reason: "cron: caught up missed occurrence", LastRun: last}
		if behind := now.Sub(t); behind >= lateCronThreshold {
			result.Late = true
			result.Reason = fmt.Sprintf("cron: caught up missed occurrence (late: %s past the scheduled minute)", behind.Round(time.Minute))
		}
		return result
	}

	return TriggerResult{Due: false, Reason: "cron: schedule not matched", LastRun: last}
}

// sameCronWallMinute reports whether x and y occupy the same wall-clock
// minute (wallMinuteLayout). Wall-minute equality also covers the DST
// fall-back repeat, where two instants an hour apart share one reading and
// count as a single cron slot.
func sameCronWallMinute(x, y time.Time) bool {
	return x.Format(wallMinuteLayout) == y.Format(wallMinuteLayout)
}

// scanCronCatchup is checkCron's catch-up scan: minute by minute over
// [start, now] (both in the evaluation location), it returns the first
// scheduled slot that is due because no firing covered it. A minute in the
// same wall-clock slot as last (the fall-back repeat) is not a new slot. A
// spring-forward gap whose skipped wall-clock readings match the schedule is
// due at the first real minute after the jump (springForward=true). found is
// false when no slot falls in the range. NextCronOccurrenceAfter runs the same
// scan, so a reader judging an order sees the slots the dispatcher fires.
func scanCronCatchup(matchesAt func(time.Time) bool, last, start, now time.Time) (slot time.Time, springForward, found bool) {
	prev := start.Add(-time.Minute)
	for t := start; !t.After(now); t = t.Add(time.Minute) {
		// Spring-forward: one absolute minute stepped over a wall-clock
		// gap (e.g. 01:59 → 03:00). Schedule minutes inside the gap can
		// never match a real instant, so evaluate the skipped wall-clock
		// readings and fire at this first real minute after the jump.
		_, prevOff := prev.Zone()
		_, tOff := t.Zone()
		if tOff > prevOff && matchesInWallGap(matchesAt, prev, t) {
			return t, true, true
		}
		if matchesAt(t) && !sameCronWallMinute(last, t) {
			return t, false, true
		}
		prev = t
	}
	return time.Time{}, false, false
}

// maxNextCronOccurrenceScan bounds NextCronOccurrenceAfter's scan forward from
// the last firing: 1,465 days (four leap years and a day), which reaches the
// next slot of an ordinary leap-day schedule. A schedule whose next slot lies
// further out (a leap day across a non-leap century year, "0 0 1 1 1") makes
// the scan run out before until; that is ErrCronScanExhausted, never "not due".
const maxNextCronOccurrenceScan = (4*366 + 1) * 24 * time.Hour

// ErrCronScanExhausted is NextCronOccurrenceAfter's answer when its bounded
// scan ended before until without finding a slot: nothing is proven either
// way, so a caller must not read it as "not due" (a doctor falls back to the
// plain age of the last firing).
var ErrCronScanExhausted = errors.New("cron: no slot within the scan bound after the last firing")

// NextCronOccurrenceAfter returns the first slot after the firing at last that
// the dispatcher would treat as due, judged at until: the same location
// (resolveOrderLocation, with until standing in for now) and the same
// catch-up scan (scanCronCatchup, so the DST fall-back repeat is one slot and
// a slot in a spring-forward gap is due at the first real minute after the
// jump). It scans forward from last, never back from until, so the slot it
// names is the real first missed one however old last is. ok is false when no
// slot has come due by until (including until at or before last). The scan
// stops at the first slot or at until, so its cost is the gap to the next
// slot, bounded by maxNextCronOccurrenceScan; a scan that reaches that bound
// before until without a slot returns ErrCronScanExhausted.
func NextCronOccurrenceAfter(a Order, last, until time.Time) (time.Time, bool, error) {
	if err := ValidateCronSchedule(a.Schedule); err != nil {
		return time.Time{}, false, err
	}
	loc, err := resolveOrderLocation(a, until)
	if err != nil {
		return time.Time{}, false, err
	}
	fields := strings.Fields(a.Schedule)
	matchesAt := func(t time.Time) bool {
		matched, err := CronScheduleMatchesAt(fields, t)
		return err == nil && matched
	}
	now := until.In(loc)
	last = last.In(loc)
	exhausted := false
	if end := last.Add(maxNextCronOccurrenceScan); now.After(end) {
		now, exhausted = end, true
	}
	start := last.Truncate(time.Minute).Add(time.Minute)
	slot, _, found := scanCronCatchup(matchesAt, last, start, now)
	if !found && exhausted {
		return time.Time{}, false, ErrCronScanExhausted
	}
	return slot, found, nil
}

// matchesInWallGap reports whether any wall-clock minute strictly between
// prev's and t's wall-clock readings matches the schedule. Such readings do
// not exist as instants in the location (a DST spring-forward skipped them),
// so they are enumerated as naive calendar readings in a fixed-offset
// container; cron fields are pure wall-clock components, so matching them
// against naive readings is exact.
func matchesInWallGap(matchesAt func(time.Time) bool, prev, t time.Time) bool {
	naive := func(x time.Time) time.Time {
		return time.Date(x.Year(), x.Month(), x.Day(), x.Hour(), x.Minute(), 0, 0, time.UTC)
	}
	for w, end := naive(prev).Add(time.Minute), naive(t); w.Before(end); w = w.Add(time.Minute) {
		if matchesAt(w) {
			return true
		}
	}
	return false
}

// checkCondition runs the check command and returns due if exit code is 0.
// Uses a timeout to prevent hanging check scripts from blocking trigger evaluation.
func checkCondition(a Order, opts TriggerOptions) TriggerResult {
	timeout := opts.ConditionTimeout
	if timeout <= 0 {
		// Derive the deadline from the order itself so every CheckTrigger
		// caller honors check_timeout, not only the ones that populate
		// TriggerOptions.ConditionTimeout (controller dispatch, store-aware
		// CLI check). Bare callers — the API /v0/orders/check evaluator and
		// the storeless CLI check — pass empty opts; CheckTimeoutOrDefault
		// returns defaultConditionCheckTimeout for an unset/invalid value, so
		// this preserves the prior 10s behavior when check_timeout is absent.
		timeout = a.CheckTimeoutOrDefault()
	}
	// Derive the check deadline from the caller's context when one is supplied so
	// a canceled tick/shutdown/reload stops a running check before check_timeout
	// elapses; nil opts (bare CLI/API evaluators) fall back to the background
	// context, keeping the timeout as the sole bound.
	parent := opts.ConditionCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if reason := runtime.ShellCommandUnavailable(a.Check); reason != "" {
		return TriggerResult{Due: false, Reason: "check command refused: " + reason}
	}
	cmd, err := runtime.ShellCommandContext(ctx, a.Check)
	if err != nil {
		return TriggerResult{Due: false, Reason: fmt.Sprintf("check command failed: %v", err)}
	}
	cleanupCommand := prepareConditionCommand(cmd, conditionCheckSignalGrace)
	cmd.WaitDelay = conditionCheckPostCancelWaitDelay
	cmd.Stdout = io.Discard
	cmd.Env = mergeConditionEnv(os.Environ(), opts.ConditionEnv)
	secrets := conditionCheckSensitiveValues(cmd.Env)
	captureBytes := conditionCheckStderrTailBytes
	if len(secrets) > 0 {
		captureBytes += len(secrets[0])
	}
	stderrTail := newBoundedTailWriter(captureBytes)
	cmd.Stderr = stderrTail
	if opts.ConditionDir != "" {
		cmd.Dir = opts.ConditionDir
	}
	err = startConditionCommand(cmd)
	if err == nil {
		defer releaseConditionCommand(cmd)
		err = cmd.Wait()
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			reason := fmt.Sprintf("check command %s after %s", ConditionCheckTimedOutMarker, timeout)
			if cleanupErr := cleanupCommand(); cleanupErr != nil {
				reason = fmt.Sprintf("%s; cleanup failed: %v", reason, cleanupErr)
			}
			return TriggerResult{Due: false, Reason: reason, TimedOut: true}
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			reason := "check command cleanup exceeded post-cancel wait delay"
			if cleanupErr := cleanupCommand(); cleanupErr != nil {
				reason = fmt.Sprintf("%s: %v", reason, cleanupErr)
			}
			return TriggerResult{Due: false, Reason: reason}
		}
		excerpt := conditionCheckStderrExcerpt(
			stderrTail.String(),
			stderrTail.dropped,
			stderrTail.written > conditionCheckStderrTailBytes,
			cmd.Env,
			secrets,
		)
		// *exec.ExitError also covers processes we killed and processes
		// something else killed: ctx.Err() == nil rules out our own
		// cancel/deadline (on Windows a canceled check is Kill()ed and reports
		// a clean-looking exit 1), and Exited() rules out a signal death we did
		// not cause (OOM killer, external SIGKILL), where ExitCode() is a
		// meaningless -1.
		//
		// Only a silent exit 1 is "condition not met": packs author checks as
		// `[ gate ] && test state`, and test and grep reserve exit >= 2 for an
		// error, so a probe that can never fire (exit 127, a missing binary)
		// must not read as a quiet "not due" forever (ga-44iyd); and a check
		// that wrote to stderr is reporting a fault whatever its exit code
		// (upstream #6679). Everything else carries ConditionProbeErrorMarker,
		// with the redacted stderr excerpt when the check wrote one.
		var exitErr *exec.ExitError
		if excerpt == "" && ctx.Err() == nil && errors.As(err, &exitErr) && exitErr.Exited() && exitErr.ExitCode() == 1 {
			return TriggerResult{Due: false, Reason: "condition: not met (exit 1)"}
		}
		reason := fmt.Sprintf("%s: %v", ConditionProbeErrorMarker, err)
		if excerpt != "" {
			reason += ": stderr: " + excerpt
		}
		return TriggerResult{Due: false, Reason: reason}
	}
	return TriggerResult{Due: true, Reason: "condition: check passed (exit 0)"}
}

func conditionCheckStderrExcerpt(stderr string, captureDropped, overLimit bool, env, secrets []string) string {
	excerpt := execenv.RedactText(stderr, env)
	for _, secret := range secrets {
		if len(secret) < 4 {
			excerpt = strings.ReplaceAll(excerpt, secret, execenv.Redacted)
		}
	}
	partialLine := captureDropped
	if len(excerpt) > conditionCheckStderrTailBytes {
		excerpt = excerpt[len(excerpt)-conditionCheckStderrTailBytes:]
		partialLine = true
	}
	if partialLine {
		if newline := strings.IndexByte(excerpt, '\n'); newline >= 0 {
			excerpt = excerpt[newline+1:]
		} else {
			excerpt = ""
		}
	}
	excerpt = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, excerpt)
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" && !overLimit {
		return ""
	}
	runes := []rune(excerpt)
	if !overLimit && len(runes) <= conditionCheckStderrExcerptRunes {
		return excerpt
	}
	if keep := conditionCheckStderrExcerptRunes - 1; len(runes) > keep {
		runes = runes[len(runes)-keep:]
	}
	return "…" + string(runes)
}

func conditionCheckSensitiveValues(env []string) []string {
	seen := map[string]struct{}{}
	values := make([]string, 0)
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		value = strings.TrimSpace(value)
		if !ok || value == "" || !execenv.IsSensitiveKey(key) {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool {
		return len(values[i]) > len(values[j])
	})
	return values
}

// mergeConditionEnv is the check's environment: the evaluating process's own
// minus any seat or parent-order identity (a check run from a seat's
// `gc order check` must not mail as that seat), then the order's overlay.
func mergeConditionEnv(environ, extra []string) []string {
	inherited := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		if !isExecUninheritedEnvKey(key) {
			inherited = append(inherited, entry)
		}
	}
	return execenv.MergeEntries(inherited, extra)
}

func isExecUninheritedEnvKey(key string) bool {
	for _, k := range ExecUninheritedEnvKeys {
		if key == k {
			return true
		}
	}
	return false
}

// checkEvent checks if matching events exist after the last cursor position.
// Events emitted by order-tracking beads (controller bookkeeping) are excluded
// to prevent event orders from self-firing on their own tracking-bead lifecycle.
func checkEvent(a Order, ep events.Provider, cursorFn CursorFunc) TriggerResult {
	if ep == nil {
		return TriggerResult{Due: false, Reason: "event: no events provider"}
	}
	var cursor uint64
	if cursorFn != nil {
		cursor = cursorFn(a.ScopedName())
	}

	matched, err := listEventsWithInFlight(ep, events.Filter{
		Type:     a.On,
		AfterSeq: cursor,
	})
	if err != nil {
		return TriggerResult{Due: false, ReadFailed: true, Reason: fmt.Sprintf("event: read error: %v", err)}
	}
	var count int
	for _, e := range matched {
		// Exclude the dispatcher's own order-tracking bookkeeping beads so an event
		// order never self-fires on lifecycle events emitted by those beads (#3720).
		if !payloadHasLabel(e.Payload, labelOrderTracking) {
			count++
		}
	}
	if count == 0 {
		return TriggerResult{Due: false, Reason: "event: no matching events"}
	}
	return TriggerResult{Due: true, Reason: fmt.Sprintf("event: %d %s event(s)", count, a.On)}
}

// CheckEventStart returns the seq a standalone event check (gc order check,
// the orders/check API) reads past for an order whose run cursor is
// runCursor: the cursor itself once the order has run, or the event head for
// an order that has never run.
//
// An event order fires on the matching events recorded after the controller
// began watching it; history recorded before then is never replayed (the
// controller seeds a never-run order at the head, see cmd/gc
// eventCheckStart). A standalone check holds no record of when watching
// began, so it reads nothing below the head and reports a never-run order not
// due: a matching event recorded since the controller began watching fires
// it on the controller's next pass. Without this, every check of a never-run
// order re-read the whole event history, every archive included, and
// reported due on history the controller would never fire on.
func CheckEventStart(ep events.Provider, runCursor uint64) (uint64, error) {
	if runCursor > 0 || ep == nil {
		return runCursor, nil
	}
	head, err := ep.LatestSeq()
	if err != nil {
		return 0, fmt.Errorf("reading event head: %w", err)
	}
	return head, nil
}

// listEventsWithInFlight reads the events filter matches, including those
// still stranded in an in-flight rotation file when the provider can read
// them ([events.InFlightProvider]). A plain List misses them during an
// archive's compression window, and a caller that moves its start past a
// check that matched nothing would then never see them.
func listEventsWithInFlight(ep events.Provider, filter events.Filter) ([]events.Event, error) {
	if inFlight, ok := ep.(events.InFlightProvider); ok {
		return inFlight.ListInFlight(filter)
	}
	return ep.List(filter)
}

// payloadHasLabel reports whether a JSON bead payload contains the given label.
func payloadHasLabel(payload json.RawMessage, label string) bool {
	if len(payload) == 0 {
		return false
	}
	var p struct {
		Labels []string `json:"labels"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return false
	}
	for _, l := range p.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// MaxSeqFromLabels extracts the highest seq:<N> value from bead labels.
// Used by CLI callers to compute the event cursor from BdStore results.
func MaxSeqFromLabels(labelSets [][]string) uint64 {
	var maxSeq uint64
	for _, labels := range labelSets {
		for _, l := range labels {
			if strings.HasPrefix(l, "seq:") {
				if n, err := strconv.ParseUint(l[4:], 10, 64); err == nil && n > maxSeq {
					maxSeq = n
				}
			}
		}
	}
	return maxSeq
}
