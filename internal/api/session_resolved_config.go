package api

import (
	"fmt"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

func resolvedSessionConfigForProvider(
	cityPath string,
	workspaceEnv map[string]string,
	programStatus runtime.ProgramStatusMode,
	alias, explicitName, template, title, transport string,
	metadata map[string]string,
	resolved *config.ResolvedProvider,
	command, workDir string,
	mcpServers []runtime.MCPServerConfig,
) (worker.ResolvedSessionConfig, error) {
	if resolved == nil {
		return worker.ResolvedSessionConfig{}, fmt.Errorf("%w: resolved provider is required", worker.ErrHandleConfig)
	}
	if transport == "acp" {
		var err error
		metadata, err = session.WithStoredMCPMetadata(
			metadata,
			firstNonEmptyString(metadata[session.MCPIdentityMetadataKey], metadata["agent_name"]),
			mcpServers,
		)
		if err != nil {
			return worker.ResolvedSessionConfig{}, err
		}
	}
	// Stamp the resolved family the way named create does, so the manager
	// derives GC_PROVIDER from it. The overlay clones and never writes the
	// caller's map.
	stamp := map[string]string{}
	if family := apiResolvedProviderFamilyMetadata(resolved); family != "" {
		stamp["provider_kind"] = family
	}
	if resolved.BuiltinAncestor != "" && resolved.BuiltinAncestor != resolved.Name {
		stamp["builtin_ancestor"] = resolved.BuiltinAncestor
	}
	metadata = withClientMetadata(metadata, stamp)
	// Use the ACP-specific command when the session uses ACP transport,
	// falling back to the default command for tmux sessions.
	resolvedCommand := resolved.CommandString()
	if transport == "acp" {
		resolvedCommand = resolved.ACPCommandString()
	}
	command = firstNonEmptyString(command, resolvedCommand, resolved.Name)
	programStatusArm, providerEnv := sessionProgramStatus(programStatus, resolved, transport)
	sessionEnv, err := checkedCityAnchoredSessionEnv(cityPath, workspaceEnv, resolved, providerEnv)
	if err != nil {
		return worker.ResolvedSessionConfig{}, err
	}
	if model := config.LaunchModelFromCommand(command); model != "" {
		sessionEnv["GC_CONTEXT_LAUNCH_MODEL"] = model
	}
	return worker.NormalizeResolvedSessionConfig(worker.ResolvedSessionConfig{
		Alias:        alias,
		ExplicitName: explicitName,
		Template:     template,
		Title:        title,
		Transport:    transport,
		Metadata:     metadata,
		Runtime: worker.ResolvedRuntime{
			Command:    command,
			WorkDir:    workDir,
			Provider:   resolved.Name,
			SessionEnv: sessionEnv,
			Resume: session.ProviderResume{
				ResumeFlag:    resolved.ResumeFlag,
				ResumeStyle:   resolved.ResumeStyle,
				ResumeCommand: resolved.ResumeCommand,
				SessionIDFlag: resolved.SessionIDFlag,
			},
			Hints: withOperatorEnv(sessionCreateHints(resolved, sessionEnv, mcpServers, programStatusArm), workspaceEnv, resolved),
		},
	})
}
