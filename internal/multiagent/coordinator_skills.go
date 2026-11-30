package multiagent

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/wuxujun/ai-agent/internal/planner"
	"github.com/wuxujun/ai-agent/internal/skills"
	"github.com/wuxujun/ai-agent/internal/types"
)

type skillInstructionsKey struct{}

// prepareSkillContext loads trusted installed instructions before any planner
// call. Context values belong to this invocation, never a global task cache.
func prepareSkillContext(ctx context.Context, goal string) (context.Context, error) {
	var b strings.Builder
	registry := planner.SkillRegistry
	if registry != nil {
		for _, s := range registry.List() {
			if !skillMatchesGoal(s, goal) {
				continue
			}
			body, _, err := registry.Body(s.Name)
			if err != nil {
				return nil, fmt.Errorf("load planner skill %q: %w", s.Name, err)
			}
			fmt.Fprintf(&b, "\nSkill: %s\n%s\n", s.Name, body)
			if b.Len() > 64*1024 {
				return nil, fmt.Errorf("selected skill instructions exceed 64KB")
			}
		}
	}
	section := ""
	if b.Len() > 0 {
		section = "\n\n=== SKILL INSTRUCTIONS (operator-installed) ===\n" + b.String() + "=== END SKILL INSTRUCTIONS ===\n"
	}
	return context.WithValue(ctx, skillInstructionsKey{}, section), nil
}
func skillMatchesGoal(s skills.Skill, goal string) bool {
	goal = strings.ToLower(goal)
	if strings.Contains(goal, s.Name) || strings.Contains(goal, strings.ReplaceAll(s.Name, "-", " ")) {
		return true
	}
	// Match all name words in any order (e.g. "review the code").
	nameWords := strings.Split(s.Name, "-")
	matchedName := len(nameWords) > 1
	for _, word := range nameWords {
		if !strings.Contains(goal, word) {
			matchedName = false
		}
	}
	if matchedName {
		return true
	}
	// Require two meaningful descriptive words to avoid activating a skill
	// merely because the goal contains a generic word such as "before".
	words := strings.FieldsFunc(strings.ToLower(s.Description), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	common := map[string]bool{"before": true, "after": true, "with": true, "from": true, "that": true, "this": true, "when": true, "then": true, "only": true, "into": true, "using": true, "must": true}
	matched := make(map[string]bool)
	for _, word := range words {
		if len([]rune(word)) >= 4 && !common[word] && strings.Contains(goal, word) {
			matched[word] = true
		}
	}
	if len(matched) >= 2 {
		return true
	}
	runes := []rune(goal)
	shared := make(map[string]bool)
	for i := 1; i < len(runes); i++ {
		if unicode.Is(unicode.Han, runes[i-1]) && unicode.Is(unicode.Han, runes[i]) {
			pair := string(runes[i-1 : i+1])
			if strings.Contains(s.Description, pair) {
				shared[pair] = true
			}
		}
	}
	return len(shared) >= 2
}
func plannerSkillSection(ctx context.Context) string {
	section, _ := ctx.Value(skillInstructionsKey{}).(string)
	// Advertise installed capabilities without suggesting execution as research.
	list := skills.PromptSection(planner.SkillRegistry)
	list = strings.Replace(list, "Available skills (call use_skill{name} to load full instructions before a specialized task):", "Installed skills (matching instructions are loaded by the coordinator; never schedule use_skill as a research step):", 1)
	return list + section
}
func rejectSkillResearchSteps(plan *ResearchPlan) error {
	if plan == nil {
		return fmt.Errorf("planner returned no plan")
	}
	for _, step := range plan.Steps {
		if step.Action == "use_skill" {
			return fmt.Errorf("use_skill is not a research action; skills are coordinator instructions")
		}
	}
	return nil
}
func (c *Coordinator) planWithSkills(ctx context.Context, task *types.Task) (*ResearchPlan, error) {
	ctx, err := prepareSkillContext(ctx, task.Goal)
	if err != nil {
		return nil, err
	}
	memories := c.inspectPlanningMemories(ctx, task)
	plan, err := c.Planner.Plan(ctx, task.Goal, task.Workspace, memories)
	if err != nil {
		return nil, err
	}
	if err := rejectSkillResearchSteps(plan); err != nil {
		return nil, err
	}
	return plan, nil
}
func (c *Coordinator) replanWithSkills(ctx context.Context, task *types.Task) (*ResearchPlan, error) {
	ctx, err := prepareSkillContext(ctx, task.Goal)
	if err != nil {
		return nil, err
	}
	memories := c.inspectPlanningMemories(ctx, task)
	plan, err := c.Planner.Replan(ctx, task.Goal, task.Workspace, task.Trace, memories)
	if err != nil {
		return nil, err
	}
	if err := rejectSkillResearchSteps(plan); err != nil {
		return nil, err
	}
	return plan, nil
}
