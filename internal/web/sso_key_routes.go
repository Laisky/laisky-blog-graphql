package web

import (
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/laisky-blog-graphql/internal/library/ssoredirect"
	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

func (h ssoCodeHandler) registerKeyRoutes(e *gin.Engine, prefix urlPrefixConfig) {
	for _, path := range ssoRoutePaths(prefix, "/sso/api-key/metadata") {
		e.GET(path, func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			key, err := jwt.SSOAPIKeyPublicKeyPEM()
			if err != nil {
				keyFailure(c, http.StatusServiceUnavailable)
				return
			}
			c.JSON(http.StatusOK, gin.H{"issuer": jwt.ScopedSSOIssuer, "algorithm": "EdDSA", "public_key_pem": key, "ttl_seconds": int(jwt.SSOAPIKeyTTL.Seconds())})
		})
	}

	for _, route := range []struct {
		path    string
		handler gin.HandlerFunc
	}{
		{"/sso/api-key/code", h.issueKeyCode}, {"/sso/api-key/select", h.selectKeyCode},
		{"/sso/api-key/list", h.listKeys}, {"/sso/api-key/introspect", h.introspectKey},
		{"/sso/api-key/refresh", h.refreshKey}, {"/sso/api-key/revoke", h.revokeKey},
	} {
		for _, path := range ssoRoutePaths(prefix, route.path) {
			e.POST(path, route.handler)
		}
	}
}

func keyClientEnabled(policy ssoredirect.Policy, clientID string) bool {
	client, ok := policy.Client(clientID)
	return ok && client.APIKeyLogin && client.LegacyTokenRedirect == ssoredirect.ModeDeny
}

// readKeyRequest applies the same bounded, duplicate-rejecting request parsing
// used by the existing code exchange; scoped credentials are header-only.
func readKeyRequest(c *gin.Context, body any, run func(string)) {
	cleanup, err := beginSSORequest(c)
	if err != nil {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	complete := false
	defer func() { _ = cleanup(complete) }()
	complete, err = decodeSSOBody(c, body)
	if err != nil {
		keyFailure(c, http.StatusBadRequest)
		return
	}
	header := c.GetHeader(ssoAuthorizationHeader)
	if len(c.Request.Header.Values(ssoAuthorizationHeader)) != 1 || !strings.HasPrefix(header, ssoBearerPrefix) || len(header) > ssoBodyLimit {
		keyFailure(c, http.StatusUnauthorized)
		return
	}
	secret := strings.TrimPrefix(header, ssoBearerPrefix)
	if secret == "" || strings.ContainsAny(secret, " \t\r\n") {
		keyFailure(c, http.StatusUnauthorized)
		return
	}
	run(secret)
}

func keyAuthorityFailure(c *gin.Context, err error) {
	if errors.Is(err, blogoneapi.ErrKeyIdentityUnavailable) {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	keyFailure(c, http.StatusUnauthorized)
}

func keyFailure(c *gin.Context, status int) {
	reason := ssoInvalidSession
	if status == http.StatusServiceUnavailable {
		reason = ssoUnavailable
	}
	if status == http.StatusBadRequest {
		reason = ssoInvalidRequest
	}
	c.JSON(status, gin.H{ssoErrorField: reason})
}

func (h ssoCodeHandler) issueKeyCode(c *gin.Context) {
	var bindings ssoCodeBindings
	readKeyRequest(c, &bindings, func(key string) {
		if len(key) > mcpauth.MaxAPIKeyLength {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		policy := loadSSORedirectPolicy(c)
		if !validSSOBindings(policy, bindings) || !keyClientEnabled(policy, bindings.ClientID) {
			keyFailure(c, http.StatusBadRequest)
			return
		}
		if h.db == nil || h.key.authenticate == nil || h.key.resolve == nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		if _, err := jwt.SSOAPIKeyPublicKeyPEM(); err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		owner, tokenID, err := h.key.authenticate(c.Request.Context(), key)
		if err != nil {
			keyAuthorityFailure(c, err)
			return
		}
		identity, err := h.key.resolve(c.Request.Context(), tokenID, owner, "")
		if err != nil {
			keyAuthorityFailure(c, err)
			return
		}
		h.issueScopedKeyCode(c, bindings, identity)
	})
}

// A username-authenticated user may select a named key belonging to themselves,
// without receiving or storing its long-lived secret. A key-origin token fails
// ordinary SSO verification and therefore cannot list/select other keys.
func (h ssoCodeHandler) selectKeyCode(c *gin.Context) {
	var request struct {
		ssoCodeBindings
		TokenID string `json:"token_id"`
	}
	readKeyRequest(c, &request, func(token string) {
		policy := loadSSORedirectPolicy(c)
		if !validSSOBindings(policy, request.ssoCodeBindings) || !keyClientEnabled(policy, request.ClientID) || !canonicalAPIKeyUUID(request.TokenID) {
			keyFailure(c, http.StatusBadRequest)
			return
		}
		if h.db == nil || h.key.user == nil || h.key.resolve == nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		if _, err := jwt.SSOAPIKeyPublicKeyPEM(); err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		user, err := h.key.user(c, token)
		if err != nil || user == nil || !user.IsActive() {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		identity, err := h.key.resolve(c.Request.Context(), request.TokenID, "", user.UID)
		if err != nil {
			keyAuthorityFailure(c, err)
			return
		}
		h.issueScopedKeyCode(c, request.ssoCodeBindings, identity)
	})
}

func (h ssoCodeHandler) listKeys(c *gin.Context) {
	var body struct{}
	readKeyRequest(c, &body, func(token string) {
		if h.key.user == nil || h.key.list == nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		user, err := h.key.user(c, token)
		if err != nil || user == nil || !user.IsActive() || user.OneAPIID <= 0 {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		keys, err := h.key.list(c.Request.Context(), user.OneAPIID)
		if err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		c.JSON(http.StatusOK, gin.H{"keys": keys})
	})
}
