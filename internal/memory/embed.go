package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/llmprovider"
	"github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/telemetry"
	"google.golang.org/genai"
)

var log = logger.Component("memory")

const defaultGeminiEmbeddingModel = "gemini-embedding-001"

var geminiEmbeddingUnsupportedLocation atomic.Bool

// CosineSimilarity calculates the cosine similarity between two float vectors.
func CosineSimilarity(v1, v2 []float32) float32 {
	if len(v1) != len(v2) {
		if len(v1) > 0 && len(v2) > 0 {
			log.Warn("CosineSimilarity: mismatched embedding dimensions; RAG matching may be degraded", "dim1", len(v1), "dim2", len(v2))
		}
		return 0
	}
	if len(v1) == 0 {
		return 0
	}
	var dotProduct, norm1, norm2 float32
	for i := range v1 {
		dotProduct += v1[i] * v2[i]
		norm1 += v1[i] * v1[i]
		norm2 += v2[i] * v2[i]
	}
	if norm1 == 0 || norm2 == 0 {
		return 0
	}
	return dotProduct / float32(math.Sqrt(float64(norm1)*float64(norm2)))
}

// EmbeddingsCompatible reports whether two non-empty vectors can be compared.
// Equal dimensions are necessary (though model identity must also be kept
// stable by configuration when rebuilding an index).
func EmbeddingsCompatible(v1, v2 []float32) bool {
	return len(v1) > 0 && len(v1) == len(v2)
}

// GetEmbedding calculates the vector embedding for the given text.
// If the LLM provider has an API key, it calls the provider's API.
// Otherwise, or if the API call fails, it falls back to a deterministic local embedding.
func GetEmbedding(ctx context.Context, text string) ([]float32, error) {
	// If running under go test, always use local embedding to avoid external API calls
	if flag.Lookup("test.v") != nil {
		return localEmbedding(text), nil
	}

	cfg := llmcore.ConfigForScene(config.LLMSceneEmbedding)
	providerSpec, providerRegistered := llmprovider.Lookup(string(cfg.Provider))

	// If no API key is set, go straight to local fallback to avoid timeouts
	if cfg.APIKey == "" && cfg.Provider != "ollama" {
		return localEmbedding(text), nil
	}
	if providerRegistered && providerSpec.Protocol == llmprovider.ProtocolGemini && geminiEmbeddingUnsupportedLocation.Load() {
		log.Debug("Gemini embedding disabled for this process after unsupported location error; using local embedding", "task_id", logger.TaskID(ctx))
		return localEmbedding(text), nil
	}

	// Set a reasonable timeout for embedding generation
	embCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	if llmcore.TaskCostBudgetEnabled(embCtx) {
		log.Warn("remote embedding skipped because its token cost cannot be accounted under the task cost budget; using local embedding", "task_id", logger.TaskID(ctx))
		return localEmbedding(text), nil
	}
	if budgetErr := llmcore.ReserveTaskLLMCall(embCtx); budgetErr != nil {
		llmcore.ObserveReliabilityContext(embCtx, llmcore.ReliabilityEvent{Kind: llmcore.ReliabilityTaskBudgetRejected, Scene: config.LLMSceneEmbedding, Provider: string(cfg.Provider), Model: cfg.Model})
		log.Warn("remote embedding skipped by task LLM budget; using local embedding", "task_id", logger.TaskID(ctx), "error", budgetErr)
		return localEmbedding(text), nil
	}

	var vec []float32
	var err error
	started := time.Now()

	if !providerRegistered || !providerSpec.Supports(llmprovider.CapabilityEmbedding) {
		return localEmbedding(text), nil
	}
	switch providerSpec.Protocol {
	case llmprovider.ProtocolGemini:
		vec, err = getGeminiEmbedding(embCtx, text, cfg)
	case llmprovider.ProtocolOpenAIChat, llmprovider.ProtocolOpenAIResponses:
		vec, err = getOpenAIEmbedding(embCtx, text, cfg)
	case llmprovider.ProtocolOllama:
		vec, err = getOllamaEmbedding(embCtx, text, cfg)
	default:
		vec = localEmbedding(text)
	}

	if err != nil {
		if providerSpec.Protocol == llmprovider.ProtocolGemini && isUnsupportedLocationError(err) {
			if geminiEmbeddingUnsupportedLocation.CompareAndSwap(false, true) {
				log.Warn("Gemini embedding API is unavailable from current location; disabling remote Gemini embeddings for this process",
					"task_id", logger.TaskID(ctx),
					"error", err,
				)
			}
			return localEmbedding(text), nil
		}
		log.Warn("Remote embedding failed (falling back to local)", "task_id", logger.TaskID(ctx),
			"provider", string(cfg.Provider), "model", cfg.Model,
			"duration_ms", time.Since(started).Milliseconds(), "error", err)
		return localEmbedding(text), nil
	}

	log.Info("embedding request completed",
		"task_id", logger.TaskID(ctx),
		"provider", string(cfg.Provider),
		"model", cfg.Model,
		"input_len", len(text),
		"dimensions", len(vec),
		"duration_ms", time.Since(started).Milliseconds(),
	)
	return vec, nil
}

func getGeminiEmbedding(ctx context.Context, text string, cfg llmcore.Config) ([]float32, error) {
	client, err := llmcore.GetGeminiClient(cfg.APIKey, cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	model := cfg.Model
	if model == "" {
		model = defaultGeminiEmbeddingModel
	} else if strings.EqualFold(model, "text-embedding-004") {
		log.Warn("configured Gemini embedding model is not supported by Gemini API embedContent; using current text embedding model",
			"task_id", logger.TaskID(ctx),
			"configured_model", model,
			"fallback_model", defaultGeminiEmbeddingModel,
		)
		model = defaultGeminiEmbeddingModel
	}

	logEmbeddingRequest(ctx, "gemini", model, cfg.BaseURL, text)

	resp, err := client.Models.EmbedContent(ctx, model, genai.Text(text), nil)
	if err != nil {
		return nil, err
	}

	if len(resp.Embeddings) == 0 || len(resp.Embeddings[0].Values) == 0 {
		return nil, fmt.Errorf("empty embedding returned from Gemini")
	}

	return resp.Embeddings[0].Values, nil
}

func getOpenAIEmbedding(ctx context.Context, text string, cfg llmcore.Config) ([]float32, error) {
	model := cfg.Model
	if model == "" {
		model = "text-embedding-3-small"
	}

	// OpenAI embedding endpoint is usually v1/embeddings
	url := cfg.BaseURL
	if strings.HasSuffix(url, "/chat/completions") {
		url = strings.Replace(url, "/chat/completions", "/embeddings", 1)
	} else if strings.HasSuffix(url, "/responses") {
		url = strings.Replace(url, "/responses", "/embeddings", 1)
	} else if !strings.Contains(url, "/embeddings") {
		// Guess based on base URL
		url = strings.TrimSuffix(url, "/") + "/embeddings"
	}

	reqBody := map[string]any{
		"model": model,
		"input": text,
	}

	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	logEmbeddingRequest(ctx, "openai", model, url, text)

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")

	client := telemetry.NewHTTPClient(cfg.Timeout)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, (4<<10)+1))
		return nil, llmcore.NewHTTPStatusError(resp.StatusCode, resp.Header, nil)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > 4<<20 {
		return nil, fmt.Errorf("embedding response exceeds 4 MiB limit")
	}

	var m struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, fmt.Errorf("invalid embedding response")
	}

	if len(m.Data) == 0 {
		return nil, fmt.Errorf("empty embedding returned from OpenAI")
	}

	return m.Data[0].Embedding, nil
}

func getOllamaEmbedding(ctx context.Context, text string, cfg llmcore.Config) ([]float32, error) {
	model := config.Get().Embedding.Model
	if model == "" {
		model = "nomic-embed-text"
	}

	// Ollama embedding endpoint is usually v1/embeddings or /api/embeddings
	url := cfg.BaseURL
	if strings.HasSuffix(url, "/chat") {
		url = strings.Replace(url, "/chat", "/embeddings", 1)
	} else if !strings.Contains(url, "/embeddings") && !strings.HasSuffix(strings.TrimSuffix(url, "/"), "/api/embed") {
		url = strings.TrimSuffix(url, "/") + "/embeddings"
	}

	// Perform a quick health check to verify if the Ollama local service is running and embedding model is pulled.
	isLocal := strings.Contains(url, "localhost") || strings.Contains(url, "127.0.0.1")
	if isLocal {
		if err := llmcore.ProbeOllama(ctx, url, model); err != nil {
			return nil, err
		}
	}

	embCfg := config.Get().Embedding
	if embCfg.MaxInputChars > 0 {
		if runes := []rune(text); len(runes) > embCfg.MaxInputChars {
			text = string(runes[:embCfg.MaxInputChars])
		}
	}
	// /api/embed (current API) truncates inputs longer than the context window;
	// the legacy /api/embeddings endpoint returns HTTP 500 instead.
	modern := strings.HasSuffix(strings.TrimSuffix(url, "/"), "/api/embed")
	reqBody := map[string]any{"model": model}
	if modern {
		reqBody["input"] = text
		reqBody["truncate"] = true
	} else {
		reqBody["prompt"] = text
	}
	if embCfg.NumCtx > 0 {
		reqBody["options"] = map[string]any{"num_ctx": embCfg.NumCtx}
	}

	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	logEmbeddingRequest(ctx, "ollama", model, url, text)

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := telemetry.NewHTTPClient(cfg.Timeout)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		var ollamaErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(detail, &ollamaErr) == nil && ollamaErr.Error != "" {
			msg := []rune(ollamaErr.Error)
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return nil, fmt.Errorf("ollama embedding HTTP %d: %s", resp.StatusCode, string(msg))
		}
		return nil, llmcore.NewHTTPStatusError(resp.StatusCode, resp.Header, nil)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > 4<<20 {
		return nil, fmt.Errorf("embedding response exceeds 4 MiB limit")
	}

	var m struct {
		Embedding  []float32   `json:"embedding"`
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, fmt.Errorf("invalid embedding response")
	}
	if len(m.Embedding) == 0 && len(m.Embeddings) > 0 {
		m.Embedding = m.Embeddings[0]
	}
	if len(m.Embedding) == 0 {
		return nil, fmt.Errorf("empty embedding returned from Ollama")
	}

	return m.Embedding, nil
}

func isUnsupportedLocationError(err error) bool {
	if err == nil {
		return false
	}
	errText := strings.ToLower(err.Error())
	return strings.Contains(errText, "user location is not supported") ||
		(strings.Contains(errText, "failed_precondition") && strings.Contains(errText, "location"))
}

func logEmbeddingRequest(ctx context.Context, provider, model, url, input string) {
	taskID := logger.TaskID(ctx)
	if url == "" {
		log.Info("sending embedding request",
			"task_id", taskID,
			"provider", provider,
			"model", model,
			"input_len", len(input),
			// "input", input,
		)
		return
	}
	log.Info("sending embedding request",
		"task_id", taskID,
		"provider", provider,
		"model", model,
		"url", url,
		"input_len", len(input),
		// "input", input,
	)
}

func localEmbedding(text string) []float32 {
	vec := make([]float32, 128)
	words := strings.Fields(strings.ToLower(text))
	if len(words) == 0 {
		return vec
	}
	for _, word := range words {
		word = strings.Trim(word, ".,!?;:()[]{}'\"-")
		if len(word) == 0 {
			continue
		}
		// FNV-1a hash
		h := uint32(2166136261)
		for i := 0; i < len(word); i++ {
			h ^= uint32(word[i])
			h *= 16777619
		}
		idx := h % 128
		vec[idx] += 1.0
	}
	// Normalize to unit length
	var sumSq float32
	for _, val := range vec {
		sumSq += val * val
	}
	if sumSq > 0 {
		norm := float32(1.0 / math.Sqrt(float64(sumSq)))
		for i := range vec {
			vec[i] *= norm
		}
	}
	return vec
}

// ApplyTimeDecay calculates the time-decayed score of a memory based on its timestamp,
// reference time, and configured decay rate.
// The formula used is: decayed_score = score * e^(-decayRate * hours)
// A decayRate of 0.0 disables time decay, returning the original score.
func ApplyTimeDecay(score float32, timestamp time.Time, referenceTime time.Time, decayRate float64) float32 {
	if decayRate <= 0 {
		return score
	}
	hours := referenceTime.Sub(timestamp).Hours()
	if hours < 0 {
		hours = 0
	}
	decayFactor := float32(math.Exp(-decayRate * hours))
	return score * decayFactor
}
