package api_test

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/store"
)

func TestAskStreamEmitsProgressAndDone(t *testing.T) {
	r := askRouter(t, store.NewMemoryStore())
	w := doAsk(t, r, "key-a", `{"goal":"PBL 的导师是谁？","stream":true}`)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d type=%s", w.Code, w.Header().Get("Content-Type"))
	}
	var events []string
	var done map[string]any
	scanner := bufio.NewScanner(strings.NewReader(w.Body.String()))
	scanner.Buffer(make([]byte, 1024), 1<<20)
	current := ""
	for scanner.Scan() {
		line := scanner.Text()
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			current = name
			events = append(events, name)
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok && current == "done" {
			if err := json.Unmarshal([]byte(data), &done); err != nil {
				t.Fatal(err)
			}
		}
	}
	joined := strings.Join(events, ",")
	for _, want := range []string{"task", "refine", "retrieve", "review", "compose", "done"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in %s", want, joined)
		}
	}
	if events[0] != "task" || events[len(events)-1] != "done" {
		t.Fatalf("order = %s", joined)
	}
	if done["id"] == nil || done["final_answer"] == "" || done["ask"] == nil {
		t.Fatalf("done payload = %v", done)
	}
	if strings.Contains(w.Body.String(), "导师是张老师\"") && strings.Contains(joined, "retrieve") {
		// evidence text may appear only inside final_answer of the done event
		for _, line := range strings.Split(w.Body.String(), "\n") {
			if strings.HasPrefix(line, "data: ") && !strings.Contains(line, `"final_answer"`) && strings.Contains(line, "导师是张老师") {
				t.Fatalf("evidence text leaked in progress event: %s", line)
			}
		}
	}
}
