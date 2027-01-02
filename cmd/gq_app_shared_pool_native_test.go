package cmd

import (
	"context"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
)

// TestNativeGQAppSharedPool is an opt-in owned fixture. Both schemas must
// already have separately verified migration seals in the same local DB.
func TestNativeGQAppSharedPool(t *testing.T) {
	dsn := os.Getenv("GQ_APP_SHARED_TEST_DSN")
	if dsn == "" {
		t.Skip("owned shared gq_app fixture not supplied")
	}
	require.Equal(t, "yes", os.Getenv("GQ_APP_SHARED_TEST_OWNED"))
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Equal(t, "postgres", u.Scheme)
	require.Equal(t, "127.0.0.1", u.Hostname())
	require.Equal(t, "/fixture", u.Path)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg := uploadMetadataConfig{postgres: true, dsn: dsn, sourceDB: "upload_fixture"}
	upload, err := openUploadMetadata(ctx, cfg)
	require.NoError(t, err)
	defer upload.Close()
	wrong := cfg
	wrong.sourceDB = "wrong_monitor"
	_, _, err = openSelectedMonitor(ctx, wrong, nil, upload)
	require.ErrorContains(t, err, "migration seal")
	receipt := dao.UploadFileMetadata{CreatedAt: time.Now().UTC(), FileID: "fixture-first", Size: 12, TelegramUID: 123}
	require.NoError(t, upload.Append(ctx, receipt), "failed monitor seal must not close upload-owned pool")
	cfg.sourceDB = "monitor_fixture"
	selected, monitor, err := openSelectedMonitor(ctx, cfg, nil, upload)
	require.NoError(t, err)
	alerts, complete, err := selected.LoadAlertCredentials(ctx, 10)
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, alerts, 1)
	_, err = selected.CreateAlertType(ctx, "fixture-second-alert")
	require.NoError(t, err)
	monitor.Close()
	receipt.FileID = "fixture-second-receipt"
	require.NoError(t, upload.Append(ctx, receipt), "closing a shared monitor must not close its owner pool")
	upload.Close()
	_, _, err = selected.LoadAlertCredentials(ctx, 10)
	require.Error(t, err, "closed owner pool must fail closed, never fall back to Mongo")
}
