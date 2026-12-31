package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gconfig "github.com/Laisky/go-config/v2"

	"github.com/Laisky/errors/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	blogmodel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

func TestSSOAPIKeyLifecycle(t *testing.T) {
	configureSSOCodeFixture(t)
	old := gconfig.Shared.Get("settings.web.sso_api_key_jwt.private_key")
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	gconfig.Shared.Set("settings.web.sso_api_key_jwt.private_key", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	t.Cleanup(func() { gconfig.Shared.Set("settings.web.sso_api_key_jwt.private_key", old) })

	const client = "metube"
	const callback = "https://yt.laisky.com/auth/sso/callback"
	configureSSOClientRegistryFixture(t, map[string]any{
		client:  map[string]any{"redirect_uris": []any{callback}, "api_key_login": true},
		"other": map[string]any{"redirect_uris": []any{"https://other.laisky.com/callback"}},
	})
	var db *redis.Client
	if socket := os.Getenv("SSO_KEY_TEST_REDIS_SOCKET"); socket != "" {
		// A synthetic local Unix socket avoids any accidental production TCP
		// endpoint. The invoking test harness owns and destroys the entire server.
		require.True(t, strings.HasPrefix(socket, filepath.Join(os.TempDir(), "sso-key-fixture-")))
		db = redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
		count, err := db.DBSize(t.Context()).Result()
		require.NoError(t, err)
		require.Zero(t, count, "fixture Redis must start empty")
	} else {
		store := miniredis.RunT(t)
		db = redis.NewClient(&redis.Options{Addr: store.Addr()})
	}
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	first, second := uuid.NewString(), uuid.NewString()
	uid := ssoTestUID
	otherUID := uuid.NewString()
	const testKey = "local-fixture-key-one"
	var inactive atomic.Bool
	var authorityCount atomic.Int32
	handler := ssoCodeHandler{db: db, validate: func(_ *gin.Context, token string) (time.Time, error) { return validateSSOCodeToken(token) }, key: ssoKeyAuthority{
		authenticate: func(_ context.Context, key string) (blogoneapi.KeyIdentity, error) {
			authorityCount.Add(1)
			if key == testKey {
				return blogoneapi.KeyIdentity{UID: uid, TokenID: first}, nil
			}
			return blogoneapi.KeyIdentity{}, errors.New("key refused")
		},
		resolve: func(_ context.Context, key, expectedUID string) (blogoneapi.KeyIdentity, error) {
			if inactive.Load() || (key != first && key != second) || expectedUID != uid {
				return blogoneapi.KeyIdentity{}, errors.New("denied")
			}
			return blogoneapi.KeyIdentity{UID: uid, TokenID: key, Name: "Verified key name"}, nil
		},
		user: func(_ *gin.Context, token string) (*blogmodel.User, error) {
			claims := new(jwt.UserClaims)
			if err := jwt.ParseSSOToken(token, claims); err != nil {
				return nil, errors.WithStack(err)
			}
			return &blogmodel.User{UID: claims.UID, OneAPIID: 1, Status: blogmodel.UserStatusActive}, nil
		},
		list: func(_ context.Context, userID int) ([]blogoneapi.NamedKey, error) {
			return []blogoneapi.NamedKey{{ID: first, Name: "One", Available: true}, {ID: second, Name: "Two", Available: true}}, nil
		},
	}}
	router := ssoFixtureRouter(handler, urlPrefixConfig{})
	handler.registerKeyRoutes(router, urlPrefixConfig{})
	verifier := strings.Repeat("v", 43)
	state, err := newSSOReference()
	require.NoError(t, err)
	binding := ssoCodeBindings{ClientID: client, RedirectURI: callback, State: state, Challenge: ssoDigest(verifier), ChallengeMethod: "S256"}
	prove := func(path string, request any, key string) ssoTokenRequest {
		t.Helper()
		response := ssoFixtureRequest(router, path, request, key, "https://sso.laisky.com")
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
		require.NotContains(t, response.Body.String(), key)
		var body struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		return ssoTokenRequest{ClientID: client, RedirectURI: callback, Code: body.Code, State: state, Verifier: verifier}
	}
	type tokenPair struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expiry  int64  `json:"expires_in"`
	}
	parse := func(raw []byte) tokenPair {
		t.Helper()
		var p tokenPair
		require.NoError(t, json.Unmarshal(raw, &p))
		require.NotEmpty(t, p.Access)
		require.NotEmpty(t, p.Refresh)
		require.Positive(t, p.Expiry)
		require.LessOrEqual(t, p.Expiry, int64(300))
		return p
	}
	// Unregistered key mode is denied before it contacts the authority.
	bad := binding
	bad.ClientID = "other"
	bad.RedirectURI = "https://other.laisky.com/callback"
	require.Equal(t, 400, ssoFixtureRequest(router, "/sso/api-key/code", bad, testKey, "https://sso.laisky.com").Code)
	require.Equal(t, int32(0), authorityCount.Load())
	// Keys outside the shared input bound must not contact the identity authority.
	require.Equal(t, http.StatusUnauthorized, ssoFixtureRequest(router, "/sso/api-key/code", binding, strings.Repeat("k", mcpauth.MaxAPIKeyLength+1), "https://sso.laisky.com").Code)
	require.Zero(t, authorityCount.Load())
	grant := prove("/sso/api-key/code", binding, testKey)
	wrong := grant
	wrong.Verifier = strings.Repeat("x", 43)
	require.Equal(t, 400, ssoFixtureRequest(router, "/sso/token", wrong, "", "").Code)
	require.Equal(t, 403, ssoFixtureRequest(router, "/sso/token", grant, "", "https://yt.laisky.com").Code)
	result := ssoFixtureRequest(router, "/sso/token", grant, "", "")
	require.Equal(t, 200, result.Code, result.Body.String())
	pair := parse(result.Body.Bytes())
	require.Equal(t, 400, ssoFixtureRequest(router, "/sso/token", grant, "", "").Code)
	claims, err := jwt.ParseSSOAPIKeyToken(pair.Access, client)
	require.NoError(t, err)
	require.Equal(t, uid, claims.UID)
	require.Equal(t, first, claims.TokenID)
	_, err = jwt.ParseSSOAPIKeyToken(pair.Access, "other")
	require.Error(t, err)
	require.Error(t, jwt.ParseSSOToken(pair.Access, new(jwt.UserClaims)))
	// No raw API key or refresh reference persisted, only the digest.
	storedKeys, err := db.Keys(t.Context(), "*").Result()
	require.NoError(t, err)
	for _, key := range storedKeys {
		v, err := db.Get(t.Context(), key).Result()
		require.NoError(t, err)
		require.NotContains(t, v, testKey)
		require.NotContains(t, v, pair.Refresh)
	}
	req := ssoKeyClientRequest{ClientID: client}
	introspected := ssoFixtureRequest(router, "/sso/api-key/introspect", req, pair.Access, "")
	require.Equal(t, 200, introspected.Code)
	require.Contains(t, introspected.Body.String(), `"key_name":"Verified key name"`)
	require.NotContains(t, introspected.Body.String(), testKey)
	require.NotContains(t, introspected.Body.String(), pair.Refresh)
	require.Equal(t, 403, ssoFixtureRequest(router, "/sso/api-key/introspect", req, pair.Access, "https://yt.laisky.com").Code)
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/list", struct{}{}, pair.Access, "https://sso.laisky.com").Code)
	username := signSSOCodeFixture(t, nil)
	list := ssoFixtureRequest(router, "/sso/api-key/list", struct{}{}, username, "https://sso.laisky.com")
	require.Equal(t, 200, list.Code)
	require.Contains(t, list.Body.String(), "Two")
	require.Contains(t, list.Body.String(), uid)
	require.NotContains(t, list.Body.String(), testKey)
	selectReq := struct {
		ssoCodeBindings
		TokenID string `json:"token_id"`
	}{binding, second}
	otherUser := signSSOCodeFixture(t, func(c *jwt.UserClaims) { c.UID = otherUID; c.Subject = otherUID })
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/select", selectReq, otherUser, "https://sso.laisky.com").Code)
	selected := prove("/sso/api-key/select", selectReq, username)
	secondPair := parse(ssoFixtureRequest(router, "/sso/token", selected, "", "").Body.Bytes())
	secondClaims, err := jwt.ParseSSOAPIKeyToken(secondPair.Access, client)
	require.NoError(t, err)
	require.Equal(t, uid, secondClaims.UID)
	require.Equal(t, second, secondClaims.TokenID)
	// Two refreshes race; exactly one succeeds and the loser cannot overwrite it.
	var wg sync.WaitGroup
	results := make(chan tokenPair, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder := ssoFixtureRequest(router, "/sso/api-key/refresh", req, pair.Refresh, "")
			if recorder.Code == 200 {
				var p tokenPair
				_ = json.Unmarshal(recorder.Body.Bytes(), &p)
				results <- p
			}
		}()
	}
	wg.Wait()
	close(results)
	require.Len(t, results, 1)
	winner := <-results
	require.NotEqual(t, pair.Refresh, winner.Refresh)
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/refresh", req, pair.Refresh, "").Code)
	require.Equal(t, 200, ssoFixtureRequest(router, "/sso/api-key/introspect", req, winner.Access, "").Code)
	// Logout revokes the entire grant; old access bearer no longer suffices.
	require.Equal(t, 204, ssoFixtureRequest(router, "/sso/api-key/revoke", req, winner.Refresh, "").Code)
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/introspect", req, winner.Access, "").Code)
	inactive.Store(true)
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/introspect", req, secondPair.Access, "").Code)
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/refresh", req, secondPair.Refresh, "").Code)
	// Rotating only the scoped signer invalidates both a prior access
	// token and its otherwise-live refresh reference. Ordinary SSO survives.
	inactive.Store(false)
	rotating := prove("/sso/api-key/code", binding, testKey)
	rotatingPair := parse(ssoFixtureRequest(router, "/sso/token", rotating, "", "").Body.Bytes())
	_, nextKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	nextDER, err := x509.MarshalPKCS8PrivateKey(nextKey)
	require.NoError(t, err)
	gconfig.Shared.Set("settings.web.sso_api_key_jwt.private_key", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: nextDER})))
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/introspect", req, rotatingPair.Access, "").Code)
	require.Equal(t, 401, ssoFixtureRequest(router, "/sso/api-key/refresh", req, rotatingPair.Refresh, "").Code)
	// Existing username code path continues with its original JWT and no refresh.
	generic := prove("/sso/code", binding, username)
	response := ssoFixtureRequest(router, "/sso/token", generic, "", "https://yt.laisky.com")
	require.Equal(t, 200, response.Code)
	require.NotContains(t, response.Body.String(), "refresh_token")
	require.Contains(t, response.Body.String(), username)
}
