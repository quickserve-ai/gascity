package transcript

import (
	"context"

	"github.com/gastownhall/gascity/internal/sessionlog"
)

// ScanClaudeContext calls visit with the text of each prompt recorded in the
// Claude transcript at path since its last compaction, newest first, until
// visit returns true, and reports whether a compaction ended the scan. A nil
// error after visit returned true means a resume still has that prompt in
// context. See sessionlog.ScanClaudeContext.
func ScanClaudeContext(ctx context.Context, path string, visit func(text string) bool) (compacted bool, err error) {
	return sessionlog.ScanClaudeContext(ctx, path, visit)
}

// ErrClaudeContextBranched reports that a resume may continue a branch that
// does not hold the prompt the scan stopped at.
var ErrClaudeContextBranched = sessionlog.ErrClaudeContextBranched
