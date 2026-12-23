package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartupArweaveWalletJSONDoesNotFallback(t *testing.T) {
	cfg := settingsConfigFixture(t, "")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__ARWEAVE__WALLET_FILE", "/nonexistent/wallet.json")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__ARWEAVE__WALLET_JSON", "{private-fixture-canary")
	require.NoError(t, setupSettings(context.Background()))
	_, err := configuredArdrive(cfg.Get, cfg.GetString)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-fixture-canary")
}

func TestStartupArweaveFileRemainsCompatible(t *testing.T) {
	cfg := settingsConfigFixture(t, "")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__ARWEAVE__WALLET_FILE", "/nonexistent/wallet.json")
	require.NoError(t, setupSettings(context.Background()))
	uploader, err := configuredArdrive(cfg.Get, cfg.GetString)
	require.NoError(t, err)
	_, err = uploader.Upload(context.Background(), []byte("synthetic"))
	require.ErrorContains(t, err, "arweave wallet not initialized", "existing lazy file failure is preserved")
}
