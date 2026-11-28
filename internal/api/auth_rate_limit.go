package api

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"sync"
	"time"
)

const authFailureCapacity = 60
const maxAuthFailureClients = 4096

type authFailureBucket struct {
	tokens  float64
	updated time.Time
}

var authFailures = struct {
	sync.Mutex
	clients map[string]authFailureBucket
}{clients: make(map[string]authFailureBucket)}

// ClientIP relies on Gin TrustedProxies being configured correctly; otherwise
// an attacker can forge X-Forwarded-For and bypass the per-client limit.
func beginAuthentication(c *gin.Context) bool {
	now := time.Now()
	ip := c.ClientIP()
	authFailures.Lock()
	bucket, ok := authFailures.clients[ip]
	if !ok {
		if len(authFailures.clients) >= maxAuthFailureClients {
			for key, entry := range authFailures.clients {
				if now.Sub(entry.updated) >= time.Minute {
					delete(authFailures.clients, key)
				}
			}
		}
		if len(authFailures.clients) >= maxAuthFailureClients {
			authFailures.Unlock()
			rejectAuthenticationRate(c)
			return false
		}
		bucket = authFailureBucket{tokens: authFailureCapacity, updated: now}
	}
	bucket.tokens = min(authFailureCapacity, bucket.tokens+now.Sub(bucket.updated).Seconds())
	bucket.updated = now
	// Reserve a token before verification to bound concurrent upstream requests.
	allowed := bucket.tokens >= 1
	if allowed {
		bucket.tokens--
	}
	authFailures.clients[ip] = bucket
	authFailures.Unlock()
	if !allowed {
		rejectAuthenticationRate(c)
	}
	return allowed
}

func finishAuthentication(c *gin.Context) {
	_, authenticated := c.Get(principalKey)
	if !authenticated && (c.Writer.Status() == http.StatusUnauthorized || c.Writer.Status() == http.StatusServiceUnavailable) {
		return
	}
	authFailures.Lock()
	defer authFailures.Unlock()
	ip := c.ClientIP()
	bucket, ok := authFailures.clients[ip]
	if ok {
		bucket.tokens = min(authFailureCapacity, bucket.tokens+1)
		authFailures.clients[ip] = bucket
	}
}

func rejectAuthenticationRate(c *gin.Context) {
	c.Header("Retry-After", "1")
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many authentication failures"})
}
