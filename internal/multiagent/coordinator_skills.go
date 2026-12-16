package multiagent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/planner"
	"github.com/wuxujun/ai-agent/internal/skills"
	"github.com/wuxujun/ai-agent/internal/tools"
	"github.com/wuxujun/ai-agent/internal/types"
)

type skillInstructionsKey struct{}

// skillAllowlistKey carries the union of allowed-tools declared by the skills
// injected for this planner call. A nil value means "no skill restriction".
type skillAllowlistKey struct{}

// prepareSkillContext loads trusted installed instructions before any planner
// call. Context values belong to this invocation, never a global task cache.
func prepareSkillContext(ctx context.Context, goal string) (context.Context, error) {
	var b strings.Builder
	registry := planner.SkillRegistry
	if registry != nil {
		type candidate struct {
			skill skills.Skill
			score int
		}
		var candidates []candidate
		for _, s := range registry.List() {
			if score := skillMatchScore(s, goal); score > 0 {
				candidates = append(candidates, candidate{s, score})
			}
		}
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
		if len(candidates) > maxInjectedSkills {
			candidates = candidates[:maxInjectedSkills]
		}
		var allowlist map[string]bool
		for _, cand := range candidates {
			body, _, err := registry.Body(cand.skill.Name)
			if err != nil {
				// Fail closed: a selected operator skill that cannot be read must
				// not be silently dropped (its constraints would be lost).
				return nil, fmt.Errorf("load planner skill %q: %w", cand.skill.Name, err)
			}
			entry := fmt.Sprintf("\nSkill: %s\n%s\n", cand.skill.Name, body)
			if b.Len()+len(entry) > maxInjectedSkillBytes {
				log.Warn("skill instructions budget reached; skipping", "skill", cand.skill.Name)
				continue
			}
			b.WriteString(entry)
			if cand.skill.AllowedTools != nil {
				if allowlist == nil {
					allowlist = make(map[string]bool)
				}
				for _, name := range cand.skill.AllowedTools {
					allowlist[name] = true
				}
			}
		}
		if allowlist != nil {
			ctx = context.WithValue(ctx, skillAllowlistKey{}, allowlist)
		}
	}
	section := ""
	if b.Len() > 0 {
		section = "\n\n=== SKILL INSTRUCTIONS (operator-installed) ===\n" + b.String() + "=== END SKILL INSTRUCTIONS ===\n"
	}
	return context.WithValue(ctx, skillInstructionsKey{}, section), nil
}

const (
	maxInjectedSkills     = 3
	maxInjectedSkillBytes = 64 * 1024
)

func skillMatchesGoal(s skills.Skill, goal string) bool { return skillMatchScore(s, goal) > 0 }

func goalTokens(goal string) map[string]bool {
	tokens := make(map[string]bool)
	for _, w := range strings.FieldsFunc(goal, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' }) {
		tokens[w] = true
		for _, part := range strings.Split(w, "-") {
			tokens[part] = true
		}
	}
	return tokens
}

// skillMatchScore: 100 exact name token, 50 all name words, 1 description
// heuristics. Word-boundary matching prevents "sql" activating on "nosql".
func skillMatchScore(s skills.Skill, goal string) int {
	goal = strings.ToLower(goal)
	tokens := goalTokens(goal)
	if tokens[s.Name] || strings.Contains(" "+goal+" ", " "+strings.ReplaceAll(s.Name, "-", " ")+" ") {
		return 100
	}
	nameWords := strings.Split(s.Name, "-")
	matchedName := len(nameWords) > 1
	for _, word := range nameWords {
		if !tokens[word] {
			matchedName = false
		}
	}
	if matchedName {
		return 50
	}
	if skillDescriptionMatches(s, goal, tokens) {
		return 1
	}
	return 0
}

func skillDescriptionMatches(s skills.Skill, goal string, tokens map[string]bool) bool {
	// Require two meaningful descriptive words to avoid activating a skill
	// merely because the goal contains a generic word such as "before".
	words := strings.FieldsFunc(strings.ToLower(s.Description), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	common := map[string]bool{"before": true, "after": true, "with": true, "from": true, "that": true, "this": true, "when": true, "then": true, "only": true, "into": true, "using": true, "must": true}
	matched := make(map[string]bool)
	for _, word := range words {
		if len([]rune(word)) >= 4 && !common[word] && tokens[word] {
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
	// Han bigrams are noisy (e.g. 分析/文件); require three distinct shared pairs.
	return len(shared) >= 3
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

// enforceSkillAllowlist mirrors the single-agent planner's allowed-tools
// check for multi-agent plans. It is gated by skill.enforce_allowed_tools.
func enforceSkillAllowlist(ctx context.Context, plan *ResearchPlan) error {
	if plan == nil || !config.Get().Skill.EnforceAllowedTools {
		return nil
	}
	allowlist, _ := ctx.Value(skillAllowlistKey{}).(map[string]bool)
	if allowlist == nil {
		return nil
	}
	for _, step := range plan.Steps {
		if !allowlist[step.Action] {
			return fmt.Errorf("action %q is not in the active skills' allowed-tools", step.Action)
		}
	}
	return nil
}

// dropRejectedSteps removes high-risk steps whose action the user already
// rejected in this task, so a replan cannot re-ask the same approval.
func dropRejectedSteps(task *types.Task, plan *ResearchPlan) error {
	rejected := userRejectedActions(task)
	if plan == nil || len(rejected) == 0 {
		return nil
	}
	kept := plan.Steps[:0:0]
	for _, step := range plan.Steps {
		if tool, ok := tools.Get(step.Action); ok && tool.RiskLevel() == types.RiskLevelHigh && rejected[step.Action] {
			log.Warn("dropping re-proposed step for user-rejected action", "task_id", task.ID, "step_id", step.ID, "action", step.Action)
			continue
		}
		kept = append(kept, step)
	}
	if len(kept) == 0 {
		return fmt.Errorf("revised plan only re-proposes actions the user rejected")
	}
	plan.Steps = kept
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
	if err := enforceSkillAllowlist(ctx, plan); err != nil {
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
	if err := enforceSkillAllowlist(ctx, plan); err != nil {
		return nil, err
	}
	if err := dropRejectedSteps(task, plan); err != nil {
		return nil, err
	}
	return plan, nil
}
