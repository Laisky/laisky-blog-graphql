package cmd

import (
	"context"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gcmd "github.com/Laisky/go-utils/v6/cmd"
	"github.com/Laisky/zap"
	"github.com/spf13/cobra"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"

	blogModel "github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogOneAPI "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/log"
)

type rootLegacyRecord struct {
	ID      primitive.ObjectID   `bson:"_id"`
	Account string               `bson:"account"`
	UID     string               `bson:"uid"`
	Status  blogModel.UserStatus `bson:"status"`
}

func validateRootLegacyRecord(records []rootLegacyRecord, q blogOneAPI.RootLegacyLinkRequest) error {
	if len(records) != 1 || records[0].Account != q.LegacyAccount ||
		records[0].UID != q.LegacyUID || records[0].ID != q.LegacyObjectID ||
		(records[0].Status != "" && records[0].Status != blogModel.UserStatusActive) {
		return errors.New("legacy account, uid, author identity or status does not match")
	}
	return nil
}

var migrateSSORootLinkCMD = &cobra.Command{
	Use:   "sso-root-link",
	Short: "preflight or explicitly link the authenticated OneAPI root to an existing Blog/CV identity",
	Args:  gcmd.NoExtraArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		f := cmd.Flags()
		get := func(key string) string { v, _ := f.GetString(key); return v }
		ctx := cmd.Context()
		apply, _ := f.GetBool("apply")
		prepare, _ := f.GetBool("prepare-schema")
		if apply && prepare {
			return errors.New("schema preparation and link application are separate operations")
		}
		obj, err := primitive.ObjectIDFromHex(get("expected-blog-object-id"))
		if err != nil {
			return errors.New("invalid expected Blog ObjectID")
		}
		q := blogOneAPI.RootLegacyLinkRequest{LegacyAccount: get("legacy-account"),
			RootUsername: get("target-username"), ExpectedRootUUID: get("expected-root-uuid"),
			LegacyUID: get("expected-legacy-uid"), LegacyObjectID: obj, ExpectedCVOwnerUID: get("expected-cv-owner-uid")}
		if err = q.Validate(); err != nil {
			return err
		}
		if apply {
			until, e := time.Parse(time.RFC3339, get("quiesced-until"))
			now := time.Now()
			if e != nil || !until.After(now) || until.After(now.Add(5*time.Minute)) {
				return errors.New("apply requires a verified bounded legacy mutation freeze (up to five minutes)")
			}
			// Bound database work by the caller's externally verified freeze.
			bounded, cancel := context.WithDeadline(ctx, until)
			defer cancel()
			ctx = bounded
		} else {
			if strings.TrimSpace(get("quiesced-until")) != "" {
				return errors.New("quiesced-until is only for apply")
			}
			bounded, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			ctx = bounded
		}
		if err = initialize(ctx, cmd); err != nil {
			return errors.New("cannot initialize targeted migration")
		}
		return runMigrateSSORootLink(ctx, q, apply, prepare)
	},
}

func init() {
	migrateCMD.AddCommand(migrateSSORootLinkCMD)
	f := migrateSSORootLinkCMD.Flags()
	f.String("legacy-account", "", "exact normalized legacy Blog account")
	f.String("target-username", "", "exact target OneAPI root username")
	f.String("expected-root-uuid", "", "independently verified OneAPI root UUID")
	f.String("expected-legacy-uid", "", "independently verified legacy SSO UID")
	f.String("expected-blog-object-id", "", "independently verified historical Blog author ObjectID")
	f.String("expected-cv-owner-uid", "", "independently verified existing CV owner allowlist UID")
	f.Bool("prepare-schema", false, "explicitly prepare SSO-owned schema only, never link accounts")
	f.Bool("apply", false, "apply exact validated link only; requires separate schema preparation")
	f.String("quiesced-until", "", "RFC3339 deadline for independently verified legacy mutation freeze")
}

// Whole-store identity coverage is only proven here when the single validated
// link exists and no other legacy account is present. This is not a release gate.
func targetedRootCoverageComplete(plan blogOneAPI.RootLegacyLinkPlan, otherCount int64) bool {
	return plan.SchemaReady && plan.AlreadyLinked && otherCount == 0
}

func runMigrateSSORootLink(ctx context.Context, q blogOneAPI.RootLegacyLinkRequest, apply, prepare bool) error {
	mongoDB, err := blogModel.NewDB(ctx)
	if err != nil {
		return errors.New("cannot open legacy Blog database")
	}
	defer func() {
		if e := mongoDB.Close(ctx); e != nil {
			log.Logger.Warn("close legacy Blog database failed")
		}
	}()
	// Select only the one explicitly requested account, and strictly project
	// metadata; no password, TOTP/passkey, OIDC or other user documents.
	readLegacy := func() error {
		c, e := mongoDB.GetCol("users").Find(ctx, bson.M{"account": q.LegacyAccount},
			options.Find().SetProjection(bson.M{"_id": 1, "account": 1, "uid": 1, "status": 1}).SetLimit(2))
		if e != nil {
			return errors.New("cannot read targeted Blog identity")
		}
		defer func() {
			if e = c.Close(ctx); e != nil {
				log.Logger.Warn("close targeted Blog cursor failed")
			}
		}()
		var records []rootLegacyRecord
		if e = c.All(ctx, &records); e != nil {
			return errors.New("cannot decode targeted Blog identity")
		}
		return validateRootLegacyRecord(records, q)
	}
	if err = readLegacy(); err != nil {
		return err
	}
	// Count only. Other legacy rows are conservatively unverified by this
	// deliberately targeted command; a separate approved coverage audit is
	// required before changing the globally authoritative store.
	otherCount, err := mongoDB.GetCol("users").CountDocuments(ctx, bson.M{"account": bson.M{"$ne": q.LegacyAccount}})
	if err != nil {
		return errors.New("cannot count other legacy accounts")
	}
	db, err := blogOneAPI.NewDB(ctx, loadOneAPIDBOptions())
	if err != nil {
		return errors.New("cannot open OneAPI identity database")
	}
	sqlDB, err := db.DB()
	if err != nil {
		return errors.New("cannot access OneAPI SQL connection")
	}
	defer func() {
		if e := sqlDB.Close(); e != nil {
			log.Logger.Warn("close OneAPI identity database failed")
		}
	}()
	repo := blogOneAPI.New(log.Logger.Named("sso_root_link"), db)
	plan, err := repo.PlanRootLegacyLink(ctx, q)
	if err != nil {
		return err
	}
	if prepare {
		if err = repo.Prepare(ctx); err != nil {
			return errors.New("SSO schema preparation failed")
		}
		plan, err = repo.PlanRootLegacyLink(ctx, q)
		if err != nil || !plan.SchemaReady {
			return errors.New("SSO schema preparation verification failed")
		}
	}
	if apply {
		if !plan.SchemaReady {
			return errors.New("SSO schema must be prepared separately")
		}
		if err = readLegacy(); err != nil {
			return err
		}
		if err = repo.ApplyRootLegacyLink(ctx, q); err != nil {
			return err
		}
		plan, err = repo.PlanRootLegacyLink(ctx, q)
		if err != nil || !plan.AlreadyLinked {
			return errors.New("root link post-apply verification failed")
		}
	}
	log.Logger.Info("targeted root legacy identity summary",
		zap.Bool("expected_identities_match", true), zap.Bool("schema_ready", plan.SchemaReady),
		zap.Bool("already_linked", plan.AlreadyLinked), zap.Bool("apply", apply), zap.Bool("prepare_schema", prepare),
		zap.Int64("other_legacy_accounts", otherCount), zap.Int64("unverified_other_legacy_accounts", otherCount),
		zap.Bool("targeted_identity_coverage_only", true), zap.Bool("whole_store_identity_coverage_confirmed", targetedRootCoverageComplete(plan, otherCount)))
	return nil
}
