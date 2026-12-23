package multiagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wuxujun/ai-agent/internal/metrics"
	"github.com/wuxujun/ai-agent/internal/types"
)

func taskWithTeamSnapshot(team, digest string) *types.Task {
	return &types.Task{
		Goal:      "resume task",
		Status:    types.StatusPaused,
		StepCount: 1,
		Trace: []types.StepTrace{{
			Step:      0,
			Action:    "plan",
			AgentRole: RolePlanner,
			Evidence: []types.Evidence{{
				Path:  "team_config",
				Query: team,
				Lines: []string{"digest:" + digest},
			}},
		}},
	}
}

func TestTeamConfigResumePolicyRequireMatchRejectsDrift(t *testing.T) {
	task := taskWithTeamSnapshot("old-team", "old-digest")
	snapshot := newTeamConfigSnapshot("new-team", TeamConfig{Workflow: WorkflowReviewed})
	snapshot.ResumePolicy = ResumeConfigRequireMatch

	err := enforceTeamConfigResumePolicy(task, snapshot)
	if !errors.Is(err, ErrTeamConfigChanged) {
		t.Fatalf("configuration drift error = %v, want ErrTeamConfigChanged", err)
	}
	if task.Status != types.StatusPartial || len(task.Unresolved) != 1 || task.Unresolved[0] != teamConfigChangedReason || !HasPendingTeamConfigChange(task) {
		t.Fatalf("task = %+v", task)
	}
	last := task.Trace[len(task.Trace)-1]
	if last.Action != TeamConfigChangeTraceAction || last.Query != string(ResumeConfigRequireMatch) || len(last.Evidence) != 0 {
		t.Fatalf("drift trace = %+v", last)
	}

	snapshot.ResumePolicy = ResumeConfigUseLatest
	if err := enforceTeamConfigResumePolicy(task, snapshot); err != nil {
		t.Fatal(err)
	}
	if HasPendingTeamConfigChange(task) {
		t.Fatalf("use_latest did not clear configuration block: %+v", task)
	}
}

func TestCoordinatorRunResumeBlocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "teams.yaml")
	if err := os.WriteFile(path, []byte(`active_team: active-team
teams:
  active-team:
    lifecycle: active
    workflow: research
  retired-team:
    lifecycle: retired
    workflow: research
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AI_AGENT_TEAMS_FILE", path)
	t.Setenv("AI_AGENT_MULTIAGENT_RESUME_CONFIG_POLICY", string(ResumeConfigRequireMatch))
	t.Cleanup(resetTeamsFileCacheForTest)

	for _, tt := range []struct {
		team, reason                string
		retiredBlocks, configBlocks int64
		wantTraceCount              int
	}{
		{"retired-team", teamRetiredReason, 1, 0, 1},
		{"active-team", teamConfigChangedReason, 0, 1, 2},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			task := taskWithTeamSnapshot(tt.team, "old-digest")
			task.ID = "resume-" + tt.team
			task.Team = tt.team
			task.TeamConfigDigest = "old-digest"
			collector := metrics.NewCollector()
			callbackCalls := 0
			c := &Coordinator{
				Metrics: collector,
				ResumeBlockedCallback: func(taskID, reason string) {
					callbackCalls++
					if taskID != task.ID || reason != tt.reason || task.Status != types.StatusPartial {
						t.Errorf("callback task=%q reason=%q status=%q", taskID, reason, task.Status)
					}
				},
			}
			if err := c.Run(context.Background(), task); err != nil {
				t.Fatalf("Run returned error for expected resume block: %v", err)
			}
			if task.Status != types.StatusPartial || len(task.Unresolved) != 1 || task.Unresolved[0] != tt.reason {
				t.Fatalf("blocked task = %+v", task)
			}
			if task.Team != tt.team || task.TeamConfigDigest != "old-digest" || len(task.Trace) != tt.wantTraceCount || task.StepCount != tt.wantTraceCount {
				t.Fatalf("blocked task snapshot or trace changed unexpectedly: %+v", task)
			}
			if callbackCalls != 1 {
				t.Fatalf("resume blocked callback calls = %d, want 1", callbackCalls)
			}
			snapshot := collector.Snapshot()
			if snapshot.MultiAgentResumeBlocks != 1 || snapshot.MultiAgentResumeRetiredBlocks != tt.retiredBlocks || snapshot.MultiAgentResumeConfigBlocks != tt.configBlocks || snapshot.MultiAgentConfigBlocks != tt.configBlocks || snapshot.MultiAgentConfigChanges != tt.configBlocks {
				t.Fatalf("resume block metrics = %+v", snapshot)
			}
		})
	}
}

func TestTeamConfigResumePolicyUseLatestRecordsMigration(t *testing.T) {
	task := taskWithTeamSnapshot("old-team", "old-digest")
	snapshot := newTeamConfigSnapshot("new-team", TeamConfig{Workflow: WorkflowReviewed})
	snapshot.ResumePolicy = ResumeConfigUseLatest

	if err := enforceTeamConfigResumePolicy(task, snapshot); err != nil {
		t.Fatal(err)
	}
	if task.Status != types.StatusPaused {
		t.Fatalf("status = %q", task.Status)
	}
	latest, ok := persistedTeamConfigFromTask(task)
	if !ok || latest.ActiveTeam != "new-team" || latest.Digest != snapshot.Digest {
		t.Fatalf("persisted team config = %+v, ok=%t", latest, ok)
	}
	last := task.Trace[len(task.Trace)-1]
	if last.Action != TeamConfigChangeTraceAction || last.Query != string(ResumeConfigUseLatest) || len(last.Evidence) != 1 {
		t.Fatalf("migration trace = %+v", last)
	}
}

func TestTeamConfigResumePolicyDoesNothingWhenDigestMatches(t *testing.T) {
	snapshot := newTeamConfigSnapshot("same-team", TeamConfig{Workflow: WorkflowResearch})
	snapshot.ResumePolicy = ResumeConfigRequireMatch
	task := taskWithTeamSnapshot(snapshot.ActiveTeam, snapshot.Digest)

	if err := enforceTeamConfigResumePolicy(task, snapshot); err != nil {
		t.Fatal(err)
	}
	if len(task.Trace) != 1 || task.StepCount != 1 {
		t.Fatalf("matching snapshot changed task: %+v", task)
	}
}

func TestTeamConfigSnapshotTreatsLegacyRuntimeAsDefault(t *testing.T) {
	withoutRuntime := newTeamConfigSnapshot("team", TeamConfig{Workflow: WorkflowResearch})
	legacy := newTeamConfigSnapshot("team", TeamConfig{Runtime: RuntimeLegacy, Workflow: WorkflowResearch})
	dag := newTeamConfigSnapshot("team", TeamConfig{Runtime: RuntimeDAG, Workflow: WorkflowResearch})
	if withoutRuntime.Digest != legacy.Digest {
		t.Fatalf("legacy runtime changed digest: %q != %q", withoutRuntime.Digest, legacy.Digest)
	}
	if dag.Digest == legacy.Digest {
		t.Fatalf("DAG runtime did not change digest %q", dag.Digest)
	}
}
