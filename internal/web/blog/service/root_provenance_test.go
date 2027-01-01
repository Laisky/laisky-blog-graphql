package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gmw "github.com/Laisky/gin-middlewares/v7"
	gconfig "github.com/Laisky/go-config/v2"
	gutils "github.com/Laisky/go-utils/v6"
	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/gin-gonic/gin"
	jwtLib "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

// The production ordinary-session middleware must reject an old validly
// signed legacy UID token even when that UID now maps to active OneAPI root.
func TestOneAPIRootRequiresFreshTrustedStoreProof(t *testing.T) {
	for key, value := range map[string]string{"settings.secret": "local-root-provenance-tests-only-012345", "settings.web.sso_jwt.private_key": ""} {
		previous := gconfig.Shared.Get(key)
		gconfig.Shared.Set(key, value)
		t.Cleanup(func() { gconfig.Shared.Set(key, previous) })
	}
	db, err := blogoneapi.NewDB(t.Context(), blogoneapi.Options{Driver: "sqlite", SQLitePath: "file:root-provenance?mode=memory&cache=shared"})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&blogoneapi.User{}, &blogoneapi.SSOUserLink{}, &blogoneapi.PasskeyCredential{}, &blogoneapi.SSOOIDCIdentity{}))
	repo := blogoneapi.New(glog.Shared, db)
	hash, err := blogoneapi.Password2Hash("fresh-root-test")
	require.NoError(t, err)
	root := blogoneapi.User{UUID: gutils.UUID7(), Username: "root", Email: "root@example.test",
		Password: hash, Status: blogoneapi.StatusEnabled, Role: blogoneapi.RoleRootUser, AffCode: "root"}
	normal := blogoneapi.User{UUID: gutils.UUID7(), Username: "normal", Email: "legacy@example.test",
		Status: blogoneapi.StatusEnabled, Role: blogoneapi.RoleCommonUser, AffCode: "norm"}
	require.NoError(t, db.Create(&root).Error)
	require.NoError(t, db.Create(&normal).Error)
	legacyUID := gutils.UUID7()
	authorID := primitive.NewObjectID()
	require.NoError(t, repo.ImportLegacyUserLink(t.Context(), root.ID, legacyUID, authorID))
	svc := &Blog{logger: glog.Shared, oneapi: repo}
	authenticate := func(uid, store string) (*model.User, error) {
		now := time.Now().UTC()
		signed, e := jwt.SignSSOToken(&jwt.UserClaims{RegisteredClaims: jwtLib.RegisteredClaims{
			Subject: uid, Issuer: jwt.SSOIssuer, IssuedAt: jwtLib.NewNumericDate(now.Add(-time.Minute)),
			ExpiresAt: jwtLib.NewNumericDate(now.Add(time.Hour))}, UID: uid, AuthStore: store})
		require.NoError(t, e)
		gc, _ := gin.CreateTestContext(httptest.NewRecorder())
		gc.Request = httptest.NewRequest(http.MethodPost, "http://example.test/query", nil)
		gc.Request.Header.Set("Authorization", "Bearer "+signed)
		return svc.ValidateAndGetUser(context.WithValue(t.Context(), gmw.CtxKeyGin, gc))
	}
	for _, store := range []string{"", jwt.SSOAuthStoreMongo, "unrecognized"} {
		_, err = authenticate(legacyUID, store)
		require.ErrorIs(t, err, model.ErrInvalidCredentials)
	}
	verified, err := svc.ValidateLogin(t.Context(), "root", "fresh-root-test")
	require.NoError(t, err)
	require.Equal(t, legacyUID, verified.UID)
	user, err := authenticate(verified.UID, jwt.SSOAuthStoreOneAPI)
	require.NoError(t, err)
	require.Equal(t, authorID, user.ID)
	require.Equal(t, blogoneapi.RoleRootUser, user.Role)
	_, err = authenticate(root.UUID, jwt.SSOAuthStoreOneAPI)
	require.ErrorIs(t, err, model.ErrInvalidCredentials)
	other, err := authenticate(normal.UUID, "")
	require.NoError(t, err)
	require.Equal(t, normal.UUID, other.UID)
	require.Equal(t, blogoneapi.RoleCommonUser, other.Role)
	// Compatibility in the legacy store; root-specific OneAPI gating is not active.
	_, err = requireAuthenticatedUser(&model.User{UID: legacyUID, Role: blogoneapi.RoleRootUser}, &jwt.UserClaims{UID: legacyUID}, true, false)
	require.NoError(t, err)
}
