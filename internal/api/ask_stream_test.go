package api_test

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/store"
)

// parseAGUI reads data-only SSE frames and returns the decoded events.
func parseAGUI(t *testing.T, body string) []map[string]any {
	t.Helper()
	var events []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 1024), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			t.Fatalf("AG-UI frames must be data-only, got %q", line)
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("invalid event %q: %v", data, err)
		}
		for k, v := range event {
			if v == nil {
				t.Fatalf("optional field %q sent as null in %s", k, data)
			}
		}
		events = append(events, event)
	}
	return events
}

func typesOf(events []map[string]any) string {
	names := make([]string, len(events))
	for i, e := range events {
		names[i], _ = e["type"].(string)
	}
	return strings.Join(names, ",")
}

func TestAskStreamIsAGUI(t *testing.T) {
	r := askRouter(t, store.NewMemoryStore())
	w := doAsk(t, r, "key-a", `{"goal":"PBL 的导师是谁？","stream":true}`)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d type=%s", w.Code, w.Header().Get("Content-Type"))
	}
	events := parseAGUI(t, w.Body.String())
	joined := typesOf(events)
	if len(events) < 4 || events[0]["type"] != "RUN_STARTED" || events[len(events)-1]["type"] != "RUN_FINISHED" {
		t.Fatalf("order = %s", joined)
	}
	if events[0]["threadId"] == "" || events[0]["runId"] == "" {
		t.Fatalf("RUN_STARTED = %v", events[0])
	}

	// Steps pair up and never nest.
	open := ""
	steps := map[string]bool{}
	text := ""
	textOpen := false
	messageID := ""
	for _, e := range events {
		switch e["type"] {
		case "STEP_STARTED":
			if open != "" {
				t.Fatalf("step %v started while %s is open: %s", e["stepName"], open, joined)
			}
			open = e["stepName"].(string)
			steps[open] = true
		case "STEP_FINISHED":
			if open != e["stepName"] {
				t.Fatalf("step %v finished but %q is open: %s", e["stepName"], open, joined)
			}
			open = ""
		case "TEXT_MESSAGE_START":
			if textOpen || e["role"] != "assistant" {
				t.Fatalf("bad TEXT_MESSAGE_START: %v %s", e, joined)
			}
			textOpen, messageID = true, e["messageId"].(string)
		case "TEXT_MESSAGE_CONTENT":
			if !textOpen || e["messageId"] != messageID || e["delta"] == "" {
				t.Fatalf("bad TEXT_MESSAGE_CONTENT: %v %s", e, joined)
			}
			text += e["delta"].(string)
		case "TEXT_MESSAGE_END":
			if !textOpen || e["messageId"] != messageID {
				t.Fatalf("bad TEXT_MESSAGE_END: %v %s", e, joined)
			}
			textOpen = false
		}
	}
	if open != "" || textOpen {
		t.Fatalf("stage or message left open: step=%q text=%v %s", open, textOpen, joined)
	}
	for _, want := range []string{"refine", "retrieve", "review", "compose"} {
		if !steps[want] {
			t.Fatalf("missing step %s in %s", want, joined)
		}
	}
	if strings.TrimSpace(text) == "" {
		t.Fatalf("no answer text streamed: %s", joined)
	}

	finished := events[len(events)-1]
	result, _ := finished["result"].(map[string]any)
	if result == nil || result["id"] == nil || result["final_answer"] == "" || result["ask"] == nil {
		t.Fatalf("RUN_FINISHED result = %v", finished["result"])
	}
	if finished["runId"] != events[0]["runId"] || finished["threadId"] != events[0]["threadId"] {
		t.Fatalf("run ids differ: %v vs %v", events[0], finished)
	}

	// Evidence text is only allowed inside the answer and the final result.
	for _, e := range events {
		switch e["type"] {
		case "RUN_FINISHED", "TEXT_MESSAGE_CONTENT", "MESSAGES_SNAPSHOT":
			continue
		}
		raw, _ := json.Marshal(e)
		if strings.Contains(string(raw), "导师是张老师") {
			t.Fatalf("evidence text leaked in %s: %s", e["type"], raw)
		}
	}
}

func TestAskStreamFailureEndsWithRunError(t *testing.T) {
	r := askRouter(t, store.NewMemoryStore())
	w := doAsk(t, r, "key-a", `{"goal":"没有资料的问题","stream":true,"sources":["history"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	events := parseAGUI(t, w.Body.String())
	last := events[len(events)-1]["type"]
	if events[0]["type"] != "RUN_STARTED" || (last != "RUN_FINISHED" && last != "RUN_ERROR") {
		t.Fatalf("order = %s", typesOf(events))
	}
	for i, e := range events[:len(events)-1] {
		if e["type"] == "RUN_ERROR" || e["type"] == "RUN_FINISHED" {
			t.Fatalf("event %d (%s) is terminal but not last: %s", i, e["type"], typesOf(events))
		}
	}
	if last == "RUN_ERROR" {
		if events[len(events)-1]["message"] == "" || events[len(events)-1]["code"] == "" {
			t.Fatalf("RUN_ERROR = %v", events[len(events)-1])
		}
	}
}
