package multiagent

import (
	"context"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/metrics"
	"github.com/wuxujun/ai-agent/internal/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Fake the collector's runtime counter without widening Coordinator.Metrics.
type runtimeCallCounter struct {
	metric.Int64Counter
	calls   int64
	runtime string
	outcome string
}

func (c *runtimeCallCounter) Add(_ context.Context, n int64, opts ...metric.AddOption) {
	c.calls += n
	cfg := metric.NewAddConfig(opts)
	attrs := cfg.Attributes()
	runtime, _ := attrs.Value(attribute.Key("runtime"))
	outcome, _ := attrs.Value(attribute.Key("outcome"))
	c.runtime, c.outcome = runtime.AsString(), outcome.AsString()
}

type runtimeCountingMeter struct {
	metric.Meter
	counter *runtimeCallCounter
}

func (m runtimeCountingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if name == "agent.multiagent.runtime.calls" {
		return m.counter, nil
	}
	return m.Meter.Int64Counter(name, opts...)
}

type runtimeCountingProvider struct {
	metric.MeterProvider
	meter metric.Meter
}

func (p runtimeCountingProvider) Meter(string, ...metric.MeterOption) metric.Meter { return p.meter }

func TestCoordinatorAdaptiveDAGEscalationObservesRuntimeOnce(t *testing.T) {
	for _, canary := range []bool{false, true} {
		name := "configured_dag"
		if canary {
			name = "canary_dag"
		}
		t.Run(name, func(t *testing.T) {
			if canary {
				configureMultiAgentSelectionTest(t, "software", RuntimeLegacy, 100)
			} else {
				configureMultiAgentSelectionTest(t, "software", RuntimeDAG, 0)
			}
			t.Setenv("AI_AGENT_MULTIAGENT_WORKFLOW", "adaptive")
			t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
				cfg.RAG.ContextMode = "prefetch"
				cfg.LLM.Scenes = nil
			}))
			base := noop.NewMeterProvider()
			counter := &runtimeCallCounter{}
			previousProvider := otel.GetMeterProvider()
			otel.SetMeterProvider(runtimeCountingProvider{MeterProvider: base, meter: runtimeCountingMeter{Meter: base.Meter("test"), counter: counter}})
			t.Cleanup(func() { otel.SetMeterProvider(previousProvider) })
			collector := metrics.NewCollector()
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			previousTracer := tracer
			tracer = provider.Tracer("test")
			t.Cleanup(func() { tracer = previousTracer; _ = provider.Shutdown(context.Background()) })

			executor := &recordingExecutor{}
			critic := &approvingCritic{}
			verifier := &finalizingVerifier{}
			c := &Coordinator{
				Planner: escalatingAdaptivePlanner{}, Researcher: &failingResearcher{},
				Executor: executor, Writer: &supportedWriter{}, PlanCritic: critic,
				FinalVerifier: verifier, SuspendForApproval: approveAll, Metrics: collector,
			}
			task := &types.Task{ID: "adaptive-dag-" + name, Goal: "inspect then correct output", Workspace: t.TempDir(), Status: types.StatusCreated, MaxSteps: 4, ToolBudget: 4}
			if err := c.Run(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			if task.Status != types.StatusCompleted || task.FinalAnswer != "verified answer" {
				t.Fatalf("task = %+v", task)
			}
			if verifier.calls != 1 {
				t.Fatalf("verifier calls = %d", verifier.calls)
			}
			var routes []string
			selections := 0
			for _, tr := range task.Trace {
				if tr.Action == WorkflowRouteTraceAction {
					routes = append(routes, tr.Query)
				}
				if tr.Action == RuntimeSelectionTraceAction {
					selections++
				}
			}
			wantSelections := 0
			if canary {
				wantSelections = 1
			}
			if len(routes) != 2 || routes[0] != string(WorkflowResearch) || routes[1] != string(WorkflowReviewed) || selections != wantSelections {
				t.Fatalf("routes=%v runtime selections=%d", routes, selections)
			}
			if counter.calls != 1 || counter.runtime != "legacy" || counter.outcome != "success" {
				t.Errorf("runtime calls=%d runtime=%s outcome=%s", counter.calls, counter.runtime, counter.outcome)
			}
			snapshot := collector.Snapshot()
			if snapshot.MultiAgentLegacyCalls != 1 || snapshot.MultiAgentDAGCalls != 0 || snapshot.MultiAgentDAGFallbacks != 1 || snapshot.MultiAgentLegacyEventsObserved != 1 || snapshot.MultiAgentDAGEventsObserved != 0 {
				t.Errorf("runtime metrics = %+v", snapshot)
			}
			spans := recorder.Ended()
			if len(spans) != 1 {
				t.Fatalf("coordinator spans = %d, want 1", len(spans))
			}
			attrs := make(map[string]string)
			for _, attr := range spans[0].Attributes() {
				attrs[string(attr.Key)] = attr.Value.AsString()
			}
			if attrs["multiagent.runtime.fallback_reason"] != "research_replan_escalated_to_reviewed" || attrs["multiagent.runtime.effective"] != "legacy" {
				t.Fatalf("span attributes = %v", attrs)
			}
		})
	}
}
