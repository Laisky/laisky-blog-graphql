package oneapi

import (
	"net/url"
	"os"
	"sync"
	"testing"

	gutils "github.com/Laisky/go-utils/v6"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"gorm.io/gorm"

	blogmodel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	"github.com/Laisky/laisky-blog-graphql/library/log"
)

// Two existing SQL accounts, deliberately different roles and credentials.
func rootLinkFixture(t *testing.T) (*Repo, *gorm.DB, RootLegacyLinkRequest, User, User) {
	t.Helper()
	repo, db := newTestRepo(t)
	rootPassword, e := Password2Hash("synthetic-root-password")
	require.NoError(t, e)
	normalPassword, e := Password2Hash("synthetic-normal-password")
	require.NoError(t, e)
	root := User{UUID: gutils.UUID7(), Username: "root", Email: "root@example.test", Password: rootPassword,
		Status: StatusEnabled, Role: RoleRootUser, Quota: 100, AffCode: "root"}
	normal := User{UUID: gutils.UUID7(), Username: "other", Email: "legacy@example.test", Password: normalPassword,
		Status: StatusEnabled, Role: RoleCommonUser, Quota: 12, AffCode: "norm"}
	require.NoError(t, db.Create(&root).Error)
	require.NoError(t, db.Create(&normal).Error)
	uid := gutils.UUID7()
	return repo, db, RootLegacyLinkRequest{LegacyAccount: normal.Email, RootUsername: "root", ExpectedRootUUID: root.UUID,
		LegacyUID: uid, LegacyObjectID: primitive.NewObjectID(), ExpectedCVOwnerUID: uid}, root, normal
}

func TestRootLegacyLinkPreservesAuthority(t *testing.T) {
	repo, db, q, root, normal := rootLinkFixture(t)
	ctx := t.Context()
	plan, e := repo.PlanRootLegacyLink(ctx, q)
	require.NoError(t, e)
	require.True(t, plan.SchemaReady)
	require.False(t, plan.AlreadyLinked)
	var n int64
	require.NoError(t, db.Model(&SSOUserLink{}).Count(&n).Error)
	require.Zero(t, n)
	require.NoError(t, repo.ApplyRootLegacyLink(ctx, q))
	require.NoError(t, repo.ApplyRootLegacyLink(ctx, q))
	plan, e = repo.PlanRootLegacyLink(ctx, q)
	require.NoError(t, e)
	require.True(t, plan.AlreadyLinked)
	require.NoError(t, db.Model(&SSOUserLink{}).Count(&n).Error)
	require.EqualValues(t, 1, n)
	// Only the root's new OneAPI credential authenticates the historical UID
	// and resolves the previous Blog ObjectID.
	user, e := repo.ValidateLogin(ctx, "root", "synthetic-root-password")
	require.NoError(t, e)
	require.Equal(t, q.LegacyUID, user.UID)
	require.Equal(t, q.ExpectedCVOwnerUID, user.UID)
	require.Equal(t, q.LegacyObjectID, user.ID)
	require.Equal(t, RoleRootUser, user.Role)
	byAuthor, e := repo.GetByBlogObjectID(ctx, q.LegacyObjectID)
	require.NoError(t, e)
	require.Equal(t, root.ID, byAuthor.OneAPIID)
	byUID, e := repo.GetByUID(ctx, q.LegacyUID)
	require.NoError(t, e)
	require.Equal(t, root.ID, byUID.OneAPIID)
	_, e = repo.ValidateLogin(ctx, normal.Email, "synthetic-root-password")
	require.Error(t, e)
	other, e := repo.ValidateLogin(ctx, normal.Email, "synthetic-normal-password")
	require.NoError(t, e)
	require.Equal(t, normal.UUID, other.UID)
	require.NotEqual(t, q.LegacyUID, other.UID)
	require.NotEqual(t, q.LegacyObjectID, other.ID)
	require.Equal(t, RoleCommonUser, other.Role)
	var actualRoot, actualNormal User
	require.NoError(t, db.First(&actualRoot, root.ID).Error)
	require.NoError(t, db.First(&actualNormal, normal.ID).Error)
	require.Equal(t, root, actualRoot)
	require.Equal(t, normal, actualNormal)
	require.NoError(t, db.Model(&oneAPIToken{}).Count(&n).Error)
	require.Zero(t, n)
}

func TestRootLegacyLinkPreflightDoesNotPrepare(t *testing.T) {
	repo, db, q, _, _ := rootLinkFixture(t)
	require.NoError(t, db.Migrator().DropTable(&SSOUserLink{}))
	plan, e := repo.PlanRootLegacyLink(t.Context(), q)
	require.NoError(t, e)
	require.False(t, plan.SchemaReady)
	require.False(t, db.Migrator().HasTable(&SSOUserLink{}))
	require.Error(t, repo.ApplyRootLegacyLink(t.Context(), q))
	require.False(t, db.Migrator().HasTable(&SSOUserLink{}))
}

func TestRootLegacyLinkRefusesMismatches(t *testing.T) {
	cases := []struct {
		name string
		edit func(*gorm.DB, *RootLegacyLinkRequest, User, User)
	}{
		{"wrong target", func(_ *gorm.DB, q *RootLegacyLinkRequest, _, _ User) { q.RootUsername = "other" }},
		{"wrong expected root UUID", func(_ *gorm.DB, q *RootLegacyLinkRequest, _, n User) { q.ExpectedRootUUID = n.UUID }},
		{"wrong expected email", func(_ *gorm.DB, q *RootLegacyLinkRequest, _, _ User) { q.LegacyAccount = "absent@example.test" }},
		{"wrong CV UID", func(_ *gorm.DB, q *RootLegacyLinkRequest, _, n User) { q.ExpectedCVOwnerUID = n.UUID }},
		{"disabled root", func(db *gorm.DB, _ *RootLegacyLinkRequest, r, _ User) {
			require.NoError(t, db.Model(&User{}).Where("id = ?", r.ID).Update("status", StatusDisabled).Error)
		}},
		{"not root role", func(db *gorm.DB, _ *RootLegacyLinkRequest, r, _ User) {
			require.NoError(t, db.Model(&User{}).Where("id = ?", r.ID).Update("role", RoleCommonUser).Error)
		}},
		{"existing different account UUID", func(_ *gorm.DB, q *RootLegacyLinkRequest, _, n User) {
			q.LegacyUID = n.UUID
			q.ExpectedCVOwnerUID = n.UUID
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, db, q, r, n := rootLinkFixture(t)
			tc.edit(db, &q, r, n)
			_, e := repo.PlanRootLegacyLink(t.Context(), q)
			require.Error(t, e)
			require.Error(t, repo.ApplyRootLegacyLink(t.Context(), q))
			var count int64
			require.NoError(t, db.Model(&SSOUserLink{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestRootLegacyLinkRefusesConflictingExistingLink(t *testing.T) {
	repo, db, q, _, normal := rootLinkFixture(t)
	require.NoError(t, repo.ImportLegacyUserLink(t.Context(), normal.ID, q.LegacyUID, q.LegacyObjectID))
	_, e := repo.PlanRootLegacyLink(t.Context(), q)
	require.Error(t, e)
	require.Error(t, repo.ApplyRootLegacyLink(t.Context(), q))
	var link SSOUserLink
	require.NoError(t, db.First(&link).Error)
	require.Equal(t, normal.ID, link.OneAPIUserID)
}

// Schema existence without all required unique constraints must fail closed.
func TestRootLegacyLinkRefusesMissingUniqueConstraint(t *testing.T) {
	repo, db, q, _, _ := rootLinkFixture(t)
	require.NoError(t, db.Migrator().DropIndex(&SSOUserLink{}, "idx_sso_user_links_sso_uid"))
	_, err := repo.PlanRootLegacyLink(t.Context(), q)
	require.Error(t, err)
	require.Error(t, repo.ApplyRootLegacyLink(t.Context(), q))
	var count int64
	require.NoError(t, db.Model(&SSOUserLink{}).Count(&count).Error)
	require.Zero(t, count)
}

// Optional Docker-owned local PostgreSQL fixture exercises actual SERIALIZABLE,
// read-only transactions and native unique indexes. Never accepts a remote DB.
func TestRootLegacyLinkPostgres(t *testing.T) {
	dsn := os.Getenv("GQ_ROOT_LINK_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("owned PostgreSQL fixture not supplied")
	}
	require.Equal(t, "yes", os.Getenv("GQ_ROOT_LINK_TEST_OWNED"))
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Equal(t, "postgres", u.Scheme)
	require.Equal(t, "127.0.0.1", u.Hostname())
	require.Equal(t, "/root_link_fixture", u.Path)
	db, err := NewDB(t.Context(), Options{Driver: "postgres", DSN: dsn})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&User{}, &oneAPIToken{}, &oneAPIOption{}, &PasskeyCredential{}))
	repo := New(log.Logger.Named("root_link_pg_fixture"), db)
	root := User{UUID: gutils.UUID7(), Username: "root", Email: "root@example.test", Status: StatusEnabled, Role: RoleRootUser, AffCode: "root"}
	normal := User{UUID: gutils.UUID7(), Username: "other", Email: "legacy@example.test", Status: StatusEnabled, Role: RoleCommonUser, AffCode: "norm"}
	require.NoError(t, db.Create(&root).Error)
	require.NoError(t, db.Create(&normal).Error)
	uid := gutils.UUID7()
	q := RootLegacyLinkRequest{LegacyAccount: normal.Email, RootUsername: "root", ExpectedRootUUID: root.UUID,
		LegacyUID: uid, LegacyObjectID: primitive.NewObjectID(), ExpectedCVOwnerUID: uid}
	p, err := repo.PlanRootLegacyLink(t.Context(), q)
	require.NoError(t, err)
	require.False(t, p.SchemaReady)
	require.False(t, db.Migrator().HasTable(&SSOUserLink{}))
	require.NoError(t, repo.Prepare(t.Context()))
	p, err = repo.PlanRootLegacyLink(t.Context(), q)
	require.NoError(t, err)
	require.True(t, p.SchemaReady)
	require.NoError(t, repo.ApplyRootLegacyLink(t.Context(), q))
	require.NoError(t, repo.ApplyRootLegacyLink(t.Context(), q))
	p, err = repo.PlanRootLegacyLink(t.Context(), q)
	require.NoError(t, err)
	require.True(t, p.AlreadyLinked)
	var count int64
	require.NoError(t, db.Model(&SSOUserLink{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestRootLegacyLinkRefusesSyntheticAuthorCollision(t *testing.T) {
	repo, db, q, _, normal := rootLinkFixture(t)
	q.LegacyObjectID = blogmodel.SyntheticObjectID(normal.ID)
	_, err := repo.PlanRootLegacyLink(t.Context(), q)
	require.Error(t, err)
	require.Error(t, repo.ApplyRootLegacyLink(t.Context(), q))
	var count int64
	require.NoError(t, db.Model(&SSOUserLink{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestRootLegacyLinkConcurrentConflictingApply(t *testing.T) {
	repo, db, q, _, _ := rootLinkFixture(t)
	another := q
	another.LegacyUID = gutils.UUID7()
	another.ExpectedCVOwnerUID = another.LegacyUID
	another.LegacyObjectID = primitive.NewObjectID()
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, req := range []RootLegacyLinkRequest{q, another} {
		wg.Add(1)
		go func() { defer wg.Done(); results <- repo.ApplyRootLegacyLink(t.Context(), req) }()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	require.Equal(t, 1, successes)
	var count int64
	require.NoError(t, db.Model(&SSOUserLink{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}
