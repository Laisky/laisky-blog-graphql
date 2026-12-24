package cmd

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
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

func TestStartupArweaveMissingFileRemainsCompatible(t *testing.T) {
	cfg := settingsConfigFixture(t, "")
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__ARWEAVE__WALLET_FILE", "/nonexistent/wallet.json")
	require.NoError(t, setupSettings(context.Background()))
	uploader, err := configuredArdrive(cfg.Get, cfg.GetString)
	require.NoError(t, err)
	_, err = uploader.Upload(context.Background(), []byte("synthetic"))
	require.ErrorContains(t, err, "arweave wallet not initialized", "existing lazy file failure is preserved")
}

func TestStartupArweaveFileRemainsCompatible(t *testing.T) {
	cfg := settingsConfigFixture(t, "")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	key.Precompute()
	encode := func(i *big.Int) string { return base64.RawURLEncoding.EncodeToString(i.Bytes()) }
	raw, err := json.Marshal(map[string]string{
		"kty": "RSA", "n": encode(key.N), "e": encode(big.NewInt(int64(key.E))),
		"d": encode(key.D), "p": encode(key.Primes[0]), "q": encode(key.Primes[1]),
		"dp": encode(key.Precomputed.Dp), "dq": encode(key.Precomputed.Dq), "qi": encode(key.Precomputed.Qinv),
	})
	require.NoError(t, err)
	walletPath := filepath.Join(t.TempDir(), "wallet.json")
	require.NoError(t, os.WriteFile(walletPath, raw, 0o600))
	t.Setenv("LAISKY_BLOG_GRAPHQL_SETTINGS__ARWEAVE__WALLET_FILE", walletPath)
	require.NoError(t, setupSettings(context.Background()))
	uploader, err := configuredArdrive(cfg.Get, cfg.GetString)
	require.NoError(t, err)
	// The initialized uploader reaches the cancellation check before any
	// network request; a missing or ignored wallet fails at the signer check.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = uploader.Upload(ctx, []byte("synthetic"))
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "upload canceled before it started")
}
