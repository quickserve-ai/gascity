package configedit

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// ErrAgentTomlInPlaceEditUnsupported reports that the top-level suspended key
// of an agents/<name>/agent.toml could not be placed or changed as one line
// without altering anything else in the file. Callers surface it; they never
// fall back to a decode/re-encode rewrite, which drops every comment (the
// ga-x5p20y data loss: rollback history kept as comments in agent.toml).
var ErrAgentTomlInPlaceEditUnsupported = errors.New("agent.toml suspended key cannot be edited in place; edit the file by hand")

var agentTomlSuspendedLineRe = regexp.MustCompile(`^(\s*suspended\s*=\s*)(?:true|false)\b(.*)$`)

// setAgentTomlSuspendedBytes returns data with only its top-level suspended
// key changed: set to true when suspended, removed when not. Every other byte
// (comments, key order, blank lines, multi-line strings) is kept.
//
// changed is false when the file already says what was asked (suspended
// already true, or no suspended key to clear); out is then nil and the caller
// writes nothing.
//
// The edit is proven, not assumed: the result is decoded again and must equal
// the original's values with exactly that one key changed. Anything else
// (a suspended key written in a form this editor does not recognize, two of
// them, a value this scanner placed inside a string or a table) is refused
// with ErrAgentTomlInPlaceEditUnsupported.
func setAgentTomlSuspendedBytes(data []byte, suspended bool) (out []byte, changed bool, err error) {
	before := map[string]any{}
	if _, err := toml.Decode(string(data), &before); err != nil {
		return nil, false, err
	}
	current, has := before["suspended"]
	if suspended && current == true {
		return nil, false, nil
	}
	if !suspended && !has {
		return nil, false, nil
	}

	if strings.TrimSpace(string(data)) == "" {
		// Only a suspend reaches here: an empty file has no key to clear.
		out = []byte("suspended = true\n")
	} else {
		lines := strings.Split(string(data), "\n")
		scan := scanAgentTomlTopLevel(lines)
		switch {
		case len(scan.suspendedLines) > 1:
			return nil, false, fmt.Errorf("%w: more than one top-level suspended line", ErrAgentTomlInPlaceEditUnsupported)
		case len(scan.suspendedLines) == 1:
			i := scan.suspendedLines[0]
			if suspended {
				m := agentTomlSuspendedLineRe.FindStringSubmatch(lines[i])
				lines[i] = m[1] + "true" + m[2]
			} else if m := agentTomlSuspendedLineRe.FindStringSubmatch(lines[i]); strings.HasPrefix(strings.TrimLeft(m[2], " \t"), "#") {
				// A comment written on the suspended line is often its
				// rollback note: keep it as a line of its own.
				indent := m[1][:len(m[1])-len(strings.TrimLeft(m[1], " \t"))]
				lines[i] = indent + strings.TrimLeft(m[2], " \t")
			} else {
				lines = append(lines[:i], lines[i+1:]...)
			}
		case has:
			// The decoder sees a suspended key the line scanner cannot place
			// (a quoted key, a dotted key, an unusual value). Refuse.
			return nil, false, fmt.Errorf("%w: the suspended key is not a plain `suspended = true|false` line", ErrAgentTomlInPlaceEditUnsupported)
		default:
			// suspended is true here (the !suspended && !has case returned).
			at := scan.insertAt(lines)
			line := "suspended = true"
			if strings.Contains(string(data), "\r\n") {
				line += "\r" // keep a CRLF file's line endings
			}
			lines = append(lines[:at], append([]string{line}, lines[at:]...)...)
		}
		out = []byte(strings.Join(lines, "\n"))
	}

	after := map[string]any{}
	if _, err := toml.Decode(string(out), &after); err != nil {
		return nil, false, fmt.Errorf("%w: the edited file no longer parses: %w", ErrAgentTomlInPlaceEditUnsupported, err)
	}
	want := make(map[string]any, len(before))
	for k, v := range before {
		want[k] = v
	}
	if suspended {
		want["suspended"] = true
	} else {
		delete(want, "suspended")
	}
	if !reflect.DeepEqual(after, want) {
		return nil, false, fmt.Errorf("%w: the one-line edit would change other values", ErrAgentTomlInPlaceEditUnsupported)
	}
	return out, true, nil
}

// agentTomlTopLevel is what one pass over an agent.toml found before its
// first table header.
type agentTomlTopLevel struct {
	// header is the index of the first table or array-of-tables header line,
	// or len(lines) when the file has none.
	header int
	// lastValueLine is the index of the last line of the last top-level
	// key/value (the closing line of a multi-line string), or -1.
	lastValueLine int
	// suspendedLines holds every top-level line matching `suspended = <bool>`.
	suspendedLines []int
}

// scanAgentTomlTopLevel walks lines up to the first table header, skipping
// the bodies of multi-line strings so a "[" or a "suspended =" inside one is
// not mistaken for structure. It is a line scanner, not a TOML parser: an
// unusual file can fool it, which is why setAgentTomlSuspendedBytes checks
// its result by decoding.
func scanAgentTomlTopLevel(lines []string) agentTomlTopLevel {
	scan := agentTomlTopLevel{header: len(lines), lastValueLine: -1}
	inString := ""
	for i, line := range lines {
		if inString != "" {
			if strings.Count(line, inString)%2 == 1 {
				inString = ""
				scan.lastValueLine = i
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			scan.header = i
			return scan
		}
		scan.lastValueLine = i
		if agentTomlSuspendedLineRe.MatchString(line) {
			scan.suspendedLines = append(scan.suspendedLines, i)
		}
		for _, delim := range []string{`"""`, `'''`} {
			if strings.Count(line, delim)%2 == 1 {
				inString = delim
				break
			}
		}
	}
	return scan
}

// insertAt is where a new top-level suspended line goes: right after the last
// top-level value, or, in a file with no top-level values, just before the
// first table header (or at the end, ahead of the final newline).
func (s agentTomlTopLevel) insertAt(lines []string) int {
	if s.lastValueLine >= 0 {
		return s.lastValueLine + 1
	}
	if s.header < len(lines) {
		return s.header
	}
	if n := len(lines); n > 0 && lines[n-1] == "" {
		return n - 1
	}
	return len(lines)
}
