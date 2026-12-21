package session

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// claudeConfigDirEnvKey names the Claude login a launch runs under.
const claudeConfigDirEnvKey = "CLAUDE_CONFIG_DIR"

// LaunchLoginKey is a short hash of the Claude login configDir names: the
// absolute CLAUDE_CONFIG_DIR, cleaned. It is "" when configDir is empty, or a
// relative or ~ value the provider resolves itself. The path is hashed so no
// account folder name lands in session metadata (ga-sr0lhb).
func LaunchLoginKey(configDir string) string {
	dir := strings.TrimSpace(configDir)
	if !filepath.IsAbs(dir) {
		return ""
	}
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	return hex.EncodeToString(sum[:8])
}

// RecordedLoginMoved reports that a conversation whose started_login_key
// is recorded was started under another Claude login than launchLogin (a
// LaunchLoginKey value, "" meaning the launch names none). It is judged only
// when recorded is bound to sessionKey, the key the row still holds: an
// unrecorded login, or one recorded for another key, is unknown and reads
// as not moved (ga-sr0lhb). The caller decides that the launch is Claude's.
func RecordedLoginMoved(recorded, sessionKey, launchLogin string) bool {
	login, key, ok := strings.Cut(strings.TrimSpace(recorded), "/")
	if !ok || key == "" || key != strings.TrimSpace(sessionKey) {
		return false
	}
	now := launchLogin
	if now == "" {
		now = "none"
	}
	return login != now
}

// startCrossesLogin reports that starting b's runtime with launch env env
// would resume a Claude conversation of another login (ga-r5zcs8): the row's
// recorded login, bound to the key it holds, differs from the login env
// launches under. env that does not set CLAUDE_CONFIG_DIR at all inherits
// whatever the runtime's own environment holds, so the login it runs under
// is unknown and the start resumes as before; an empty value names none, as
// the reconciler's record does.
func startCrossesLogin(b map[string]string, env map[string]string) bool {
	if strings.TrimSpace(b["session_key"]) == "" || ProviderFamilyFromMetadata(b, "") != "claude" {
		return false
	}
	dir, set := env[claudeConfigDirEnvKey]
	if !set {
		return false
	}
	return RecordedLoginMoved(b["started_login_key"], b["session_key"], LaunchLoginKey(dir))
}
