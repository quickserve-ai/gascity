package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// nudgeRefusalCity is a file-backed city with one asleep session per name. The
// store stamps each session created now, so refusals that should show are dated
// after that.
type nudgeRefusalCity struct {
	dir   string
	store beads.Store
	ids   map[string]string
}

func newNudgeRefusalCity(t *testing.T, names ...string) nudgeRefusalCity {
	t.Helper()
	clearGCEnv(t)
	clearInheritedCityRoutingEnv(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")
	dir := t.TempDir()
	t.Setenv("GC_CITY", dir)
	writeNamedSessionCityTOML(t, dir)
	store, err := openCityStoreAt(dir)
	if err != nil {
		t.Fatalf("openCityStoreAt(%q): %v", dir, err)
	}
	c := nudgeRefusalCity{dir: dir, store: store, ids: map[string]string{}}
	for _, name := range names {
		b, err := store.Create(beads.Bead{
			Title:  name,
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"session_name": name,
				"template":     "worker",
				"state":        "asleep",
			},
		})
		if err != nil {
			t.Fatalf("store.Create(%s): %v", name, err)
		}
		c.ids[name] = b.ID
	}
	return c
}

func (c nudgeRefusalCity) record(t *testing.T, name, outcome, reason string, at time.Time) {
	t.Helper()
	if err := appendNudgeDeliveryRecord(c.dir, nudgeDeliveryRecord{
		Time: at.UTC(), Agent: name, Session: name, SessionID: c.ids[name],
		ItemIDs: []string{"item-" + at.UTC().Format(time.RFC3339Nano)}, Outcome: outcome, Reason: reason,
	}); err != nil {
		t.Fatalf("appendNudgeDeliveryRecord: %v", err)
	}
}

// reasons runs the text list and returns each session's REASON cell. It
// splits rows on whitespace, as the city's session menu does, so a REASON
// value containing a space fails here by shifting TARGET.
func (c nudgeRefusalCity) reasons(t *testing.T) map[string]string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := cmdSessionList("", "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionList() = %d; stderr=%s", code, stderr.String())
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 5 {
			t.Fatalf("short row %q", line)
		}
		if _, ok := c.ids[f[4]]; !ok {
			t.Fatalf("field 5 = %q, want a session name (TARGET shifted): %q", f[4], line)
		}
		out[f[4]] = f[3]
	}
	if len(out) != len(c.ids) {
		t.Fatalf("listed %d sessions, want %d:\n%s", len(out), len(c.ids), stdout.String())
	}
	return out
}

func (c nudgeRefusalCity) jsonRows(t *testing.T) map[string]map[string]any {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := cmdSessionList("", "", true, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdSessionList(--json) = %d; stderr=%s", code, stderr.String())
	}
	var got struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decoding %s: %v", stdout.String(), err)
	}
	out := map[string]map[string]any{}
	for _, row := range got.Sessions {
		out[row["session_name"].(string)] = row
	}
	if len(out) != len(c.ids) {
		t.Fatalf("listed %d sessions, want %d:\n%s", len(out), len(c.ids), stdout.String())
	}
	return out
}

func TestSessionListShowsARefusedNudgeOnItsOwnSeatOnly(t *testing.T) {
	c := newNudgeRefusalCity(t, "held-seat", "other-seat")
	at := time.Now().Add(time.Minute).Truncate(time.Second)
	c.record(t, "held-seat", nudgeDeliveryOutcomeDeferred, "human_draft", at)

	reasons := c.reasons(t)
	want := "nudge-held@" + nudgeRefusalClock(at, time.Now()) + "(human_draft)"
	if !strings.HasSuffix(reasons["held-seat"], want) {
		t.Errorf("held-seat REASON = %q, want suffix %q", reasons["held-seat"], want)
	}
	if strings.Contains(reasons["other-seat"], "nudge") {
		t.Errorf("other-seat REASON = %q: another seat's refusal leaked", reasons["other-seat"])
	}

	rows := c.jsonRows(t)
	if got := rows["held-seat"]["last_nudge_refused_reason"]; got != "human_draft" {
		t.Errorf("last_nudge_refused_reason = %v, want human_draft", got)
	}
	if got := rows["held-seat"]["last_nudge_refused_at"]; got != at.UTC().Format(time.RFC3339) {
		t.Errorf("last_nudge_refused_at = %v, want %s", got, at.UTC().Format(time.RFC3339))
	}
	for _, key := range []string{"last_nudge_refused_reason", "last_nudge_refused_at"} {
		if got, ok := rows["other-seat"][key]; ok {
			t.Errorf("other-seat %s = %v, want absent", key, got)
		}
	}
}

func TestSessionListLaterDeliveryClearsARefusedNudge(t *testing.T) {
	base := time.Now().Add(time.Hour).Truncate(time.Second)
	stamp := func(at time.Time) func(*testing.T, nudgeRefusalCity) {
		return func(_ *testing.T, c nudgeRefusalCity) {
			stampLastNudgeDeliveredAt(sessionFrontDoor(c.store), c.ids["seat"], at)
		}
	}
	record := func(outcome, reason string, at time.Time) func(*testing.T, nudgeRefusalCity) {
		return func(t *testing.T, c nudgeRefusalCity) { c.record(t, "seat", outcome, reason, at) }
	}
	first := &nudgeRefusal{At: base, Reason: "question_dialog"}
	for _, tc := range []struct {
		name string
		// after runs once the refusal at base is logged.
		after []func(*testing.T, nudgeRefusalCity)
		want  *nudgeRefusal
	}{
		{"logged delivery", []func(*testing.T, nudgeRefusalCity){record(nudgeDeliveryOutcomeDelivered, "", base.Add(time.Minute))}, nil},
		{"logged delivery, unobserved", []func(*testing.T, nudgeRefusalCity){record(nudgeDeliveryOutcomeDeliveredUnobserved, "", base.Add(time.Minute))}, nil},
		{"logged delivery with the same timestamp", []func(*testing.T, nudgeRefusalCity){record(nudgeDeliveryOutcomeDelivered, "", base)}, nil},
		// Two processes can append out of turn.
		{"older refusal appended after the delivery", []func(*testing.T, nudgeRefusalCity){
			record(nudgeDeliveryOutcomeDelivered, "", base.Add(time.Minute)),
			record(nudgeDeliveryOutcomeDeferred, "human_draft", base.Add(30*time.Second)),
		}, nil},
		// A direct nudge writes no log line, only the session's stamp.
		{"direct delivery stamp", []func(*testing.T, nudgeRefusalCity){stamp(base.Add(time.Minute))}, nil},
		{"older stamp", []func(*testing.T, nudgeRefusalCity){stamp(base.Add(-time.Minute))}, first},
		{"later failure", []func(*testing.T, nudgeRefusalCity){record(nudgeDeliveryOutcomeFailed, "boom", base.Add(time.Minute))}, first},
		{"later non-delivery", []func(*testing.T, nudgeRefusalCity){record(nudgeDeliveryOutcomeNotDelivered, "runtime declined", base.Add(time.Minute))}, first},
		{"refused again after a delivery", []func(*testing.T, nudgeRefusalCity){
			record(nudgeDeliveryOutcomeDelivered, "", base.Add(time.Minute)),
			record(nudgeDeliveryOutcomeSubmitWithheld, "human_draft", base.Add(2*time.Minute)),
		}, &nudgeRefusal{At: base.Add(2 * time.Minute), Reason: "human_draft"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newNudgeRefusalCity(t, "seat")
			c.record(t, "seat", nudgeDeliveryOutcomeDeferred, "question_dialog", base)
			for _, step := range tc.after {
				step(t, c)
			}
			reason, row := c.reasons(t)["seat"], c.jsonRows(t)["seat"]
			if tc.want == nil {
				if strings.Contains(reason, "nudge") {
					t.Errorf("REASON = %q, want no refusal", reason)
				}
				for _, key := range []string{"last_nudge_refused_reason", "last_nudge_refused_at"} {
					if got, ok := row[key]; ok {
						t.Errorf("%s = %v, want absent", key, got)
					}
				}
				return
			}
			if want := "nudge-held@" + nudgeRefusalClock(tc.want.At, time.Now()) + "(" + tc.want.Reason + ")"; !strings.HasSuffix(reason, want) {
				t.Errorf("REASON = %q, want suffix %q", reason, want)
			}
			if got := row["last_nudge_refused_reason"]; got != tc.want.Reason {
				t.Errorf("last_nudge_refused_reason = %v, want %s", got, tc.want.Reason)
			}
			if got, want := row["last_nudge_refused_at"], tc.want.At.UTC().Format(time.RFC3339); got != want {
				t.Errorf("last_nudge_refused_at = %v, want %s", got, want)
			}
		})
	}
}

// A record that names no session cannot be pinned to a seat.
func TestSessionListSkipsARefusalWithNoSessionID(t *testing.T) {
	c := newNudgeRefusalCity(t, "seat")
	if err := appendNudgeDeliveryRecord(c.dir, nudgeDeliveryRecord{
		Time: time.Now().UTC(), Agent: "someone", Outcome: nudgeDeliveryOutcomeDeferred, Reason: "human_draft",
	}); err != nil {
		t.Fatal(err)
	}
	if got := c.reasons(t)["seat"]; strings.Contains(got, "nudge") {
		t.Errorf("REASON = %q, want no refusal", got)
	}
	refused, err := readStandingNudgeRefusals(c.dir)
	if err != nil || len(refused) != 0 {
		t.Errorf("readStandingNudgeRefusals = %v, %v, want none", refused, err)
	}
}

// A store may hand a deleted session's id to a new one.
func TestSessionListSkipsARefusalOlderThanTheSession(t *testing.T) {
	c := newNudgeRefusalCity(t, "seat")
	c.record(t, "seat", nudgeDeliveryOutcomeDeferred, "human_draft", time.Now().Add(-time.Hour))
	if got := c.reasons(t)["seat"]; strings.Contains(got, "nudge") {
		t.Errorf("REASON = %q, want no refusal", got)
	}
	if got, ok := c.jsonRows(t)["seat"]["last_nudge_refused_reason"]; ok {
		t.Errorf("last_nudge_refused_reason = %v, want absent", got)
	}
}

func TestSessionListSaysUnknownForARefusalWithNoTime(t *testing.T) {
	c := newNudgeRefusalCity(t, "seat")
	c.record(t, "seat", nudgeDeliveryOutcomeDeferred, "human_draft", time.Time{})
	if got := c.reasons(t)["seat"]; !strings.HasSuffix(got, "nudge-held:unknown") {
		t.Errorf("REASON = %q, want nudge-held:unknown", got)
	}
}

// Rotation moves every record to deliveries.jsonl.1; a refusal must not
// disappear from the list because the log turned over.
func TestSessionListReadsARefusalFromTheRotatedLog(t *testing.T) {
	c := newNudgeRefusalCity(t, "held-seat", "cleared-seat")
	base := time.Now().Add(time.Hour)
	c.record(t, "held-seat", nudgeDeliveryOutcomeDeferred, "approval_prompt", base)
	c.record(t, "cleared-seat", nudgeDeliveryOutcomeDeferred, "approval_prompt", base)
	path := nudgeDeliveryLogPath(c.dir)
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	c.record(t, "cleared-seat", nudgeDeliveryOutcomeDelivered, "", base.Add(time.Minute))

	reasons := c.reasons(t)
	if !strings.Contains(reasons["held-seat"], "(approval_prompt)") {
		t.Errorf("held-seat REASON = %q, want the rotated refusal", reasons["held-seat"])
	}
	if strings.Contains(reasons["cleared-seat"], "nudge") {
		t.Errorf("cleared-seat REASON = %q, want no refusal", reasons["cleared-seat"])
	}
}

func TestSessionListSaysUnknownWhenTheNudgeLogCannotBeRead(t *testing.T) {
	for _, generation := range []string{"", ".1"} {
		for _, tc := range []struct {
			name  string
			spoil func(t *testing.T, path string)
		}{
			{"corrupt", func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte("{not json\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}},
			{"unreadable", func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}},
		} {
			t.Run(tc.name+generation, func(t *testing.T) {
				c := newNudgeRefusalCity(t, "seat")
				path := nudgeDeliveryLogPath(c.dir) + generation
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				tc.spoil(t, path)
				if got := c.reasons(t)["seat"]; !strings.HasSuffix(got, "nudge-held:unknown") {
					t.Errorf("REASON = %q, want nudge-held:unknown", got)
				}
				row := c.jsonRows(t)["seat"]
				if got := row["last_nudge_refused_reason"]; got != "unknown" {
					t.Errorf("last_nudge_refused_reason = %v, want unknown", got)
				}
				if got, ok := row["last_nudge_refused_at"]; ok {
					t.Errorf("last_nudge_refused_at = %v, want absent: no time was read", got)
				}
			})
		}
	}
}

func TestSessionListWithNoNudgeLogShowsNoRefusal(t *testing.T) {
	c := newNudgeRefusalCity(t, "seat")
	if got := c.reasons(t)["seat"]; strings.Contains(got, "nudge") {
		t.Errorf("REASON = %q, want no nudge text for a city that never queued one", got)
	}
}

func TestNudgeRefusalClockNamesTheDayOnlyWhenItIsNotToday(t *testing.T) {
	now := time.Date(2026, 12, 21, 20, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 21, 19, 39, 0, 0, time.Local), "7:39PM"},
		{time.Date(2026, 12, 20, 19, 39, 0, 0, time.Local), "12/20-7:39PM"},
		{time.Date(2025, 12, 21, 19, 39, 0, 0, time.Local), "2025/12/21-7:39PM"},
	} {
		if got := nudgeRefusalClock(tc.at, now); got != tc.want {
			t.Errorf("nudgeRefusalClock(%s) = %q, want %q", tc.at, got, tc.want)
		}
	}
}

// The API does not carry refused nudges, so a list served by the city's own
// API reads them from the city's delivery log, as the local read does.
func TestSessionListServedByAPIShowsRefusedNudges(t *testing.T) {
	c := newNudgeRefusalCity(t, "held", "quiet")
	created := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	refusedAt := created.Add(30 * time.Minute)
	c.record(t, "held", nudgeDeliveryOutcomeDeferred, "human_draft", refusedAt)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		item := func(name string) map[string]any {
			return map[string]any{
				"id": c.ids[name], "template": "worker", "state": "asleep", "title": "", "session_name": name,
				"provider": "", "created_at": created.Format(time.RFC3339), "attached": false, "running": false, "agent_name": "",
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{item("held"), item("quiet")}}) //nolint:errcheck
	}))
	defer ts.Close()
	client := api.NewCityScopedClient(ts.URL, "test-city")

	var stdout, stderr bytes.Buffer
	if code := routeSessionList(c.dir, "", "", client, "", true, &stdout, &stderr); code != 0 {
		t.Fatalf("routeSessionList(--json) = %d; stderr=%s", code, stderr.String())
	}
	var doc struct {
		Sessions []sessionListJSONRow `json:"sessions"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil || len(doc.Sessions) != 2 {
		t.Fatalf("sessions = %d, err %v\n%s", len(doc.Sessions), err, stdout.String())
	}
	held, quiet := doc.Sessions[0], doc.Sessions[1]
	if held.LastNudgeRefusedReason != "human_draft" || held.LastNudgeRefusedAt == nil || !held.LastNudgeRefusedAt.Equal(refusedAt) {
		t.Errorf("held row = %q at %v, want human_draft at %v", held.LastNudgeRefusedReason, held.LastNudgeRefusedAt, refusedAt)
	}
	if quiet.LastNudgeRefusedReason != "" || quiet.LastNudgeRefusedAt != nil {
		t.Errorf("quiet row = %q at %v, want no refusal", quiet.LastNudgeRefusedReason, quiet.LastNudgeRefusedAt)
	}

	stdout.Reset()
	if code := routeSessionList(c.dir, "", "", client, "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("routeSessionList = %d; stderr=%s", code, stderr.String())
	}
	if got := strings.Count(stdout.String(), "nudge-held@"); got != 1 {
		t.Errorf("text list shows %d refused nudges, want 1\n%s", got, stdout.String())
	}
}
