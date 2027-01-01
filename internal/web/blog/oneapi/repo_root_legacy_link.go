package oneapi

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormlogger "gorm.io/gorm/logger"

	blogmodel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
)

// RootLegacyLinkRequest is an explicit operator assertion, not a login alias.
// IDs must be independently verified against the historical Blog identity,
// the authoritative OneAPI root account and the current CV owner allowlist.
type RootLegacyLinkRequest struct {
	LegacyAccount      string
	RootUsername       string
	ExpectedRootUUID   string
	LegacyUID          string
	LegacyObjectID     primitive.ObjectID
	ExpectedCVOwnerUID string
}

// RootLegacyLinkPlan deliberately exposes no account IDs or credential data.
type RootLegacyLinkPlan struct {
	SchemaReady   bool
	AlreadyLinked bool
}

// Validate checks the explicit, independently obtained identity assertions.
func (q RootLegacyLinkRequest) Validate() error {
	if q.RootUsername != "root" || q.LegacyAccount == "" ||
		q.LegacyAccount != strings.ToLower(strings.TrimSpace(q.LegacyAccount)) ||
		!strings.Contains(q.LegacyAccount, "@") ||
		!canonicalID(q.ExpectedRootUUID) || !canonicalID(q.LegacyUID) ||
		q.LegacyObjectID.IsZero() || q.ExpectedCVOwnerUID != q.LegacyUID {
		return errors.New("invalid or inconsistent expected root/legacy/CV identity")
	}
	return nil
}

type rootLinkUser struct {
	ID       int
	UUID     string
	Username string
	Status   int
	Role     int
}

// inspectRootLegacyLink reads only the explicitly selected root and
// legacy-email account metadata and the exact candidate collision keys.
// It must run inside the caller's transaction.
func inspectRootLegacyLink(tx *gorm.DB, q RootLegacyLinkRequest, lock bool) (RootLegacyLinkPlan, SSOUserLink, error) {
	var plan RootLegacyLinkPlan
	var desired SSOUserLink
	users := func() *gorm.DB {
		db := tx.Model(&User{}).Select("id,uuid,username,status,role")
		if lock {
			db = db.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		return db
	}
	var roots, emails []rootLinkUser
	if err := users().Where("username = ?", q.RootUsername).Limit(2).Find(&roots).Error; err != nil {
		return plan, desired, errors.New("cannot verify root identity")
	}
	if len(roots) != 1 || roots[0].Username != q.RootUsername || roots[0].UUID != q.ExpectedRootUUID ||
		roots[0].Status != StatusEnabled || roots[0].Role != RoleRootUser || roots[0].ID <= 0 {
		return plan, desired, errors.New("root identity, status or role does not match")
	}
	root := roots[0]
	// The existing lower-privilege account is deliberately not claimed.
	if err := users().Where("email = ?", q.LegacyAccount).Limit(2).Find(&emails).Error; err != nil {
		return plan, desired, errors.New("cannot verify separate email account")
	}
	if len(emails) != 1 || emails[0].ID == root.ID || emails[0].Role != RoleCommonUser ||
		!canonicalID(emails[0].UUID) || emails[0].UUID == root.UUID {
		return plan, desired, errors.New("separate ordinary email account does not match")
	}
	var count int64
	if err := tx.Model(&User{}).Where("uuid = ? AND id <> ?", q.LegacyUID, root.ID).Count(&count).Error; err != nil || count != 0 {
		return plan, desired, errors.New("legacy uid collides with another OneAPI identity")
	}
	if id, ok := blogmodel.OneAPIIDFromSyntheticObjectID(q.LegacyObjectID); ok && id != root.ID {
		if err := tx.Model(&User{}).Where("id = ?", id).Count(&count).Error; err != nil || count != 0 {
			return plan, desired, errors.New("legacy blog author collides with another OneAPI identity")
		}
	}
	now := time.Now().UTC()
	desired = SSOUserLink{OneAPIUserID: root.ID, OneAPIUserUUID: root.UUID, SSOUID: q.LegacyUID,
		BlogObjectID: q.LegacyObjectID.Hex(), CreatedAt: now, UpdatedAt: now}
	plan.SchemaReady = tx.Migrator().HasTable(&SSOUserLink{})
	if !plan.SchemaReady {
		return plan, desired, nil
	}
	// The link must have the standard primary key and three single-column
	// unique constraints before accepting any plan or write. Merely finding
	// a table does not prove the uniqueness invariant.
	cols, err := tx.Migrator().ColumnTypes(&SSOUserLink{})
	if err != nil {
		return plan, desired, errors.New("cannot verify sso link primary key")
	}
	primary := false
	for _, col := range cols {
		if col.Name() == "oneapi_user_id" {
			value, known := col.PrimaryKey()
			primary = known && value
		}
	}
	indexes, err := tx.Migrator().GetIndexes(&SSOUserLink{})
	if err != nil {
		return plan, desired, errors.New("cannot verify sso link unique indexes")
	}
	unique := map[string]bool{}
	for _, idx := range indexes {
		value, known := idx.Unique()
		if known && value && len(idx.Columns()) == 1 {
			unique[idx.Columns()[0]] = true
		}
	}
	if !primary || !unique["oneapi_user_uuid"] || !unique["sso_uid"] || !unique["blog_object_id"] {
		return plan, desired, errors.New("sso link identity uniqueness constraints missing")
	}
	var links []SSOUserLink
	if err := tx.Select("oneapi_user_id,oneapi_user_uuid,sso_uid,blog_object_id").
		Where("oneapi_user_id = ? OR oneapi_user_uuid = ? OR sso_uid = ? OR blog_object_id = ?", root.ID, root.UUID, q.LegacyUID, q.LegacyObjectID.Hex()).Limit(2).Find(&links).Error; err != nil {
		return plan, desired, errors.New("cannot verify existing sso identity links")
	}
	if len(links) > 0 {
		if len(links) != 1 || links[0].OneAPIUserID != desired.OneAPIUserID ||
			links[0].OneAPIUserUUID != desired.OneAPIUserUUID || links[0].SSOUID != desired.SSOUID ||
			links[0].BlogObjectID != desired.BlogObjectID {
			return plan, desired, errors.New("existing sso identity link conflicts")
		}
		plan.AlreadyLinked = true
	}
	return plan, desired, nil
}

// PlanRootLegacyLink never prepares schema, creates links or selects
// credential fields. Missing SSO schema is explicitly reported.
func (r *Repo) PlanRootLegacyLink(ctx context.Context, q RootLegacyLinkRequest) (plan RootLegacyLinkPlan, err error) {
	if err = q.Validate(); err != nil {
		return
	}
	if r == nil || r.db == nil {
		return plan, errors.New("oneapi repository is not configured")
	}
	db := r.db.Session(&gorm.Session{Logger: gormlogger.Discard}).WithContext(ctx)
	err = db.Transaction(func(tx *gorm.DB) error {
		var e error
		plan, _, e = inspectRootLegacyLink(tx, q, false)
		return e
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelSerializable})
	return
}

// ApplyRootLegacyLink writes only the side-table link, never edits the OneAPI
// accounts. Schema must already be prepared; concurrent conflicts fail closed.
func (r *Repo) ApplyRootLegacyLink(ctx context.Context, q RootLegacyLinkRequest) error {
	if err := q.Validate(); err != nil {
		return err
	}
	if r == nil || r.db == nil {
		return errors.New("oneapi repository is not configured")
	}
	db := r.db.Session(&gorm.Session{Logger: gormlogger.Discard}).WithContext(ctx)
	return db.Transaction(func(tx *gorm.DB) error {
		plan, desired, err := inspectRootLegacyLink(tx, q, true)
		if err != nil {
			return err
		}
		if !plan.SchemaReady {
			return errors.New("sso link schema must be prepared separately")
		}
		if plan.AlreadyLinked {
			return nil
		}
		if err = tx.Create(&desired).Error; err != nil {
			return errors.New("root legacy identity link creation failed or conflicted")
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
}
