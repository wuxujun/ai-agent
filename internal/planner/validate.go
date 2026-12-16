package planner

import (
	"errors"
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/skills"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

// Validator is the optional contract a tool can implement to participate in
// planner-side parameter validation. ValidateDecision dispatches to Validate
// whenever the underlying tool implements it; tools without Validate are
// passed through (the tool's own Execute remains the authoritative gate).
//
// Implementing this interface keeps validation in lock-step with the tool
// registry: registering a new tool with a Validate method makes its parameter
// checks immediately effective, no edits to validate.go required. This closes
// the previous gap where git_diff / http_fetch / web_search / use_skill all
// fell through validate.go's hardcoded switch and only failed at execute time.
type Validator interface {
	Validate(params map[string]any) error
}

type ToolArgumentValidationError struct {
	ActionIndex int
	Action      string
	Err         error
}

func (e *ToolArgumentValidationError) Error() string {
	return fmt.Sprintf("validation failed for action %s: %v", e.Action, e.Err)
}

func (e *ToolArgumentValidationError) Unwrap() error { return e.Err }

// An optional task supplies durable skill activation traces. Callers validating
// schema shape alone may omit it; runtime callers must supply their task.
func ValidateDecision(d *PlanDecision, tasks ...*types.Task) error {
	if d == nil {
		return errors.New("decision is required")
	}
	if len(tasks) > 0 && tasks[0] != nil && config.Get().Skill.EnforceAllowedTools {
		if err := validateSkillActions(d, tasks[0]); err != nil {
			return err
		}
	}
	if len(d.Actions) == 0 {
		return errors.New("decision must contain at least one action")
	}

	for i, ac := range d.Actions {
		// "none" is the sentinel stop action and is never a registered tool.
		// Every other action must correspond to a tool in the registry, so the
		// set of valid actions stays in lock-step with PlannerDecisionSchema
		// (both derive from tools.DefaultRegistry).
		if ac.Action == "none" {
			if !d.Stop {
				return errors.New("action=none requires stop=true")
			}
			if strings.TrimSpace(d.FinalAnswer) == "" {
				return errors.New("stop decision requires final_answer")
			}
			continue
		}

		if d.Stop {
			return errors.New("stop=true requires action=none")
		}

		if err := ValidateToolArguments(ac.Action, ac.Parameters); err != nil {
			var argumentErr *ToolArgumentValidationError
			if errors.As(err, &argumentErr) {
				return &ToolArgumentValidationError{ActionIndex: i, Action: argumentErr.Action, Err: argumentErr.Err}
			}
			return err
		}
	}
	return nil
}

func ValidateToolArguments(action string, params map[string]any) error {
	tool, ok := tools.Get(action)
	if !ok {
		return fmt.Errorf("invalid action: %s", action)
	}
	if v, ok := unwrapValidator(tool); ok {
		if err := v.Validate(params); err != nil {
			return &ToolArgumentValidationError{ActionIndex: -1, Action: action, Err: err}
		}
	}
	return nil
}

// unwrapValidator inspects tool for a Validator. Because the default registry
// wraps every tool in an internal middleware, we accept either:
//  1. tool itself implementing Validator (rare — bare tool registered manually)
//  2. tool exposing an Unwrap() tools.Tool whose result implements Validator
//     (the standard registry path)
//
// The Unwrap escape hatch is added to tools.toolMiddleware in the same change
// to keep the wrapper transparent for validation.
func unwrapValidator(tool tools.Tool) (Validator, bool) {
	if v, ok := tool.(Validator); ok {
		return v, true
	}
	type unwrapper interface{ Unwrap() tools.Tool }
	if u, ok := tool.(unwrapper); ok {
		if v, ok := u.Unwrap().(Validator); ok {
			return v, true
		}
	}
	return nil, false
}

// ActiveSkill is reconstructed from successful tool traces, never LLM text.
// Resource reads do not change the active skill. A later load switches skills.
// An in-flight task resolves the skill's current SKILL.md on disk so body and
// allowed-tools always come from the same version.
func ActiveSkill(task *types.Task) (skills.Skill, bool, error) {
	s, _, active, err := activeSkillWithBody(task)
	return s, active, err
}

func activeSkillWithBody(task *types.Task) (skills.Skill, string, bool, error) {
	if task == nil {
		return skills.Skill{}, "", false, nil
	}
	for i := len(task.Trace) - 1; i >= 0; i-- {
		tr := task.Trace[i]
		if tr.Action != "use_skill" || tr.Error != "" || !strings.HasPrefix(tr.Query, "use_skill:") {
			continue
		}
		name := strings.TrimPrefix(tr.Query, "use_skill:")
		if SkillRegistry == nil {
			return skills.Skill{}, "", true, fmt.Errorf("active skill registry unavailable")
		}
		s, body, _, err := SkillRegistry.LoadSkill(name)
		if err != nil {
			return skills.Skill{}, "", true, fmt.Errorf("active skill is unavailable: %w", err)
		}
		return s, body, true, nil
	}
	return skills.Skill{}, "", false, nil
}

func validateSkillActions(d *PlanDecision, task *types.Task) error {
	s, active, err := ActiveSkill(task)
	for _, ac := range d.Actions {
		if ac.Action == "use_skill" && len(d.Actions) > 1 {
			if resource, _ := ac.Parameters["resource"].(string); resource == "" {
				return fmt.Errorf("load skill instructions in a separate decision before choosing subsequent actions")
			}
		}
	}
	for _, ac := range d.Actions {
		if ac.Action == "none" || ac.Action == "use_skill" {
			continue
		}
		if err != nil {
			return err
		}
		// An omitted allowlist adds no restriction; existing tool policy still applies.
		if !active || s.AllowedTools == nil {
			continue
		}
		if !skillAllowsAction(s, ac.Action) {
			return fmt.Errorf("action %q is not allowed by active skill %q; select an allowed action", ac.Action, s.Name)
		}
	}
	return nil
}

func skillAllowsAction(s skills.Skill, action string) bool {
	for _, name := range s.AllowedTools {
		if name == action {
			return true
		}
	}
	return false
}
