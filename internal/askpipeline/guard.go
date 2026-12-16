package askpipeline

import (
	"context"

	"github.com/wuxujun/ai-agent/internal/promptguard"
	"github.com/wuxujun/ai-agent/internal/types"
)

// PromptGuard returns a Request.Guard that drops evidence the detector marks
// malicious or unscannable. Detector errors fail closed.
func PromptGuard(detector promptguard.Detector, task *types.Task) func(context.Context, []Evidence) ([]Evidence, types.TokenUsage, error) {
	return func(ctx context.Context, items []Evidence) ([]Evidence, types.TokenUsage, error) {
		if detector == nil || len(items) == 0 {
			return items, types.TokenUsage{}, nil
		}
		sources := make([]promptguard.Source, len(items))
		ids := make([]string, len(items))
		for i, ev := range items {
			ids[i] = evidenceKey(ev)
			sources[i] = promptguard.Source{ID: ids[i], Kind: ev.Source, Text: ev.Title + "\n" + ev.Snippet}
		}
		result, usage, err := detector.Detect(ctx, task, sources)
		if err != nil {
			return nil, usage, err
		}
		kept := make([]Evidence, 0, len(items))
		for i, ev := range items {
			if _, quarantined := promptguard.Quarantined(result, ids[i]); quarantined {
				continue
			}
			kept = append(kept, ev)
		}
		return kept, usage, nil
	}
}
