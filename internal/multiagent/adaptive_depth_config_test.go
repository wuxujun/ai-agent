package multiagent

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
)

// Frozen pre-adaptive-depth JSON shape: adding policy fields must not invalidate
// persisted task digests when the new policy is not configured.
type legacyTeamConfigBeforeAdaptiveDepth struct {
	Lifecycle        TeamLifecycle         `yaml:"lifecycle" json:"lifecycle,omitempty"`
	Runtime          OrchestrationRuntime  `yaml:"runtime" json:"runtime,omitempty"`
	DAGCanaryPercent int                   `yaml:"dag_canary_percent" json:"dag_canary_percent,omitempty"`
	Workflow         Workflow              `yaml:"workflow" json:"workflow"`
	Routing          WorkflowRoutingConfig `yaml:"routing" json:"routing"`
	CriticPolicy     CriticPolicyConfig    `yaml:"critic_policy" json:"critic_policy"`
	Planner          AgentConfig           `yaml:"planner" json:"planner"`
	Critic           AgentConfig           `yaml:"critic" json:"critic"`
	Executor         AgentConfig           `yaml:"executor" json:"executor"`
	Verifier         AgentConfig           `yaml:"verifier" json:"verifier"`
	Researcher       AgentConfig           `yaml:"researcher" json:"researcher"`
	Writer           AgentConfig           `yaml:"writer" json:"writer"`
}

func TestAdaptiveDepthTeamConfigDigestCompatibility(t *testing.T) {
	for _, runtime := range []OrchestrationRuntime{RuntimeLegacy, RuntimeDAG} {
		t.Run(string(runtime), func(t *testing.T) {
			legacy := legacyTeamConfigBeforeAdaptiveDepth{Workflow: WorkflowResearch, Planner: AgentConfig{Model: "compatibility-model"}}
			if runtime == RuntimeDAG {
				legacy.Runtime = runtime
			}
			before, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			var team TeamConfig
			if err := json.Unmarshal(before, &team); err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(team)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("unset adaptive depth changed JSON:\nbefore=%s\nafter=%s", before, after)
			}
			hash := sha256.Sum256(before)
			oldDigest := fmt.Sprintf("%x", hash[:12])
			if got := newTeamConfigSnapshot("team", team).Digest; got != oldDigest {
				t.Fatalf("digest=%s, legacy=%s", got, oldDigest)
			}
			for _, limit := range []int{0, 2} {
				t.Run(fmt.Sprint(limit), func(t *testing.T) {
					explicit := team
					explicit.AdaptiveDepth.MaxIterations = &limit
					raw, err := json.Marshal(explicit)
					if err != nil {
						t.Fatal(err)
					}
					want := []byte(fmt.Sprintf(`"adaptive_depth":{"max_iterations":%d}`, limit))
					if !bytes.Contains(raw, want) {
						t.Fatalf("missing explicit policy %s in %s", want, raw)
					}
					if got := newTeamConfigSnapshot("team", explicit).Digest; got == oldDigest {
						t.Fatalf("explicit %d preserved old digest", limit)
					}
				})
			}
		})
	}
}
