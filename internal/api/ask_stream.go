package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/askpipeline"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/types"
)

// askStream writes the ask run as an AG-UI event stream (Server-Sent Events,
// data-only frames: `data: {"type":"RUN_STARTED",...}`). The HTTP status is
// 200 once streaming starts; failures arrive as a RUN_ERROR event, after
// which nothing else is sent.
//
// Event order:
//
//	RUN_STARTED
//	STEP_STARTED / ACTIVITY_SNAPSHOT / STEP_FINISHED   per stage
//	                                                   (refine, retrieve, expand, review)
//	STEP_STARTED compose
//	TEXT_MESSAGE_START, TEXT_MESSAGE_CONTENT x N, TEXT_MESSAGE_END
//	MESSAGES_SNAPSHOT                                  only if the citation check changed the draft
//	STEP_FINISHED compose
//	RUN_FINISHED {result: task JSON}   |   RUN_ERROR {message, code}
//
// Every optional field without a value is omitted, never sent as null.
// Comment lines (": keep-alive") keep the connection open between slow model
// calls; they are SSE comments, not AG-UI events.
type askStream struct {
	c        *gin.Context
	mu       sync.Mutex
	closed   bool
	stopped  chan struct{}
	threadID string
	runID    string
	// messageID is the answer message; it stays unique within the thread.
	messageID string
	// step is the stage currently open; each stage is closed before the next.
	step string
	// textOpen is true between TEXT_MESSAGE_START and TEXT_MESSAGE_END.
	textOpen bool
	// streamed accumulates the deltas so the final answer can be compared.
	streamed []byte
	// activity counts ACTIVITY_SNAPSHOT messages for unique ids.
	activity int
}

func startAskStream(c *gin.Context, taskID, sessionID string) *askStream {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Header("Connection", "keep-alive")
	c.Status(http.StatusOK)
	threadID := sessionID
	if threadID == "" {
		threadID = taskID
	}
	s := &askStream{
		c: c, stopped: make(chan struct{}),
		threadID: threadID, runID: taskID, messageID: "msg-" + taskID,
	}
	s.write(map[string]any{"type": "RUN_STARTED", "threadId": s.threadID, "runId": s.runID})
	go s.keepAlive()
	return s
}

func (s *askStream) keepAlive() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopped:
			return
		case <-ticker.C:
			s.mu.Lock()
			if !s.closed {
				_, _ = fmt.Fprint(s.c.Writer, ": keep-alive\n\n")
				s.c.Writer.Flush()
			}
			s.mu.Unlock()
		}
	}
}

// write sends one AG-UI event. The caller holds no lock.
func (s *askStream) write(event map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeLocked(event)
}

func (s *askStream) writeLocked(event map[string]any) {
	if s.closed {
		return
	}
	event["timestamp"] = time.Now().UnixMilli()
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(s.c.Writer, "data: %s\n\n", data)
	s.c.Writer.Flush()
}

// closeStepLocked ends the open stage, if any.
func (s *askStream) closeStepLocked() {
	if s.step == "" {
		return
	}
	s.writeLocked(map[string]any{"type": "STEP_FINISHED", "stepName": s.step})
	s.step = ""
}

func (s *askStream) openStepLocked(name string) {
	if s.step == name {
		return
	}
	s.closeStepLocked()
	s.step = name
	s.writeLocked(map[string]any{"type": "STEP_STARTED", "stepName": name})
}

// event translates one pipeline event. Evidence bodies never reach this
// layer; stage details carry counts and names only.
func (s *askStream) event(e askpipeline.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	switch e.Type {
	case askpipeline.EventAnswerDelta:
		text, _ := e.Data["text"].(string)
		if text == "" {
			return
		}
		s.openTextLocked()
		s.streamed = append(s.streamed, text...)
		s.writeLocked(map[string]any{"type": "TEXT_MESSAGE_CONTENT", "messageId": s.messageID, "delta": text})
	case askpipeline.EventCompose:
		phase, _ := e.Data["phase"].(string)
		if phase == "start" {
			s.openStepLocked("compose")
			return
		}
		// Compose end: close the answer message, then the stage. Whether the
		// citation check changed the draft is decided in finish.
		s.closeTextLocked()
		s.closeStepLocked()
	default:
		s.openStepLocked(e.Type)
		s.activity++
		content := map[string]any{"round": e.Round}
		for k, v := range e.Data {
			content[k] = v
		}
		s.writeLocked(map[string]any{
			"type": "ACTIVITY_SNAPSHOT", "messageId": fmt.Sprintf("activity-%s-%d", s.runID, s.activity),
			"activityType": "ASK_" + upper(e.Type), "content": content,
		})
		// Stages are short and sequential; close right away so clients can
		// show progress per stage.
		s.closeStepLocked()
	}
}

func (s *askStream) openTextLocked() {
	if s.textOpen {
		return
	}
	s.openStepLocked("compose")
	s.textOpen = true
	s.writeLocked(map[string]any{"type": "TEXT_MESSAGE_START", "messageId": s.messageID, "role": "assistant"})
}

func (s *askStream) closeTextLocked() {
	if !s.textOpen {
		return
	}
	s.textOpen = false
	s.writeLocked(map[string]any{"type": "TEXT_MESSAGE_END", "messageId": s.messageID})
}

func (s *askStream) finish(h *Handler, task *types.Task, result *askpipeline.Result, runErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	// Whatever happened, no message or stage may stay open before the
	// terminal event.
	s.closeTextLocked()
	s.closeStepLocked()
	if runErr != nil {
		code := "ask_failed"
		switch {
		case errors.Is(runErr, askpipeline.ErrAllSourcesFailed):
			code = "all_sources_failed"
		case errors.Is(runErr, context.DeadlineExceeded):
			code = "timeout"
		case errors.Is(runErr, context.Canceled):
			code = "canceled"
		case llmcore.IsTaskBudgetError(runErr):
			code = "budget_exhausted"
		}
		// Events are closed objects: extra data travels in metadata.
		meta := map[string]any{"task_id": task.ID}
		if result != nil && len(result.SourceErrors) > 0 {
			meta["source_errors"] = result.SourceErrors
		}
		s.writeLocked(map[string]any{"type": "RUN_ERROR", "message": askErrorMessage(code), "code": code, "metadata": meta})
	} else {
		body := h.askResponseFor(task, result)
		// A run that never reached compose (for example no evidence) still
		// delivers its answer as a message before the run finishes.
		if len(s.streamed) == 0 && strings.TrimSpace(result.Answer) != "" {
			s.openTextLocked()
			s.streamed = append(s.streamed, result.Answer...)
			s.writeLocked(map[string]any{"type": "TEXT_MESSAGE_CONTENT", "messageId": s.messageID, "delta": result.Answer})
			s.closeTextLocked()
			s.closeStepLocked()
		}
		// When the citation check altered the streamed draft, restate the
		// message so clients replace what they already rendered. Only needed
		// if a message was streamed at all.
		if len(s.streamed) > 0 && strings.TrimSpace(string(s.streamed)) != strings.TrimSpace(result.Answer) {
			s.writeLocked(map[string]any{
				"type": "MESSAGES_SNAPSHOT",
				"messages": []map[string]any{
					{"id": s.messageID, "role": "assistant", "content": result.Answer},
				},
			})
		}
		event := map[string]any{
			"type": "RUN_FINISHED", "threadId": s.threadID, "runId": s.runID, "result": body,
		}
		if usage := agUIUsage(result.Usage); usage != nil {
			event["usage"] = usage
		}
		s.writeLocked(event)
	}
	s.closed = true
	close(s.stopped)
}

func agUIUsage(u types.TokenUsage) []map[string]any {
	if u.TotalTokens == 0 && u.PromptTokens == 0 && u.CompletionTokens == 0 {
		return nil
	}
	return []map[string]any{{
		"inputTokens": u.PromptTokens, "outputTokens": u.CompletionTokens, "totalTokens": u.TotalTokens,
	}}
}

func askErrorMessage(code string) string {
	switch code {
	case "all_sources_failed":
		return "all retrieval sources are unavailable"
	case "timeout":
		return "ask timed out"
	case "canceled":
		return "ask was canceled"
	case "budget_exhausted":
		return "LLM budget exhausted"
	default:
		return "ask pipeline failed"
	}
}

func upper(s string) string { return strings.ToUpper(s) }
