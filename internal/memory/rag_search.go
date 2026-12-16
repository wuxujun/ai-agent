package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/policy"

	"github.com/wuxujun/ai-agent/internal/types"
)

// The shared template contains only transport policy, never session state.
var ragHTTPClient = policy.SafeHTTPClient(10 * time.Second)

type ragSessionKey struct{}

func withRAGSession(ctx context.Context) context.Context {
	if _, ok := ctx.Value(ragSessionKey{}).(*http.Client); ok {
		return ctx
	}
	client := *ragHTTPClient
	client.Jar, _ = cookiejar.New(nil)
	// Redirects may move credentials or MCP session headers to another port or
	// origin. Discovery is handled explicitly below, never by HTTP redirects.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return context.WithValue(ctx, ragSessionKey{}, &client)
}

func doRAGHTTP(req *http.Request) (*http.Response, error) {
	if err := policy.ValidateConfiguredURL(req.URL.String(), true); err != nil || req.URL.Fragment != "" {
		return nil, errors.New("invalid RAG HTTP endpoint")
	}
	ctx := withRAGSession(req.Context())
	resp, err := ctx.Value(ragSessionKey{}).(*http.Client).Do(req.WithContext(ctx))
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		// HTTP errors normally embed the complete URL, including session tokens.
		return resp, &url.Error{Op: requestErr.Op, URL: ragLogOrigin(req.URL.String()), Err: requestErr.Err}
	}
	return resp, err
}

func resolveRAGEndpoint(baseURL, endpoint string) (string, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", errors.New("invalid RAG discovery origin")
	}
	target, err := base.Parse(endpoint)
	if err != nil || target.User != nil || target.Fragment != "" ||
		!strings.EqualFold(base.Scheme, target.Scheme) || !strings.EqualFold(base.Host, target.Host) {
		return "", errors.New("RAG SSE endpoint must remain on the configured origin")
	}
	if err := policy.ValidateConfiguredURL(target.String(), true); err != nil {
		return "", errors.New("invalid RAG SSE endpoint")
	}
	return target.String(), nil
}

// SearchThirdPartyRAG queries an external/third-party RAG URL to retrieve relevant historical memories/knowledge.
func SearchThirdPartyRAG(ctx context.Context, query string) ([]types.Memory, error) {
	ctx = withRAGSession(ctx)
	cfg := config.Get()
	ragURL := cfg.RAG.SearchURL
	if ragURL == "" {
		return nil, nil // No third-party RAG URL configured
	}

	method := cfg.RAG.SearchMethod
	if method == "" {
		method = "GET"
	}

	taskID := logger.TaskID(ctx)
	log.Info("Querying third-party RAG", "task_id", taskID, "origin", ragLogOrigin(ragURL), "method", method)
	upperMethod := strings.ToUpper(strings.TrimSpace(method))
	if upperMethod == "MCP" || upperMethod == "JSON-RPC" || isStreamableMCPURL(ragURL) {
		return queryMCP(ctx, ragURL, cfg.RAG.Authorization, query)
	}

	// First attempt: try sending the request as configured
	mems, err := doRAGRequest(ctx, ragURL, method, query, cfg.RAG.Authorization, false)
	if err != nil {
		// Self-healing: if the endpoint is an MCP server and rejected our payload
		// with an invalid message version / expected 2.0 error, or session init error, retry as JSON-RPC 2.0 with handshake.
		if requiresMCPInitialization(err) {
			log.Warn("Detected MCP server requiring initialization, launching MCP client query", "task_id", taskID, "origin", ragLogOrigin(ragURL))
			return queryMCP(ctx, ragURL, cfg.RAG.Authorization, query)
		}
		return nil, err
	}

	return mems, nil
}

func doRAGRequest(ctx context.Context, ragURL, method, query, auth string, forceJSONRPC bool) ([]types.Memory, error) {
	var req *http.Request
	var err error
	var requestBody []byte

	upperMethod := strings.ToUpper(method)
	isJSONRPC := forceJSONRPC || upperMethod == "MCP" || upperMethod == "JSON-RPC" || (upperMethod == "POST" && strings.Contains(ragURL, "/tools/call"))

	if isJSONRPC {
		cfg := config.Get()
		toolName := cfg.RAG.ToolName
		if toolName == "" {
			toolName = "search"
		}
		payload := map[string]any{
			"jsonrpc": "2.0",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": buildSearchArguments(query),
			},
			"id": 1,
		}
		jsonBytes, marErr := json.Marshal(payload)
		if marErr != nil {
			return nil, fmt.Errorf("failed to marshal JSON-RPC request: %w", marErr)
		}
		requestBody = jsonBytes
		req, err = http.NewRequestWithContext(ctx, "POST", ragURL, bytes.NewBuffer(jsonBytes))
		if err != nil {
			return nil, fmt.Errorf("failed to create JSON-RPC POST request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
	} else if upperMethod == "POST" {
		body := map[string]string{"query": query}
		jsonBytes, marErr := json.Marshal(body)
		if marErr != nil {
			return nil, fmt.Errorf("failed to marshal query to JSON: %w", marErr)
		}
		requestBody = jsonBytes
		req, err = http.NewRequestWithContext(ctx, "POST", ragURL, bytes.NewBuffer(jsonBytes))
		if err != nil {
			return nil, fmt.Errorf("failed to create POST request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
	} else {
		// GET
		parsedURL, parseErr := url.Parse(ragURL)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid third-party RAG URL: %w", parseErr)
		}
		q := parsedURL.Query()
		q.Set("q", query)
		q.Set("query", query)
		parsedURL.RawQuery = q.Encode()

		req, err = http.NewRequestWithContext(ctx, "GET", parsedURL.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create GET request: %w", err)
		}
	}

	logRAGRequest(ctx, "third_party_rag", req.Method, req.URL.String(), requestBody)

	req.Header.Set("Accept", "application/json, text/event-stream")

	if auth != "" {
		authVal := auth
		if !strings.HasPrefix(strings.ToLower(authVal), "bearer ") {
			authVal = "Bearer " + authVal
		}
		req.Header.Set("Authorization", authVal)
	}

	started := time.Now()
	resp, err := doRAGHTTP(req)
	if err != nil {
		logRAGFailure(ctx, "third_party_rag", req.Method, req.URL.String(), started, err)
		return nil, fmt.Errorf("HTTP request to third-party RAG failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logRAGResponse(ctx, "third_party_rag", req.Method, req.URL.String(), started, resp.StatusCode, nil)
		return nil, readRAGHTTPError(resp)
	}

	bodyBytes, err := readRAGResponse(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	logRAGResponse(ctx, "third_party_rag", req.Method, req.URL.String(), started, resp.StatusCode, bodyBytes)

	return parseRAGResponse(ctx, bodyBytes)
}

func parseRAGResponse(ctx context.Context, data []byte) ([]types.Memory, error) {
	dataStr := string(data)
	if strings.Contains(dataStr, "data:") {
		lines := strings.Split(dataStr, "\n")
		var jsonData string
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "data:") {
				jsonData = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				break
			}
		}
		if jsonData != "" {
			data = []byte(jsonData)
		}
	}
	// Try parsing as JSON-RPC 2.0 response first
	var rpcResp struct {
		JSONRPC string `json:"jsonrpc"`
		Result  struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &rpcResp); err == nil && rpcResp.JSONRPC == "2.0" {
		if rpcResp.Error != nil {
			return nil, fmt.Errorf("MCP JSON-RPC error: %s (code %d)", rpcResp.Error.Message, rpcResp.Error.Code)
		}
		if rpcResp.Result.IsError {
			var errMsg []string
			for _, content := range rpcResp.Result.Content {
				if content.Type == "text" && content.Text != "" {
					errMsg = append(errMsg, content.Text)
				}
			}
			if len(errMsg) > 0 {
				return nil, fmt.Errorf("MCP tool execution error: %s", strings.Join(errMsg, "; "))
			}
			return nil, fmt.Errorf("MCP tool execution failed (isError: true)")
		}
		var allMemories []types.Memory
		for _, content := range rpcResp.Result.Content {
			if content.Type == "text" && content.Text != "" {
				allMemories = append(allMemories, memoriesFromMCPText(ctx, content.Text, len(allMemories)+1)...)
			}
		}
		if len(allMemories) > 0 {
			return allMemories, nil
		}
	}

	// Try parsing as simple array of Memory objects first
	var list []types.Memory
	if err := json.Unmarshal(data, &list); err == nil && len(list) > 0 {
		return list, nil
	}

	// Try parsing as a map of slices, extracting standard fields dynamically
	var rawMap map[string]any
	if err := json.Unmarshal(data, &rawMap); err == nil {
		// Look for common keys containing lists of matches/memories
		for _, key := range []string{"results", "memories", "items", "documents", "data", "matches"} {
			if val, ok := rawMap[key]; ok {
				if sliceVal, isSlice := val.([]any); isSlice {
					return parseSliceToMemories(sliceVal), nil
				}
			}
		}
	}

	// Also support parsing raw slice of generic maps if it was parsed as []any directly
	var rawSlice []any
	if err := json.Unmarshal(data, &rawSlice); err == nil {
		return parseSliceToMemories(rawSlice), nil
	}

	return nil, fmt.Errorf("unable to parse third-party RAG response")
}

func memoriesFromMCPText(ctx context.Context, text string, startID int) []types.Memory {
	if mems, err := parseRAGResponse(ctx, []byte(text)); err == nil && len(mems) > 0 {
		return mems
	}
	if mems := parseRAGTextFragments(text, startID); len(mems) > 0 {
		return mems
	}

	limit := config.Get().RAG.MaxRawFallbackBytes
	if limit <= 0 {
		limit = 4000
	}
	trimmed, truncated := truncateUTF8Bytes(strings.TrimSpace(text), limit, "\n[truncated raw RAG response]")
	if truncated {
		log.Warn("truncated unstructured third-party RAG response", "task_id", logger.TaskID(ctx), "original_bytes", len(text), "included_bytes", len(trimmed), "limit_bytes", limit)
	}
	return []types.Memory{{ID: fmt.Sprintf("mem-ext-%d", startID), KeyFindings: trimmed}}
}

// parseRAGTextFragments handles the common human-readable MCP response format:
// "## 片段N", followed by optional 标题/内容/来源 fields. Splitting before
// reranking prevents one multi-document response from becoming a huge memory.
func parseRAGTextFragments(text string, startID int) []types.Memory {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var memories []types.Memory
	var title string
	var body []string
	started := false
	flush := func() {
		if !started {
			return
		}
		findings := strings.TrimSpace(strings.Join(body, "\n"))
		if title == "" && findings == "" {
			return
		}
		memories = append(memories, types.Memory{
			ID:          fmt.Sprintf("mem-ext-fragment-%d", startID+len(memories)),
			Goal:        title,
			KeyFindings: findings,
		})
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		compact := strings.ReplaceAll(trimmed, " ", "")
		if strings.HasPrefix(compact, "##片段") {
			flush()
			started = true
			title = ""
			body = nil
			continue
		}
		if !started {
			continue
		}
		if value, ok := trimFieldPrefix(trimmed, "标题"); ok {
			title = value
			continue
		}
		if value, ok := trimFieldPrefix(trimmed, "内容"); ok {
			if value != "" {
				body = append(body, value)
			}
			continue
		}
		body = append(body, line)
	}
	flush()
	return memories
}

func trimFieldPrefix(line, field string) (string, bool) {
	for _, separator := range []string{":", "："} {
		prefix := field + separator
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix)), true
		}
	}
	return "", false
}

func truncateUTF8Bytes(value string, limit int, suffix string) (string, bool) {
	if limit <= 0 || len(value) <= limit {
		return value, false
	}
	allowed := limit - len(suffix)
	if allowed < 0 {
		allowed = limit
		suffix = ""
	}
	cut := 0
	for index := range value {
		if index > allowed {
			break
		}
		cut = index
	}
	if cut == 0 && allowed > 0 {
		for _, r := range value {
			encoded := string(r)
			if len(encoded) > allowed {
				break
			}
			cut = len(encoded)
			break
		}
	}
	return value[:cut] + suffix, true
}

func parseSliceToMemories(slice []any) []types.Memory {
	var memories []types.Memory
	for _, item := range slice {
		itemMap, isMap := item.(map[string]any)
		if !isMap {
			continue
		}

		mem := types.Memory{}

		// 1. Extract ID
		if id, ok := getStringField(itemMap, "id", "uuid"); ok {
			mem.ID = id
		} else {
			mem.ID = fmt.Sprintf("mem-ext-%d", len(memories)+1)
		}

		// 2. Extract Goal
		if goal, ok := getStringField(itemMap, "goal", "title", "query", "task"); ok {
			mem.Goal = goal
		}

		// 3. Extract Key Findings
		if findings, ok := getStringField(itemMap, "key_findings", "findings", "content", "text", "snippet", "body", "description"); ok {
			mem.KeyFindings = findings
		}

		// 4. Extract Final Answer
		if answer, ok := getStringField(itemMap, "final_answer", "answer", "result", "output"); ok {
			mem.FinalAnswer = answer
		}

		memories = append(memories, mem)
	}
	return memories
}

func getStringField(m map[string]any, keys ...string) (string, bool) {
	for _, key := range keys {
		if val, ok := m[key]; ok {
			if strVal, isStr := val.(string); isStr {
				return strVal, true
			}
		}
	}
	return "", false
}

func queryMCP(ctx context.Context, ragURL, auth, query string) ([]types.Memory, error) {
	ctx = withRAGSession(ctx)
	if isStreamableMCPURL(ragURL) {
		log.Info("Running MCP Streamable HTTP initialization", "task_id", logger.TaskID(ctx), "origin", ragLogOrigin(ragURL))
		return doMCPHandshakeAndCall(ctx, ragURL, auth, query, nil)
	}

	log.Info("Attempting MCP SSE handshake", "task_id", logger.TaskID(ctx), "origin", ragLogOrigin(ragURL))

	// Create SSE GET request
	req, err := http.NewRequestWithContext(ctx, "GET", ragURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if auth != "" {
		authVal := auth
		if !strings.HasPrefix(strings.ToLower(authVal), "bearer ") {
			authVal = "Bearer " + authVal
		}
		req.Header.Set("Authorization", authVal)
	}

	logRAGRequest(ctx, "mcp_sse_handshake", req.Method, req.URL.String(), nil)

	started := time.Now()
	resp, err := doRAGHTTP(req)
	if err != nil {
		logRAGFailure(ctx, "mcp_sse_handshake", req.Method, req.URL.String(), started, err)
		return nil, err
	}
	defer resp.Body.Close()

	logRAGResponse(ctx, "mcp_sse_handshake", req.Method, req.URL.String(), started, resp.StatusCode, nil)

	// Capture initial session headers from GET response (e.g. Mcp-Session-Id, Cookie etc. are handled by CookieJar)
	initialHeaders := make(map[string]string)
	for _, key := range []string{"Mcp-Session-Id", "X-Session-Id", "Session-Id", "mcp-session-id", "x-session-id", "session-id"} {
		if val := resp.Header.Get(key); val != "" {
			initialHeaders[key] = val
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		endpointURL, readErr := readMCPSSEEndpoint(ctx, resp.Body)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(readErr, errRAGResponseLimit) {
			return nil, readErr
		}
		if errors.Is(readErr, context.DeadlineExceeded) {
			log.Warn("Timeout waiting for SSE endpoint event, falling back to direct POST", "task_id", logger.TaskID(ctx))
		}
		if readErr == nil && endpointURL != "" {
			postURL, err := resolveRAGEndpoint(ragURL, endpointURL)
			if err != nil {
				return nil, err
			}
			return doMCPHandshakeAndCall(ctx, postURL, auth, query, initialHeaders)
		}
	}

	// Fallback/Direct: if it wasn't an SSE endpoint or SSE connection failed/timed out,
	// run the 3-step initialization flow directly on ragURL.
	_ = resp.Body.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	log.Info("Running direct MCP initialization on URL", "task_id", logger.TaskID(ctx), "origin", ragLogOrigin(ragURL))
	return doMCPHandshakeAndCall(ctx, ragURL, auth, query, initialHeaders)
}

func isStreamableMCPURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	path := strings.TrimSuffix(strings.ToLower(parsed.Path), "/")
	return path == "/mcp" || strings.HasSuffix(path, "/mcp")
}

func doMCPHandshakeAndCall(ctx context.Context, postURL, auth, query string, initialHeaders map[string]string) ([]types.Memory, error) {
	ctx = withRAGSession(ctx)
	authVal := auth
	if authVal != "" && !strings.HasPrefix(strings.ToLower(authVal), "bearer ") {
		authVal = "Bearer " + authVal
	}

	// Create sessionHeaders copy
	sessionHeaders := make(map[string]string)
	for k, v := range initialHeaders {
		sessionHeaders[k] = v
	}

	// Step 1: initialize
	initPayload := map[string]any{
		"jsonrpc": "2.0",
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "ai-agent",
				"version": "1.0.0",
			},
		},
		"id": 1,
	}
	var initResp any
	respHeaders, err := sendJSONRPCWithHeaders(ctx, postURL, authVal, initPayload, &initResp, sessionHeaders)
	if err != nil {
		return nil, fmt.Errorf("MCP initialize failed: %w", err)
	}

	// Propagate session headers returned by the server
	for _, key := range []string{"Mcp-Session-Id", "X-Session-Id", "Session-Id", "mcp-session-id", "x-session-id", "session-id"} {
		if val := respHeaders.Get(key); val != "" {
			sessionHeaders[key] = val
		}
	}

	// Step 2: initialized notification
	initializedPayload := map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}
	_, err = sendJSONRPCWithHeaders(ctx, postURL, authVal, initializedPayload, nil, sessionHeaders)
	if err != nil {
		return nil, fmt.Errorf("MCP initialized notification failed: %w", err)
	}

	// Step 3: tools/call search
	cfg := config.Get()
	toolName := cfg.RAG.ToolName
	if toolName == "" {
		toolName = "search"
	}
	toolPayload := map[string]any{
		"jsonrpc": "2.0",
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": buildSearchArguments(query),
		},
		"id": 2,
	}
	var rpcResp struct {
		JSONRPC string `json:"jsonrpc"`
		Result  struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_, err = sendJSONRPCWithHeaders(ctx, postURL, authVal, toolPayload, &rpcResp, sessionHeaders)
	if err != nil {
		return nil, fmt.Errorf("MCP tools/call failed: %w", err)
	}

	if rpcResp.Error != nil {
		return nil, fmt.Errorf("MCP JSON-RPC error: %s (code %d)", rpcResp.Error.Message, rpcResp.Error.Code)
	}
	if rpcResp.Result.IsError {
		var errMsg []string
		for _, content := range rpcResp.Result.Content {
			if content.Type == "text" && content.Text != "" {
				errMsg = append(errMsg, content.Text)
			}
		}
		if len(errMsg) > 0 {
			return nil, fmt.Errorf("MCP tool execution error: %s", strings.Join(errMsg, "; "))
		}
		return nil, fmt.Errorf("MCP tool execution failed (isError: true)")
	}

	var allMemories []types.Memory
	for _, content := range rpcResp.Result.Content {
		if content.Type == "text" && content.Text != "" {
			allMemories = append(allMemories, memoriesFromMCPText(ctx, content.Text, len(allMemories)+1)...)
		}
	}

	return allMemories, nil
}

func sendJSONRPCWithHeaders(ctx context.Context, postURL, auth string, payload any, respTarget any, extraHeaders map[string]string) (http.Header, error) {
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", postURL, bytes.NewBuffer(jsonBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	logRAGRequest(ctx, "mcp_jsonrpc", req.Method, req.URL.String(), jsonBytes)

	started := time.Now()
	resp, err := doRAGHTTP(req)
	if err != nil {
		logRAGFailure(ctx, "mcp_jsonrpc", req.Method, req.URL.String(), started, err)
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logRAGResponse(ctx, "mcp_jsonrpc", req.Method, req.URL.String(), started, resp.StatusCode, nil)
		return nil, readRAGHTTPError(resp)
	}

	bodyBytes, err := readRAGResponse(resp.Body)
	if err != nil {
		return nil, err
	}
	rawBodyBytes := bodyBytes

	// Parse SSE-wrapped JSON-RPC responses (e.g. data: {"jsonrpc": "2.0", ...})
	bodyStr := string(bodyBytes)
	if strings.Contains(bodyStr, "data:") {
		lines := strings.Split(bodyStr, "\n")
		var jsonData string
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "data:") {
				jsonData = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				break
			}
		}
		if jsonData != "" {
			bodyBytes = []byte(jsonData)
		}
	}

	logRAGResponse(ctx, "mcp_jsonrpc", req.Method, req.URL.String(), started, resp.StatusCode, rawBodyBytes)
	if !bytes.Equal(rawBodyBytes, bodyBytes) {
		logRAGResponse(ctx, "mcp_jsonrpc_parsed_sse_data", req.Method, req.URL.String(), started, resp.StatusCode, bodyBytes)
	}

	if respTarget != nil {
		if err := json.Unmarshal(bodyBytes, respTarget); err != nil {
			return nil, err
		}
	}
	return resp.Header, nil
}

func ragLogOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "invalid"
	}
	return u.Scheme + "://" + u.Host
}

func logRAGRequest(ctx context.Context, kind, method, targetURL string, body []byte) {
	log.Info("RAG request", "task_id", logger.TaskID(ctx), "kind", kind,
		"method", method, "origin", ragLogOrigin(targetURL), "body_len", len(body))
}

func logRAGResponse(ctx context.Context, kind, method, targetURL string, started time.Time, statusCode int, body []byte) {
	log.Info("RAG response", "task_id", logger.TaskID(ctx), "kind", kind,
		"method", method, "origin", ragLogOrigin(targetURL), "status", statusCode, "body_len", len(body),
		"duration_ms", time.Since(started).Milliseconds())
}

func logRAGFailure(ctx context.Context, kind, method, targetURL string, started time.Time, err error) {
	log.Warn("RAG request failed", "task_id", logger.TaskID(ctx), "kind", kind,
		"method", method, "origin", ragLogOrigin(targetURL),
		"duration_ms", time.Since(started).Milliseconds(), "error", err)
}

func ragResponsePreview(body []byte, limit int) (string, bool) {
	// HTTP bodies are untrusted bytes. Normalize malformed sequences first, then
	// truncate only at rune boundaries so slog/OTel never receives invalid UTF-8.
	valid := strings.ToValidUTF8(string(body), "�")
	return truncateUTF8Bytes(valid, limit, "")
}

func buildSearchArguments(query string) map[string]any {
	topK, minScore := 5, 0.0
	if cfg := config.Get(); cfg != nil {
		if cfg.RAG.SearchTopK > 0 {
			topK = cfg.RAG.SearchTopK
		}
		minScore = cfg.RAG.SearchMinScore
	}
	return map[string]any{
		"query":           query,
		"top_k":           topK,
		"min_score":       minScore,
		"rewrite":         false,
		"include_sources": true,
		"include_chunks":  true,
	}
}
