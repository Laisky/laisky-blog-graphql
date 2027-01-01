package cmd

import (
	"testing"

	gutils "github.com/Laisky/go-utils/v6"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson/primitive"

	blogModel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogOneAPI "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
)

func TestTargetedRootLegacyProjectionValidation(t *testing.T) {
	uid := gutils.UUID7()
	id := primitive.NewObjectID()
	q := blogOneAPI.RootLegacyLinkRequest{LegacyAccount: "legacy@example.test", RootUsername: "root", ExpectedRootUUID: gutils.UUID7(), LegacyUID: uid, LegacyObjectID: id, ExpectedCVOwnerUID: uid}
	record := rootLegacyRecord{ID: id, Account: q.LegacyAccount, UID: uid, Status: blogModel.UserStatusActive}
	require.NoError(t, validateRootLegacyRecord([]rootLegacyRecord{record}, q))
	require.Error(t, validateRootLegacyRecord(nil, q))
	require.Error(t, validateRootLegacyRecord([]rootLegacyRecord{record, record}, q))
	wrong := record
	wrong.UID = gutils.UUID7()
	require.Error(t, validateRootLegacyRecord([]rootLegacyRecord{wrong}, q))
	wrong = record
	wrong.ID = primitive.NewObjectID()
	require.Error(t, validateRootLegacyRecord([]rootLegacyRecord{wrong}, q))
	wrong = record
	wrong.Status = blogModel.UserStatusPending
	require.Error(t, validateRootLegacyRecord([]rootLegacyRecord{wrong}, q))
	wrong = record
	wrong.Account = "other@example.test"
	require.Error(t, validateRootLegacyRecord([]rootLegacyRecord{wrong}, q))
}

func TestTargetedRootCoverageFailsClosed(t *testing.T) {
	require.False(t, targetedRootCoverageComplete(blogOneAPI.RootLegacyLinkPlan{}, 0))
	require.False(t, targetedRootCoverageComplete(blogOneAPI.RootLegacyLinkPlan{SchemaReady: true}, 0))
	p := blogOneAPI.RootLegacyLinkPlan{SchemaReady: true, AlreadyLinked: true}
	require.True(t, targetedRootCoverageComplete(p, 0))
	require.False(t, targetedRootCoverageComplete(p, 1))
	require.False(t, targetedRootCoverageComplete(p, -1))
}
