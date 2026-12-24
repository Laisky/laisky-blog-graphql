package arweave

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestArdriveJSONWalletUploadsWithIdenticalIdentity checks a signed
// transaction against the existing local gateway and independent verifier;
// no external Arweave request or real credential is used.
func TestArdriveJSONWalletUploadsWithIdenticalIdentity(t *testing.T) {
	walletPath, pub := writeTestWallet(t)
	raw, err := os.ReadFile(walletPath)
	require.NoError(t, err)
	gw := newFakeGateway(t)
	uploader, err := newArdriveFromJSON(raw, gw.url)
	require.NoError(t, err)
	require.Equal(t, newArdrive(walletPath, gw.url).signer.Address, uploader.signer.Address)
	require.NoError(t, os.Remove(walletPath), "in-memory uploader does not depend on a file")
	payload := []byte("synthetic wallet acceptance")
	id, err := uploader.Upload(context.Background(), payload)
	require.NoError(t, err)
	tx := gw.onlyTx(t)
	require.Equal(t, tx.ID, id)
	require.Equal(t, payload, gw.deliveredData(t, tx))
	require.NoError(t, verifyArweaveSignature(t, tx, pub))
}

func TestArdriveJSONWalletRejectsMalformedCredentialWithoutDisclosure(t *testing.T) {
	for _, raw := range []string{
		"", "{private-fixture-canary", "{\"kty\":\"private-fixture-canary\"}",
		"{\"kty\":\"RSA\",\"n\":\"AQ\",\"e\":\"AQAB\",\"d\":\"AQ\"}",
	} {
		uploader, err := NewArdriveFromJSON([]byte(raw))
		require.Error(t, err)
		require.Nil(t, uploader)
		require.NotContains(t, err.Error(), "private-fixture-canary")
	}
}
