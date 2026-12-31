package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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
	resumePromptStillRunning  resumePromptReason = "process-still-running"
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
// claude only (the rule loginMoved applies), and logged once with its reason; the log never
// carries conversation or prompt text.
//
// launch is the prepared launch, roots the transcript roots it reads
// (launchTranscriptRoots), initialMessage the session's first-start message,
// and resumed whether launch.Command resumes the session's own conversation.
func chooseResumePrompt(candidate startCandidate, tp TemplateParams, cfg *config.City, launch runtime.Config, roots []string, initialMessage string, resumed bool) string {
	provider := sessionTranscriptProvider(tp.ResolvedProvider, candidate.info)
	if candidate.adoptingLive || strings.TrimSpace(tp.Prompt) == "" || !strings.EqualFold(provider, "claude") {
		return ""
	}
	began := time.Now()
	sessionKey := strings.TrimSpace(candidate.info.SessionKey)
	var reason resumePromptReason
	var err error
	switch {
	// A launch is only ever resumed with a resolved provider.
	case !resumed || !commandResumesKey(launch.Command, sessionKey, tp.ResolvedProvider.Command):
		reason = resumePromptNotResumed
	// The process being replaced may still write to its conversation, or
	// compact it, after it is read here.
	case candidate.relaunching:
		reason = resumePromptStillRunning
	case !runsResumeInTmux(tp, cfg):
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
		slog.String("session", startLeaseName(candidate)), // the name the start runs under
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

// commandResumesKey reports whether command resumes the claude conversation
// sessionKey by name. A configured resume command need not: "--continue"
// takes the latest conversation, whatever else the command mentions. A command
// splitCommand cannot split is not known to, and neither is one that runs
// another program than launcher, the provider's own command: what that program
// does with the words is its own affair.
func commandResumesKey(command, sessionKey, launcher string) bool {
	args, ok := splitCommand(command)
	program, launcherOK := splitCommand(launcher)
	if !ok || !launcherOK || sessionKey == "" || len(args) == 0 || len(program) == 0 ||
		args[0] != program[0] || slices.ContainsFunc(args, isShellProgram) {
		return false
	}
	named := false
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--":
			return named // what follows is no option
		case "--continue", "-c":
			return false
		case "--resume", "-r":
			if !inline && i+1 < len(args) {
				value = args[i+1]
			}
			named = value == sessionKey
		}
	}
	return named
}

// isShellProgram reports whether word names a shell. One given a script to run
// takes the words after it as that script's arguments, not as claude's.
func isShellProgram(word string) bool {
	return slices.Contains([]string{"sh", "bash", "dash", "ksh", "zsh", "fish"}, filepath.Base(word))
}

// splitCommand splits command into the words a shell runs it with. ok is false
// when it is not one plain command: a quote or escape left open, or an
// operator, expansion or comment, which the shell acts on instead of passing
// it along.
func splitCommand(command string) (words []string, ok bool) {
	var word strings.Builder
	var quote rune
	inWord, escaped := false, false
	for _, r := range strings.TrimSpace(command) {
		switch {
		case escaped:
			if r == '\n' {
				return nil, false
			}
			if quote == '"' && !strings.ContainsRune("$`\"\\", r) {
				word.WriteRune('\\')
			}
			word.WriteRune(r)
			escaped = false
		case quote == '\'' && r != quote:
			word.WriteRune(r)
		case quote != 0 && r == quote:
			quote = 0
		case r == '\\':
			escaped, inWord = true, true
		case r == '$' || r == '`':
			return nil, false
		case quote != 0:
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case strings.ContainsRune(";&|<>()\n", r) || r == '#' && !inWord:
			return nil, false
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, false
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, true
}

// runsResumeInTmux reports whether every setting that can choose tp's session
// runtime chooses tmux, which runs the launch command as given on this host
// and sends the full prompt when the resume turns out to be from a summary.
// Others may host the session elsewhere (k8s), in a thread of their own
// (t3bridge), or wrap its first turn (herdr).
func runsResumeInTmux(tp TemplateParams, cfg *config.City) bool {
	return isTmuxRuntimeName(tp.EffectiveSessionProvider) && isTmuxRuntimeName(os.Getenv("GC_SESSION")) &&
		(cfg == nil || isTmuxRuntimeName(cfg.Session.Provider))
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
