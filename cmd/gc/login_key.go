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

// loginMoved reports that row's conversation was started under another
// Claude login than the one tp launches under (ga-sr0lhb). Claude refuses to
// resume it ("This session belongs to another account"), and a projects
// folder shared between logins makes its transcript read present under both,
// so the transcript probe alone cannot see the move. Judged only for a
// committed conversation (started_config_hash set: a rotation clears it, so a
// replacement key's retry before its commit is never judged against the old
// login), of a Claude launch (the provider's builtin ancestor or command is
// exactly claude), whose login was recorded at that commit. An unrecorded
// one (from before started_login_key, or adopted) keeps the probe's verdict.
func loginMoved(row session.Info, tp TemplateParams) bool {
	started := strings.TrimSpace(row.StartedLoginKey)
	if started == "" || strings.TrimSpace(row.StartedConfigHash) == "" ||
		!strings.EqualFold(sessionTranscriptProvider(tp.ResolvedProvider, row), "claude") {
		return false
	}
	return started != launchLoginKey(tp)
}
