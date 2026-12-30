package web

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gconfig "github.com/Laisky/go-config/v2"
	"github.com/gin-gonic/gin"
	jwtLib "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/errors/v2"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	blogmodel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
	"github.com/Laisky/laisky-blog-graphql/library/log"
)

// TestSSOKeyIntegrationFixture is an opt-in native TLS provider for dependent
// browser/service contract qualification. It uses real source route handlers,
// signer and dedicated Redis. Authority identity fixtures are entirely synthetic.
// It never binds a non-loopback network listener or uses production credentials.
func TestSSOKeyIntegrationFixture(t *testing.T) {
	dir := os.Getenv("SSO_KEY_FIXTURE_DIR")
	if dir == "" {
		t.Skip("set isolated SSO_KEY_FIXTURE_DIR to start the consumer integration fixture")
	}
	require.True(t, strings.HasPrefix(dir, filepath.Join(os.TempDir(), "sso-key-integration-")))
	require.Equal(t, filepath.Clean(dir), dir)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.Zero(t, info.Mode().Perm()&0077)
	socket := filepath.Join(dir, "redis.sock")
	db := redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	size, err := db.DBSize(t.Context()).Result()
	require.NoError(t, err)
	require.Zero(t, size)
	configureSSOCodeFixture(t)
	old := gconfig.Shared.Get("settings.web.sso_api_key_jwt.private_key")
	_, signer, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(signer)
	require.NoError(t, err)
	gconfig.Shared.Set("settings.web.sso_api_key_jwt.private_key", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	t.Cleanup(func() { gconfig.Shared.Set("settings.web.sso_api_key_jwt.private_key", old) })
	callbacks := []any{"https://yt.laisky.com/auth/sso/callback"}
	if callback := os.Getenv("SSO_KEY_FIXTURE_REDIRECT_URI"); callback != "" && callback != callbacks[0] {
		callbacks = append(callbacks, callback)
	}
	configureSSOClientRegistryFixture(t, map[string]any{"metube": map[string]any{"redirect_uris": callbacks, "api_key_login": true}})
	type fixtureIdentity struct{ owner, uid, id string }
	first := fixtureIdentity{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	second := fixtureIdentity{first.owner, first.uid, uuid.NewString()}
	other := fixtureIdentity{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	firstAPIKey, secondAPIKey, otherAPIKey := "synthetic-key-first", "synthetic-key-second", "synthetic-key-other"
	keys := map[string]fixtureIdentity{firstAPIKey: first, secondAPIKey: second, otherAPIKey: other}
	var actualRepo *blogoneapi.Repo
	var actualClient *http.Client
	var actualURL string
	if source := os.Getenv("SSO_KEY_ONEAPI_FIXTURE_INFO"); source != "" {
		require.True(t, strings.HasPrefix(source, filepath.Join(os.TempDir(), "oneapi-key-integration-")))
		var authority struct {
			URL            string `json:"url"`
			TLSCAFile      string `json:"tls_ca_file"`
			DatabaseFile   string `json:"database_file"`
			FirstOwnerUUID string `json:"first_owner_uuid"`
			FirstOwnerID   int    `json:"first_owner_id"`
			OtherOwnerUUID string `json:"other_owner_uuid"`
			FirstKey       string `json:"first_key"`
			FirstKeyID     string `json:"first_key_id"`
			SecondKey      string `json:"second_key"`
			SecondKeyID    string `json:"second_key_id"`
			OtherKey       string `json:"other_key"`
			OtherKeyID     string `json:"other_key_id"`
		}
		raw, err := os.ReadFile(source)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &authority))
		parsed, err := url.Parse(authority.URL)
		require.NoError(t, err)
		require.Equal(t, "https", parsed.Scheme)
		require.Equal(t, "127.0.0.1", parsed.Hostname())
		for _, path := range []string{authority.TLSCAFile, authority.DatabaseFile} {
			require.Equal(t, filepath.Dir(source), filepath.Dir(path))
		}
		pemData, err := os.ReadFile(authority.TLSCAFile)
		require.NoError(t, err)
		roots := x509.NewCertPool()
		require.True(t, roots.AppendCertsFromPEM(pemData))
		actualClient = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}}
		actualURL = authority.URL
		database, err := blogoneapi.NewDB(t.Context(), blogoneapi.Options{Driver: "sqlite", SQLitePath: authority.DatabaseFile})
		require.NoError(t, err)
		sqldb, err := database.DB()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sqldb.Close()) })
		actualRepo = blogoneapi.New(log.Logger.Named("native_sso_identity_fixture"), database)
		require.NoError(t, actualRepo.Prepare(t.Context()))
		legacyUID := uuid.NewString()
		require.NoError(t, actualRepo.ImportLegacyUserLink(t.Context(), authority.FirstOwnerID, legacyUID, blogmodel.SyntheticObjectID(authority.FirstOwnerID)))
		first = fixtureIdentity{authority.FirstOwnerUUID, legacyUID, authority.FirstKeyID}
		second = fixtureIdentity{first.owner, first.uid, authority.SecondKeyID}
		otherProof, err := actualRepo.ResolvePresentedKey(t.Context(), authority.OtherKey)
		require.NoError(t, err)
		other = fixtureIdentity{authority.OtherOwnerUUID, otherProof.UID, authority.OtherKeyID}
		firstAPIKey, secondAPIKey, otherAPIKey = authority.FirstKey, authority.SecondKey, authority.OtherKey
		keys = map[string]fixtureIdentity{firstAPIKey: first, secondAPIKey: second, otherAPIKey: other}
	}
	var mu sync.RWMutex
	revoked := map[string]bool{}
	h := ssoCodeHandler{db: db, validate: func(_ *gin.Context, token string) (time.Time, error) { return validateSSOCodeToken(token) }, key: ssoKeyAuthority{
		authenticate: func(_ context.Context, key string) (blogoneapi.KeyIdentity, error) {
			fixture, ok := keys[key]
			if !ok {
				return blogoneapi.KeyIdentity{}, errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
			}
			return blogoneapi.KeyIdentity{UID: fixture.uid, TokenID: fixture.id}, nil
		},
		resolve: func(_ context.Context, id, uid string) (blogoneapi.KeyIdentity, error) {
			mu.RLock()
			defer mu.RUnlock()
			if revoked[id] {
				return blogoneapi.KeyIdentity{}, errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
			}
			for _, fi := range keys {
				if id == fi.id && uid == fi.uid {
					return blogoneapi.KeyIdentity{UID: fi.uid, TokenID: fi.id}, nil
				}
			}
			return blogoneapi.KeyIdentity{}, errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
		},
		user: func(_ *gin.Context, raw string) (*blogmodel.User, error) {
			claims := new(jwt.UserClaims)
			if err := jwt.ParseSSOToken(raw, claims); err != nil {
				return nil, errors.WithStack(err)
			}
			if claims.UID != first.uid {
				return nil, errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
			}
			return &blogmodel.User{UID: first.uid, OneAPIID: 1, Status: blogmodel.UserStatusActive}, nil
		},
		list: func(_ context.Context, _ int) ([]blogoneapi.NamedKey, error) {
			return []blogoneapi.NamedKey{{ID: first.id, Name: "First", Available: true}, {ID: second.id, Name: "Second", Available: true}}, nil
		},
	}}
	if actualRepo != nil {
		validator, err := mcpauth.NewOneAPITokenValidator(actualURL, actualClient)
		require.NoError(t, err)
		authenticator, err := mcpauth.NewAuthenticator(validator, mcpauth.AuthenticatorOptions{})
		require.NoError(t, err)
		h.key.authenticate = func(ctx context.Context, key string) (blogoneapi.KeyIdentity, error) {
			if err := authenticator.VerifyFreshKey(ctx, key); err != nil {
				if mcpauth.IsUnavailable(err) {
					return blogoneapi.KeyIdentity{}, errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
				}
				return blogoneapi.KeyIdentity{}, errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
			}
			return actualRepo.ResolvePresentedKey(ctx, key)
		}
		h.key.resolve = actualRepo.ResolveKeyIdentity
		h.key.list = actualRepo.ListNamedKeys
		h.key.user = func(c *gin.Context, raw string) (*blogmodel.User, error) {
			claims := new(jwt.UserClaims)
			if err := jwt.ParseSSOToken(raw, claims); err != nil {
				return nil, errors.WithStack(err)
			}
			user, err := actualRepo.GetByUID(c.Request.Context(), claims.UID)
			if err != nil || !user.IsActive() {
				return nil, errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
			}
			return user, nil
		}
	}
	router := ssoFixtureRouter(h, urlPrefixConfig{})
	h.registerKeyRoutes(router, urlPrefixConfig{})
	// This control exists only in the isolated test binary to emulate durable
	// account/key revocation while a dependent service holds its local session.
	// Synthetic GraphQL WhoAmI projection for consumer-side ordinary-session
	// checks; verify actual generic signer and current fixture owner first.
	router.POST("/query", func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			c.Status(401)
			return
		}
		user, err := h.key.user(c, strings.TrimPrefix(header, "Bearer "))
		if err != nil || user == nil || !user.IsActive() {
			c.JSON(401, gin.H{"errors": []gin.H{{"message": "unauthorized"}}})
			return
		}
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
		if err != nil || !bytes.Contains(body, []byte("WhoAmI")) {
			c.Status(400)
			return
		}
		c.JSON(200, gin.H{"data": gin.H{"WhoAmI": gin.H{"id": user.UID}}})
	})
	controlActual := func(c *gin.Context, op string) bool {
		if actualRepo == nil {
			return false
		}
		if !canonicalAPIKeyUUID(c.Param("id")) {
			c.Status(400)
			return true
		}
		req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, actualURL+"/fixture/"+op+"/"+c.Param("id"), nil)
		if err != nil {
			c.Status(503)
			return true
		}
		result, err := actualClient.Do(req)
		if err != nil {
			c.Status(503)
			return true
		}
		_ = result.Body.Close()
		c.Status(result.StatusCode)
		return true
	}
	router.POST("/fixture/expire/:id", func(c *gin.Context) {
		if !controlActual(c, "expire") {
			c.Status(501)
		}
	})
	router.POST("/fixture/revoke/:id", func(c *gin.Context) {
		if controlActual(c, "revoke") {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		revoked[c.Param("id")] = true
		c.Status(http.StatusNoContent)
	})
	srv := httptest.NewTLSServer(router)
	t.Cleanup(srv.Close)
	ordinary, err := jwt.SSOPublicKeyPEM()
	require.NoError(t, err)
	scoped, err := jwt.SSOAPIKeyPublicKeyPEM()
	require.NoError(t, err)
	now := time.Now()
	usernameToken, err := jwt.SignSSOToken(&jwt.UserClaims{RegisteredClaims: jwtLib.RegisteredClaims{
		Issuer: jwt.SSOIssuer, Subject: first.uid, ID: uuid.NewString(), IssuedAt: jwtLib.NewNumericDate(now), ExpiresAt: jwtLib.NewNumericDate(now.Add(time.Hour)),
	}, UID: first.uid, Username: "synthetic@example.test", DisplayName: "Synthetic Owner"})
	require.NoError(t, err)
	certPath := filepath.Join(dir, "tls.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600))
	data, err := json.Marshal(map[string]any{
		"tls_ca_file": certPath, "first_api_key": firstAPIKey, "second_api_key": secondAPIKey, "other_api_key": otherAPIKey,

		"url": srv.URL, "tls_certificate_pem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})),
		"ordinary_public_key": ordinary, "scoped_public_key": scoped, "username_token": usernameToken,
		"first_uid": first.uid, "first_key_id": first.id, "second_key_id": second.id, "other_uid": other.uid, "other_key_id": other.id,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "info.tmp"), data, 0600))
	require.NoError(t, os.Rename(filepath.Join(dir, "info.tmp"), filepath.Join(dir, "info.json")))
	deadline := time.Now().Add(12 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}
