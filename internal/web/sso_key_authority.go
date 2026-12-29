package web

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"
	ginMw "github.com/Laisky/gin-middlewares/v7"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	blogmodel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	blogservice "github.com/Laisky/laisky-blog-graphql/internal/web/blog/service"
	billing "github.com/Laisky/laisky-blog-graphql/library/billing/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/httpclient"
)

const oneAPIIdentityPath = "/api/token/identity"

// ssoKeyAuthority has no key-auth fallback. Every accepted grant must first
// prove the actual current owner and credential, then be rechecked by UUID
// against the authoritative shared database on each access/refresh.
type ssoKeyAuthority struct {
	authenticate func(context.Context, string) (string, string, error)
	resolve      func(context.Context, string, string, string) (blogoneapi.KeyIdentity, error)
	user         func(*gin.Context, string) (*blogmodel.User, error)
	list         func(context.Context, int) ([]blogoneapi.NamedKey, error)
}

func newSSOKeyAuthority(s *blogservice.Blog) ssoKeyAuthority {
	return ssoKeyAuthority{
		authenticate: authenticateAPIKey,
		resolve:      s.ResolveKeyIdentity,
		list:         s.ListNamedKeys,
		user: func(c *gin.Context, token string) (*blogmodel.User, error) {
			if _, err := validateSSOCodeToken(token); err != nil {
				return nil, errors.WithStack(err)
			}
			request := c.Request.Clone(c.Request.Context())
			request.Header = c.Request.Header.Clone()
			request.Header.Set(ssoAuthorizationHeader, ssoBearerPrefix+token)
			original := c.Request
			c.Request = request
			defer func() { c.Request = original }()
			user, err := s.ValidateAndGetUser(ginMw.Ctx(c))
			return user, errors.WithStack(err)
		},
	}
}

// authenticateAPIKey consults the exact configured OneAPI origin, never follows
// redirects, does not cache the API key, and never logs its value or response.
func authenticateAPIKey(ctx context.Context, key string) (string, string, error) {
	settings := mcpauth.LoadValidationSettingsFromConfig()
	if !settings.Enabled {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	base := settings.BaseURL
	if base == "" && settings.Endpoint != "" {
		var ok bool
		base, ok = strings.CutSuffix(settings.Endpoint, mcpauth.OneAPITokenBalancePath)
		if !ok {
			return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
		}
	}
	if base == "" {
		base = billing.BillingAPI
	}
	release, err := mcpauth.Installed().AdmitIdentityCall(ctx, base)
	if err != nil {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	defer release()
	return fetchKeyIdentity(ctx, base, key, &http.Client{Timeout: ssoRequestTimeout})
}

// fetchKeyIdentity takes an injectable TLS client for synthetic authority
// qualification; it always copies it to forbid following redirects.
func fetchKeyIdentity(ctx context.Context, base, key string, client *http.Client) (string, string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(u.String(), "/")+oneAPIIdentityPath, nil)
	if err != nil {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	request.Header.Set(ssoAuthorizationHeader, ssoBearerPrefix+key)
	request.Header.Set("Accept", "application/json")
	httpclient.InjectTraceContext(request)
	client = httpclient.WithoutRedirects(client)
	response, err := client.Do(request)
	if err != nil {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	defer func() { _ = response.Body.Close() }()
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
	}
	if response.StatusCode != http.StatusOK || media != "application/json" {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || len(raw) > 4096 {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	var decoded struct {
		Success bool `json:"success"`
		Data    struct {
			UserUUID  string `json:"user_uuid"`
			TokenUUID string `json:"token_uuid"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &decoded) != nil || !decoded.Success || !canonicalAPIKeyUUID(decoded.Data.UserUUID) || !canonicalAPIKeyUUID(decoded.Data.TokenUUID) {
		return "", "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	return decoded.Data.UserUUID, decoded.Data.TokenUUID, nil
}

func canonicalAPIKeyUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}
