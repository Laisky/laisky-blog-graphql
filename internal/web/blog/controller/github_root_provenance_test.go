package controller

import (
	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestPendingLegacyGitHubBindCannotUpgradeToRoot(t *testing.T) {
	root := &model.User{OneAPIID: 1, UID: "synthetic-uid", Role: blogoneapi.RoleRootUser}
	state := githubOAuthState{UserUID: root.UID}
	require.False(t, githubRootBindAuthorityMatches(state, root))
	state.AuthStore = jwt.SSOAuthStoreMongo
	require.False(t, githubRootBindAuthorityMatches(state, root))
	state.AuthStore = jwt.SSOAuthStoreOneAPI
	require.True(t, githubRootBindAuthorityMatches(state, root))
	state.UserUID = "different"
	require.False(t, githubRootBindAuthorityMatches(state, root))
	root.Role = blogoneapi.RoleCommonUser
	require.True(t, githubRootBindAuthorityMatches(githubOAuthState{}, root))
	root.OneAPIID = 0
	root.Role = blogoneapi.RoleRootUser
	require.True(t, githubRootBindAuthorityMatches(githubOAuthState{}, root))
}
