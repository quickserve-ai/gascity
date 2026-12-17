package main

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/session"
)

// loginKeyMetadata is the session metadata key that records the Claude login
// a runtime started under (ga-sr0lhb).
const loginKeyMetadata = "started_login_key"

// launchLoginKey is a short hash of the Claude login tp launches under: the
// absolute CLAUDE_CONFIG_DIR of its operator env (workspace, provider and
// agent env), cleaned. It is "" when the operator env names none, or names a
// relative or ~ value the provider resolves itself, the same rule
// launchTranscriptRoots applies. The path is hashed so no account folder name
// lands in session metadata.
func launchLoginKey(tp TemplateParams) string {
	dir := strings.TrimSpace(tp.OperatorEnv["CLAUDE_CONFIG_DIR"])
	if !filepath.IsAbs(dir) {
		return ""
	}
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	return hex.EncodeToString(sum[:8])
}

// recordedLogin is the started_login_key value a committed start writes:
// the login it launched under ("none" when the operator env names none),
// bound to the session key the conversation runs on. "" (unknown) when there
// is no key. Binding to the key makes the record govern only that
// conversation: a rotation (a new key) leaves nothing to judge, and a reopen
// that keeps the key keeps its login (ga-sr0lhb).
func recordedLogin(tp TemplateParams, sessionKey string) string {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return ""
	}
	login := launchLoginKey(tp)
	if login == "" {
		login = "none"
	}
	return login + "/" + key
}

// loginMoved reports that row's conversation was started under another
// Claude login than the one tp launches under (ga-sr0lhb). Claude refuses to
// resume it ("This session belongs to another account"), and a projects
// folder shared between logins makes its transcript read present under both,
// so the transcript probe alone cannot see the move. Judged only when the
// row's recorded login is bound to the key it still holds, and only for a
// Claude launch (the provider's builtin ancestor or command is exactly
// claude). An unrecorded login (from before started_login_key, adopted, or
// recorded for another key) keeps the probe's verdict.
func loginMoved(row session.Info, tp TemplateParams) bool {
	login, key, ok := strings.Cut(strings.TrimSpace(row.StartedLoginKey), "/")
	if !ok || key == "" || key != strings.TrimSpace(row.SessionKey) ||
		!strings.EqualFold(sessionTranscriptProvider(tp.ResolvedProvider, row), "claude") {
		return false
	}
	now := launchLoginKey(tp)
	if now == "" {
		now = "none"
	}
	return login != now
}
