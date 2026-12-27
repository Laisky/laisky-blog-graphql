package telegram

import (
	"context"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/alertjournal"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/model"
)

type alertJournalRecorder interface {
	AlertJournalEnabled() bool
	RecordAlertJournal(context.Context, *model.AlertTypes, []int, alertjournal.Event, string)
}
type journalContextKey struct{}
type journalProjection struct {
	event    alertjournal.Event
	stableID string
}

// recordAlertJournal is called after authenticating, admitting and validating
// the subscriber set, but before provider delivery. The journal represents
// accepted input, not a claim that Telegram acknowledged the message.
func (r *MutationResolver) recordAlertJournal(ctx context.Context, alert *model.AlertTypes, recipients []int, complete string) {
	recorder, ok := r.svc.(alertJournalRecorder)
	if !ok || !recorder.AlertJournalEnabled() {
		return
	}
	projection, ok := ctx.Value(journalContextKey{}).(journalProjection)
	if !ok {
		projection.event = alertjournal.Project(complete)
	}
	recorder.RecordAlertJournal(ctx, alert, recipients, projection.event, projection.stableID)
}
