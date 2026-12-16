package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/skills"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestUseSkillEmitsSearchableSpan(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "code-review")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: code-review
description: Review code.
allowed-tools: read_file
---
Review the code carefully.
`), 0o644); err != nil {
		t.Fatal(err)
	}

	registry := skills.NewRegistry(root)
	if err := registry.Load(); err != nil {
		t.Fatal(err)
	}

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previousProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		skillTracer = previousProvider.Tracer("ai-agent/skills")
		_ = provider.Shutdown(context.Background())
	})
	skillTracer = otel.Tracer("ai-agent/skills")

	result, err := (&UseSkillTool{Skills: registry}).Execute(
		context.Background(),
		root,
		map[string]interface{}{"name": "code-review"},
	)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Query != "use_skill:code-review" {
		t.Fatalf("query = %q", result.Query)
	}

	spans := recorder.Ended()
	if len(spans) != 1 || spans[0].Name() != "skill.use" {
		t.Fatalf("spans = %+v", spans)
	}
	attributes := make(map[string]any)
	for _, attr := range spans[0].Attributes() {
		attributes[string(attr.Key)] = attr.Value.AsInterface()
	}
	if attributes["agent.skill.name"] != "code-review" {
		t.Fatalf("skill attribute = %#v", attributes["agent.skill.name"])
	}
	if attributes["agent.skill.loaded"] != true {
		t.Fatalf("loaded attribute = %#v", attributes["agent.skill.loaded"])
	}
	if attributes["agent.orchestrator.mode"] == "" {
		t.Fatalf("orchestrator mode attribute = %#v", attributes["agent.orchestrator.mode"])
	}
	if attributes["agent.skill.allowed_tool_count"] != int64(1) {
		t.Fatalf("allowed tool count = %#v", attributes["agent.skill.allowed_tool_count"])
	}
}

func TestUseSkillResourceChunkedRead(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\ndescription: Demo\n---\nBody"), 0o644); err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("甲", 500) + strings.Repeat("b", 700)
	if err := os.WriteFile(filepath.Join(skillDir, "guide.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	registry := skills.NewRegistry(root)
	if err := registry.Load(); err != nil {
		t.Fatal(err)
	}
	tool := &UseSkillTool{Skills: registry}

	res1, err := tool.Execute(context.Background(), root, map[string]any{
		"name":     "demo",
		"resource": "guide.txt",
		"offset":   0,
		"limit":    500,
	})
	if err != nil {
		t.Fatalf("chunk 1 failed: %v", err)
	}
	if res1.Query != "use_skill_resource:chunk:demo/guide.txt#0-500" {
		t.Fatalf("unexpected query: %q", res1.Query)
	}
	if !strings.Contains(res1.Observation, "chars 0-500 of 1200, has_more=true, next_offset=500") || !strings.Contains(res1.Observation, strings.Repeat("甲", 500)) {
		t.Fatalf("unexpected chunk 1 observation: %q", res1.Observation)
	}

	res2, err := tool.Execute(context.Background(), root, map[string]any{
		"name":     "demo",
		"resource": "guide.txt",
		"offset":   float64(500),
		"limit":    float64(800),
	})
	if err != nil {
		t.Fatalf("chunk 2 failed: %v", err)
	}
	if !strings.Contains(res2.Observation, "chars 500-1200 of 1200, has_more=false, next_offset=1200") || !strings.Contains(res2.Observation, strings.Repeat("b", 700)) {
		t.Fatalf("unexpected chunk 2 observation: %q", res2.Observation)
	}

	if _, err := tool.Execute(context.Background(), root, map[string]any{"name": "demo", "resource": "guide.txt", "offset": -1}); err == nil {
		t.Fatal("expected negative offset to fail")
	}
	if _, err := tool.Execute(context.Background(), root, map[string]any{"name": "demo", "resource": "guide.txt", "limit": 1.5}); err == nil {
		t.Fatal("expected non-integer limit to fail")
	}

	// Huge limit must not overflow start+limit and panic.
	resHuge, err := tool.Execute(context.Background(), root, map[string]any{
		"name":     "demo",
		"resource": "guide.txt",
		"offset":   100,
		"limit":    int(^uint(0) >> 1),
	})
	if err != nil {
		t.Fatalf("huge limit failed: %v", err)
	}
	if !strings.Contains(resHuge.Observation, "chars 100-1200 of 1200, has_more=false, next_offset=1200") {
		t.Fatalf("unexpected huge limit observation: %q", resHuge.Observation)
	}
}
