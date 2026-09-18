// Package doctor provides system health diagnostics for a Gas City workspace.
// It defines a Check interface and runner that executes checks with streaming
// output, optional --fix support, and a summary report.
package doctor

import (
	"io"
	"time"
)

// CheckStatus represents the outcome of a health check.
type CheckStatus int

const (
	// StatusOK means the check passed.
	StatusOK CheckStatus = iota
	// StatusWarning means the check found a non-critical issue.
	StatusWarning
	// StatusError means the check found a critical problem.
	StatusError
	// StatusSkipped means the check did NOT assess its subject — it was
	// unconfigured, inapplicable, or its precondition could not be resolved.
	//
	// It exists to separate two states that StatusOK previously merged:
	//
	//	"I looked and it is fine"   -> StatusOK
	//	"I was not asked to look"   -> StatusSkipped
	//
	// The operator read a green line either way, which is worse than a
	// missing check: a missing check is visibly absent, while a vacuous OK
	// actively reassures. dolt-local-only-remote returned OK on an unset
	// config key for at least 22 hours while hq carried precisely the
	// off-box remote that check exists to catch (ga-cc4wzn / ga-51iq0s).
	//
	// Skipped is NOT a failure: it does not gate dispatch, does not affect
	// exit codes, and never triggers --fix. Use IsFailure to ask whether a
	// status represents an actual problem; do not compare against StatusOK.
	//
	// Only use Skipped where the check genuinely did not assess. When
	// "unconfigured" means the subject CANNOT have the fault (no config, so
	// no config can be wrong), StatusOK remains honest and correct.
	//
	// Its value is negative on purpose. StatusOK keeps the zero value (an
	// unset CheckResult must default to OK, not to "not assessed") and the
	// assessed statuses keep their numeric values, while a raw comparison
	// written anywhere ranks a not-assessed result below every assessed one:
	// the warm-up scan counts `>= StatusWarning` as a failure and keeps the
	// `>` maximum as its severity, and a skipped check must be neither.
	StatusSkipped CheckStatus = -1
)

// IsFailure reports whether the status represents a problem the operator
// should act on. StatusOK (assessed, healthy) and StatusSkipped (not
// assessed) are both non-failures.
//
// Prefer this over `status != StatusOK`, which silently treats a skipped
// check as failing — attempting fixes, printing hints, and marking it
// advisory.
func (s CheckStatus) IsFailure() bool {
	return s == StatusWarning || s == StatusError
}

// Assessed reports whether the check actually evaluated its subject. A
// false result means the check produced no evidence either way.
func (s CheckStatus) Assessed() bool { return s != StatusSkipped }

// severityRank orders statuses by how much they demand the operator's
// attention, for "worst result wins" aggregation. The numeric values already
// agree (StatusSkipped is negative), but this ranking is the contract: an
// aggregation that asks it can never let a not-assessed result mask a real
// finding, whatever values a later status is given.
func (s CheckStatus) severityRank() int {
	switch s {
	case StatusSkipped:
		return 0 // not assessed — never outranks a real finding
	case StatusOK:
		return 1
	case StatusWarning:
		return 2
	case StatusError:
		return 3
	}
	return 0
}

// WorseOf returns whichever status demands more attention, ranking a
// not-assessed result below every assessed one.
func WorseOf(a, b CheckStatus) CheckStatus {
	if b.severityRank() > a.severityRank() {
		return b
	}
	return a
}

// CheckSeverity tells consumers (e.g. dispatch gates) whether a failing check
// should be treated as blocking or merely informational. The zero value is
// SeverityBlocking so existing checks remain blocking without modification.
type CheckSeverity int

const (
	// SeverityBlocking means a failing result should gate consumers
	// (dispatch, automation, exit codes). This is the default.
	SeverityBlocking CheckSeverity = iota
	// SeverityAdvisory means a failing result is informational only;
	// consumers may proceed past it without remediation.
	SeverityAdvisory
)

// Check is a single diagnostic check. Implementations are registered with
// a Doctor and executed sequentially during Run.
type Check interface {
	// Name returns a short, unique identifier for this check (e.g. "city-config").
	Name() string
	// Run executes the check and returns a result.
	Run(ctx *CheckContext) *CheckResult
	// CanFix reports whether this check supports automatic remediation.
	CanFix() bool
	// Fix attempts to automatically remediate the issue found by Run.
	// Only called when CanFix returns true and Run returned a non-OK status.
	Fix(ctx *CheckContext) error
	// WarmupEligible reports whether this check should be included in
	// `gc start`'s warm-up scan (in addition to running on demand via
	// `gc doctor`). Default for all in-tree checks is false; opt in by
	// returning true. Pack-declared checks opt in via `warmup = true`
	// on the pack.toml [[doctor]] entry or doctor.toml manifest.
	WarmupEligible() bool
}

// CheckContext carries shared state for all checks during a doctor run.
type CheckContext struct {
	// CityPath is the absolute path to the city root directory.
	CityPath string
	// Verbose enables extra diagnostic output in check results.
	Verbose bool
	// Output is the writer used for doctor output during Doctor.Run.
	// Checks that need to surface fix-time diagnostics should use this
	// writer so captured doctor output includes the diagnostics.
	Output io.Writer
	// Deadline is when the runner will abandon this Run under its per-check
	// timeout, or zero when no timeout applies. A check doing bounded work
	// sizes its budget from it so it returns a verdict before being
	// abandoned as "outcome unknown".
	Deadline time.Time
	// Done, when non-nil, is closed once the runner abandons this Run at the
	// per-check timeout. Nothing reads an abandoned check's result, so a check
	// that issues many store or subprocess calls should stop issuing new ones
	// once it closes (see Canceled). Nil for unbounded runs.
	Done <-chan struct{}
}

// Canceled reports whether the runner has abandoned the check execution this
// context belongs to. A nil context, or one without Done, is never canceled.
func (c *CheckContext) Canceled() bool {
	if c == nil || c.Done == nil {
		return false
	}
	select {
	case <-c.Done:
		return true
	default:
		return false
	}
}

// Renderer is implemented by checks that produce additional, optional
// output after their standard summary line. Renderer is opt-in: the
// doctor runner type-asserts each check and skips the call when the
// check does not implement it.
type Renderer interface {
	RenderExtras(ctx *CheckContext, w io.Writer)
}

// FixHintError is an error a Check's Fix may return when the fix fails for a
// reason whose remedy differs from the FixHint Run suggested; the runner
// reports Err as FixError and Hint as the result's FixHint.
type FixHintError struct {
	// Err is the underlying fix failure, reported verbatim as FixError.
	Err error
	// Hint replaces the result's FixHint when non-empty.
	Hint string
}

// Error returns the underlying error's text unchanged.
func (e *FixHintError) Error() string { return e.Err.Error() }

// Unwrap returns the underlying error.
func (e *FixHintError) Unwrap() error { return e.Err }

// CheckResult holds the outcome of a single check execution.
type CheckResult struct {
	// Name identifies which check produced this result.
	Name string
	// Status is the outcome: OK, Warning, or Error.
	Status CheckStatus
	// Severity classifies a failing Status for gate consumers. Zero
	// value (SeverityBlocking) preserves the legacy "every error gates"
	// behavior; checks that opt in to SeverityAdvisory let callers
	// proceed past their failures.
	Severity CheckSeverity
	// Message is a human-readable summary of the result.
	Message string
	// Details holds extra lines shown only in verbose mode.
	Details []string
	// FixHint is a suggestion shown when the check fails and cannot auto-fix.
	// When an attempted Fix fails with a *FixHintError carrying a non-empty
	// Hint, the runner replaces FixHint with that Hint.
	FixHint string
	// Payload is optional structured evidence, projected into `gc doctor
	// --json` as the result's `payload` object and never rendered to a
	// terminal.
	//
	// It exists for the consumers that have to branch on a check's findings —
	// the acceptance matrix, a perf gate, an operator's jq — and that would
	// otherwise be matching substrings of Message. Those two must never become
	// separate accounts of one run: a check that sets this projects it from the
	// same values its Message is built from.
	//
	// Nil for every check with nothing structured to say, which is nearly all
	// of them. Whatever is set here is marshaled as-is, so it has to be a type
	// whose JSON shape the check owns deliberately.
	Payload any
	// FixError describes why an attempted automatic remediation failed.
	FixError string
	// FixAttempted is true when automatic remediation ran but did not
	// leave the check passing.
	FixAttempted bool
	// Fixed is true when --fix successfully remediated the issue.
	Fixed bool
	// TimedOut is true when the check exceeded the doctor's per-check
	// timeout and was abandoned. The check's real outcome is unknown:
	// the runner reports StatusError/SeverityAdvisory so the run keeps
	// going without gating automation on an unfinished check.
	TimedOut bool
}
