package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	ginMw "github.com/Laisky/gin-middlewares/v7"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Laisky/laisky-blog-graphql/internal/library/ssoredirect"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

const (
	blogSSOOrigin              = ssoredirect.BlogRedirectURI
	ssoIssuerOrigin            = "https://sso.laisky.com"
	mcpIssuerOrigin            = "https://mcp.laisky.com"
	blogSSOClient              = ssoredirect.BlogClientID
	ssoCodeTTL                 = 60 * time.Second
	ssoRequestTimeout          = 5 * time.Second
	ssoBodyLimit               = 8192
	ssoErrorField              = "error"
	ssoExpiresInField          = "expires_in"
	ssoInvalidRequest          = "invalid_request"
	ssoInvalidGrant            = "invalid_grant"
	ssoInvalidSession          = "invalid_session"
	ssoUnavailable             = "temporarily_unavailable"
	ssoAuthorizationHeader     = "Authorization"
	ssoBearerPrefix            = "Bearer "
	ssoCodeTransportContextKey = "laisky.sso.code_transport"
)

type ssoCodeBindings struct {
	ClientID        string `json:"client_id"`
	RedirectURI     string `json:"redirect_uri"`
	State           string `json:"state"`
	Challenge       string `json:"code_challenge"`
	ChallengeMethod string `json:"code_challenge_method"`
}

type ssoCodeRecord struct {
	ssoCodeBindings
	Token  string `json:"token"`
	APIKey bool   `json:"api_key,omitempty"`
}

type ssoTokenRequest struct {
	ClientID    string `json:"client_id"`
	RedirectURI string `json:"redirect_uri"`
	Code        string `json:"code"`
	State       string `json:"state"`
	Verifier    string `json:"code_verifier"`
}

type ssoCodeHandler struct {
	db       *redis.Client
	validate func(*gin.Context, string) (time.Time, error)
	key      ssoKeyAuthority
}

// registerSSOCodeRoutes mounts the single-use code handoff for Blog and the registered
// clients in settings.web.sso.clients alongside the existing API prefix.
func registerSSOCodeRoutes(engine *gin.Engine, prefix urlPrefixConfig, resolver *Resolver) {
	var handler ssoCodeHandler
	if resolver != nil && resolver.args.Rdb != nil && resolver.args.BlogSvc != nil {
		handler.db = resolver.args.Rdb.GetDB().Client
		handler.key = newSSOKeyAuthority(resolver.args.BlogSvc)
		handler.validate = func(c *gin.Context, token string) (time.Time, error) {
			expiry, err := validateSSOCodeToken(token)
			if err != nil {
				return time.Time{}, err
			}
			request := c.Request.Clone(c.Request.Context())
			request.Header = c.Request.Header.Clone()
			request.Header.Set(ssoAuthorizationHeader, ssoBearerPrefix+token)
			original := c.Request
			c.Request = request
			defer func() { c.Request = original }()
			if _, err := resolver.args.BlogSvc.ValidateAndGetUser(ginMw.Ctx(c)); err != nil {
				return time.Time{}, errors.Wrap(err, "validate active sso user")
			}
			return expiry, nil
		}
	}
	for _, path := range ssoRoutePaths(prefix, "/sso/code") {
		engine.POST(path, handler.issue)
	}
	for _, path := range ssoRoutePaths(prefix, "/sso/token") {
		engine.POST(path, handler.redeem)
	}
	handler.registerKeyRoutes(engine, prefix)
}

// ssoRoutePaths preserves the existing public-root proxy fallback without broad new aliases.
func ssoRoutePaths(prefix urlPrefixConfig, suffix string) []string {
	paths := []string{prefix.join(suffix)}
	if prefix.public == "" && paths[0] != suffix {
		paths = append(paths, suffix)
	}
	return paths
}

// ssoCodeTransport restricts origins and preflights only for the new scoped code endpoints.
func ssoCodeTransport(prefix urlPrefixConfig) gin.HandlerFunc {
	paths := make(map[string]bool)
	serverOnly := make(map[string]bool)
	for _, suffix := range []string{"/sso/api-key/code", "/sso/api-key/select", "/sso/api-key/list"} {
		for _, path := range ssoRoutePaths(prefix, suffix) {
			paths[path] = false
		}
	}
	for _, suffix := range []string{"/sso/api-key/introspect", "/sso/api-key/refresh", "/sso/api-key/revoke"} {
		for _, path := range ssoRoutePaths(prefix, suffix) {
			paths[path] = false
			serverOnly[path] = true
		}
	}
	for _, path := range ssoRoutePaths(prefix, "/sso/code") {
		paths[path] = false
	}
	for _, path := range ssoRoutePaths(prefix, "/sso/token") {
		paths[path] = true
	}
	return func(c *gin.Context) {
		tokenEndpoint, matched := paths[c.Request.URL.Path]
		if !matched {
			c.Next()
			return
		}
		c.Set(ssoCodeTransportContextKey, true)
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		origin := c.GetHeader("Origin")
		// Redemption accepts the origin of any registered callback (always including Blog);
		// redeem then binds the origin to the requested client. Issuance stays issuer-only.
		allowed := origin == "" || loadSSORedirectPolicy(c).RedeemOriginAllowed(origin)
		if !tokenEndpoint {
			allowed = origin == "" || origin == ssoIssuerOrigin || origin == mcpIssuerOrigin
		}
		if serverOnly[c.Request.URL.Path] && origin != "" {
			allowed = false
		}
		if !allowed {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{ssoErrorField: ssoInvalidRequest})
			return
		}
		if origin != "" {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
			c.Header("Access-Control-Allow-Methods", "POST")
			c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		if c.Request.Method != http.MethodPost {
			c.Header("Allow", "POST, OPTIONS")
			c.AbortWithStatusJSON(http.StatusMethodNotAllowed, gin.H{ssoErrorField: ssoInvalidRequest})
			return
		}
		c.Next()
	}
}

// validateSSOCodeToken excludes legacy JWT fallback and requires a live, UUID-bound SSO bearer.
func validateSSOCodeToken(token string) (time.Time, error) {
	claims := new(jwt.UserClaims)
	if err := jwt.ParseSSOToken(token, claims); err != nil {
		return time.Time{}, errors.Wrap(err, "verify sso bearer")
	}
	if claims.ExpiresAt == nil || !claims.ExpiresAt.After(time.Now()) ||
		claims.Subject == "" || claims.Subject != claims.UID {
		return time.Time{}, errors.New("invalid sso claims")
	}
	if _, err := uuid.Parse(claims.UID); err != nil {
		return time.Time{}, errors.Wrap(err, "verify sso uid")
	}
	return claims.ExpiresAt.Time, nil
}

// ssoDigest derives a non-reversible Redis key or PKCE challenge from a public code or verifier.
func ssoDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// validSSOEntropy accepts the unpadded encoding of exactly 32 random bytes.
func validSSOEntropy(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == 32
}

// validSSOVerifier enforces RFC 7636's 43–128 unreserved-character verifier.
func validSSOVerifier(value string) bool {
	if len(value) < 43 || len(value) > 128 {
		return false
	}
	for _, ch := range value {
		if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') &&
			(ch < '0' || ch > '9') && !strings.ContainsRune("-._~", ch) {
			return false
		}
	}
	return true
}

// validSSOBindings admits only an exact registered callback (the built-in Blog root or a
// settings.web.sso.clients entry) with canonical state and an S256 challenge.
func validSSOBindings(policy ssoredirect.Policy, binding ssoCodeBindings) bool {
	return policy.ValidCodeBinding(binding.ClientID, binding.RedirectURI) &&
		validSSOEntropy(binding.State) && validSSOEntropy(binding.Challenge) && binding.ChallengeMethod == "S256"
}

// loadSSORedirectPolicy reads the registry once per request. An invalid configuration is
// logged and fails closed to the built-in Blog client.
func loadSSORedirectPolicy(c *gin.Context) ssoredirect.Policy {
	policy, err := ssoredirect.Load()
	if err != nil {
		ginMw.GetLogger(c).Error("sso redirect policy is invalid; only the built-in blog client is served", zap.Error(err))
	}
	return policy
}

// beginSSORequest bounds socket reads and downstream work before decoding a scoped SSO request.
// Its cleanup resets the connection deadline only after the entire request body reached EOF;
// rejected partial bodies retain the deadline so net/http cannot stall while draining them.
func beginSSORequest(c *gin.Context) (func(bool) error, error) {
	controller := http.NewResponseController(c.Writer)
	if err := controller.SetReadDeadline(time.Now().Add(ssoRequestTimeout)); err != nil {
		return nil, errors.Wrap(err, "set sso request read deadline")
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), ssoRequestTimeout)
	c.Request = c.Request.WithContext(ctx)
	return func(bodyComplete bool) error {
		cancel()
		if !bodyComplete {
			return nil
		}
		if err := controller.SetReadDeadline(time.Time{}); err != nil {
			return errors.Wrap(err, "reset sso request read deadline")
		}
		return nil
	}, nil
}

// decodeSSOBody bounds the full JSON body and rejects duplicate, unknown, trailing or query-carried fields.
// Its boolean reports complete body EOF independently of JSON validity for safe deadline cleanup.
func decodeSSOBody(c *gin.Context, target any) (bool, error) {
	contentType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if c.Request.URL.RawQuery != "" || err != nil || contentType != "application/json" {
		return false, errors.New("invalid sso request")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, ssoBodyLimit))
	if err != nil {
		return false, errors.Wrap(err, "read bounded sso body")
	}
	// Tokenizing the bounded object rejects duplicate keys, including escaped keys
	// and case variants that encoding/json otherwise treats as the same struct field.
	fields := json.NewDecoder(bytes.NewReader(raw))
	first, err := fields.Token()
	if err != nil || first != json.Delim('{') {
		return true, errors.New("invalid sso json object")
	}
	seen := make([]string, 0)
	for fields.More() {
		key, err := fields.Token()
		if err != nil {
			return true, errors.Wrap(err, "read sso json field")
		}
		name, ok := key.(string)
		if !ok {
			return true, errors.New("invalid sso json field")
		}
		// Match encoding/json's Unicode field aliases; comparisons stay bounded by the 8 KiB body.
		for _, prior := range seen {
			if strings.EqualFold(name, prior) {
				return true, errors.New("duplicate sso json field")
			}
		}
		seen = append(seen, name)
		var value json.RawMessage
		if err := fields.Decode(&value); err != nil {
			return true, errors.Wrap(err, "read sso json value")
		}
	}
	if _, err := fields.Token(); err != nil {
		return true, errors.Wrap(err, "read sso json end")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return true, errors.Wrap(err, "decode sso request")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return true, errors.New("trailing sso request")
	}
	return true, nil
}

// issue verifies an active SSO session and stores a random one-minute code for the registered
// client without returning its bearer.
func (h ssoCodeHandler) issue(c *gin.Context) {
	logger := ginMw.GetLogger(c).Named("sso_code.issue")
	fail := func(status int, reason string) {
		logger.Debug("sso code request rejected", zap.Int("status", status), zap.String("reason", reason))
		c.JSON(status, gin.H{ssoErrorField: reason})
	}

	cleanup, err := beginSSORequest(c)
	if err != nil {
		fail(http.StatusServiceUnavailable, ssoUnavailable)
		return
	}
	bodyComplete := false
	defer func() {
		if err := cleanup(bodyComplete); err != nil {
			logger.Debug("sso read deadline reset failed")
		}
	}()
	var bindings ssoCodeBindings
	bodyComplete, decodeErr := decodeSSOBody(c, &bindings)
	if decodeErr != nil || !validSSOBindings(loadSSORedirectPolicy(c), bindings) {
		fail(http.StatusBadRequest, ssoInvalidRequest)
		return
	}
	header := c.GetHeader(ssoAuthorizationHeader)
	if len(c.Request.Header.Values(ssoAuthorizationHeader)) != 1 ||
		!strings.HasPrefix(header, ssoBearerPrefix) || len(header) > ssoBodyLimit {
		fail(http.StatusUnauthorized, ssoInvalidSession)
		return
	}
	if h.db == nil || h.validate == nil {
		fail(http.StatusServiceUnavailable, ssoUnavailable)
		return
	}
	ctx := c.Request.Context()
	token := strings.TrimPrefix(header, ssoBearerPrefix)
	expiry, err := h.validate(c, token)
	if err != nil {
		fail(http.StatusUnauthorized, ssoInvalidSession)
		return
	}
	ttl := min(ssoCodeTTL, time.Until(expiry))
	if ttl < time.Second {
		fail(http.StatusUnauthorized, ssoInvalidSession)
		return
	}
	code, err := storeSSOCode(ctx, h.db, ssoCodeRecord{ssoCodeBindings: bindings, Token: token}, ttl)
	if err != nil {
		fail(http.StatusServiceUnavailable, ssoUnavailable)
		return
	}
	logger.Debug("issued scoped sso code")
	c.JSON(http.StatusOK, gin.H{"code": code, ssoExpiresInField: int64(ttl.Seconds())})
}

func newSSOReference() (string, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	if err != nil {
		return "", errors.Wrap(err, "generate scoped reference")
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// storeSSOCode publishes the same bounded one-use PKCE record for ordinary and
// key-origin SSO. The old record's JSON bytes remain unchanged.
func storeSSOCode(ctx context.Context, db *redis.Client, record ssoCodeRecord, ttl time.Duration) (string, error) {
	encoded, err := json.Marshal(record)
	if err != nil {
		return "", errors.Wrap(err, "encode sso code")
	}
	for range 3 {
		code, err := newSSOReference()
		if err != nil {
			return "", errors.WithStack(err)
		}
		inserted, err := db.SetNX(ctx, ssoredirect.CodeKeyPrefix(record.ClientID)+ssoDigest(code), encoded, ttl).Result()
		if err != nil {
			return "", errors.Wrap(err, "store sso code")
		}
		if inserted {
			return code, nil
		}
	}
	return "", errors.New("could not allocate scoped sso code")
}

// consumeSSOCode validates the exact serialized record before deleting it in the same Redis execution.
const consumeSSOCode = `local value = redis.call('GET', KEYS[1])
if not value or value ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])`

// redeem validates PKCE and callback bindings before atomically consuming a code and rechecking its active session.
func (h ssoCodeHandler) redeem(c *gin.Context) {
	logger := ginMw.GetLogger(c).Named("sso_code.redeem")
	fail := func(status int, reason string) {
		logger.Debug("sso code request rejected", zap.Int("status", status), zap.String("reason", reason))
		c.JSON(status, gin.H{ssoErrorField: reason})
	}

	cleanup, err := beginSSORequest(c)
	if err != nil {
		fail(http.StatusServiceUnavailable, ssoUnavailable)
		return
	}
	bodyComplete := false
	defer func() {
		if err := cleanup(bodyComplete); err != nil {
			logger.Debug("sso read deadline reset failed")
		}
	}()
	var request ssoTokenRequest
	policy := loadSSORedirectPolicy(c)
	bodyComplete, decodeErr := decodeSSOBody(c, &request)
	if decodeErr != nil || !policy.ValidCodeBinding(request.ClientID, request.RedirectURI) || !validSSOEntropy(request.Code) ||
		!validSSOEntropy(request.State) || !validSSOVerifier(request.Verifier) {
		fail(http.StatusBadRequest, ssoInvalidGrant)
		return
	}
	// A browser may redeem only from the origin of the client's own callback.
	if origin := c.GetHeader("Origin"); origin != "" {
		if expected, ok := policy.RedeemOrigin(request.ClientID, request.RedirectURI); !ok || origin != expected {
			fail(http.StatusForbidden, ssoInvalidRequest)
			return
		}
	}
	if len(c.Request.Header.Values(ssoAuthorizationHeader)) > 1 {
		fail(http.StatusBadRequest, ssoInvalidGrant)
		return
	}
	if h.db == nil || h.validate == nil {
		fail(http.StatusServiceUnavailable, ssoUnavailable)
		return
	}
	ctx := c.Request.Context()
	key := ssoredirect.CodeKeyPrefix(request.ClientID) + ssoDigest(request.Code)
	raw, err := h.db.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		fail(http.StatusBadRequest, ssoInvalidGrant)
		return
	}
	if err != nil {
		fail(http.StatusServiceUnavailable, ssoUnavailable)
		return
	}
	var record ssoCodeRecord
	if json.Unmarshal([]byte(raw), &record) != nil || !validSSOBindings(policy, record.ssoCodeBindings) ||
		record.ClientID != request.ClientID || record.RedirectURI != request.RedirectURI ||
		subtle.ConstantTimeCompare([]byte(record.State), []byte(request.State)) != 1 ||
		subtle.ConstantTimeCompare([]byte(record.Challenge), []byte(ssoDigest(request.Verifier))) != 1 {
		fail(http.StatusBadRequest, ssoInvalidGrant)
		return
	}
	if record.APIKey && (c.GetHeader("Origin") != "" || !keyClientEnabled(policy, request.ClientID)) {
		fail(http.StatusForbidden, ssoInvalidRequest)
		return
	}
	consumed, err := h.db.Eval(ctx, consumeSSOCode, []string{key}, raw).Int()
	if err != nil {
		fail(http.StatusServiceUnavailable, ssoUnavailable)
		return
	}
	if consumed != 1 {
		fail(http.StatusBadRequest, ssoInvalidGrant)
		return
	}
	if record.APIKey {
		h.redeemKeyCode(c, request, record)
		return
	}
	expiry, err := h.validate(c, record.Token)
	if err != nil || time.Until(expiry) < time.Second {
		fail(http.StatusBadRequest, ssoInvalidGrant)
		return
	}
	logger.Debug("redeemed scoped sso code")
	c.JSON(http.StatusOK, gin.H{"access_token": record.Token, "token_type": "Bearer", ssoExpiresInField: int64(time.Until(expiry).Seconds())})
}
