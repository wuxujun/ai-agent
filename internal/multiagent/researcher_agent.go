package multiagent

import (
	"context"
	"fmt"

	"github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/policy"
	"github.com/wuxujun/ai-agent/internal/tools"
)

// ResearcherAgent executes ResearchSteps using local file-system tools.
// It contains no LLM — it is a pure tool executor that bridges the PlannerAgent's
// directives to the underlying tools package.
type ResearcherAgent struct{}

// ExecutorAgent is the tool-running role used by the reviewed four-role
// workflow. It shares the policy-enforced execution implementation with the
// legacy ResearcherAgent but has independent team identity and trace roles.
type ExecutorAgent struct{}

func (e *ExecutorAgent) Execute(ctx context.Context, workspace string, step ResearchStep) (*StepEvidence, error) {
	log := teamLogger(ctx)
	taskID := logger.TaskID(ctx)
	agentName := "Executor"
	activeTeam := teamConfigFromContext(ctx).Team
	if activeTeam.Executor.Name != "" {
		agentName = activeTeam.Executor.Name
	}
	log.Info("Execution step starting", "task_id", taskID, "step_id", step.ID, "action", step.Action, "desc", step.Description, "agent_name", agentName)
	return executeResearchStep(ctx, workspace, step, "ExecutorAgent")
}

// Research executes a single ResearchStep and returns gathered evidence.
// Errors inside individual tool calls are treated as non-fatal: the observation
// records the error and the caller can decide whether to continue.
func (r *ResearcherAgent) Research(ctx context.Context, workspace string, step ResearchStep) (*StepEvidence, error) {
	log := teamLogger(ctx)
	taskID := logger.TaskID(ctx)
	agentName := "Researcher"
	activeTeam := teamConfigFromContext(ctx).Team
	if activeTeam.Researcher.Name != "" {
		agentName = activeTeam.Researcher.Name
	}
	log.Info("Research step starting", "task_id", taskID, "step_id", step.ID, "action", step.Action, "desc", step.Description, "agent_name", agentName)
	return executeResearchStep(ctx, workspace, step, "ResearcherAgent")
}

func executeResearchStep(ctx context.Context, workspace string, step ResearchStep, roleName string) (*StepEvidence, error) {
	if step.Action == "use_skill" {
		return nil, fmt.Errorf("use_skill is not a research action")
	}
	log := teamLogger(ctx)
	taskID := logger.TaskID(ctx)
	// Validate workspace boundary before any operation.
	if err := policy.ValidateWorkspace(workspace); err != nil {
		return nil, fmt.Errorf("%s workspace policy: %w", roleName, err)
	}

	ev := &StepEvidence{
		StepID:   step.ID,
		StepDesc: step.Description,
		Action:   step.Action,
	}

	tool, ok := tools.Get(step.Action)
	if !ok {
		ev.Observation = fmt.Sprintf("unsupported action %q — skipping", step.Action)
		ev.Failed = true
		log.Info("Unsupported action", "task_id", taskID, "step_id", step.ID, "action", step.Action)
		return ev, nil
	}

	params := stepToParams(step)
	// Apply default for find_files if glob is empty
	if step.Action == "find_files" && params["pattern"] == "" {
		params["pattern"] = "*"
	}

	result, err := tool.Execute(ctx, workspace, params)
	if err != nil {
		ev.Observation = fmt.Sprintf("%s error: %v", step.Action, err)
		ev.Failed = true
		log.Info("Step tool error", "task_id", taskID, "step_id", step.ID, "action", step.Action, "error", err)
		return ev, nil // non-fatal
	}
	ev.Observation = result.Observation
	ev.Evidence = result.Evidence
	ev.TokenUsage = result.TokenUsage
	ev.FollowupURIs = append([]string(nil), result.FollowupURIs...)

	log.Info("Research step done", "task_id", taskID, "step_id", step.ID, "observation", ev.Observation, "evidence_count", len(ev.Evidence))
	return ev, nil
}

// stepToParams translates a ResearchStep's semantic fields into the generic
// parameter map expected by tools.Tool.Execute. Every possible key is populated;
// each tool reads only the keys it needs, so the superset mapping is safe.
func stepToParams(step ResearchStep) map[string]interface{} {
	if step.RepairedParameters != nil {
		params := make(map[string]interface{}, len(step.RepairedParameters))
		for name, value := range step.RepairedParameters {
			params[name] = value
		}
		return params
	}
	return map[string]interface{}{
		"pattern":   step.FileGlob,              // find_files
		"glob":      step.FileGlob,              // search_text filter
		"query":     step.SearchQuery,           // search_text / web_search
		"path":      step.FilePath,              // read_file / write_file / git_diff
		"content":   step.Content,               // write_file
		"command":   step.Command,               // execute_code
		"args":      step.Args,                  // execute_code
		"url":       step.URL,                   // http_fetch
		"prompt":    step.Prompt,                // analyze_image
		"uri":       firstNonEmptyStepURI(step), // wiki_graph / wiki_suggest
		"depth":     step.GraphDepth,            // wiki_graph
		"direction": step.GraphDirection,        // wiki_graph
		"limit":     step.SuggestLimit,          // wiki_suggest
	}
}

func firstNonEmptyStepURI(step ResearchStep) string {
	if step.SuggestURI != "" {
		return step.SuggestURI
	}
	return step.GraphURI
}
