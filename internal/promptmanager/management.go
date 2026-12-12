package promptmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/policy"
)

// ManagementScope identifies a tenant and configured Langfuse project without
// persisting credentials. Secret-key rotation keeps the same scope.
func ManagementScope(tenantID string, cfg config.LangfuseConfig) (string, error) {
	endpoint, err := buildPromptCollectionURL(cfg.Host)
	if err != nil {
		return "", err
	}
	if err := policy.ValidateConfiguredURL(endpoint, true); err != nil {
		return "", err
	}
	base, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	base.Host = strings.ToLower(base.Host)
	base.RawQuery = base.Query().Encode()
	base.Fragment = ""
	if (base.Scheme == "https" && base.Port() == "443") || (base.Scheme == "http" && base.Port() == "80") {
		base.Host = strings.TrimSuffix(base.Host, ":"+base.Port())
	}
	input, err := json.Marshal([]string{tenantID, base.String(), cfg.PublicKey})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(input)
	return hex.EncodeToString(digest[:]), nil
}

type PromptMetadata struct {
	Name     string   `json:"name"`
	Versions []int    `json:"versions"`
	Labels   []string `json:"labels"`
}

type PromptVersion struct {
	Name    string          `json:"name"`
	Version int             `json:"version"`
	Labels  []string        `json:"labels"`
	Type    string          `json:"type"`
	Prompt  json.RawMessage `json:"prompt"`
}

type storedPromptVersion struct {
	PromptVersion
	Config json.RawMessage `json:"config,omitempty"`
}

type promptChatMessage struct {
	Type    string  `json:"type,omitempty"`
	Role    string  `json:"role,omitempty"`
	Content *string `json:"content,omitempty"`
	Name    string  `json:"name,omitempty"`
}

func (pm *PromptManager) ReadPromptMetadata(ctx context.Context, name string) (PromptMetadata, bool, error) {
	endpoint, err := buildPromptCollectionURL(promptConfig(ctx).Host)
	if err != nil {
		return PromptMetadata{}, false, err
	}
	target, err := url.Parse(endpoint)
	if err != nil {
		return PromptMetadata{}, false, err
	}
	query := target.Query()
	query.Set("name", name)
	query.Set("limit", "20")
	for page := 1; page <= 3; page++ {
		query.Set("page", strconv.Itoa(page))
		target.RawQuery = query.Encode()
		var response struct {
			Data []PromptMetadata `json:"data"`
			Meta struct {
				TotalPages int `json:"totalPages"`
			} `json:"meta"`
		}
		if err := pm.managementJSON(ctx, http.MethodGet, target.String(), nil, &response); err != nil {
			return PromptMetadata{}, false, err
		}
		if response.Data == nil {
			return PromptMetadata{}, false, errors.New("invalid Langfuse prompt list")
		}
		for _, prompt := range response.Data {
			if prompt.Name != name {
				continue
			}
			if len(prompt.Versions) == 0 || slices.Min(prompt.Versions) <= 0 {
				return PromptMetadata{}, false, errors.New("invalid Langfuse prompt versions")
			}
			slices.Sort(prompt.Versions)
			slices.Reverse(prompt.Versions)
			prompt.Versions = slices.Compact(prompt.Versions)
			return prompt, true, nil
		}
		if page >= response.Meta.TotalPages {
			return PromptMetadata{}, false, nil
		}
	}
	return PromptMetadata{}, false, errors.New("Langfuse prompt metadata exceeded pagination limit")
}

func (pm *PromptManager) ReadPromptVersion(ctx context.Context, name string, version int) (PromptVersion, error) {
	prompt, err := pm.readStoredPromptVersion(ctx, name, version)
	if err != nil {
		return PromptVersion{}, err
	}
	return publicPromptVersion(prompt.PromptVersion)
}

func (pm *PromptManager) readStoredPromptVersion(ctx context.Context, name string, version int) (storedPromptVersion, error) {
	selector := Selector{Version: version}
	if version == 0 {
		selector.Label = "latest"
	}
	endpoint, err := buildPromptURL(promptConfig(ctx).Host, name, selector)
	if err != nil {
		return storedPromptVersion{}, err
	}
	target, err := url.Parse(endpoint)
	if err != nil {
		return storedPromptVersion{}, err
	}
	query := target.Query()
	query.Set("resolve", "false")
	target.RawQuery = query.Encode()
	var prompt storedPromptVersion
	if err := pm.managementJSON(ctx, http.MethodGet, target.String(), nil, &prompt); err != nil {
		return storedPromptVersion{}, err
	}
	if prompt.Name != name || prompt.Version <= 0 || (version > 0 && prompt.Version != version) ||
		(version == 0 && !slices.Contains(prompt.Labels, "latest")) {
		return storedPromptVersion{}, errors.New("Langfuse returned an unexpected prompt version")
	}
	return prompt, nil
}

func publicPromptVersion(prompt PromptVersion) (PromptVersion, error) {
	switch prompt.Type {
	case "text":
		var content string
		if bytes.HasPrefix(prompt.Prompt, []byte{'"'}) && json.Unmarshal(prompt.Prompt, &content) == nil {
			return prompt, nil
		}
	case "chat":
		var messages []promptChatMessage
		if err := json.Unmarshal(prompt.Prompt, &messages); err == nil && messages != nil {
			prompt.Prompt, err = json.Marshal(messages)
			return prompt, err
		}
	}
	return PromptVersion{}, errors.New("Langfuse returned an invalid prompt body")
}

func (pm *PromptManager) managementJSON(ctx context.Context, method, endpoint string, payload []byte, dest any) error {
	cfg := promptConfig(ctx)
	if !cfg.Enabled || cfg.PublicKey == "" || cfg.SecretKey == "" {
		return errors.New("Langfuse prompt management is unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.SetBasicAuth(cfg.PublicKey, cfg.SecretKey)
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := pm.doPromptRequest(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && !(method == http.MethodPost && resp.StatusCode == http.StatusCreated) {
		return &HTTPStatusError{Method: req.Method, StatusCode: resp.StatusCode}
	}
	return decodePromptResponse(resp.Body, dest)
}
