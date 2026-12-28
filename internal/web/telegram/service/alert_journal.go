package service

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/gin-middlewares/v7"
	gconfig "github.com/Laisky/go-config/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"golang.org/x/time/rate"

	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/alertjournal"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/model"
)

var ErrAlertJournalForbidden = errors.New("alert journal access denied")
var journalDegradedLog = rate.Sometimes{Interval: time.Minute}

// AlertJournal binds the sole selected subscription and reader at startup.
type AlertJournal struct {
	store      *alertjournal.Store
	alertID    primitive.ObjectID
	owner      int
	readerHash string
}

// ConfigureAlertJournal is optional: absent/partial configuration never starts
// a journal or broadens access. The configured hash is not a new credential.
func (s *Telegram) ConfigureAlertJournal(ctx context.Context, pool *pgxpool.Pool) {
	if s == nil || pool == nil {
		return
	}
	id, err := primitive.ObjectIDFromHex(gconfig.Shared.GetString("settings.telegram.alert_journal.alert_id"))
	uid := gconfig.Shared.GetInt("settings.telegram.alert_journal.owner_uid")
	hash := gconfig.Shared.GetString("settings.telegram.alert_journal.reader_key_hash")
	hashBytes, hashErr := hex.DecodeString(hash)
	if err != nil || id.IsZero() || uid <= 0 || hashErr != nil || len(hashBytes) != 32 {
		if uid != 0 || hash != "" || gconfig.Shared.GetString("settings.telegram.alert_journal.alert_id") != "" {
			gmw.GetLogger(ctx).Warn("telegram alert journal configuration incomplete; journal disabled")
		}
		go alertjournal.MaintainExpired(ctx, pool)
		return
	}
	store := alertjournal.New(pool, id.Hex(), uid)
	s.alertJournal = &AlertJournal{store: store, alertID: id, owner: uid, readerHash: hex.EncodeToString(hashBytes)}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	if store.Prepare(bounded) != nil {
		gmw.GetLogger(ctx).Warn("telegram alert journal unavailable; delivery remains enabled")
	}
	cancel()
	go store.Maintain(ctx)
}

// AlertJournalEnabled allows the route to remain absent when not configured.
func (s *Telegram) AlertJournalEnabled() bool { return s != nil && s.alertJournal != nil }

// RecordAlertJournal writes once per authorized event, only if the selected
// recipient actually belongs to the validated fanout. Its failure must never
// change normal provider delivery or trigger an alert-loop error.
func (s *Telegram) RecordAlertJournal(ctx context.Context, alert *model.AlertTypes, recipients []int, event alertjournal.Event, stableID string) {
	if !s.AlertJournalEnabled() || alert == nil || alert.ID != s.alertJournal.alertID {
		return
	}
	for _, uid := range recipients {
		if uid != s.alertJournal.owner {
			continue
		}
		budget := 2 * time.Second
		if deadline, ok := ctx.Deadline(); ok {
			budget = min(budget, max(0, time.Until(deadline)/5))
		}
		bounded, cancel := context.WithTimeout(ctx, budget)
		err := s.alertJournal.store.Append(bounded, event, stableID)
		cancel()
		if err != nil {
			journalDegradedLog.Do(func() { gmw.GetLogger(ctx).Warn("telegram alert journal append failed; coverage gap possible") })
		}
		return
	}
}

// ReadAlertJournal checks the sealed authenticated key and current membership
// before any fetch. Reader inputs contain no owner or alert type.
func (s *Telegram) ReadAlertJournal(ctx context.Context, cursor string, limit int) (alertjournal.Page, error) {
	if !s.AlertJournalEnabled() {
		return alertjournal.Page{}, errors.WithStack(ErrAlertJournalForbidden)
	}
	a, ok := mcpauth.FromContext(ctx)
	if !ok || subtle.ConstantTimeCompare([]byte(a.APIKeyHash), []byte(s.alertJournal.readerHash)) != 1 {
		return alertjournal.Page{}, errors.WithStack(ErrAlertJournalForbidden)
	}
	users, err := s.LoadUsersByAlertType(ctx, &model.AlertTypes{ID: s.alertJournal.alertID})
	if err != nil {
		return alertjournal.Page{}, errors.WithStack(alertjournal.ErrUnavailable)
	}
	for _, user := range users {
		if user != nil && user.UID == s.alertJournal.owner {
			return s.alertJournal.store.Read(ctx, cursor, limit)
		}
	}
	return alertjournal.Page{}, errors.WithStack(ErrAlertJournalForbidden)
}
