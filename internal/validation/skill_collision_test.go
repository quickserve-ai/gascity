package validation

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

// writeAgentSkill creates a skill directory under baseSkillsDir with the
// given name and a minimal SKILL.md file. Returns the path to the
// agent's skills dir (mkdir -p'd) so tests can reuse it.
func writeAgentSkill(t *testing.T, baseSkillsDir, skillName string) {
	t.Helper()
	path := filepath.Join(baseSkillsDir, skillName)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
	if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("# "+skillName), 0o644); err != nil {
		t.Fatalf("WriteFile(SKILL.md): %v", err)
	}
}

// makeAgentSkillsDir returns <root>/<agentName>/skills after ensuring the
// directory exists.
func makeAgentSkillsDir(t *testing.T, root, agentName string) string {
	t.Helper()
	dir := filepath.Join(root, agentName, "skills")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	return dir
}

func TestValidateSkillCollisionsProviderFamily(t *testing.T) {
	claudeBase := "builtin:claude"
	wrapperBase := "provider:myclaude"
	customBase := ""
	providers := map[string]config.ProviderSpec{
		"myclaude": {Base: &claudeBase},
		"wrapper":  {Base: &wrapperBase},
		"custom":   {Base: &customBase, Command: "custom"},
	}
	for _, tc := range []struct {
		name              string
		agentProvider     string
		otherProvider     string
		workspaceProvider string
		wantCollision     bool
	}{
		{name: "wrapped claude", agentProvider: "myclaude", otherProvider: "myclaude", wantCollision: true},
		{name: "wrapper and builtin share sink", agentProvider: "myclaude", otherProvider: "claude", wantCollision: true},
		{name: "two hop workspace wrapper", workspaceProvider: "wrapper", wantCollision: true},
		{name: "custom without family", agentProvider: "custom", otherProvider: "custom"},
		{name: "unknown provider", agentProvider: "unknown", otherProvider: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			aSkills := makeAgentSkillsDir(t, root, "a")
			bSkills := makeAgentSkillsDir(t, root, "b")
			writeAgentSkill(t, aSkills, "notes")
			writeAgentSkill(t, bSkills, "notes")
			cfg := &config.City{
				Providers: providers,
				Workspace: config.Workspace{Provider: tc.workspaceProvider},
				Agents: []config.Agent{
					{Name: "a", Provider: tc.agentProvider, Scope: "city", SkillsDir: aSkills},
					{Name: "b", Provider: tc.otherProvider, Scope: "city", SkillsDir: bSkills},
				},
			}
			var want []SkillCollision
			if tc.wantCollision {
				want = []SkillCollision{{
					ScopeRoot:  "<city>",
					Vendor:     "claude",
					SkillName:  "notes",
					AgentNames: []string{"a", "b"},
				}}
			}
			if got := ValidateSkillCollisions(cfg); !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestValidateSkillCollisions(t *testing.T) {
	t.Run("no agents returns nil", func(t *testing.T) {
		if got := ValidateSkillCollisions(&config.City{}); got != nil {
			t.Fatalf("want nil, got %+v", got)
		}
	})

	t.Run("nil cfg returns nil", func(t *testing.T) {
		if got := ValidateSkillCollisions(nil); got != nil {
			t.Fatalf("want nil, got %+v", got)
		}
	})

	t.Run("single agent no collision", func(t *testing.T) {
		tmp := t.TempDir()
		skills := makeAgentSkillsDir(t, tmp, "mayor")
		writeAgentSkill(t, skills, "plan")

		cfg := &config.City{
			Agents: []config.Agent{{
				Name:      "mayor",
				Provider:  "claude",
				Scope:     "city",
				SkillsDir: skills,
			}},
		}
		if got := ValidateSkillCollisions(cfg); got != nil {
			t.Fatalf("want nil, got %+v", got)
		}
	})

	t.Run("same scope and vendor collide", func(t *testing.T) {
		tmp := t.TempDir()
		mayorSkills := makeAgentSkillsDir(t, tmp, "mayor")
		supervisorSkills := makeAgentSkillsDir(t, tmp, "supervisor")
		writeAgentSkill(t, mayorSkills, "plan")
		writeAgentSkill(t, supervisorSkills, "plan")

		cfg := &config.City{
			Agents: []config.Agent{
				{
					Name:      "mayor",
					Provider:  "claude",
					Scope:     "city",
					SkillsDir: mayorSkills,
				},
				{
					Name:      "supervisor",
					Provider:  "claude",
					Scope:     "city",
					SkillsDir: supervisorSkills,
				},
			},
		}
		got := ValidateSkillCollisions(cfg)
		want := []SkillCollision{{
			ScopeRoot:  "<city>",
			Vendor:     "claude",
			SkillName:  "plan",
			AgentNames: []string{"mayor", "supervisor"},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("pi agents at one scope root collide", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		writeAgentSkill(t, aSkills, "plan")
		writeAgentSkill(t, bSkills, "plan")

		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "a", Provider: "pi", Scope: "city", SkillsDir: aSkills},
				{Name: "b", Provider: "pi", Scope: "city", SkillsDir: bSkills},
			},
		}
		got := ValidateSkillCollisions(cfg)
		want := []SkillCollision{{
			ScopeRoot:  "<city>",
			Vendor:     "pi",
			SkillName:  "plan",
			AgentNames: []string{"a", "b"},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("codex and pi share a sink and collide", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		writeAgentSkill(t, aSkills, "plan")
		writeAgentSkill(t, bSkills, "plan")

		// codex and pi both materialize into .agents/skills, so the
		// gate must group them together even though the provider
		// names differ.
		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "a", Provider: "codex", Scope: "city", SkillsDir: aSkills},
				{Name: "b", Provider: "pi", Scope: "city", SkillsDir: bSkills},
			},
		}
		got := ValidateSkillCollisions(cfg)
		want := []SkillCollision{{
			ScopeRoot:  "<city>",
			Vendor:     "codex",
			SkillName:  "plan",
			AgentNames: []string{"a", "b"},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("different vendors do not collide", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		writeAgentSkill(t, aSkills, "plan")
		writeAgentSkill(t, bSkills, "plan")

		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "a", Provider: "claude", Scope: "city", SkillsDir: aSkills},
				{Name: "b", Provider: "codex", Scope: "city", SkillsDir: bSkills},
			},
		}
		if got := ValidateSkillCollisions(cfg); got != nil {
			t.Fatalf("want nil, got %+v", got)
		}
	})

	t.Run("different scopes do not collide", func(t *testing.T) {
		tmp := t.TempDir()
		citySkills := makeAgentSkillsDir(t, tmp, "city-agent")
		rigSkills := makeAgentSkillsDir(t, tmp, "rig-agent")
		writeAgentSkill(t, citySkills, "plan")
		writeAgentSkill(t, rigSkills, "plan")

		cfg := &config.City{
			Rigs: []config.Rig{{Name: "pit", Path: "/path/to/rig"}},
			Agents: []config.Agent{
				{Name: "city-agent", Provider: "claude", Scope: "city", SkillsDir: citySkills},
				{Name: "rig-agent", Provider: "claude", Scope: "rig", Dir: "pit", SkillsDir: rigSkills},
			},
		}
		if got := ValidateSkillCollisions(cfg); got != nil {
			t.Fatalf("want nil, got %+v", got)
		}
	})

	t.Run("three agents one colliding pair", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		cSkills := makeAgentSkillsDir(t, tmp, "c")
		writeAgentSkill(t, aSkills, "A")
		writeAgentSkill(t, bSkills, "A")
		writeAgentSkill(t, cSkills, "B")

		cfg := &config.City{
			Rigs: []config.Rig{{Name: "pit", Path: "/path/to/rig"}},
			Agents: []config.Agent{
				{Name: "a", Provider: "claude", Scope: "rig", Dir: "pit", SkillsDir: aSkills},
				{Name: "b", Provider: "claude", Scope: "rig", Dir: "pit", SkillsDir: bSkills},
				{Name: "c", Provider: "claude", Scope: "rig", Dir: "pit", SkillsDir: cSkills},
			},
		}
		got := ValidateSkillCollisions(cfg)
		want := []SkillCollision{{
			ScopeRoot:  "/path/to/rig",
			Vendor:     "claude",
			SkillName:  "A",
			AgentNames: []string{"pit/a", "pit/b"},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("agents without provider are skipped", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		writeAgentSkill(t, aSkills, "plan")
		writeAgentSkill(t, bSkills, "plan")

		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "a", Scope: "city", SkillsDir: aSkills},
				{Name: "b", Scope: "city", SkillsDir: bSkills},
			},
		}
		if got := ValidateSkillCollisions(cfg); got != nil {
			t.Fatalf("want nil (no provider → no sink → no collision), got %+v", got)
		}
	})

	t.Run("non-skill-sink provider is skipped", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		writeAgentSkill(t, aSkills, "plan")
		writeAgentSkill(t, bSkills, "plan")

		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "a", Provider: "copilot", Scope: "city", SkillsDir: aSkills},
				{Name: "b", Provider: "copilot", Scope: "city", SkillsDir: bSkills},
			},
		}
		if got := ValidateSkillCollisions(cfg); got != nil {
			t.Fatalf("want nil (copilot has no sink), got %+v", got)
		}
	})

	t.Run("empty scope treated as rig", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		writeAgentSkill(t, aSkills, "plan")
		writeAgentSkill(t, bSkills, "plan")

		cfg := &config.City{
			Rigs: []config.Rig{{Name: "pit", Path: "/path/to/rig"}},
			Agents: []config.Agent{
				{Name: "a", Provider: "claude", Dir: "pit", SkillsDir: aSkills},
				{Name: "b", Provider: "claude", Dir: "pit", SkillsDir: bSkills},
			},
		}
		got := ValidateSkillCollisions(cfg)
		want := []SkillCollision{{
			ScopeRoot:  "/path/to/rig",
			Vendor:     "claude",
			SkillName:  "plan",
			AgentNames: []string{"pit/a", "pit/b"},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("skills dir without SKILL.md is ignored", func(t *testing.T) {
		tmp := t.TempDir()
		aSkills := makeAgentSkillsDir(t, tmp, "a")
		bSkills := makeAgentSkillsDir(t, tmp, "b")
		// Agent a has a real skill.
		writeAgentSkill(t, aSkills, "plan")
		// Agent b has a directory named "plan" but no SKILL.md (not a skill).
		if err := os.MkdirAll(filepath.Join(bSkills, "plan"), 0o755); err != nil {
			t.Fatal(err)
		}

		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "a", Provider: "claude", Scope: "city", SkillsDir: aSkills},
				{Name: "b", Provider: "claude", Scope: "city", SkillsDir: bSkills},
			},
		}
		if got := ValidateSkillCollisions(cfg); got != nil {
			t.Fatalf("want nil (b's plan/ has no SKILL.md), got %+v", got)
		}
	})

	t.Run("agent SkillsDir missing from disk is a no-op", func(t *testing.T) {
		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "a", Provider: "claude", Scope: "city", SkillsDir: "/nonexistent"},
				{Name: "b", Provider: "claude", Scope: "city", SkillsDir: "/also-nonexistent"},
			},
		}
		if got := ValidateSkillCollisions(cfg); got != nil {
			t.Fatalf("want nil, got %+v", got)
		}
	})
}

// writeOptInSkill creates <skillsRoot>/opt-in/<name>/SKILL.md, an opt-in
// skill as a pack ships it.
func writeOptInSkill(t *testing.T, skillsRoot, name string) {
	t.Helper()
	writeAgentSkill(t, filepath.Join(skillsRoot, config.OptInSkillsDir), name)
}

// everyOptInAtScopeRoot places every agent's opt-ins in its scope-root
// sink, as stage 1 does for an agent whose work_dir is that root.
func everyOptInAtScopeRoot(*config.Agent) bool { return true }

func TestValidateSkillCollisionsOptInComparesSources(t *testing.T) {
	t.Run("two seats choosing the same opt-in skill share it", func(t *testing.T) {
		tmp := t.TempDir()
		fleetSkills := filepath.Join(tmp, "fleet", "skills")
		writeOptInSkill(t, fleetSkills, "login")

		cfg := &config.City{
			PackSkills: []config.DiscoveredSkillCatalog{{SourceDir: fleetSkills, BindingName: "fleet"}},
			Agents: []config.Agent{
				{Name: "mayor", Provider: "claude", Scope: "city", OptInSkills: []string{"fleet.login"}},
				{Name: "rotator", Provider: "claude", Scope: "city", OptInSkills: []string{"fleet.login"}},
			},
		}
		if got := ValidateSkillCollisionsWithOptIn(cfg, everyOptInAtScopeRoot); got != nil {
			t.Fatalf("want nil, got %+v", got)
		}
	})

	t.Run("an opt-in and another seat's agent-local skill of one name collide", func(t *testing.T) {
		tmp := t.TempDir()
		citySkills := filepath.Join(tmp, "city", "skills")
		writeOptInSkill(t, citySkills, "notes")
		supervisorSkills := makeAgentSkillsDir(t, tmp, "supervisor")
		writeAgentSkill(t, supervisorSkills, "notes")

		cfg := &config.City{
			PackSkillsDir: citySkills,
			Agents: []config.Agent{
				{Name: "mayor", Provider: "claude", Scope: "city", OptInSkills: []string{"notes"}},
				{Name: "supervisor", Provider: "claude", Scope: "city", SkillsDir: supervisorSkills},
			},
		}
		got := ValidateSkillCollisionsWithOptIn(cfg, everyOptInAtScopeRoot)
		want := []SkillCollision{{
			ScopeRoot:  "<city>",
			Vendor:     "claude",
			SkillName:  "notes",
			AgentNames: []string{"mayor", "supervisor"},
			OptIn:      true,
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("one opt-in name from two sources in one sink collides", func(t *testing.T) {
		tmp := t.TempDir()
		shared := filepath.Join(tmp, "shared-checkout")
		opsA := filepath.Join(tmp, "ops-a", "skills")
		opsB := filepath.Join(tmp, "ops-b", "skills")
		writeOptInSkill(t, opsA, "audit")
		writeOptInSkill(t, opsB, "audit")

		cfg := &config.City{
			Rigs: []config.Rig{{Name: "fe", Path: shared}, {Name: "be", Path: shared}},
			RigPackSkills: map[string][]config.DiscoveredSkillCatalog{
				"fe": {{SourceDir: opsA, BindingName: "ops"}},
				"be": {{SourceDir: opsB, BindingName: "ops"}},
			},
			Agents: []config.Agent{
				{Name: "polecat", Dir: "fe", Provider: "claude", OptInSkills: []string{"ops.audit"}},
				{Name: "refinery", Dir: "be", Provider: "claude", OptInSkills: []string{"ops.audit"}},
			},
		}
		got := ValidateSkillCollisionsWithOptIn(cfg, everyOptInAtScopeRoot)
		want := []SkillCollision{{
			ScopeRoot:  shared,
			Vendor:     "claude",
			SkillName:  "ops.audit",
			AgentNames: []string{"be/refinery", "fe/polecat"},
			OptIn:      true,
		}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestValidateSkillCollisionsOptInFollowsDelivery(t *testing.T) {
	tmp := t.TempDir()
	citySkills := filepath.Join(tmp, "city", "skills")
	writeOptInSkill(t, citySkills, "notes")
	supervisorSkills := makeAgentSkillsDir(t, tmp, "supervisor")
	writeAgentSkill(t, supervisorSkills, "notes")
	cfg := &config.City{
		PackSkillsDir: citySkills,
		Agents: []config.Agent{
			{Name: "katya", Provider: "claude", Scope: "city", WorkDir: ".gc/agents/katya", OptInSkills: []string{"notes"}},
			{Name: "supervisor", Provider: "claude", Scope: "city", SkillsDir: supervisorSkills},
		},
	}
	// katya's opt-in goes to her own work_dir, not the scope-root sink
	// supervisor's agent-local notes lives in: nothing collides there.
	notAtRoot := func(a *config.Agent) bool { return a.WorkDir == "" }
	if got := ValidateSkillCollisionsWithOptIn(cfg, notAtRoot); got != nil {
		t.Fatalf("an opt-in delivered outside the scope root collided there: %+v", got)
	}
	if got := ValidateSkillCollisions(cfg); got != nil {
		t.Fatalf("the agent-local-only validator counted an opt-in: %+v", got)
	}
	if got := ValidateSkillCollisionsWithOptIn(cfg, everyOptInAtScopeRoot); len(got) != 1 || got[0].SkillName != "notes" {
		t.Fatalf("an opt-in delivered at the scope root did not collide: %+v", got)
	}
}
