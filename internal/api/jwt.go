package api

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/policy"
)

const (
	maxJWKSResponseBytes   = 1 << 20
	minJWKSRefreshInterval = 5 * time.Second
)

var tenantIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type cachedJWTKey struct {
	key       *rsa.PublicKey
	algorithm string
}

type jwtVerifier struct {
	config config.APIJWTConfig
	client *http.Client

	mu          sync.Mutex
	keys        map[string]cachedJWTKey
	expiresAt   time.Time
	refreshedAt time.Time
	// inflight is non-nil while one goroutine fetches JWKS outside mu. Other
	// callers that need fresh keys wait on it instead of starting a second
	// fetch; callers whose cached keys are still valid never wait.
	inflight *jwksFetch
	// fetchKeysFunc overrides the network fetch in tests.
	fetchKeysFunc func(context.Context) (map[string]cachedJWTKey, error)
}

type jwksFetch struct {
	done chan struct{}
	keys map[string]cachedJWTKey
	err  error
}

var jwtVerifierState struct {
	sync.Mutex
	config   config.APIJWTConfig
	verifier *jwtVerifier
}

func verifierFor(jwtConfig config.APIJWTConfig) *jwtVerifier {
	jwtVerifierState.Lock()
	defer jwtVerifierState.Unlock()
	if jwtVerifierState.verifier != nil && reflect.DeepEqual(jwtVerifierState.config, jwtConfig) {
		return jwtVerifierState.verifier
	}
	verifier := &jwtVerifier{
		config: jwtConfig,
		client: policy.ConfiguredHTTPClient(time.Duration(jwtConfig.JWKSRequestTimeoutSeconds)*time.Second, false),
	}
	// The JWKS location is operator-configured. Do not let a compromised issuer
	// redirect this server to an internal metadata or control-plane endpoint.
	verifier.client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	jwtVerifierState.config = jwtConfig
	jwtVerifierState.verifier = verifier
	return verifier
}

func (v *jwtVerifier) verify(ctx context.Context, rawToken string) (string, error) {
	allowedAlgorithms := make([]string, 0, len(v.config.AllowedAlgorithms))
	for _, algorithm := range v.config.AllowedAlgorithms {
		allowedAlgorithms = append(allowedAlgorithms, strings.ToUpper(strings.TrimSpace(algorithm)))
	}
	claims := jwt.MapClaims{}
	options := []jwt.ParserOption{
		jwt.WithValidMethods(allowedAlgorithms),
		jwt.WithIssuer(strings.TrimSpace(v.config.Issuer)),
		jwt.WithAudience(strings.TrimSpace(v.config.Audience)),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(time.Duration(v.config.ClockSkewSeconds) * time.Second),
	}
	token, err := jwt.ParseWithClaims(rawToken, claims, func(token *jwt.Token) (any, error) {
		if _, ok := token.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected JWT signing method %q", token.Method.Alg())
		}
		return v.keyFor(ctx, token)
	}, options...)
	if err != nil || token == nil || !token.Valid {
		logJWTRejected(ctx, v.config, rawToken, err)
		return "", errors.New("JWT validation failed")
	}
	tenantID, ok := claims[strings.TrimSpace(v.config.TenantClaim)].(string)
	tenantID = strings.TrimSpace(tenantID)
	if !ok || !tenantIDPattern.MatchString(tenantID) {
		return "", errors.New("JWT tenant claim is missing or invalid")
	}
	return tenantID, nil
}

func (v *jwtVerifier) keyFor(ctx context.Context, token *jwt.Token) (*rsa.PublicKey, error) {
	kid, _ := token.Header["kid"].(string)
	kid = strings.TrimSpace(kid)
	keys, err := v.cachedKeys(ctx, false)
	if err != nil {
		return nil, err
	}
	key, ok := selectJWTKey(keys, kid)
	if !ok {
		// A previously unseen key ID commonly means the issuer rotated its key.
		keys, err = v.cachedKeys(ctx, true)
		if err != nil {
			return nil, err
		}
		key, ok = selectJWTKey(keys, kid)
	}
	if !ok {
		return nil, errors.New("JWT signing key not found")
	}
	if key.algorithm != "" && key.algorithm != token.Method.Alg() {
		return nil, errors.New("JWT key algorithm does not match token algorithm")
	}
	return key.key, nil
}

func selectJWTKey(keys map[string]cachedJWTKey, kid string) (cachedJWTKey, bool) {
	if kid != "" {
		key, ok := keys[kid]
		return key, ok
	}
	if len(keys) != 1 {
		return cachedJWTKey{}, false
	}
	for _, key := range keys {
		return key, true
	}
	return cachedJWTKey{}, false
}

func (v *jwtVerifier) cachedKeys(ctx context.Context, forceRefresh bool) (map[string]cachedJWTKey, error) {
	v.mu.Lock()
	if !forceRefresh && len(v.keys) > 0 && time.Now().Before(v.expiresAt) {
		keys := v.keys
		v.mu.Unlock()
		return keys, nil
	}
	// Unknown-kid requests are unauthenticated input. Bound forced refreshes so
	// an attacker cannot turn arbitrary JWT headers into a JWKS request flood.
	if forceRefresh && len(v.keys) > 0 && time.Since(v.refreshedAt) < minJWKSRefreshInterval {
		keys := v.keys
		v.mu.Unlock()
		return keys, nil
	}
	fetch := v.inflight
	leader := fetch == nil
	if leader {
		fetch = &jwksFetch{done: make(chan struct{})}
		v.inflight = fetch
	}
	v.mu.Unlock()

	if leader {
		// The network call runs without holding mu, so requests with valid
		// cached keys are not blocked by a slow JWKS endpoint. The shared fetch
		// is detached from this request so one client's cancellation cannot
		// fail every waiter; fetchKeys applies its own timeout.
		fetcher := v.fetchKeys
		if v.fetchKeysFunc != nil {
			fetcher = v.fetchKeysFunc
		}
		keys, err := fetcher(context.WithoutCancel(ctx))
		v.mu.Lock()
		if err == nil {
			v.keys = keys
			v.refreshedAt = time.Now()
			v.expiresAt = v.refreshedAt.Add(time.Duration(v.config.JWKSCacheTTLSeconds) * time.Second)
		}
		fetch.keys, fetch.err = keys, err
		v.inflight = nil
		v.mu.Unlock()
		close(fetch.done)
	} else {
		select {
		case <-fetch.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fetch.err != nil {
		return nil, fetch.err
	}
	return fetch.keys, nil
}

func (v *jwtVerifier) fetchKeys(ctx context.Context) (map[string]cachedJWTKey, error) {
	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(v.config.JWKSRequestTimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, v.config.JWKSURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build JWKS request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	response, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch JWKS: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, fmt.Errorf("fetch JWKS: HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxJWKSResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read JWKS: %w", err)
	}
	if len(body) > maxJWKSResponseBytes {
		return nil, errors.New("JWKS response is too large")
	}
	var document struct {
		Keys []struct {
			KeyID         string   `json:"kid"`
			KeyType       string   `json:"kty"`
			Use           string   `json:"use"`
			KeyOperations []string `json:"key_ops"`
			Algorithm     string   `json:"alg"`
			Modulus       string   `json:"n"`
			Exponent      string   `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, fmt.Errorf("decode JWKS: %w", err)
	}
	keys := make(map[string]cachedJWTKey)
	for _, item := range document.Keys {
		if item.KeyType != "RSA" || (item.Use != "" && item.Use != "sig") || !allowsJWTVerification(item.KeyOperations) {
			continue
		}
		keyID := strings.TrimSpace(item.KeyID)
		if keyID == "" {
			continue
		}
		publicKey, err := rsaPublicKey(item.Modulus, item.Exponent)
		if err != nil {
			return nil, fmt.Errorf("decode JWKS key %q: %w", keyID, err)
		}
		if _, exists := keys[keyID]; exists {
			return nil, fmt.Errorf("JWKS contains duplicate key ID %q", keyID)
		}
		keys[keyID] = cachedJWTKey{key: publicKey, algorithm: strings.TrimSpace(item.Algorithm)}
	}
	if len(keys) == 0 {
		return nil, errors.New("JWKS contains no usable RSA signing keys")
	}
	return keys, nil
}

func allowsJWTVerification(operations []string) bool {
	if len(operations) == 0 {
		return true
	}
	for _, operation := range operations {
		if operation == "verify" {
			return true
		}
	}
	return false
}

func rsaPublicKey(encodedModulus, encodedExponent string) (*rsa.PublicKey, error) {
	modulusBytes, err := base64.RawURLEncoding.DecodeString(encodedModulus)
	if err != nil || len(modulusBytes) == 0 {
		return nil, errors.New("invalid RSA modulus")
	}
	exponentBytes, err := base64.RawURLEncoding.DecodeString(encodedExponent)
	if err != nil || len(exponentBytes) == 0 || len(exponentBytes) > 4 {
		return nil, errors.New("invalid RSA exponent")
	}
	exponent := 0
	for _, value := range exponentBytes {
		exponent = exponent<<8 | int(value)
	}
	if exponent < 3 || exponent%2 == 0 {
		return nil, errors.New("invalid RSA exponent")
	}
	modulus := new(big.Int).SetBytes(modulusBytes)
	if modulus.BitLen() < 2048 {
		return nil, errors.New("RSA signing key must be at least 2048 bits")
	}
	return &rsa.PublicKey{N: modulus, E: exponent}, nil
}

// logJWTRejected explains why a bearer JWT was rejected. The caller still
// returns a generic error to the client; only non-secret header and claim
// fields (alg, kid, iss, aud, exp) are logged, never the token or signature.
func logJWTRejected(ctx context.Context, cfg config.APIJWTConfig, rawToken string, err error) {
	reason := "invalid"
	switch {
	case err == nil:
	case errors.Is(err, jwt.ErrTokenMalformed):
		reason = "malformed"
	case errors.Is(err, jwt.ErrTokenExpired):
		reason = "expired"
	case errors.Is(err, jwt.ErrTokenNotValidYet), errors.Is(err, jwt.ErrTokenUsedBeforeIssued):
		reason = "not_valid_yet"
	case errors.Is(err, jwt.ErrTokenInvalidIssuer):
		reason = "issuer_mismatch"
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		reason = "audience_mismatch"
	case errors.Is(err, jwt.ErrTokenRequiredClaimMissing):
		reason = "required_claim_missing"
	case errors.Is(err, jwt.ErrTokenSignatureInvalid):
		reason = "signature_invalid"
	case errors.Is(err, jwt.ErrTokenUnverifiable):
		reason = "unverifiable" // key lookup, JWKS fetch or algorithm problem
	}
	attrs := []any{
		"task_id", logger.TaskID(ctx),
		"reason", reason,
		"expected_issuer", strings.TrimSpace(cfg.Issuer),
		"expected_audience", strings.TrimSpace(cfg.Audience),
		"allowed_algorithms", cfg.AllowedAlgorithms,
	}
	claims := jwt.MapClaims{}
	if parsed, _, parseErr := jwt.NewParser().ParseUnverified(rawToken, claims); parseErr == nil {
		kid, _ := parsed.Header["kid"].(string)
		attrs = append(attrs, "alg", parsed.Method.Alg(), "kid", kid, "iss", claims["iss"], "aud", claims["aud"])
		if exp, expErr := claims.GetExpirationTime(); expErr == nil && exp != nil {
			attrs = append(attrs, "exp", exp.UTC().Format(time.RFC3339))
		}
		_, hasTenant := claims[strings.TrimSpace(cfg.TenantClaim)]
		attrs = append(attrs, "tenant_claim", cfg.TenantClaim, "has_tenant_claim", hasTenant)
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	log.Warn("jwt rejected", attrs...)
}
