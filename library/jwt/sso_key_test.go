package jwt

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"testing"
	"time"

	gconfig "github.com/Laisky/go-config/v2"
	jwtLib "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSSOAPIKeySigningIsIndependentAndScoped(t *testing.T) {
	const ordinaryConfig = "settings.web.sso_jwt.private_key"
	const scopedConfig = "settings.web.sso_api_key_jwt.private_key"
	for _, setting := range []string{ordinaryConfig, scopedConfig} {
		old := gconfig.Shared.Get(setting)
		t.Cleanup(func() { gconfig.Shared.Set(setting, old) })
	}
	gen := func() string {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		raw, err := x509.MarshalPKCS8PrivateKey(key)
		require.NoError(t, err)
		return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
	}
	ordinaryKey := gen()
	gconfig.Shared.Set(ordinaryConfig, ordinaryKey)
	scopedKey := gen()
	uid := uuid.NewString()
	now := time.Now().UTC()
	claims := &APIKeyClaims{RegisteredClaims: jwtLib.RegisteredClaims{Issuer: ScopedSSOIssuer, Subject: uid, Audience: jwtLib.ClaimStrings{"metube"}, ID: uuid.NewString(), IssuedAt: jwtLib.NewNumericDate(now), ExpiresAt: jwtLib.NewNumericDate(now.Add(SSOAPIKeyTTL))},
		UID: uid, TokenID: uuid.NewString(), Scope: "metube:access", SessionID: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	gconfig.Shared.Set(scopedConfig, "")
	_, err := SignSSOAPIKeyToken(claims)
	require.Error(t, err)
	gconfig.Shared.Set(scopedConfig, ordinaryKey)
	_, err = SignSSOAPIKeyToken(claims)
	require.Error(t, err)
	gconfig.Shared.Set(scopedConfig, scopedKey)
	raw, err := SignSSOAPIKeyToken(claims)
	require.NoError(t, err)
	parsed, err := ParseSSOAPIKeyToken(raw, "metube")
	require.NoError(t, err)
	require.Equal(t, uid, parsed.UID)
	require.Error(t, ParseSSOToken(raw, new(UserClaims)))
	_, err = ParseSSOAPIKeyToken(raw, "other")
	require.Error(t, err)
	ordinaryPublic, err := SSOPublicKeyPEM()
	require.NoError(t, err)
	public, err := SSOAPIKeyPublicKeyPEM()
	require.NoError(t, err)
	require.NotEqual(t, ordinaryPublic, public)
	// Even a generic consumer that does not validate issuer cannot validate the
	// scoped signature with the ordinary key.
	pemBlock, _ := pem.Decode([]byte(ordinaryPublic))
	pin, err := x509.ParsePKIXPublicKey(pemBlock.Bytes)
	require.NoError(t, err)
	_, err = jwtLib.Parse(raw, func(_ *jwtLib.Token) (any, error) { return pin, nil }, jwtLib.WithValidMethods([]string{"EdDSA"}))
	require.Error(t, err)
	reference := claims.SessionID + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	before, err := DigestSSORefreshReference(reference)
	require.NoError(t, err)
	_, err = DigestSSORefreshReference("not-an-opaque-reference")
	require.Error(t, err)
	gconfig.Shared.Set(scopedConfig, gen())
	afterDigest, err := DigestSSORefreshReference(reference)
	require.NoError(t, err)
	require.NotEqual(t, before, afterDigest)
	_, err = ParseSSOAPIKeyToken(raw, "metube")
	require.Error(t, err)
	after, err := SSOPublicKeyPEM()
	require.NoError(t, err)
	require.Equal(t, ordinaryPublic, after)
}
