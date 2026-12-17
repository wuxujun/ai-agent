package tools

import (
	"context"
	"net/url"
	"time"

	"github.com/wuxujun/ai-agent/internal/logger"
)

// logExternalHTTP records one outbound HTTP call made by a tool. Only the
// scheme and host are logged: paths and query strings can carry user input.
func logExternalHTTP(ctx context.Context, tool, rawURL string, started time.Time, status, bodyBytes int, err error) {
	log := logger.Component("tools.external")
	attrs := []any{
		"task_id", logger.TaskID(ctx),
		"tool", tool,
		"origin", externalOrigin(rawURL),
		"duration_ms", time.Since(started).Milliseconds(),
	}
	if err != nil {
		log.WarnContext(ctx, "tool external request failed", append(attrs, "error", err)...)
		return
	}
	log.InfoContext(ctx, "tool external request completed", append(attrs, "status", status, "body_bytes", bodyBytes)...)
}

func externalOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "invalid"
	}
	return u.Scheme + "://" + u.Host
}
