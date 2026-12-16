package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/promptmanager"
	"github.com/wuxujun/ai-agent/internal/store"
)

func (h *Handler) saveTenantPromptBody(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	catalog, ok := h.requireTenantPromptCatalog(c, ctx)
	if !ok {
		return
	}
	name := c.Query("name")
	if _, found := catalog.definition(name); !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "prompt was not found"})
		return
	}
	tenantName, err := promptmanager.TenantPromptName(catalog.tenantID, name)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "invalid tenant prompt scope"})
		return
	}
	var request struct {
		BaseVersion int             `json:"base_version"`
		Prompt      json.RawMessage `json:"prompt"`
	}
	reader := http.MaxBytesReader(c.Writer, c.Request.Body, promptmanager.MaxPromptBytes)
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	err = decoder.Decode(&request)
	if err == nil {
		err = decoder.Decode(new(json.RawMessage))
		switch err {
		case io.EOF:
			err = nil
		case nil:
			err = errors.New("invalid trailing data")
		}
	}
	var sizeErr *http.MaxBytesError
	switch {
	case errors.As(err, &sizeErr):
		writeTenantPromptSaveError(c, ctx, promptmanager.ErrPromptBodyTooLarge)
		return
	case err != nil || request.BaseVersion <= 0 || len(request.Prompt) == 0:
		c.JSON(http.StatusBadRequest, gin.H{"error": "base_version and prompt are required"})
		return
	}
	state, ok := h.store.(store.PromptInitializationStore)
	if !ok {
		writeTenantPromptSaveError(c, ctx, errPromptStateUnavailable)
		return
	}
	_, release, err := acquirePromptManagementLease(ctx, state, catalog.scope)
	if err != nil {
		writeTenantPromptSaveError(c, ctx, err)
		return
	}
	defer release()

	ctx = promptmanager.WithManagementConfig(ctx, catalog.config)
	prompt, created, err := promptmanager.GetManager().SavePromptBody(ctx, tenantName, request.BaseVersion, request.Prompt)
	if err != nil {
		writeTenantPromptSaveError(c, ctx, err)
		return
	}
	prompt.Name = name
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		log.Info("tenant prompt version saved", "tenant_id", catalog.tenantID, "actor_id", principalFromGin(c).ActorID,
			"base_version", request.BaseVersion, "version", prompt.Version)
	}
	c.JSON(status, gin.H{"prompt": prompt, "created": created})
}

func writeTenantPromptSaveError(c *gin.Context, ctx context.Context, err error) {
	switch {
	case errors.Is(err, promptmanager.ErrPromptVersionConflict), promptmanager.IsHTTPStatus(err, http.StatusConflict):
		c.JSON(http.StatusConflict, gin.H{"error": "the latest prompt version has changed", "code": "prompt_version_conflict"})
	case errors.Is(err, promptmanager.ErrInvalidPromptEdit):
		c.JSON(http.StatusBadRequest, gin.H{"error": "the edited body does not match the prompt type or message structure"})
	case errors.Is(err, promptmanager.ErrPromptReferenceEdit):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "code": "prompt_reference_edit"})
	case errors.Is(err, promptmanager.ErrEmptyPromptBody):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "code": "prompt_empty_body"})
	case errors.Is(err, promptmanager.ErrPromptBodyTooLarge):
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": err.Error()})
	case promptRequestTimedOut(ctx, err):
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "Langfuse prompt request timed out"})
	case errors.Is(err, errPromptStateUnavailable):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "prompt management is unavailable"})
	case promptmanager.IsHTTPStatus(err, http.StatusNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "prompt was not found"})
	case promptmanager.IsHTTPStatus(err, http.StatusBadRequest), promptmanager.IsHTTPStatus(err, http.StatusUnprocessableEntity):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "Langfuse rejected the prompt body"})
	default:
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not save the prompt to Langfuse"})
	}
}
