package sessionlog

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// claudeLine is one transcript entry: uuid, its parent, and extra fields.
func claudeLine(t *testing.T, uuid, parent string, fields map[string]any) string {
	t.Helper()
	entry := map[string]any{"uuid": uuid, "parentUuid": parent}
	if parent == "" {
		entry["parentUuid"] = nil
	}
	for k, v := range fields {
		entry[k] = v
	}
	line, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	return string(line)
}

func claudePromptFields(content any) map[string]any {
	return map[string]any{
		"type": "user", "promptSource": "typed", "origin": map[string]string{"kind": "human"},
		"message": map[string]any{"role": "user", "content": content},
	}
}

func scanClaudeLines(t *testing.T, stopAt string, lines ...string) ([]string, bool, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "k.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var seen []string
	compacted, err := ScanClaudeContext(context.Background(), path, func(text string) bool {
		seen = append(seen, text)
		return text == stopAt
	})
	return seen, compacted, err
}

func TestScanClaudeContextVisitsPromptsNewestFirst(t *testing.T) {
	reply := map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": "ok"}}
	toolResult := claudePromptFields([]map[string]any{{"type": "tool_result", "tool_use_id": "t", "content": "printed"}})
	unprompted := map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "hook feedback"}}
	meta := claudePromptFields("skill body")
	meta["isMeta"] = true
	side := claudePromptFields("subagent task")
	side["isSidechain"] = true
	seen, compacted, err := scanClaudeLines(t, "",
		`{"type":"file-history-snapshot"}`,
		claudeLine(t, "a", "", claudePromptFields("first")),
		claudeLine(t, "b", "a", reply),
		claudeLine(t, "c", "b", claudePromptFields([]map[string]any{{"type": "text", "text": "second"}})),
		claudeLine(t, "d", "c", toolResult),
		claudeLine(t, "e", "d", unprompted),
		claudeLine(t, "f", "e", meta),
		claudeLine(t, "g", "f", claudePromptFields("\n\n<pasted_content id=\"ab12\">\npasted\ntext\n</pasted_content id=\"ab12\">\n")),
		claudeLine(t, "s", "g", side),
		"",
	)
	if err != nil || compacted {
		t.Fatalf("compacted %v, err %v; want a scan to the first entry", compacted, err)
	}
	if want := []string{"pasted\ntext", "second", "first"}; !slices.Equal(seen, want) {
		t.Fatalf("visited %q, want %q", seen, want)
	}
}

func TestScanClaudeContextStopsWhenVisitSaysSo(t *testing.T) {
	seen, _, err := scanClaudeLines(t, "second",
		claudeLine(t, "a", "", claudePromptFields("first")),
		claudeLine(t, "b", "a", claudePromptFields("second")),
		claudeLine(t, "c", "b", claudePromptFields("third")),
		claudeLine(t, "d", "b", claudePromptFields("fourth, on another branch")),
	)
	if err != nil || !slices.Equal(seen, []string{"fourth, on another branch", "third", "second"}) {
		t.Fatalf("visited %q, err %v; want a stop at the second prompt, which every branch holds", seen, err)
	}
}

// A prompt only one branch holds is refused wherever that branch lies in the
// file: which branch a resume continues is not known here.
func TestScanClaudeContextRefusesAPromptOneBranchLacks(t *testing.T) {
	first := claudeLine(t, "a", "", claudePromptFields("first"))
	held := claudeLine(t, "b", "a", claudePromptFields("second"))
	after := claudeLine(t, "c", "b", claudePromptFields("after it"))
	other := claudeLine(t, "d", "a", claudePromptFields("rewound past it"))
	for name, lines := range map[string][]string{
		"other branch last":     {first, held, after, other},
		"other branch between":  {first, held, other, after},
		"parent not in file":    {first, held, claudeLine(t, "e", "gone", claudePromptFields("orphan"))},
		"second root in a file": {first, held, claudeLine(t, "f", "", claudePromptFields("new root"))},
	} {
		if _, _, err := scanClaudeLines(t, "second", lines...); !errors.Is(err, ErrClaudeContextBranched) {
			t.Errorf("%s: err = %v, want ErrClaudeContextBranched", name, err)
		}
	}
}

// A compaction ends the context even when the entries after it link past it,
// as the messages a compaction keeps do.
func TestScanClaudeContextEndsAtCompaction(t *testing.T) {
	boundary := map[string]any{"type": "system", "subtype": "compact_boundary"}
	for name, parent := range map[string]string{"linked through the boundary": "b", "linked past the boundary": "a"} {
		t.Run(name, func(t *testing.T) {
			seen, compacted, err := scanClaudeLines(t, "",
				claudeLine(t, "a", "", claudePromptFields("first")),
				claudeLine(t, "b", "", boundary),
				claudeLine(t, "c", parent, claudePromptFields("after")),
			)
			if err != nil || !compacted || !slices.Equal(seen, []string{"after"}) {
				t.Fatalf("visited %q, compacted %v, err %v; want only what follows the compaction", seen, compacted, err)
			}
		})
	}
}

// A prompt that only names a compaction record is no compaction.
func TestScanClaudeContextIgnoresAQuotedCompaction(t *testing.T) {
	seen, compacted, err := scanClaudeLines(t, "",
		claudeLine(t, "a", "", claudePromptFields("first")),
		claudeLine(t, "b", "a", claudePromptFields(`{"subtype":"compact_boundary"}`)),
	)
	if err != nil || compacted || len(seen) != 2 {
		t.Fatalf("visited %q, compacted %v, err %v; want both prompts", seen, compacted, err)
	}
}

func TestScanClaudeContextReportsWhatItCannotRead(t *testing.T) {
	first := claudeLine(t, "a", "", claudePromptFields("first"))
	t.Run("torn tail", func(t *testing.T) {
		_, _, err := scanClaudeLines(t, "", first, `{"type":"user","uuid":"b","parentUuid":"a","message":{"content":"secret`)
		if !errors.Is(err, ErrClaudeContextMalformed) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("err = %v, want ErrClaudeContextMalformed without the record's text", err)
		}
	})
	// A prompt whose text cannot be told may be a newer start message, so an
	// older one must not be taken for the newest.
	for name, message := range map[string]any{
		"message is text":        "secret",
		"content is a number":    map[string]any{"role": "user", "content": 7},
		"content is missing":     map[string]any{"role": "user"},
		"content block is text":  map[string]any{"role": "user", "content": []any{"secret"}},
		"message is null":        nil,
		"content is null":        map[string]any{"role": "user", "content": nil},
		"block text is null":     map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": nil}}},
		"block text is missing":  map[string]any{"role": "user", "content": []any{map[string]any{"type": "text"}}},
		"second block is null":   map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "x"}, map[string]any{"type": "text", "text": nil}}},
		"block is null":          map[string]any{"role": "user", "content": []any{nil}},
		"block text is a number": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": 7}}},
	} {
		t.Run("prompt whose "+name, func(t *testing.T) {
			later := claudePromptFields(nil)
			later["message"] = message
			seen, _, err := scanClaudeLines(t, "first", first, claudeLine(t, "b", "a", later))
			if !errors.Is(err, ErrClaudeContextMalformed) || strings.Contains(err.Error(), "secret") || len(seen) != 0 {
				t.Fatalf("visited %q, err = %v; want ErrClaudeContextMalformed without the record's text", seen, err)
			}
		})
	}
	t.Run("prompt with no id", func(t *testing.T) {
		_, _, err := scanClaudeLines(t, "first", first, claudeLine(t, "", "a", claudePromptFields("second")))
		if !errors.Is(err, ErrClaudeContextMalformed) {
			t.Fatalf("err = %v, want ErrClaudeContextMalformed", err)
		}
	})
	t.Run("no file", func(t *testing.T) {
		_, err := ScanClaudeContext(context.Background(), filepath.Join(t.TempDir(), "none.jsonl"), func(string) bool { return true })
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("err = %v, want os.ErrNotExist", err)
		}
	})
	t.Run("context ended", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "k.jsonl")
		if err := os.WriteFile(path, []byte(first+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := ScanClaudeContext(ctx, path, func(string) bool { return true }); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestUnwrapClaudePasteLeavesOtherTextAlone(t *testing.T) {
	for _, text := range []string{
		"plain",
		"look at this\n<pasted_content id=\"a\">\nx\n</pasted_content id=\"a\">",
		"<pasted_content id=\"a\">\nx\n</pasted_content id=\"a\">\nwhat is it?",
		"<pasted_content id=\"a\">\nx\n</pasted_content id=\"b\">",
		"<pasted_content id=\"a\">\nunclosed",
	} {
		if got := unwrapClaudePaste(text); got != text {
			t.Errorf("unwrapClaudePaste(%q) = %q, want it unchanged", text, got)
		}
	}
}
