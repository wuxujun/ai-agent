package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/askpipeline"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/types"
)

// askStream writes ask progress as Server-Sent Events. The response status is
// 200 once streaming starts; pipeline failures arrive as an "error" event.
//
// Events, in order: task (id and status), then refine / retrieve / expand /
// review per round, compose {phase: start}, answer_delta {text} while the
// answer is generated, compose {phase: end, answer_changed}, and finally
// either "done" (the full task JSON, identical to the non-streaming 201 body)
// or "error". When answer_changed is true the citation check altered the
// draft, and clients should replace the streamed text with done.final_answer.
// Comment lines keep the connection alive between slow model calls.
type askStream struct {
	c       *gin.Context
	mu      sync.Mutex
	closed  bool
	stopped chan struct{}
}

func startAskStream(c *gin.Context, taskID string) *askStream {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Header("Connection", "keep-alive")
	c.Status(http.StatusOK)
	s := &askStream{c: c, stopped: make(chan struct{})}
	s.write("task", map[string]any{"id": taskID, "status": types.StatusRunning})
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

func (s *askStream) write(event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	_, _ = fmt.Fprintf(s.c.Writer, "event: %s\ndata: %s\n\n", event, data)
	s.c.Writer.Flush()
}

func (s *askStream) event(e askpipeline.Event) { s.write(e.Type, e) }

func (s *askStream) finish(h *Handler, task *types.Task, result *askpipeline.Result, runErr error) {
	if runErr != nil {
		code := "ask_failed"
		switch {
		case errors.Is(runErr, askpipeline.ErrAllSourcesFailed):
			code = "all_sources_failed"
		case errors.Is(runErr, context.DeadlineExceeded):
			code = "timeout"
		case llmcore.IsTaskBudgetError(runErr):
			code = "budget_exhausted"
		}
		body := map[string]any{"error": code, "task_id": task.ID}
		if result != nil && len(result.SourceErrors) > 0 {
			body["source_errors"] = result.SourceErrors
		}
		s.write("error", body)
	} else {
		s.write("done", h.askResponseFor(task, result))
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	close(s.stopped)
}
