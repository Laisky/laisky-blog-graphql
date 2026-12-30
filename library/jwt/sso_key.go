package jwt

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gconfig "github.com/Laisky/go-config/v2"
	jwtLib "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	ScopedSSOIssuer = "laisky-sso-api-key"
	SSOAPIKeyTTL    = 5 * time.Minute
)

// APIKeyClaims explicitly excludes the generic SSO user/profile contract.
type APIKeyClaims struct {
	jwtLib.RegisteredClaims
	UID       string `json:"uid"`
	TokenID   string `json:"token_id"`
	Scope     string `json:"scope"`
	SessionID string `json:"sid"`
}

// SignSSOAPIKeyToken signs an application-only credential. Its issuer differs
// from that of ordinary SSO, so the existing generic verifier rejects it.
func SignSSOAPIKeyToken(claims *APIKeyClaims) (string, error) {
	if claims == nil || len(claims.Audience) != 1 || !validAPIKeyClaims(claims, claims.Audience[0]) {
		return "", errors.New("invalid scoped credential claims")
	}
	key, err := ssoAPIKeyPrivateKey()
	if err != nil {
		return "", errors.Wrap(err, "load sso signing key")
	}
	v, err := jwtLib.NewWithClaims(jwtLib.SigningMethodEdDSA, claims).SignedString(key)
	return v, errors.WithStack(err)
}

// ParseSSOAPIKeyToken explicitly verifies issuer, audience, algorithm, scope,
// claim shape and maximum lifetime before returning a scoped identity.
func ParseSSOAPIKeyToken(raw, clientID string) (*APIKeyClaims, error) {
	if clientID == "" {
		return nil, errors.New("missing scoped credential audience")
	}
	privateKey, err := ssoAPIKeyPrivateKey()
	if err != nil {
		return nil, errors.Wrap(err, "load sso verification key")
	}
	key := privateKey.Public()
	claims := new(APIKeyClaims)
	token, err := jwtLib.ParseWithClaims(raw, claims, func(_ *jwtLib.Token) (any, error) { return key, nil },
		jwtLib.WithIssuer(ScopedSSOIssuer), jwtLib.WithAudience(clientID), jwtLib.WithValidMethods([]string{jwtLib.SigningMethodEdDSA.Alg()}), jwtLib.WithExpirationRequired(), jwtLib.WithIssuedAt())
	if err != nil || token == nil || !token.Valid || !validAPIKeyClaims(claims, clientID) {
		return nil, errors.New("invalid scoped credential")
	}
	return claims, nil
}

func validAPIKeyClaims(c *APIKeyClaims, clientID string) bool {
	validID := func(s string) bool { id, err := uuid.Parse(s); return err == nil && id != uuid.Nil && id.String() == s }
	return c.Issuer == ScopedSSOIssuer && len(c.Audience) == 1 && c.Audience[0] == clientID &&
		c.Subject == c.UID && validID(c.UID) && validID(c.TokenID) && validID(c.ID) &&
		c.ExpiresAt != nil && c.IssuedAt != nil && c.ExpiresAt.After(c.IssuedAt.Time) &&
		c.ExpiresAt.Sub(c.IssuedAt.Time) <= SSOAPIKeyTTL &&
		c.Scope == clientID+":access" && validScopedSessionID(c.SessionID)
}

func validScopedSessionID(value string) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return len(value) == 43 && err == nil && len(b) == 32
}

// ssoAPIKeyPrivateKey loads an independent opt-in signing key. Never derive
// from the existing generic issuer or accept the same key for both issuers.
func ssoAPIKeyPrivateKey() (ed25519.PrivateKey, error) {
	configured := strings.TrimSpace(gconfig.Shared.GetString("settings.web.sso_api_key_jwt.private_key"))
	if configured == "" {
		return nil, errors.New("scoped sso signing key is not configured")
	}
	key, err := parseEd25519PrivateKeyPEM(configured)
	if err != nil {
		return nil, errors.New("invalid scoped sso signing key")
	}
	root, err := ssoPrivateKey()
	if err != nil {
		return nil, errors.New("ordinary sso signing key is unavailable")
	}
	if bytes.Equal(key.Public().(ed25519.PublicKey), root.Public().(ed25519.PublicKey)) {
		return nil, errors.New("scoped and ordinary sso signing keys must differ")
	}
	return key, nil
}

// SSOAPIKeyPublicKeyPEM exposes verification material only, independent of
// the standard SSO verifier pin. Relying parties still require live grant
// introspection for revocation before authorizing key-origin use.
func SSOAPIKeyPublicKeyPEM() (string, error) {
	key, err := ssoAPIKeyPrivateKey()
	if err != nil {
		return "", errors.WithStack(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return "", errors.Wrap(err, "marshal scoped sso public key")
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}
