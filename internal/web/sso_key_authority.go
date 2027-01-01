package web

import (
	"context"
	"time"

	"github.com/Laisky/errors/v2"
	ginMw "github.com/Laisky/gin-middlewares/v7"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	blogmodel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	blogservice "github.com/Laisky/laisky-blog-graphql/internal/web/blog/service"
)

// ssoKeyAuthority has no key-auth fallback. Every accepted grant must first
// prove the actual current owner and credential, then be rechecked by UUID
// against the authoritative shared database on each access/refresh.
type ssoKeyAuthority struct {
	authenticate func(context.Context, string) (blogoneapi.KeyIdentity, error)
	resolve      func(context.Context, string, string) (blogoneapi.KeyIdentity, error)
	user         func(*gin.Context, string) (*blogmodel.User, error)
	list         func(context.Context, int) ([]blogoneapi.NamedKey, error)
}

func newSSOKeyAuthority(s *blogservice.Blog) ssoKeyAuthority {
	return ssoKeyAuthority{
		authenticate: func(ctx context.Context, key string) (blogoneapi.KeyIdentity, error) {
			if err := authenticateAPIKey(ctx, key); err != nil {
				return blogoneapi.KeyIdentity{}, errors.WithStack(err)
			}
			identity, err := s.ResolvePresentedKey(ctx, key)
			return identity, errors.WithStack(err)
		},
		resolve: s.ResolveKeyIdentity,
		list:    s.ListNamedKeys,
		user: func(c *gin.Context, token string) (*blogmodel.User, error) {
			user, _, err := validateCurrentOrdinarySSO(s, c, token)
			return user, err
		},
	}
}

// validateCurrentOrdinarySSO is the shared live ordinary-session gate for
// named-key operations and both PKCE issue and redemption. It must not
// re-sign or upgrade the original token's authentication provenance.
func validateCurrentOrdinarySSO(s *blogservice.Blog, c *gin.Context, token string) (*blogmodel.User, time.Time, error) {
	expiry, err := validateSSOCodeToken(token)
	if err != nil {
		return nil, time.Time{}, err
	}
	request := c.Request.Clone(c.Request.Context())
	request.Header = c.Request.Header.Clone()
	request.Header.Set(ssoAuthorizationHeader, ssoBearerPrefix+token)
	original := c.Request
	c.Request = request
	defer func() { c.Request = original }()
	user, err := s.ValidateAndGetUser(ginMw.Ctx(c))
	if err != nil {
		return nil, time.Time{}, errors.Wrap(err, "validate active sso user")
	}
	return user, expiry, nil
}

// authenticateAPIKey reuses the installed, ordinary OneAPI key validator.
// No identity endpoint, second provider configuration, or altered quota rule.
func authenticateAPIKey(ctx context.Context, key string) error {
	settings := mcpauth.LoadValidationSettingsFromConfig()
	if !settings.Enabled {
		return errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	if err := mcpauth.Installed().VerifyFreshKey(ctx, key); err != nil {
		if mcpauth.IsUnavailable(err) {
			return errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
		}
		return errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
	}
	return nil
}

func canonicalAPIKeyUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}
