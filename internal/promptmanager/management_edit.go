package promptmanager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
)

var (
	ErrPromptVersionConflict = errors.New("the latest prompt version has changed")
	ErrInvalidPromptEdit     = errors.New("prompt edit does not match the stored prompt type or message structure")
	ErrPromptReferenceEdit   = errors.New("new or changed Langfuse prompt references are not allowed")
	ErrEmptyPromptBody       = errors.New("prompt body must contain text")
	ErrPromptBodyTooLarge    = errors.New("prompt body is too large")
)

// SavePromptBody reads the latest raw version and creates a new version with
// only the body changed. The caller holds the tenant's management lease.
// An edit is a string for text, or the ordered text contents of chat messages.
func (pm *PromptManager) SavePromptBody(ctx context.Context, name string, baseVersion int, edit json.RawMessage) (PromptVersion, bool, error) {
	current, err := pm.readStoredPromptVersion(ctx, name, 0)
	if err != nil {
		return PromptVersion{}, false, err
	}
	if current.Version != baseVersion {
		return PromptVersion{}, false, ErrPromptVersionConflict
	}
	body, changed, err := editPromptBody(current.PromptVersion, edit)
	if err != nil {
		return PromptVersion{}, false, err
	}
	if !changed {
		prompt, err := publicPromptVersion(current.PromptVersion)
		return prompt, false, err
	}

	cfg := promptConfig(ctx)
	endpoint, err := buildPromptCollectionURL(cfg.Host)
	if err != nil {
		return PromptVersion{}, false, err
	}
	// Langfuse assigns latest and inherits the latest version's tags.
	// Provide an empty deployment label list, keeping label changes explicit.
	config := current.Config
	if string(config) == "null" {
		config = nil
	}
	payload, err := json.Marshal(struct {
		Name   string          `json:"name"`
		Type   string          `json:"type"`
		Prompt json.RawMessage `json:"prompt"`
		Config json.RawMessage `json:"config,omitempty"`
		Labels []string        `json:"labels"`
	}{name, current.Type, body, config, []string{}})
	if err != nil {
		return PromptVersion{}, false, err
	}
	if len(payload) > MaxPromptBytes {
		return PromptVersion{}, false, ErrPromptBodyTooLarge
	}

	var created PromptVersion
	if err := pm.managementJSON(ctx, http.MethodPost, endpoint, payload, &created); err != nil {
		return PromptVersion{}, false, err
	}
	if created.Name != current.Name || created.Type != current.Type || created.Version <= current.Version ||
		!slices.Contains(created.Labels, "latest") {
		return PromptVersion{}, false, errors.New("Langfuse returned an unexpected version after saving")
	}
	pm.mu.Lock()
	delete(pm.cache, promptCacheKey(cfg.Host, cfg.PublicKey, name, Selector{Label: "latest"}))
	pm.mu.Unlock()

	// Use the submitted raw body even if an upstream deployment expands
	// references in its creation response.
	created.Prompt = body
	prompt, err := publicPromptVersion(created)
	return prompt, true, err
}

func editPromptBody(current PromptVersion, edit json.RawMessage) (json.RawMessage, bool, error) {
	switch current.Type {
	case "text":
		var before, after *string
		if err := json.Unmarshal(current.Prompt, &before); err != nil || before == nil {
			return nil, false, errors.New("Langfuse returned an invalid text prompt")
		}
		if err := json.Unmarshal(edit, &after); err != nil || after == nil {
			return nil, false, ErrInvalidPromptEdit
		}
		if strings.TrimSpace(*after) == "" {
			return nil, false, ErrEmptyPromptBody
		}
		if addsPromptReference(*before, *after) {
			return nil, false, ErrPromptReferenceEdit
		}
		return edit, *before != *after, nil
	case "chat":
		return editChatPromptBody(current.Prompt, edit)
	default:
		return nil, false, errors.New("Langfuse returned an invalid prompt type")
	}
}

func editChatPromptBody(current, edit json.RawMessage) (json.RawMessage, bool, error) {
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(current, &messages); err != nil || messages == nil {
		return nil, false, errors.New("Langfuse returned an invalid chat prompt")
	}
	originalBody, err := json.Marshal(messages)
	if err != nil {
		return nil, false, err
	}
	var contents []*string
	if err := json.Unmarshal(edit, &contents); err != nil || len(contents) == 0 {
		return nil, false, ErrInvalidPromptEdit
	}
	index := 0
	changed := false
	hasText := false
	for _, fields := range messages {
		var messageType string
		_ = json.Unmarshal(fields["type"], &messageType)
		if messageType == "placeholder" || fields["content"] == nil {
			continue
		}
		var before *string
		if err := json.Unmarshal(fields["content"], &before); err != nil {
			return nil, false, errors.New("Langfuse returned an invalid chat message")
		}
		if before == nil {
			continue
		}
		if index == len(contents) || contents[index] == nil {
			return nil, false, ErrInvalidPromptEdit
		}
		after := *contents[index]
		index++
		hasText = hasText || strings.TrimSpace(after) != ""
		if addsPromptReference(*before, after) {
			return nil, false, ErrPromptReferenceEdit
		}
		if *before != after {
			replacement, err := json.Marshal(after)
			if err != nil {
				return nil, false, err
			}
			fields["content"] = replacement
			changed = true
		}
	}
	if index != len(contents) {
		return nil, false, ErrInvalidPromptEdit
	}
	if !hasText {
		return nil, false, ErrEmptyPromptBody
	}
	body, err := json.Marshal(messages)
	if err != nil {
		return nil, false, err
	}
	// Langfuse also searches across serialized chat fields. A delimiter
	// added to another message must not complete an existing partial tag.
	if addsPromptReference(string(originalBody), string(body)) {
		return nil, false, ErrPromptReferenceEdit
	}
	return body, changed, nil
}

// Managed edits may keep or remove existing references. A new reference could
// resolve another tenant's content when the runtime fetches the prompt.
func addsPromptReference(before, after string) bool {
	references := make(map[string]int)
	for _, token := range promptReferenceTags(before) {
		references[token]++
	}
	for _, token := range promptReferenceTags(after) {
		if references[token] == 0 {
			return true
		}
		references[token]--
	}
	return false
}

func promptReferenceTags(text string) []string {
	const marker = "@@@langfusePrompt"
	var tags []string
	for _, tail := range strings.Split(text, marker)[1:] {
		reference, _, closed := strings.Cut(tail, "@@@")
		if closed {
			tags = append(tags, reference)
			continue
		}
		tags = append(tags, tail+"\x00")
	}
	return tags
}
