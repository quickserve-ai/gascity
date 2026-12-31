package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/worker"
	workertranscript "github.com/gastownhall/gascity/internal/worker/transcript"
)

// resumePromptLookupLimit bounds how long a wake waits to learn whether its
// conversation still holds the start prompt. Past it the full prompt is sent.
// Tests shorten it.
var resumePromptLookupLimit = 2 * time.Second

// heldPromptNotice ends every short wake line. chooseResumePrompt also knows
// a short line it sent on an earlier wake by it.
const heldPromptNotice = "You already hold your start prompt. Run your resume check.\n\n" +
	"To read the prompt again, capture it to a file and read that file in parts: " +
	"`f=$(mktemp \"${TMPDIR:-/tmp}/prime.XXXXXX\") && gc prime > \"$f\" && echo \"$f\"`"

// resumePromptReason is why a resume got the short wake line (held) or the
// full start prompt (every other value).
type resumePromptReason string

const (
	resumePromptHeld          resumePromptReason = "held"
	resumePromptNotResumed    resumePromptReason = "launch-does-not-resume-it"
	resumePromptRuntime       resumePromptReason = "runtime-not-known-to-resume"
	resumePromptNoBeacon      resumePromptReason = "prompt-has-no-beacon-and-body"
	resumePromptFileMissing   resumePromptReason = "conversation-file-missing"
	resumePromptFileAmbiguous resumePromptReason = "conversation-file-ambiguous"
	resumePromptUnreadable    resumePromptReason = "conversation-unreadable"
	resumePromptBranched      resumePromptReason = "conversation-branched"
	resumePromptTimeLimit     resumePromptReason = "lookup-time-limit"
	resumePromptCompacted     resumePromptReason = "compacted-since"
	resumePromptAbsent        resumePromptReason = "no-start-message"
	resumePromptChanged       resumePromptReason = "prompt-changed"
)

// chooseResumePrompt returns the short wake line for a resume whose
// conversation still holds the start prompt it would be sent, and "" when the
// full prompt must be sent: it is not known to hold it. The choice is made for
// the claude family only, and logged once with its reason; the log never
// carries conversation or prompt text.
//
// launch is the prepared launch, roots the transcript roots it reads
// (launchTranscriptRoots), initialMessage the session's first-start message,
// and resumed whether launch.Command resumes the session's own conversation.
func chooseResumePrompt(candidate startCandidate, tp TemplateParams, cfg *config.City, launch runtime.Config, roots []string, initialMessage string, resumed bool) string {
	provider := sessionTranscriptProvider(tp.ResolvedProvider, candidate.info)
	if candidate.adoptingLive || strings.TrimSpace(tp.Prompt) == "" || !strings.Contains(strings.ToLower(provider), "claude") {
		return ""
	}
	began := time.Now()
	sessionKey := strings.TrimSpace(candidate.info.SessionKey)
	var reason resumePromptReason
	var err error
	switch {
	// A configured resume command can resume without naming a conversation
	// ("--continue"), which may be another one.
	case !resumed || !strings.Contains(launch.Command, sessionKey):
		reason = resumePromptNotResumed
	case !runsResumeHere(tp.EffectiveSessionProvider) || !runsResumeHere(os.Getenv("GC_SESSION")):
		reason = resumePromptRuntime
	default:
		reason, err = lookUpHeldPrompt(heldPromptLookup{
			roots: keyedProbeRoots(roots, provider), known: sessionTranscriptSearchPaths(cfg), workDir: launch.WorkDir, sessionKey: sessionKey,
			prompt: tp.Prompt, nudge: tp.Hints.Nudge, initialMessage: initialMessage,
		})
	}
	choice, short := "full", ""
	if reason == resumePromptHeld {
		choice, short = "short", shortWakeLine(tp.Prompt, tp.Hints.Nudge)
	}
	attrs := []any{
		slog.String("session", candidate.name()),
		slog.String("agent", tp.DisplayName()),
		slog.String("choice", choice),
		slog.String("reason", string(reason)),
		slog.Int64("lookup_ms", time.Since(began).Milliseconds()),
	}
	if err != nil {
		attrs = append(attrs, slog.Any("error", err))
	}
	slog.Default().Info("resume start prompt chosen", attrs...)
	return short
}

// runsResumeHere reports whether the named session runtime is known to run
// the launch command as given on this host, so the conversation it resumes is
// the one kept here. Others may host the session elsewhere (k8s) or in a
// thread of their own (t3bridge).
func runsResumeHere(runtimeName string) bool {
	return isTmuxRuntimeName(runtimeName) || strings.TrimSpace(runtimeName) == "herdr"
}

// shortWakeLine is what a resume that still holds prompt is sent: prompt's
// beacon, the configured nudge, and heldPromptNotice.
func shortWakeLine(prompt, nudge string) string {
	beacon, _, _ := strings.Cut(prompt, "\n")
	if nudge = strings.TrimSpace(nudge); nudge != "" {
		beacon += "\n\n" + nudge
	}
	return beacon + "\n\n" + heldPromptNotice
}

// heldPromptLookup is one question to lookUpHeldPrompt: does the conversation
// sessionKey of workDir hold prompt?
type heldPromptLookup struct {
	roots      []string // the transcript roots the launch reads
	known      []string // every transcript root known, for a second copy
	workDir    string
	sessionKey string

	prompt, nudge, initialMessage string // what gc delivers, in the forms it may have
}

// lookUpHeldPrompt reports whether q's claude conversation still holds its
// prompt as a start message, within resumePromptLookupLimit, and the error that
// kept it from telling. The error never quotes the conversation.
func lookUpHeldPrompt(q heldPromptLookup) (resumePromptReason, error) {
	identity, body, ok := runtime.CutBeacon(q.prompt)
	if !ok || strings.TrimSpace(body) == "" {
		return resumePromptNoBeacon, nil // nothing to know a start message by, or nothing to leave out
	}
	// Every form gc delivers this prompt in, compared without its beacon line.
	held := make(map[string]bool)
	for _, sent := range []string{body, prependStartupPromptToNudge(body, q.nudge)} {
		held[trimMessageEnd(sent)] = true
		if q.initialMessage != "" {
			held[trimMessageEnd(appendInitialMessageToStartupNudge(sent, q.initialMessage))] = true
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), resumePromptLookupLimit)
	defer cancel()
	reason, err := worker.ObserveBounded(ctx, "resume-prompt/"+q.sessionKey, func(ctx context.Context) (resumePromptReason, error) {
		path, reason, err := claudeConversationFile(q)
		if path == "" {
			return reason, err
		}
		found := resumePromptAbsent
		compacted, err := workertranscript.ScanClaudeContext(ctx, path, func(text string) bool {
			id, sent, ok := runtime.CutBeacon(text)
			sent = trimMessageEnd(sent)
			switch {
			case !ok || id != identity || strings.HasSuffix(sent, heldPromptNotice):
				return false // another message, or an earlier wake's short line
			case held[sent]:
				found = resumePromptHeld
			default:
				found = resumePromptChanged // the newest start message governs, whatever an older one said
			}
			return true
		})
		if err == nil && compacted {
			found = resumePromptCompacted
		}
		return found, err
	})
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, worker.ErrObservationOutstanding):
		reason = resumePromptTimeLimit
	case errors.Is(err, fs.ErrNotExist):
		reason = resumePromptFileMissing
	case errors.Is(err, workertranscript.ErrClaudeContextBranched):
		reason = resumePromptBranched
	default:
		reason = resumePromptUnreadable
	}
	return reason, err
}

// claudeConversationFile is the one transcript of q's conversation, or "" and
// why there is none to read. Two paths to the same file, as when accounts
// share a projects folder, are one; two different files are refused, even
// when only one lies under the roots the launch reads: a provider wrapper may
// point the launch at the other.
func claudeConversationFile(q heldPromptLookup) (string, resumePromptReason, error) {
	paths, err := workertranscript.DiscoverClaudeKeyedPaths(q.roots, q.workDir, q.sessionKey)
	if err != nil {
		return "", "", err
	}
	if len(paths) == 0 {
		return "", resumePromptFileMissing, nil
	}
	copies, err := workertranscript.DiscoverClaudeKeyedPaths(q.known, q.workDir, q.sessionKey)
	if err != nil {
		return "", "", err
	}
	first, err := os.Stat(paths[0])
	if err != nil {
		return "", "", err
	}
	for _, path := range append(paths[1:], copies...) {
		other, err := os.Stat(path)
		if err != nil {
			return "", "", err
		}
		if !os.SameFile(first, other) {
			return "", resumePromptFileAmbiguous, nil
		}
	}
	return paths[0], "", nil
}

// trimMessageEnd drops trailing white space, which a paste does not keep: a
// prompt that differs only there is the same prompt.
func trimMessageEnd(text string) string { return strings.TrimRight(text, " \t\r\n") }
