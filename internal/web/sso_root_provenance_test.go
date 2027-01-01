package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	gutils "github.com/Laisky/go-utils/v6"
	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson/primitive"

	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	blogservice "github.com/Laisky/laisky-blog-graphql/internal/web/blog/service"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

func TestMigratedRootRejectsLegacyOrdinarySSORoutes(t *testing.T) {
	configureSSOCodeFixture(t)
	sql, err := blogoneapi.NewDB(t.Context(), blogoneapi.Options{Driver: "sqlite", SQLitePath: "file:root-sso-routes?mode=memory&cache=shared"})
	require.NoError(t, err)
	raw, err := sql.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	require.NoError(t, sql.AutoMigrate(&blogoneapi.User{}, &blogoneapi.PasskeyCredential{}))
	require.NoError(t, sql.Exec("CREATE TABLE tokens (id integer primary key, uuid text, user_id integer, user_uuid text, key text, status integer, created_at integer, updated_at integer, name text, subnet text, expired_time integer, remain_quota integer, unlimited_quota boolean)").Error)
	require.NoError(t, sql.Exec("CREATE TABLE options (key text primary key, value text)").Error)
	repo := blogoneapi.New(glog.Shared, sql)
	svc, err := blogservice.New(t.Context(), glog.Shared, nil, repo)
	require.NoError(t, err)
	hash, err := blogoneapi.Password2Hash("fresh-root-test")
	require.NoError(t, err)
	root := blogoneapi.User{UUID: gutils.UUID7(), Username: "root", Email: "root@example.test", Password: hash,
		Status: blogoneapi.StatusEnabled, Role: blogoneapi.RoleRootUser, AffCode: "root"}
	require.NoError(t, sql.Create(&root).Error)
	require.NoError(t, repo.ImportLegacyUserLink(t.Context(), root.ID, ssoTestUID, primitive.NewObjectID()))
	tokenID := gutils.UUID7()
	require.NoError(t, sql.Exec("INSERT INTO tokens(id,uuid,user_id,user_uuid,key,status,name,expired_time,remain_quota,unlimited_quota) VALUES(1,?,?,?,?,1,?,-1,10,false)", tokenID, root.ID, root.UUID, "synthetic-key-only", "synthetic root key").Error)
	store := miniredis.RunT(t)
	redisDB := redis.NewClient(&redis.Options{Addr: store.Addr()})
	t.Cleanup(func() { require.NoError(t, redisDB.Close()) })
	h := ssoCodeHandler{db: redisDB, key: newSSOKeyAuthority(svc), validate: func(c *gin.Context, token string) (time.Time, error) {
		_, expiry, e := validateCurrentOrdinarySSO(svc, c, token)
		return expiry, e
	}}
	r := ssoFixtureRouter(h, urlPrefixConfig{})
	h.registerKeyRoutes(r, urlPrefixConfig{})
	verifier := strings.Repeat("a", 43)
	state := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	bindings := ssoCodeBindings{ClientID: blogSSOClient, RedirectURI: blogSSOOrigin, State: state, Challenge: ssoDigest(verifier), ChallengeMethod: "S256"}
	old := signSSOCodeFixture(t, nil)
	// Model a code issued and stored by the old legacy authority before switch.
	code, err := storeSSOCode(t.Context(), redisDB, ssoCodeRecord{ssoCodeBindings: bindings, Token: old}, time.Minute)
	require.NoError(t, err)
	req := ssoTokenRequest{ClientID: blogSSOClient, RedirectURI: blogSSOOrigin, Code: code, State: state, Verifier: verifier}
	redeemed := ssoFixtureRequest(r, "/sso/token", req, "", blogSSOOrigin)
	require.Equal(t, http.StatusBadRequest, redeemed.Code)
	require.False(t, store.Exists("sso:blog:code:"+ssoDigest(code)), "valid pending record reached one-time consumption before authorization denial")
	require.NotContains(t, redeemed.Body.String(), old)
	require.NotEqual(t, http.StatusOK, ssoFixtureRequest(r, "/sso/code", bindings, old, "https://sso.laisky.com").Code)
	result := ssoFixtureRequest(r, "/sso/api-key/list", struct{}{}, old, "https://sso.laisky.com")
	require.Equal(t, http.StatusUnauthorized, result.Code)
	require.NotContains(t, result.Body.String(), "synthetic root key")
	// A root login that actually proved its OneAPI password can issue ordinary
	// codes and use the same central named-key list.
	user, err := svc.ValidateLogin(t.Context(), "root", "fresh-root-test")
	require.NoError(t, err)
	require.Equal(t, ssoTestUID, user.UID)
	fresh := signSSOCodeFixture(t, func(c *jwt.UserClaims) { c.AuthStore = jwt.SSOAuthStoreOneAPI })
	issued := ssoFixtureRequest(r, "/sso/code", bindings, fresh, "https://sso.laisky.com")
	require.Equal(t, http.StatusOK, issued.Code)
	var issuedBody struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(issued.Body.Bytes(), &issuedBody))
	req.Code = issuedBody.Code
	exchange := ssoFixtureRequest(r, "/sso/token", req, "", blogSSOOrigin)
	require.Equal(t, http.StatusOK, exchange.Code)
	var exchanged struct {
		Access string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(exchange.Body.Bytes(), &exchanged))
	require.Equal(t, fresh, exchanged.Access, "exchange must not re-sign or upgrade provenance")

	result = ssoFixtureRequest(r, "/sso/api-key/list", struct{}{}, fresh, "https://sso.laisky.com")
	require.Equal(t, http.StatusOK, result.Code)
	require.Contains(t, result.Body.String(), "synthetic root key")
	require.NotContains(t, result.Body.String(), "synthetic-key-only")
}
