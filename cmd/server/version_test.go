package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"testing"

	ginjson "github.com/gin-gonic/gin/codec/json"
	"github.com/wuxujun/ai-agent/internal/buildinfo"
	"github.com/wuxujun/ai-agent/internal/config"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/metrics"
	"github.com/wuxujun/ai-agent/internal/orchestrator"
	"github.com/wuxujun/ai-agent/internal/store"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestVersionRoute(t *testing.T) {
	const path = "/api/version"
	t.Setenv("AI_AGENT_REDIS_BUS_URL", "")
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = "version-test-key"
	}))

	dir := t.TempDir()
	if err := logger.Configure(logger.Options{
		Level: "info", FileEnabled: true, AccessEnabled: true, Directory: dir,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logger.Reinit("info") })

	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	st := store.NewMemoryStore()
	defer st.Close()
	mc := metrics.NewCollector()
	app := buildApp(config.Get(), st, &orchestrator.Engine{Store: st, Metrics: mc}, mc, llmcore.NewDefaultRuntime(mc))
	defer func() { app.paused.Stop(); app.paused.Wait() }()

	wantVersion := map[string]string{"version": buildinfo.Current(), "commit": "unknown", "go_version": "unknown"}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.GoVersion != "" {
			wantVersion["go_version"] = info.GoVersion
		}
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				wantVersion["commit"] = setting.Value
				break
			}
		}
	}

	for _, tc := range []struct {
		name    string
		status  int
		failure func() error
		body    map[string]string
		log     string
	}{
		{name: "success", status: http.StatusOK, body: wantVersion},
		{
			name: "error", status: http.StatusInternalServerError,
			failure: func() error { return errors.New("version test serialization failure") },
			body:    map[string]string{"error": "internal server error", "code": "internal_server_error", "request_id": "version-error"},
			log:     "request error",
		},
		{
			name: "panic", status: http.StatusInternalServerError,
			failure: func() error { panic("version test serialization panic") },
			body:    map[string]string{"error": "internal server error"},
			log:     "panic recovered",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.failure != nil {
				// Fail the real route's first JSON render. The middleware can
				// still encode its response using the underlying codec.
				original := ginjson.API
				ginjson.API = &failOnceJSONCodec{Core: original, fail: tc.failure}
				t.Cleanup(func() { ginjson.API = original })
			}

			requestID := "version-" + tc.name
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("X-Request-ID", requestID)
			w := httptest.NewRecorder()
			spans.Reset()
			app.server.Handler.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("GET %s = %d %s, want %d", path, w.Code, w.Body, tc.status)
			}
			if mediaType, _, err := mime.ParseMediaType(w.Header().Get("Content-Type")); err != nil || mediaType != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", w.Header().Get("Content-Type"))
			}
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || !reflect.DeepEqual(body, tc.body) {
				t.Fatalf("response = %q (%v), want %v", w.Body, err, tc.body)
			}

			ended := spans.Ended()
			if len(ended) != 1 || ended[0].Name() != "GET "+path || ended[0].SpanKind() != trace.SpanKindServer {
				t.Fatalf("expected one GET %s server span, got %v", path, ended)
			}
			traceID := ended[0].SpanContext().TraceID().String()
			access := versionLogRecord(t, dir, "access", requestID)
			if access["msg"] != "http request" || access["method"] != http.MethodGet || access["path"] != path ||
				access["route"] != path || access["status"] != float64(tc.status) || access["trace_id"] != traceID {
				t.Fatalf("unexpected access log record: %v", access)
			}
			if tc.log != "" {
				failure := versionLogRecord(t, dir, "error", requestID)
				if failure["msg"] != tc.log || failure["trace_id"] != traceID {
					t.Fatalf("unexpected middleware log record: %v", failure)
				}
			}
		})
	}

	w := httptest.NewRecorder()
	app.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/tasks = %d %s, want 401", w.Code, w.Body)
	}
}

type failOnceJSONCodec struct {
	ginjson.Core
	fail func() error
}

func (codec *failOnceJSONCodec) Marshal(value any) ([]byte, error) {
	if fail := codec.fail; fail != nil {
		codec.fail = nil
		return nil, fail()
	}
	return codec.Core.Marshal(value)
}

func versionLogRecord(t *testing.T, dir, level, requestID string) map[string]any {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, level+"-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file := json.NewDecoder(bytes.NewReader(data))
		for {
			var record map[string]any
			if err := file.Decode(&record); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if record["request_id"] == requestID {
				return record
			}
		}
	}
	t.Fatalf("no %s log record for %s", level, requestID)
	return nil
}
