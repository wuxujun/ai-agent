package multiagent

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/wuxujun/ai-agent/internal/promptmanager"
	"gopkg.in/yaml.v3"
)

type PromptBootstrapSummary struct {
	Existing int
	Created  int
}

type TeamPromptBinding struct {
	Team     string                 `json:"team"`
	Role     string                 `json:"role"`
	Selector promptmanager.Selector `json:"selector"`
}

type TeamPromptDefinition struct {
	Seed     promptmanager.Seed
	Bindings []TeamPromptBinding
}

// Serialize tenant bootstrap writes within this process. Waiting respects
// cancellation and the API's bootstrap timeout.
var tenantPromptBootstrapGate = make(chan struct{}, 1)

// BootstrapTenantTeamPrompts creates copies only for the already-authorized
// teams supplied by the API. It never writes to their system prompt names.
func BootstrapTenantTeamPrompts(ctx context.Context, tenantID string, cfg *TeamsConfig) (PromptBootstrapSummary, error) {
	if strings.TrimSpace(tenantID) == "" {
		return PromptBootstrapSummary{}, fmt.Errorf("tenant prompt initialization requires a tenant")
	}
	if err := ctx.Err(); err != nil {
		return PromptBootstrapSummary{}, err
	}
	seeds, err := TeamPromptSeeds(cfg)
	if err != nil {
		return PromptBootstrapSummary{}, err
	}
	select {
	case tenantPromptBootstrapGate <- struct{}{}:
		defer func() { <-tenantPromptBootstrapGate }()
	case <-ctx.Done():
		return PromptBootstrapSummary{}, ctx.Err()
	}
	var summary PromptBootstrapSummary
	for _, seed := range seeds {
		_, created, err := promptmanager.GetManager().EnsureTenantTextPrompt(ctx, tenantID, seed)
		if err != nil {
			return summary, err
		}
		if created {
			summary.Created++
		} else {
			summary.Existing++
		}
	}
	return summary, nil
}

// LoadTeamsConfigStrict loads teams.yaml for startup synchronization. Unlike
// GetTeamsConfig, it returns parse and file errors instead of silently falling
// back to defaults.
func LoadTeamsConfigStrict() (*TeamsConfig, error) {
	paths := []string{"teams.yaml", "../teams.yaml", "../../teams.yaml"}
	var lastErr error
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			lastErr = err
			continue
		}
		var cfg TeamsConfig
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if len(cfg.Teams) == 0 {
			return nil, fmt.Errorf("%s defines no teams", path)
		}
		return &cfg, nil
	}
	return nil, fmt.Errorf("load teams.yaml: %w", lastErr)
}

// TeamPromptSeeds returns every explicitly named team prompt in deterministic
// order. Inline-only prompts stay local until prompt_name is configured.
func TeamPromptSeeds(cfg *TeamsConfig) ([]promptmanager.Seed, error) {
	definitions, err := TeamPromptDefinitions(cfg)
	if err != nil {
		return nil, err
	}
	seeds := make([]promptmanager.Seed, 0, len(definitions))
	for _, definition := range definitions {
		seeds = append(seeds, definition.Seed)
	}
	return seeds, nil
}

// TeamPromptDefinitions uses the same named prompts and selectors for
// initialization and the management catalog.
func TeamPromptDefinitions(cfg *TeamsConfig) ([]TeamPromptDefinition, error) {
	if cfg == nil {
		return nil, fmt.Errorf("teams config is nil")
	}
	teamNames := make([]string, 0, len(cfg.Teams))
	for name := range cfg.Teams {
		teamNames = append(teamNames, name)
	}
	sort.Strings(teamNames)

	byName := make(map[string]TeamPromptDefinition)
	for _, teamName := range teamNames {
		team := cfg.Teams[teamName]
		roles := []struct {
			name   string
			config AgentConfig
		}{
			{name: "planner", config: team.Planner},
			{name: "critic", config: team.Critic},
			{name: "executor", config: team.Executor},
			{name: "verifier", config: team.Verifier},
			{name: "researcher", config: team.Researcher},
			{name: "writer", config: team.Writer},
		}
		for _, role := range roles {
			if err := addPromptSeed(byName, teamName, role.name, role.config); err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(team.Verifier.DraftPromptName) != "" {
			if err := addPromptSeed(byName, teamName, "verifier-draft", draftAgentConfig(team.Verifier)); err != nil {
				return nil, err
			}
		}
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	definitions := make([]TeamPromptDefinition, 0, len(names))
	for _, name := range names {
		definitions = append(definitions, byName[name])
	}
	return definitions, nil
}

func addPromptSeed(byName map[string]TeamPromptDefinition, team, role string, agent AgentConfig) error {
	name := strings.TrimSpace(agent.PromptName)
	if name == "" {
		name = strings.TrimSpace(agent.LangfusePrompt)
	}
	if name == "" {
		return nil
	}
	location := team + "/" + role
	selector, err := agentPromptSelector(agent).Normalize()
	if err != nil {
		return fmt.Errorf("team prompt %s: %w", location, err)
	}
	candidate := promptmanager.Seed{
		Name: name, Content: strings.TrimSpace(agent.SystemPrompt), Selector: selector,
	}
	definition := byName[name]
	if definition.Seed.Name == "" {
		definition.Seed = candidate
	}
	if definition.Seed.Selector != candidate.Selector {
		return fmt.Errorf("Langfuse prompt %q uses conflicting selectors at %s", name, location)
	}
	switch {
	case definition.Seed.Content == "":
		definition.Seed.Content = candidate.Content
	case candidate.Content != "" && definition.Seed.Content != candidate.Content:
		return fmt.Errorf("Langfuse prompt %q uses conflicting local content at %s", name, location)
	}
	definition.Bindings = append(definition.Bindings, TeamPromptBinding{Team: team, Role: role, Selector: selector})
	byName[name] = definition
	return nil
}

func BootstrapTeamPrompts(ctx context.Context, cfg *TeamsConfig) (PromptBootstrapSummary, error) {
	seeds, err := TeamPromptSeeds(cfg)
	if err != nil {
		return PromptBootstrapSummary{}, err
	}
	var summary PromptBootstrapSummary
	for _, seed := range seeds {
		resolved, created, err := promptmanager.GetManager().EnsureTextPrompt(ctx, seed)
		if err != nil {
			return summary, fmt.Errorf("bootstrap prompt %q: %w", seed.Name, err)
		}
		if resolved.Version <= 0 {
			return summary, fmt.Errorf("bootstrap prompt %q returned invalid version %d", seed.Name, resolved.Version)
		}
		if created {
			summary.Created++
		} else {
			summary.Existing++
		}
	}
	return summary, nil
}
