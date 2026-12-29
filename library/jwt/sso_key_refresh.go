package jwt

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strings"

	"github.com/Laisky/errors/v2"
)

// DigestSSORefreshReference stores a keyed, non-reversible digest of the
// issuer-generated opaque refresh reference, never a raw API key or password.
// The digest key is domain-separated from the independent scoped signer using
// HKDF-SHA256. Scoped signing-key rotation invalidates existing references as
// well as access signatures, without affecting ordinary SSO.
func DigestSSORefreshReference(ref string) (string, error) {
	sid, secret, ok := strings.Cut(ref, ".")
	if !ok || !validScopedSessionID(sid) || !validScopedSessionID(secret) {
		return "", errors.New("invalid opaque refresh reference")
	}
	signer, err := ssoAPIKeyPrivateKey()
	if err != nil {
		return "", errors.WithStack(err)
	}
	seed := signer.Seed()
	defer clear(seed)
	pepper, err := hkdf.Key(sha256.New, seed, nil, "laisky-sso-api-key/refresh-mac/v1", ed25519.SeedSize)
	if err != nil {
		return "", errors.Wrap(err, "derive scoped refresh digest key")
	}
	defer clear(pepper)
	mac := hmac.New(sha256.New, pepper)
	_, _ = mac.Write([]byte(ref))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}
