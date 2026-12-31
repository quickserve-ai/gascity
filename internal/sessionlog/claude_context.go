package sessionlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

var (
	// ErrClaudeContextMalformed reports a transcript record the context scan
	// could not decode.
	ErrClaudeContextMalformed = errors.New("claude transcript holds a record that does not decode")
	// ErrClaudeContextBranched reports that the prompt the scan stopped at is
	// not behind every entry recorded after it, so a resume may continue a
	// branch that does not hold it.
	ErrClaudeContextBranched = errors.New("claude transcript has a branch that does not hold the prompt")
)

// claudeContextLine is the subset of a Claude transcript entry the context
// scan reads.
type claudeContextLine struct {
	claudeTurnLine
	UUID       string `json:"uuid"`
	ParentUUID string `json:"parentUuid"`
	IsMeta     bool   `json:"isMeta"`
}

// ScanClaudeContext calls visit with the text of each prompt recorded in the
// Claude transcript at path since its last compaction, newest first, until
// visit returns true. compacted reports that the scan ended at a compaction,
// which drops everything before it from the context.
//
// A nil error after visit returned true means a resume still has that prompt
// in context: every main-chain entry recorded after it descends from it, so
// whichever branch the resume continues holds it. Otherwise the error is
// ErrClaudeContextBranched.
//
// Only a message sent to Claude as a prompt counts: a user entry with the
// origin or promptSource Claude records on every prompt, holding text alone. A
// tool result, an entry Claude writes itself and a subagent's entry are not
// prompts, whatever text they hold. A prompt that is one whole paste is
// visited as the pasted text (unwrapClaudePaste).
//
// Reading stops with ctx's error once ctx ends. An error means it is not known
// what the context holds.
func ScanClaudeContext(ctx context.Context, path string, visit func(text string) bool) (compacted bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("opening claude transcript: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only
	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("reading claude transcript size: %w", err)
	}

	// parents are the entries the ones read so far descend from: an entry is
	// behind all of them when it is the only one left.
	parents := make(map[string]bool)
	var scanErr error
	_, err = eachLineBackward(contextReaderAt{ctx, f}, info.Size(), info.Size(), func(line []byte) bool {
		if line = bytes.TrimSpace(line); len(line) == 0 {
			return false
		}
		var e claudeContextLine
		if json.Unmarshal(line, &e) != nil {
			scanErr = ErrClaudeContextMalformed // not the decoder's error, which can quote the conversation
			return true
		}
		if e.IsSidechain {
			return false
		}
		if (e.Type == "system" && e.Subtype == "compact_boundary") || e.IsCompactSummary {
			compacted = true
			return true
		}
		if e.UUID == "" {
			return false
		}
		delete(parents, e.UUID)
		text, ok, err := e.promptText()
		if err != nil {
			scanErr = err
			return true
		}
		if ok && visit(text) {
			if len(parents) > 0 {
				scanErr = ErrClaudeContextBranched
			}
			return true
		}
		parents[e.ParentUUID] = true
		return false
	})
	if err != nil {
		return false, fmt.Errorf("reading claude transcript: %w", err)
	}
	return compacted, scanErr
}

// promptText is the text of a prompt entry, and whether e is one. A prompt
// whose message does not decode is ErrClaudeContextMalformed: it may hold any
// text.
func (e claudeContextLine) promptText() (text string, ok bool, err error) {
	if e.Type != "user" || e.IsMeta || !e.prompted() {
		return "", false, nil
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(e.Message, &msg) != nil {
		return "", false, ErrClaudeContextMalformed
	}
	if json.Unmarshal(msg.Content, &text) != nil {
		var blocks []ContentBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			return "", false, ErrClaudeContextMalformed
		}
		if len(blocks) != 1 || blocks[0].Type != "text" {
			return "", false, nil
		}
		text = blocks[0].Text
	}
	return unwrapClaudePaste(text), true, nil
}

// unwrapClaudePaste returns the pasted text of a prompt that is one whole
// paste, which Claude Code records as
//
//	<pasted_content id="X">
//	...
//	</pasted_content id="X">
//
// and any other text unchanged. A paste with words around it is not unwrapped:
// it is a message about the paste.
func unwrapClaudePaste(text string) string {
	const open, openEnd = `<pasted_content id="`, "\">\n"
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), open)
	if !ok {
		return text
	}
	id, rest, ok := strings.Cut(rest, openEnd)
	if !ok || strings.ContainsAny(id, "\"\n") {
		return text
	}
	inner, ok := strings.CutSuffix(rest, "\n</pasted_content id=\""+id+"\">")
	if !ok {
		return text
	}
	return inner
}

// contextReaderAt is r until ctx ends, then ctx's error.
type contextReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (c contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.ReadAt(p, off)
}
