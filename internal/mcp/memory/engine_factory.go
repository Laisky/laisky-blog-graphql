package memory

import (
	"context"
	"strings"

	errors "github.com/Laisky/errors/v2"
	sdkmemory "github.com/Laisky/go-utils/v6/agents/memory"
	memorystorage "github.com/Laisky/go-utils/v6/agents/memory/storage"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

// newEngineForAuth builds a memory engine bound to one authenticated storage adapter.
func (service *Service) newEngineForAuth(ctx context.Context, auth files.AuthContext, project string) (*sdkmemory.StandardEngine, error) {
	native, err := service.nativeStorage(ctx, auth, project)
	if err != nil && !errors.Is(err, errNativeAtomicUnavailable) {
		return nil, err
	}
	if native != nil {
		return service.newEngineForStorage(auth, native)
	}

	adapter, err := newStorageAdapter(service.fileService, auth)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	return service.newEngineForStorage(auth, adapter)
}

func (service *Service) newEngineForStorage(auth files.AuthContext, backend memorystorage.Engine) (*sdkmemory.StandardEngine, error) {
	config := sdkmemory.Config{
		RecentContextItems:     service.settings.RecentContextItems,
		RecallFactsLimit:       service.settings.RecallFactsLimit,
		SearchLimit:            service.settings.SearchLimit,
		CompactThreshold:       service.settings.CompactThreshold,
		L1RetentionDays:        service.settings.L1RetentionDays,
		L2RetentionDays:        service.settings.L2RetentionDays,
		CompactionMinAge:       service.settings.CompactionMinAge,
		SummaryRefreshInterval: service.settings.SummaryRefreshInterval,
		MaxProcessedTurns:      service.settings.MaxProcessedTurns,
		TimeNow:                service.clock,
	}

	if service.settings.Heuristic.Enabled {
		config.LLMModel = service.settings.Heuristic.Model
		config.LLMAPIBase = strings.TrimSpace(service.settings.Heuristic.BaseURL)
		config.LLMTimeout = service.settings.Heuristic.Timeout
		config.LLMMaxOutputTokens = service.settings.Heuristic.MaxOutputTokens
		config.LLMAPIKey = strings.TrimSpace(auth.APIKey)
	}

	engine, err := sdkmemory.NewEngine(backend, config)
	if err != nil {
		return nil, errors.Wrap(err, "new memory engine")
	}

	return engine, nil
}
