package calllog

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/library/log"
)

// contextRecordingDB records the context of the audit insert.
type contextRecordingDB struct {
	insertCtx context.Context
}

func (d *contextRecordingDB) Exec(ctx context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	d.insertCtx = ctx
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (*contextRecordingDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	panic("not used")
}

func (*contextRecordingDB) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("not used")
}

func TestRecordOutlivesTheRequestButNotTheWriteTimeout(t *testing.T) {
	db := &contextRecordingDB{}
	svc := &Service{db: db, logger: log.Logger.Named("call_log_test"), clock: func() time.Time { return time.Now().UTC() }}

	requestCtx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	require.NoError(t, svc.Record(requestCtx, RecordInput{ToolName: "file_write", APIKey: "sk-write-context"}))

	require.NotNil(t, db.insertCtx)
	require.ErrorIs(t, db.insertCtx.Err(), context.Canceled, "the insert context is released once Record returns")
	deadline, ok := db.insertCtx.Deadline()
	require.True(t, ok, "an audit write that outlives its request must still be bounded")
	require.WithinDuration(t, start.Add(callLogWriteTimeout), deadline, time.Second)
}
