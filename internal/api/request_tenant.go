package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// applyRequestTenant lets an X-API-Key caller choose the tenant a new task is
// recorded under via the request's tenant_id field.
//
//   - Admin key (api.api_key or a tenant key with admin: true): tenant_id is
//     used as given; empty or absent falls back to "default".
//   - Non-admin tenant key: tenant_id may be empty or equal to the key's own
//     tenant; any other value is rejected with 403, so a tenant key can never
//     write into another tenant.
//   - Bearer / console callers: tenant_id must be empty or match the verified
//     identity; the tenant always comes from the credential.
//
// On success the effective principal is stored back on the request, so all
// later tenant lookups (workspace, budgets, wiki space) use the same tenant.
func applyRequestTenant(c *gin.Context, requested string) (Principal, bool) {
	principal := principalFromGin(c)
	requested = strings.TrimSpace(requested)
	if requested != "" && !tenantIDPattern.MatchString(requested) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
		return principal, false
	}
	if principal.ViaAPIKey && principal.Admin {
		tenantID := requested
		if tenantID == "" {
			tenantID = "default"
		}
		if tenantID != principal.TenantID {
			log.Info("task tenant set from request", "tenant_id", tenantID, "key_tenant", principal.TenantID)
			principal.TenantID = tenantID
			principal.ActorID = "api-key:" + tenantID
			setPrincipal(c, principal)
		}
		return principal, true
	}
	if requested != "" && requested != principal.TenantID {
		c.JSON(http.StatusForbidden, gin.H{"error": "tenant_id does not match the authenticated tenant"})
		return principal, false
	}
	return principal, true
}
