package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

type listQueryCaptureStore struct {
	beads.Store
	listCalls []beads.ListQuery
}

func (s *listQueryCaptureStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.listCalls = append(s.listCalls, q)
	return s.Store.List(q)
}

func TestResolveConfiguredNamedSessionID_BoundedListCalls(t *testing.T) {
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city", SessionTemplate: "{{.City}}--{{.Agent}}"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	spec, ok := findNamedSessionSpec(cfg, cityName, "mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(mayor) = false")
	}

	inner := beads.NewMemStore()
	for i := 0; i < 200; i++ {
		_, _ = inner.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"session_name": fmt.Sprintf("worker-%d", i),
			},
		})
	}
	target, err := inner.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":               spec.SessionName,
			"alias":                      "mayor",
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "mayor",
			namedSessionModeMetadata:     spec.Mode,
		},
	})
	if err != nil {
		t.Fatalf("Create(canonical): %v", err)
	}

	store := &listQueryCaptureStore{Store: inner}
	id, matched, err := resolveConfiguredNamedSessionID(cityPath, cfg, store, "mayor", namedSessionResolveOptions{})
	if err != nil {
		t.Fatalf("resolveConfiguredNamedSessionID: %v", err)
	}
	if !matched {
		t.Fatalf("matched = false, want true")
	}
	if id != target.ID {
		t.Fatalf("got %q, want canonical %q", id, target.ID)
	}
	if len(store.listCalls) == 0 {
		t.Fatalf("expected at least one List call")
	}
	if len(store.listCalls) != 1 {
		t.Fatalf("List calls = %d, want 1 canonical lookup", len(store.listCalls))
	}
	for i, q := range store.listCalls {
		if len(q.Metadata) == 0 {
			t.Fatalf("List call #%d has no metadata filter (would scan all beads): %+v", i, q)
		}
	}
}

func TestResolveConfiguredNamedSessionID_BoundedConflictListCalls(t *testing.T) {
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city", SessionTemplate: "{{.City}}--{{.Agent}}"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	spec, ok := findNamedSessionSpec(cfg, cityName, "mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(mayor) = false")
	}

	inner := beads.NewMemStore()
	_, err := inner.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": spec.SessionName,
			"template":     "other",
			"agent_name":   "other",
		},
	})
	if err != nil {
		t.Fatalf("Create(conflict): %v", err)
	}

	store := &listQueryCaptureStore{Store: inner}
	_, matched, err := resolveConfiguredNamedSessionID(cityPath, cfg, store, "mayor", namedSessionResolveOptions{})
	if err == nil {
		t.Fatal("resolveConfiguredNamedSessionID succeeded, want conflict")
	}
	if !matched {
		t.Fatalf("matched = false, want true")
	}
	if !errors.Is(err, errNamedSessionConflict) {
		t.Fatalf("error = %v, want errNamedSessionConflict", err)
	}
	if len(store.listCalls) == 0 {
		t.Fatalf("expected at least one List call")
	}
	if len(store.listCalls) > 4 {
		t.Fatalf("List calls = %d, want bounded small constant without duplicate session_name lookup", len(store.listCalls))
	}
	for i, q := range store.listCalls {
		if len(q.Metadata) == 0 {
			t.Fatalf("List call #%d has no metadata filter (would scan all beads): %+v", i, q)
		}
	}
}

func TestResolveSessionID_BeadID(t *testing.T) {
	store := beads.NewMemStore()
	// Create a real session bead so the direct lookup succeeds.
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
	})

	id, err := resolveSessionID(store, b.ID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != b.ID {
		t.Errorf("got %q, want %q", id, b.ID)
	}
}

func TestResolveSessionID_Alias(t *testing.T) {
	store := beads.NewMemStore()
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias": "overseer",
		},
	})

	id, err := resolveSessionID(store, "overseer")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != b.ID {
		t.Errorf("got %q, want %q", id, b.ID)
	}
}

func TestResolveSessionID_QualifiedAlias(t *testing.T) {
	store := beads.NewMemStore()
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias": "myrig/witness",
		},
	})

	id, err := resolveSessionID(store, "myrig/witness")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != b.ID {
		t.Errorf("got %q, want %q", id, b.ID)
	}
}

func TestResolveSessionID_QualifiedAliasBasename(t *testing.T) {
	store := beads.NewMemStore()
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias": "myrig/witness",
		},
	})

	id, err := resolveSessionIDWithConfig(t.TempDir(), nil, store, "witness")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != b.ID {
		t.Errorf("got %q, want %q", id, b.ID)
	}
}

func TestResolveSessionIDWithConfig_UsesTargetedConfiguredNamedLookup(t *testing.T) {
	// The configured-named-session lookup must stay bounded so wake/dispatch
	// don't fan out under reconciler load. Pre-collapse this issued four
	// metadata-field List calls per resolution; the fix for ga-pa57 folded
	// them into one label-scoped scan with in-process filtering. The
	// assertion has been relaxed from "no broad scan" to "≤2 List calls"
	// because the fan-out budget — not the query shape — is what mattered.
	store := &countingSessionListStore{MemStore: beads.NewMemStore()}
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	cityPath := t.TempDir()
	sessionName := config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, "mayor")
	b, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":               sessionName,
			"alias":                      "mayor",
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "mayor",
			namedSessionModeMetadata:     "on_demand",
		},
	})
	if err != nil {
		t.Fatalf("Create(canonical): %v", err)
	}

	startCalls := store.calls
	id, err := resolveSessionIDWithConfig(cityPath, cfg, store, "mayor")
	if err != nil {
		t.Fatalf("resolveSessionIDWithConfig(mayor): %v", err)
	}
	if id != b.ID {
		t.Fatalf("got %q, want %q", id, b.ID)
	}
	if delta := store.calls - startCalls; delta > 2 {
		t.Fatalf("resolveSessionIDWithConfig issued %d List calls, want ≤2 (regression risk for ga-pa57 contention)", delta)
	}
}

type countingSessionListStore struct {
	*beads.MemStore
	calls int
}

func (s *countingSessionListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.calls++
	return s.MemStore.List(query)
}

func TestResolveSessionID_DoesNotResolveHistoricalAlias(t *testing.T) {
	store := beads.NewMemStore()
	_, _ = store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor",
		},
	})

	_, err := resolveSessionID(store, "mayor")
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("resolveSessionID(historical alias) = %v, want ErrSessionNotFound", err)
	}
}

func TestResolveSessionID_DoesNotResolveTemplateName(t *testing.T) {
	store := beads.NewMemStore()
	_, _ = store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession, "template:myrig/worker"},
		Metadata: map[string]string{
			"template": "myrig/worker",
		},
	})

	_, err := resolveSessionID(store, "worker")
	if err == nil {
		t.Fatal("expected template name to stay unresolved")
	}
	if !strings.Contains(err.Error(), "session not found") {
		t.Fatalf("unexpected error for template lookup: %v", err)
	}
}

func TestResolveSessionID_Ambiguous(t *testing.T) {
	store := beads.NewMemStore()
	_, _ = store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias": "worker",
		},
	})
	_, _ = store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias": "worker",
		},
	})

	_, err := resolveSessionID(store, "worker")
	if err == nil {
		t.Fatal("expected ambiguity error")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error should mention ambiguous, got: %v", err)
	}
}

func TestResolveSessionID_NotFound(t *testing.T) {
	store := beads.NewMemStore()
	_, err := resolveSessionID(store, "nonexistent")
	if err == nil {
		t.Fatal("expected not found error")
	}
	if !strings.Contains(err.Error(), "session not found") {
		t.Errorf("error should mention not found, got: %v", err)
	}
}

func TestResolveSessionID_SkipsClosedBeads(t *testing.T) {
	store := beads.NewMemStore()
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"template": "worker",
		},
	})
	_ = store.Close(b.ID)

	_, err := resolveSessionID(store, "worker")
	if err == nil {
		t.Fatal("expected not found for closed session")
	}
}

func TestResolveSessionIDAllowClosed_ResolvesClosedNamedSession(t *testing.T) {
	store := beads.NewMemStore()
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "sky",
		},
	})
	_ = store.Close(b.ID)

	id, err := resolveSessionIDAllowClosed(store, "sky")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != b.ID {
		t.Fatalf("got %q, want %q", id, b.ID)
	}
}

func TestResolveSessionIDAllowClosed_DoesNotResolveClosedHistoricalAlias(t *testing.T) {
	store := beads.NewMemStore()
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor",
		},
	})
	_ = store.Close(b.ID)

	_, err := resolveSessionIDAllowClosed(store, "mayor")
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("resolveSessionIDAllowClosed(historical alias) = %v, want ErrSessionNotFound", err)
	}
}

func TestResolveSessionIDWithConfig_ResolvesExistingSessionName(t *testing.T) {
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "mayor", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	sessionName := config.NamedSessionRuntimeName(cfg.Workspace.Name, cfg.Workspace, "mayor")
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":              sessionName,
			"configured_named_session":  "true",
			"configured_named_identity": "mayor",
			"configured_named_mode":     "on_demand",
		},
	})

	id, err := resolveSessionIDWithConfig(filepath.Join(t.TempDir(), "city"), cfg, store, sessionName)
	if err != nil {
		t.Fatalf("resolveSessionIDWithConfig(reserved session_name): %v", err)
	}
	if id != b.ID {
		t.Fatalf("got %q, want %q", id, b.ID)
	}
}

func TestResolveSessionIDWithConfig_ResolvesQualifiedNamedAlias(t *testing.T) {
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "witness", Dir: "demo"}},
		NamedSessions: []config.NamedSession{{
			Template: "witness",
			Dir:      "demo",
		}},
	}
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":                     "demo/witness",
			"configured_named_session":  "true",
			"configured_named_identity": "demo/witness",
			"configured_named_mode":     "on_demand",
		},
	})

	id, err := resolveSessionIDWithConfig(filepath.Join(t.TempDir(), "city"), cfg, store, "demo/witness")
	if err != nil {
		t.Fatalf("resolveSessionIDWithConfig(qualified alias): %v", err)
	}
	if id != b.ID {
		t.Fatalf("got %q, want %q", id, b.ID)
	}
}

func TestResolveSessionIDAllowClosedWithConfig_DoesNotResolveClosedReservedAlias(t *testing.T) {
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "mayor", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":                     "mayor",
			"configured_named_session":  "true",
			"configured_named_identity": "mayor",
			"configured_named_mode":     "on_demand",
		},
	})
	_ = store.Close(b.ID)

	_, err := resolveSessionIDAllowClosedWithConfig(filepath.Join(t.TempDir(), "city"), cfg, store, "mayor")
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("resolveSessionIDAllowClosedWithConfig(closed alias) error = %v, want session not found", err)
	}
}

func TestResolveSessionIDWithConfig_ReservedNamedTargetConflictsWithLiveAlias(t *testing.T) {
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "mayor", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	_, _ = store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "s-gc-squatter",
			"alias":        "mayor",
		},
	})

	_, err := resolveSessionIDWithConfig(filepath.Join(t.TempDir(), "city"), cfg, store, "mayor")
	if err == nil || !strings.Contains(err.Error(), "configured named session conflict") {
		t.Fatalf("resolveSessionIDWithConfig(mayor) = %v, want configured named session conflict", err)
	}
}

func TestResolveSessionIDMaterializingNamed_UndefinedNameRejectsLiveEphemeralBackingShadow(t *testing.T) {
	maxOne := 1
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "woodhouse", MaxActiveSessions: &maxOne}},
		NamedSessions: []config.NamedSession{{
			Template: "woodhouse",
			Mode:     "on_demand",
		}},
	}
	shadow, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":   "woodhouse-ga-dl5gy",
			"template":       "woodhouse",
			"agent_name":     "woodhouse",
			"session_origin": "ephemeral",
			"pool_managed":   "true",
		},
	})
	if err != nil {
		t.Fatalf("Create(shadow): %v", err)
	}

	_, err = resolveSessionIDMaterializingNamed(filepath.Join(t.TempDir(), "city"), cfg, store, "woodhouse", io.Discard)
	if !errors.Is(err, errNamedSessionConflict) {
		t.Fatalf("resolveSessionIDMaterializingNamed(woodhouse) = %v, want errNamedSessionConflict", err)
	}
	all, err := session.ListAllSessionBeads(beads.SessionStore{Store: store}, beads.ListQuery{})
	if err != nil {
		t.Fatalf("ListAllSessionBeads: %v", err)
	}
	if len(all) != 1 || all[0].ID != shadow.ID {
		t.Fatalf("sessions = %+v, want only existing ephemeral shadow %s", all, shadow.ID)
	}
}

func TestResolveSessionIDMaterializingNamed_QualifiedAliasBasenameDoesNotStealNamedTarget(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{
			{Name: "mayor", StartCommand: "true"},
			{Name: "mayor", Dir: "ops", StartCommand: "true"},
		},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	ordinary, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "s-gc-ops-mayor",
			"alias":        "ops/mayor",
		},
	})

	id, err := resolveSessionIDMaterializingNamed(t.TempDir(), cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	if id == ordinary.ID {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor) returned qualified alias basename match %q; want canonical named session", id)
	}
	bead, err := store.Get(id)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	if bead.Metadata["alias"] != "mayor" {
		t.Fatalf("alias = %q, want mayor", bead.Metadata["alias"])
	}
	if bead.Metadata[namedSessionMetadataKey] != "true" {
		t.Fatalf("configured_named_session = %q, want true", bead.Metadata[namedSessionMetadataKey])
	}
}

func TestResolveSessionIDAllowClosedWithConfig_ReservedNamedTargetIgnoresClosedHistoricalBead(t *testing.T) {
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "mayor", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	b, _ := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor",
		},
	})
	_ = store.Close(b.ID)

	_, err := resolveSessionIDAllowClosedWithConfig(filepath.Join(t.TempDir(), "city"), cfg, store, "mayor")
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("resolveSessionIDAllowClosedWithConfig(mayor) error = %v, want session not found", err)
	}
}

func TestResolveSessionIDMaterializingNamed_MaterializesConfiguredNamedSession(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}

	id, err := resolveSessionIDMaterializingNamed(t.TempDir(), cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	bead, err := store.Get(id)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	if bead.Metadata["alias"] != "mayor" {
		t.Fatalf("alias = %q, want mayor", bead.Metadata["alias"])
	}
	if bead.Metadata[namedSessionMetadataKey] != "true" {
		t.Fatalf("configured_named_session = %q, want true", bead.Metadata[namedSessionMetadataKey])
	}
}

func TestResolveSessionIDMaterializingNamedIgnoresAgentTmuxAlias(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
			TmuxAlias:    "crew--{{.CityName}}",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}

	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	bead, err := store.Get(id)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	wantSessionName := config.NamedSessionRuntimeName(cityName, cfg.Workspace, "mayor")
	if got := bead.Metadata["session_name"]; got != wantSessionName {
		t.Fatalf("session_name = %q, want configured named runtime name %q", got, wantSessionName)
	}
	if got := bead.Metadata["session_name"]; got == "crew--test-city" {
		t.Fatalf("session_name = %q, want configured named sessions to ignore tmux_alias", got)
	}
}

// TestResolveSessionIDMaterializingNamed_BareNameResolvesV2BoundNamedSession
// guards against the regression reported in #800: after packs V2, imported
// named sessions carry a BindingName (e.g. "gastown.mayor"). Users who
// previously typed `gc session attach mayor` must still resolve to the
// binding-qualified identity so they don't have to type the full
// "gastown.mayor" form.
func TestResolveSessionIDMaterializingNamed_BareNameResolvesV2BoundNamedSession(t *testing.T) {
	store := beads.NewMemStore()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			BindingName:  "gastown",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template:    "mayor",
			BindingName: "gastown",
		}},
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	spec, ok := findNamedSessionSpec(cfg, cityName, "gastown.mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(gastown.mayor) = false")
	}
	existing, err := store.Create(beads.Bead{
		Title:  "gastown.mayor",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":               spec.SessionName,
			"template":                   "gastown.mayor",
			"agent_name":                 "gastown.mayor",
			"state":                      "asleep",
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "gastown.mayor",
			namedSessionModeMetadata:     spec.Mode,
		},
	})
	if err != nil {
		t.Fatalf("store.Create(): %v", err)
	}

	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	if id != existing.ID {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor) = %q, want %q", id, existing.ID)
	}
}

// TestResolveSessionIDMaterializingNamed_FullyQualifiedStillResolvesV2BoundNamedSession
// confirms that the qualified form keeps working alongside the bare-name
// convenience path.
func TestResolveSessionIDMaterializingNamed_FullyQualifiedStillResolvesV2BoundNamedSession(t *testing.T) {
	store := beads.NewMemStore()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			BindingName:  "gastown",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template:    "mayor",
			BindingName: "gastown",
		}},
	}
	cityName := config.EffectiveCityName(cfg, filepath.Base(cityPath))
	spec, ok := findNamedSessionSpec(cfg, cityName, "gastown.mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(gastown.mayor) = false")
	}
	existing, err := store.Create(beads.Bead{
		Title:  "gastown.mayor",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":               spec.SessionName,
			"template":                   "gastown.mayor",
			"agent_name":                 "gastown.mayor",
			"state":                      "asleep",
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "gastown.mayor",
			namedSessionModeMetadata:     spec.Mode,
		},
	})
	if err != nil {
		t.Fatalf("store.Create(): %v", err)
	}

	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "gastown.mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(gastown.mayor): %v", err)
	}
	if id != existing.ID {
		t.Fatalf("resolveSessionIDMaterializingNamed(gastown.mayor) = %q, want %q", id, existing.ID)
	}
}

func TestResolveSessionIDMaterializingNamed_AdoptsCanonicalRuntimeSessionNameBead(t *testing.T) {
	store := beads.NewMemStore()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	spec, ok := findNamedSessionSpec(cfg, config.EffectiveCityName(cfg, filepath.Base(cityPath)), "mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(mayor) = false")
	}
	sessionName := spec.SessionName
	bead, err := store.Create(beads.Bead{
		Title:  "mayor",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": sessionName,
			"template":     "mayor",
			"agent_name":   "mayor",
			"state":        "asleep",
		},
	})
	if err != nil {
		t.Fatalf("store.Create(): %v", err)
	}

	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	if id != bead.ID {
		t.Fatalf("resolved ID = %q, want adopted bead %q", id, bead.ID)
	}
}

func TestResolveConfiguredNamedSessionID_AdoptsCanonicalRuntimeSessionNameBeadWithoutIdentityMetadata(t *testing.T) {
	store := beads.NewMemStore()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	spec, ok := findNamedSessionSpec(cfg, config.EffectiveCityName(cfg, filepath.Base(cityPath)), "mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(mayor) = false")
	}
	bead, err := store.Create(beads.Bead{
		Title:  "mayor",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": spec.SessionName,
			"template":     "mayor",
			"agent_name":   "mayor",
			"state":        "asleep",
		},
	})
	if err != nil {
		t.Fatalf("store.Create(): %v", err)
	}

	id, matched, err := resolveConfiguredNamedSessionID(cityPath, cfg, store, "mayor", namedSessionResolveOptions{})
	if err != nil {
		t.Fatalf("resolveConfiguredNamedSessionID(mayor): %v", err)
	}
	if !matched {
		t.Fatalf("matched = false, want true")
	}
	if id != bead.ID {
		t.Fatalf("resolved ID = %q, want adopted bead %q", id, bead.ID)
	}
}

func TestResolveSessionIDMaterializingNamed_DoesNotAdoptOrdinaryPoolSessionForSameTemplate(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "claude",
			Dir:               "gascity",
			StartCommand:      "true",
			MaxActiveSessions: intPtr(3),
		}},
		NamedSessions: []config.NamedSession{{
			Template: "claude",
			Dir:      "gascity",
			Mode:     "on_demand",
		}},
	}
	ordinary, err := store.Create(beads.Bead{
		Title:  "ordinary-pool-worker",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "claude-mc-ordinary",
			"template":     "gascity/claude",
			"agent_name":   "gascity/claude",
			"state":        "asleep",
		},
	})
	if err != nil {
		t.Fatalf("store.Create(): %v", err)
	}

	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "gascity/claude", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(gascity/claude): %v", err)
	}
	if id == ordinary.ID {
		t.Fatalf("resolveSessionIDMaterializingNamed(gascity/claude) adopted ordinary pool worker %q", ordinary.ID)
	}

	named, err := store.Get(id)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	if got := named.Metadata[namedSessionMetadataKey]; got != "true" {
		t.Fatalf("configured_named_session = %q, want true", got)
	}
	if got := named.Metadata["alias"]; got != "gascity/claude" {
		t.Fatalf("alias = %q, want gascity/claude", got)
	}

	preserved, err := store.Get(ordinary.ID)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", ordinary.ID, err)
	}
	if preserved.Status != "open" {
		t.Fatalf("ordinary pool worker status = %q, want open", preserved.Status)
	}
	if got := preserved.Metadata[namedSessionMetadataKey]; got != "" {
		t.Fatalf("ordinary pool worker configured_named_session = %q, want empty", got)
	}
}

func TestResolveSessionIDMaterializingNamed_RuntimeSessionNameWrongTemplateConflicts(t *testing.T) {
	store := beads.NewMemStore()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	spec, ok := findNamedSessionSpec(cfg, config.EffectiveCityName(cfg, filepath.Base(cityPath)), "mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(mayor) = false")
	}
	sessionName := spec.SessionName
	other, err := store.Create(beads.Bead{
		Title:  "other",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": sessionName,
			"template":     "other",
			"agent_name":   "other",
			"state":        "asleep",
		},
	})
	if err != nil {
		t.Fatalf("store.Create(): %v", err)
	}
	snapshot, err := loadSessionBeadSnapshot(store)
	if err != nil {
		t.Fatalf("loadSessionBeadSnapshot(): %v", err)
	}
	if info, conflict := findNamedSessionConflictInfo(snapshot, spec); !conflict {
		t.Fatalf("findNamedSessionConflictInfo() = false, want conflict; snapshot=%#v", snapshot.OpenInfos())
	} else if info.Template != "other" {
		t.Fatalf("findNamedSessionConflictInfo() info template = %q, want other", info.Template)
	}

	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "mayor", nil)
	if err == nil || !strings.Contains(err.Error(), "conflicts with configured named session") {
		t.Fatalf(
			"resolveSessionIDMaterializingNamed(mayor) = id %q err %v, want configured named session conflict (wrong bead %q)",
			id,
			err,
			other.ID,
		)
	}
	// ga-lm5coj: the conflict is a name squat, and every by-name verb refuses on
	// it — kill included. The error must name the verb that clears it, and that
	// verb must be able to address the squatter by its bead ID.
	if !errors.Is(err, errNamedSessionConflict) {
		t.Fatalf("err = %v, want errNamedSessionConflict in the chain", err)
	}
	if want := "gc session close " + other.ID; !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %q, want the remedy %q", err, want)
	}
	if got, err := resolveSessionIDWithConfig(cityPath, cfg, store, other.ID); err != nil || got != other.ID {
		t.Fatalf("resolve squatter by bead ID = %q, %v; want %q (the remedy must be addressable)", got, err, other.ID)
	}
}

func TestResolveSessionIDWithConfig_ConflictAdviceFollowsTheConflictShape(t *testing.T) {
	// ga-lm5coj review: close stops the runtime, ends the bead and releases its
	// work. The conflict error may recommend it only for a squat: a bead that
	// records a template or agent other than this seat's. A pool session the
	// reconciler adopts, or a bead that could be the seat's own unstamped
	// session (ga-1ycmli), must never be pointed at close.
	cityPath := filepath.Join(t.TempDir(), "city")
	cfg := &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "mayor", StartCommand: "true", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "mayor"}},
	}
	spec, ok := findNamedSessionSpec(cfg, config.EffectiveCityName(cfg, filepath.Base(cityPath)), "mayor")
	if !ok {
		t.Fatal("findNamedSessionSpec(mayor) = false")
	}
	for _, tc := range []struct {
		name      string
		metadata  map[string]string
		wantClose bool
		want      string
	}{
		{"runtime name, other template", map[string]string{"session_name": spec.SessionName, "template": "other", "agent_name": "other", "state": "asleep"}, true, `template="other"`},
		{"alias, other template", map[string]string{"session_name": "s-rogue", "alias": "mayor", "template": "other", "state": "active"}, true, "name squat"},
		{"alias, no template", map[string]string{"session_name": "s-bare", "alias": "mayor", "state": "active"}, false, "gc session show"},
		{"runtime name, no template", map[string]string{"session_name": spec.SessionName, "state": "asleep"}, false, "gc session show"},
		{"pool session the reconciler adopts", map[string]string{"session_name": "mayor-ga-x1", "template": "mayor", "agent_name": "mayor", "session_origin": "ephemeral", "pool_managed": "true", "state": "active"}, false, "reconciler adopts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := beads.NewMemStore()
			b, err := store.Create(beads.Bead{Type: session.BeadType, Labels: []string{session.LabelSession}, Metadata: tc.metadata})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			_, err = resolveSessionIDWithConfig(cityPath, cfg, store, "mayor")
			if !errors.Is(err, errNamedSessionConflict) {
				t.Fatalf("err = %v, want errNamedSessionConflict", err)
			}
			msg := err.Error()
			if got := strings.Contains(msg, "a name squat"); got != tc.wantClose {
				t.Fatalf("calls it a squat = %v, want %v: %q", got, tc.wantClose, msg)
			}
			// Every kind but the adoptable pool session names the remedy, at
			// least conditionally, so no conflict leaves the seat with no way
			// out (the ga-lm5coj deadlock).
			if got, want := strings.Contains(msg, "gc session close "+b.ID), tc.want != "reconciler adopts"; got != want {
				t.Fatalf("names the close remedy = %v, want %v: %q", got, want, msg)
			}
			if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "state=") || !strings.Contains(msg, "pool_managed=") {
				t.Fatalf("err = %q, want %q and the bead's state/template/pool_managed", msg, tc.want)
			}
		})
	}
}

func TestResolveSessionIDWithConfig_ConflictUnderALegacyTemplateSpellingIsNotASquat(t *testing.T) {
	// #127 review round 2: the runtime treats a pre-binding template spelling
	// ("qcore/archer") as the bound agent ("qcore/cherub-law.archer"), so a
	// seat's own unstamped bead carrying it must not be called a squat. The
	// same holds for a bead whose agent_name is the seat's identity.
	cityPath := filepath.Join(t.TempDir(), "city")
	cfg := &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "archer", Dir: "qcore", BindingName: "cherub-law", StartCommand: "true", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{Name: "archer", Template: "cherub-law.archer", Dir: "qcore"}},
	}
	for _, md := range []map[string]string{
		{"session_name": "s-legacy", "alias": "qcore/archer", "template": "qcore/archer", "state": "active"},
		{"session_name": "s-named", "alias": "qcore/archer", "template": "qcore/drifted", "agent_name": "qcore/archer", "state": "active"},
	} {
		store := beads.NewMemStore()
		b, err := store.Create(beads.Bead{Type: session.BeadType, Labels: []string{session.LabelSession}, Metadata: md})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, err = resolveSessionIDWithConfig(cityPath, cfg, store, "qcore/archer")
		if !errors.Is(err, errNamedSessionConflict) {
			t.Fatalf("%v: err = %v, want errNamedSessionConflict", md, err)
		}
		if strings.Contains(err.Error(), "a name squat") || !strings.Contains(err.Error(), "gc session show "+b.ID) {
			t.Fatalf("%v: err = %q, want the check-first advice, not a squat", md, err)
		}
	}
}

func TestResolveSessionIDWithConfig_LegacyTemplateSpellingIsNotASquatWhenTheSeatNameDiffers(t *testing.T) {
	// #127 round-3 review: the case above is vetoed by the plain identity
	// match (the seat is qcore/archer, and so is the legacy template). Here
	// the seat is qcore/lead, so ONLY the template equivalence
	// (findAgentByTemplate's legacy form: qcore/archer is the bound
	// qcore/cherub-law.archer) can tell that this bead is the seat's own.
	cityPath := filepath.Join(t.TempDir(), "city")
	cfg := &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "archer", Dir: "qcore", BindingName: "cherub-law", StartCommand: "true", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{Name: "lead", Template: "cherub-law.archer", Dir: "qcore"}},
	}
	store := beads.NewMemStore()
	b, err := store.Create(beads.Bead{Type: session.BeadType, Labels: []string{session.LabelSession}, Metadata: map[string]string{
		"session_name": "s-lead-legacy", "alias": "qcore/lead", "template": "qcore/archer", "state": "active",
	}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, err = resolveSessionIDWithConfig(cityPath, cfg, store, "qcore/lead")
	if !errors.Is(err, errNamedSessionConflict) {
		t.Fatalf("err = %v, want errNamedSessionConflict", err)
	}
	if strings.Contains(err.Error(), "a name squat") || !strings.Contains(err.Error(), "gc session show "+b.ID) {
		t.Fatalf("err = %q, want the check-first advice, not a squat", err)
	}
}

func TestResolveSessionIDWithConfig_ConfigNameNotFoundNamesTheSessionIdentity(t *testing.T) {
	// ga-lm5coj: a session is addressed by its named-session identity, never by
	// its agent config name — the session surface deliberately does not resolve
	// template names (#666). The refusal must say which name is wanted.
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "cherub-law.archer", Dir: "qcore", StartCommand: "true"}},
		NamedSessions: []config.NamedSession{
			{Name: "archer", Template: "cherub-law.archer", Dir: "qcore"},
		},
	}
	_, err := resolveSessionIDWithConfig(t.TempDir(), cfg, store, "qcore/cherub-law.archer")
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound (config names stay unresolved)", err)
	}
	if !strings.Contains(err.Error(), `"qcore/archer"`) {
		t.Fatalf("err = %q, want it to name the session identity qcore/archer", err)
	}

	// Review 2026-09-23: a target that IS a configured named-session identity
	// (not materialized) must not be pointed at a sibling on the same template.
	shared := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker", StartCommand: "true"}},
		NamedSessions: []config.NamedSession{
			{Template: "worker"},
			{Name: "w2", Template: "worker"},
		},
	}
	_, err = resolveSessionIDWithConfig(t.TempDir(), shared, store, "worker")
	if err == nil || strings.Contains(err.Error(), "agent config name") {
		t.Fatalf("err = %v, want no config-name hint for a configured named-session identity", err)
	}

	_, err = resolveSessionIDWithConfig(t.TempDir(), cfg, store, "qcore/nobody")
	if !errors.Is(err, session.ErrSessionNotFound) || strings.Contains(err.Error(), "named session is") {
		t.Fatalf("err = %v, want a plain not-found for a name that is no config name", err)
	}
}

func TestResolveSessionIDMaterializingNamed_RecreatesClosedConfiguredNamedSession(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	city := t.TempDir()
	mgr := session.NewManagerWithOptions(beadstest.Sessions(store), runtime.NewFake(), session.WithCityPath(city))
	info, err := mgr.CreateSession(
		context.Background(), session.CreateOptions{Alias: "mayor", ExplicitName: config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, "mayor"), Template: "mayor", Title: "Mayor", Command: "true", WorkDir: t.TempDir(), Provider: "shell", Transport: "", Env: nil, Resume: session.ProviderResume{}, Hints: runtime.Config{}, ExtraMeta: map[string]string{
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "mayor",
			namedSessionModeMetadata:     "on_demand",
		}})
	if err != nil {
		t.Fatalf("CreateSessionAliasedNamedWithTransportAndMetadata: %v", err)
	}
	if err := mgr.Close(context.Background(), testOperatorIn(t, city), info.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	id, err := resolveSessionIDMaterializingNamed(t.TempDir(), cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	// Explicit gc session close retires the canonical identifiers first.
	// Materialization should therefore mint a fresh canonical bead instead
	// of reviving the deliberately retired runtime identity.
	if id == info.ID {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor) = %q, want fresh bead after explicit close", id)
	}
	bead, err := store.Get(id)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	if got := bead.Metadata[namedSessionIdentityMetadata]; got != "mayor" {
		t.Fatalf("configured_named_identity = %q, want mayor", got)
	}
	if bead.Status != "open" {
		t.Fatalf("status = %q, want open", bead.Status)
	}
}

func TestResolveSessionIDMaterializingNamed_UsesQualifiedNamedTarget(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "witness",
			Dir:          "demo",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "witness",
			Dir:      "demo",
		}},
	}

	id, err := resolveSessionIDMaterializingNamed(t.TempDir(), cfg, store, "demo/witness", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(demo/witness): %v", err)
	}
	bead, err := store.Get(id)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	if bead.Metadata["alias"] != "demo/witness" {
		t.Fatalf("alias = %q, want demo/witness", bead.Metadata["alias"])
	}
}

func TestResolveSessionIDMaterializingNamed_PrefersReopenableCanonicalClosedBead(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	cityPath := t.TempDir()

	retired, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "mayor",
			namedSessionModeMetadata:     "on_demand",
		},
	})
	if err != nil {
		t.Fatalf("Create(retired): %v", err)
	}
	if err := store.Close(retired.ID); err != nil {
		t.Fatalf("Close(retired): %v", err)
	}

	sessionName := config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, "mayor")
	canonical, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":               sessionName,
			"alias":                      "mayor",
			"close_reason":               "suspended",
			"closed_at":                  "2026-04-04T10:00:00Z",
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "mayor",
			namedSessionModeMetadata:     "on_demand",
		},
	})
	if err != nil {
		t.Fatalf("Create(canonical): %v", err)
	}
	if err := store.Close(canonical.ID); err != nil {
		t.Fatalf("Close(canonical): %v", err)
	}

	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	if id != canonical.ID {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor) = %q, want canonical %q", id, canonical.ID)
	}

	reopened, err := store.Get(canonical.ID)
	if err != nil {
		t.Fatalf("Get(%s): %v", canonical.ID, err)
	}
	if reopened.Status != "open" {
		t.Fatalf("status = %q, want open", reopened.Status)
	}
	if reopened.Metadata["close_reason"] != "" {
		t.Fatalf("close_reason = %q, want empty", reopened.Metadata["close_reason"])
	}
}

func TestResolveSessionIDMaterializingNamed_RejectsTemplatePrefixOnSessionSurface(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	cityPath := t.TempDir()

	canonicalID, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed(mayor): %v", err)
	}
	_, err = resolveSessionIDMaterializingNamed(cityPath, cfg, store, "template:mayor", nil)
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("resolveSessionIDMaterializingNamed(template:mayor) = %v, want ErrSessionNotFound", err)
	}
	all, err := store.ListByLabel(session.LabelSession, 0)
	if err != nil {
		t.Fatalf("ListByLabel: %v", err)
	}
	if len(all) != 1 || all[0].ID != canonicalID {
		t.Fatalf("session beads after template: target = %#v, want only canonical %q", all, canonicalID)
	}
}

func TestResolveSessionIDMaterializingNamed_DoesNotResolveQualifiedTemplateSession(t *testing.T) {
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "claude",
			Dir:          "gascity",
			StartCommand: "true",
		}},
	}
	existing, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession, "template:gascity/claude"},
		Metadata: map[string]string{
			"template":             "gascity/claude",
			"session_name":         "s-gc-existing",
			"state":                "creating",
			"pending_create_claim": "true",
			"manual_session":       "true",
		},
	})
	if err != nil {
		t.Fatalf("create existing session: %v", err)
	}

	_, err = resolveSessionIDMaterializingNamed(t.TempDir(), cfg, store, "gascity/claude", nil)
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("resolveSessionIDMaterializingNamed(gascity/claude) = %v, want ErrSessionNotFound", err)
	}

	all, err := store.ListByLabel(session.LabelSession, 0)
	if err != nil {
		t.Fatalf("ListByLabel: %v", err)
	}
	if len(all) != 1 || all[0].ID != existing.ID {
		t.Fatalf("session beads = %#v, want existing session %q only", all, existing.ID)
	}
}

// Regression test for #423: passing nil stderr to the reopen path must not
// panic. The defensive guard in materializeSessionForTemplateWithOptions
// and reopenClosedConfiguredNamedSessionBead should normalise nil to
// io.Discard.
func TestResolveSessionIDMaterializingNamed_NilStderrDoesNotPanic(t *testing.T) {
	t.Setenv("GC_SESSION", "fake")

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "mayor",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "mayor",
		}},
	}
	cityPath := t.TempDir()

	sessionName := config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, "mayor")
	canonical, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":               sessionName,
			"alias":                      "mayor",
			"close_reason":               "suspended",
			"closed_at":                  "2026-04-04T10:00:00Z",
			namedSessionMetadataKey:      "true",
			namedSessionIdentityMetadata: "mayor",
			namedSessionModeMetadata:     "on_demand",
		},
	})
	if err != nil {
		t.Fatalf("Create(canonical): %v", err)
	}
	if err := store.Close(canonical.ID); err != nil {
		t.Fatalf("Close(canonical): %v", err)
	}

	// Exercise the reopen path — before #423 this would SIGSEGV.
	id, err := resolveSessionIDMaterializingNamed(cityPath, cfg, store, "mayor", nil)
	if err != nil {
		t.Fatalf("resolveSessionIDMaterializingNamed: %v", err)
	}
	if id != canonical.ID {
		t.Fatalf("got %q, want canonical %q", id, canonical.ID)
	}
}

// resolveSessionIDAllowClosed is session.ResolveSessionIDAllowClosed over a
// single store serving the sessions class.
func resolveSessionIDAllowClosed(store beads.Store, identifier string) (string, error) {
	return session.ResolveSessionIDAllowClosed(beadstest.Sessions(store), identifier)
}
