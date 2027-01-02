package cmd

import (
	"context"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	"github.com/Laisky/laisky-blog-graphql/library/db/mongo"
)

const monitorBackendKey = "settings.db.monitor.backend"

func loadMonitorConfig(get configGetter) (uploadMetadataConfig, error) {
	return loadGQAppBackendConfig(get, monitorBackendKey, "settings.db.monitor.db", "monitor")
}

func openSelectedMonitor(ctx context.Context, cfg uploadMetadataConfig, legacy mongo.DB, upload *dao.PostgresUploadMetadata) (*dao.Monitor, *dao.PostgresMonitor, error) {
	if !cfg.postgres {
		return dao.NewMonitor(legacy), nil, nil
	}
	var store *dao.PostgresMonitor
	if upload != nil {
		store = dao.SharePostgresMonitor(upload)
	} else {
		candidate, err := dao.OpenPostgresMonitor(ctx, cfg.dsn)
		if err != nil {
			return nil, nil, err
		}
		store = candidate
	}
	if err := store.CheckSeal(ctx, cfg.sourceDB); err != nil {
		store.Close()
		return nil, nil, err
	}
	selected, err := dao.NewPostgresMonitor(store)
	if err != nil {
		store.Close()
		return nil, nil, err
	}
	return selected, store, nil
}
func validateMonitorConfig(get configGetter, errs *[]string) {
	if _, err := loadMonitorConfig(get); err != nil {
		appendValidationErrorf(errs, "%s", err.Error())
	}
}
