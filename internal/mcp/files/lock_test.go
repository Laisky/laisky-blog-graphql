package files

import (
	"context"
	"database/sql"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	errors "github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
)

func TestTenantLockReturnsRetryableBusyAfterAdmissionBudget(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT pg_try_advisory_xact_lock\(\$1\)`).WithArgs(tenantLockKey("a")).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(false))
	mock.ExpectRollback()
	calls := 0
	err = withTenantLockWait(context.Background(), db, true, "a", 20*time.Millisecond, func(*sql.Tx) error {
		calls++
		return nil
	})
	require.True(t, IsCode(err, ErrCodeResourceBusy), "%v", err)
	typed, ok := AsError(err)
	require.True(t, ok)
	require.True(t, typed.Retryable)
	require.Zero(t, calls)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTenantLockDoesNotClassifyCommitFailureAsBusy(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT pg_try_advisory_xact_lock\(\$1\)`).WithArgs(tenantLockKey("a")).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	mock.ExpectCommit().WillReturnError(errors.New("connection lost during commit"))
	calls := 0
	err = (DefaultLockProvider{}).WithTenantLock(context.Background(), db, true, "a", func(*sql.Tx) error {
		calls++
		return nil
	})
	require.ErrorContains(t, err, "commit mutation transaction")
	wire, ok := AsError(err)
	require.True(t, ok)
	require.Equal(t, ErrCodeSearchBackend, wire.Code)
	require.False(t, wire.Retryable)
	require.Equal(t, 1, calls)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTenantLockDoesNotRetryCallbackFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT pg_try_advisory_xact_lock").WithArgs(tenantLockKey("a")).
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	mock.ExpectRollback()
	callbackErr := errors.New("storage failed after acquiring lock")
	calls := 0
	err = (DefaultLockProvider{}).WithTenantLock(context.Background(), db, true, "a", func(*sql.Tx) error {
		calls++
		return callbackErr
	})
	require.ErrorIs(t, err, callbackErr)
	require.False(t, IsCode(err, ErrCodeResourceBusy))
	require.Equal(t, 1, calls)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTenantLockDoesNotClassifyInternalTimeoutAsCallerTimeout(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT pg_try_advisory_xact_lock").WithArgs(tenantLockKey("a")).
		WillReturnError(context.DeadlineExceeded)
	mock.ExpectRollback()
	calls := 0
	err = (DefaultLockProvider{}).WithTenantLock(context.Background(), db, true, "a", func(*sql.Tx) error {
		calls++
		return nil
	})
	wire, ok := AsError(err)
	require.True(t, ok)
	require.Equal(t, ErrCodeSearchBackend, wire.Code)
	require.False(t, wire.Retryable)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, calls)
	require.NoError(t, mock.ExpectationsWereMet())
}

type unsignaledCallerDeadline struct {
	context.Context
	deadline time.Time
}

func (ctx unsignaledCallerDeadline) Deadline() (time.Time, bool) { return ctx.deadline, true }

func TestTenantLockRecognizesElapsedCallerDeadlineBeforeTimerSignal(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := unsignaledCallerDeadline{Context: context.Background(), deadline: time.Now().Add(-time.Second)}
	calls := 0
	err = (DefaultLockProvider{}).WithTenantLock(ctx, db, true, "a", func(*sql.Tx) error {
		calls++
		return nil
	})
	require.True(t, IsCode(err, ErrCodeRequestTimeout))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, calls)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTenantLockKeyUsesSeparateNamespace(t *testing.T) {
	seen := make(map[int64]struct{})
	for _, identity := range []string{"tenant-alpha", "tenant-beta", "tenant-gamma", "tenant-delta"} {
		key := tenantLockKey(identity)
		require.Negative(t, key, "former project advisory keys are always nonnegative")
		require.Equal(t, key, tenantLockKey(identity), "independent callers of the same tenant must agree")
		require.NotContains(t, seen, key)
		seen[key] = struct{}{}
	}
}
