package multiagent

import (
	"context"
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/promptguard"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

// inspectPlanningMemories returns an invocation-local copy, preserving stored
// memories. Every planning path uses this before passing memories to the planner.
func (c *Coordinator) inspectPlanningMemories(ctx context.Context, task *types.Task) []types.Memory {
	if len(task.Memories) == 0 {
		return nil
	}
	sources := make([]promptguard.Source, len(task.Memories))
	for i, memory := range task.Memories {
		sources[i] = promptguard.Source{
			ID: fmt.Sprintf("memory_%d", i+1), Kind: "memory",
			Text: strings.Join([]string{memory.Goal, memory.KeyFindings, memory.FinalAnswer}, "\n"),
		}
	}
	// Always apply deterministic rules, including for custom detectors that
	// return no result on failure or omit their own deterministic checks.
	result := &promptguard.Result{Findings: promptguard.DeterministicFindings(sources)}
	var usage types.TokenUsage
	var err error
	if c.PromptInjectionDetector != nil {
		var detected *promptguard.Result
		detected, usage, err = c.PromptInjectionDetector.Detect(ctx, task, sources)
		if detected != nil {
			for _, finding := range detected.Findings {
				if _, quarantined := promptguard.Quarantined(result, finding.SourceID); !quarantined {
					result.Findings = append(result.Findings, finding)
				}
			}
		}
	}
	memories := make([]types.Memory, 0, len(task.Memories))
	for i, memory := range task.Memories {
		if _, quarantined := promptguard.Quarantined(result, sources[i].ID); !quarantined {
			memories = append(memories, memory)
		}
	}
	audit := promptguard.NewAuditTrace(task.StepCount, "historical_memory", len(sources), result, usage, err)
	audit.AgentRole = RolePlanner
	task.Trace = append(task.Trace, audit)
	task.StepCount++
	if c.Metrics != nil {
		c.Metrics.ObserveTokens(usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, "prompt_injection_detector")
	}
	return memories
}

func (c *Coordinator) inspectStepEvidence(ctx context.Context, task *types.Task, evidence *StepEvidence, failed bool) *types.StepTrace {
	if c.PromptInjectionDetector == nil || evidence == nil {
		return nil
	}
	tool, _ := tools.Get(evidence.Action)
	if !tools.IsExternalTool(evidence.Action) || (failed && !tools.IsMCPTool(tool)) {
		return nil
	}
	id := fmt.Sprintf("research:%s:%s", evidence.StepID, evidence.Action)
	sources := []promptguard.Source{{ID: id, Kind: evidence.Action, Text: promptguard.EvidenceText(evidence.Observation, evidence.Evidence)}}
	result, usage, err := c.PromptInjectionDetector.Detect(ctx, task, sources)
	if finding, quarantined := promptguard.Quarantined(result, id); quarantined {
		evidence.Observation = fmt.Sprintf("external content quarantined (%s)", finding.Category)
		if tools.IsMCPTool(tool) {
			evidence.Observation = promptguard.QuarantineMessage
		}
		evidence.Evidence = promptguard.QuarantineEvidence(evidence.Evidence)
	}
	if err != nil {
		log.Warn("Prompt injection model check failed; deterministic result retained", "task_id", task.ID, "error", err)
	}
	if c.Metrics != nil {
		c.Metrics.ObserveTokens(usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, "prompt_injection_detector")
	}
	audit := promptguard.NewAuditTrace(task.StepCount, "research_output", 1, result, usage, err)
	audit.AgentRole = RoleResearcher
	return &audit
}
