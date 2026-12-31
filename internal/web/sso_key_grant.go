package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	jwtLib "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

const (
	ssoKeySessionTTL  = 24 * time.Hour
	ssoKeyGrantPrefix = "sso:api-key:grant:"
	ssoKeyUIDField    = "uid"
)

type ssoKeyGrant struct {
	ClientID      string `json:"client_id"`
	UID           string `json:"uid"`
	TokenID       string `json:"token_id"`
	RefreshDigest string `json:"refresh_digest"`
	ExpiresAt     int64  `json:"expires_at"`
	KeyName       string `json:"-"`
}

func scopedToken(grant ssoKeyGrant, sid string) (string, time.Time, error) {
	now := time.Now().UTC().Truncate(time.Second)
	expiry := minTime(now.Add(jwt.SSOAPIKeyTTL), time.Unix(grant.ExpiresAt, 0))
	if !expiry.After(now) {
		return "", time.Time{}, errors.New("scoped grant expired")
	}
	claims := &jwt.APIKeyClaims{RegisteredClaims: jwtLib.RegisteredClaims{
		Issuer: jwt.ScopedSSOIssuer, Subject: grant.UID, Audience: jwtLib.ClaimStrings{grant.ClientID},
		ID: uuid.NewString(), IssuedAt: jwtLib.NewNumericDate(now), ExpiresAt: jwtLib.NewNumericDate(expiry),
	}, UID: grant.UID, TokenID: grant.TokenID, Scope: grant.ClientID + ":access", SessionID: sid}
	raw, err := jwt.SignSSOAPIKeyToken(claims)
	return raw, expiry, errors.WithStack(err)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (h ssoCodeHandler) issueScopedKeyCode(c *gin.Context, binding ssoCodeBindings, id blogoneapi.KeyIdentity) {
	sid, err := newSSOReference()
	if err != nil {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	expiration := time.Now().UTC().Add(ssoKeySessionTTL)
	if !id.ExpiresAt.IsZero() {
		expiration = minTime(expiration, id.ExpiresAt)
	}
	grant := ssoKeyGrant{ClientID: binding.ClientID, UID: id.UID, TokenID: id.TokenID, ExpiresAt: expiration.Unix()}
	raw, expiry, err := scopedToken(grant, sid)
	if err != nil {
		keyFailure(c, http.StatusUnauthorized)
		return
	}
	ttl := min(ssoCodeTTL, time.Until(expiry))
	if ttl < time.Second {
		keyFailure(c, http.StatusUnauthorized)
		return
	}
	code, err := storeSSOCode(c.Request.Context(), h.db, ssoCodeRecord{ssoCodeBindings: binding, Token: raw, APIKey: true}, ttl)
	if err != nil {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": code, ssoExpiresInField: int64(ttl.Seconds())})
}

func (h ssoCodeHandler) redeemKeyCode(c *gin.Context, request ssoTokenRequest, record ssoCodeRecord) {
	// Key-origin refresh references are server-side credentials. Never return
	// them to a browser-origin redemption (legacy username redemption unchanged).
	if c.GetHeader("Origin") != "" || h.key.resolve == nil || !keyClientEnabled(loadSSORedirectPolicy(c), request.ClientID) {
		keyFailure(c, http.StatusForbidden)
		return
	}
	claims, err := jwt.ParseSSOAPIKeyToken(record.Token, request.ClientID)
	if err != nil || !validSSOEntropy(claims.SessionID) {
		keyFailure(c, http.StatusBadRequest)
		return
	}
	identity, err := h.key.resolve(c.Request.Context(), claims.TokenID, claims.UID)
	if err != nil {
		keyAuthorityFailure(c, err)
		return
	}
	expires := time.Now().UTC().Add(ssoKeySessionTTL)
	if !identity.ExpiresAt.IsZero() {
		expires = minTime(expires, identity.ExpiresAt)
	}
	grant := ssoKeyGrant{ClientID: request.ClientID, UID: identity.UID, TokenID: identity.TokenID, ExpiresAt: expires.Unix()}
	refresh, err := newSSOReference()
	if err != nil {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	refresh = claims.SessionID + "." + refresh
	grant.RefreshDigest, err = jwt.DigestSSORefreshReference(refresh)
	if err != nil {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	access, accessExpiry, err := scopedToken(grant, claims.SessionID)
	if err != nil {
		keyFailure(c, http.StatusUnauthorized)
		return
	}
	encoded, err := json.Marshal(grant)
	if err != nil {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	stored, err := h.db.SetNX(c.Request.Context(), ssoKeyGrantPrefix+claims.SessionID, encoded, time.Until(time.Unix(grant.ExpiresAt, 0))).Result()
	if err != nil || !stored {
		keyFailure(c, http.StatusServiceUnavailable)
		return
	}
	writeKeyToken(c, access, refresh, accessExpiry, grant.ExpiresAt)
}

func writeKeyToken(c *gin.Context, access, refresh string, accessExpiry time.Time, refreshExpiry int64) {
	c.JSON(http.StatusOK, gin.H{"access_token": access, "token_type": "Bearer", ssoExpiresInField: max(0, int64(time.Until(accessExpiry).Seconds())),
		"refresh_token": refresh, "refresh_expires_in": max(0, int64(time.Until(time.Unix(refreshExpiry, 0)).Seconds()))})
}

type ssoKeyClientRequest struct {
	ClientID string `json:"client_id"`
}

func (h ssoCodeHandler) liveKeyGrant(ctx context.Context, sid, clientID string) (ssoKeyGrant, string, error) {
	if h.db == nil || h.key.resolve == nil || !validSSOEntropy(sid) {
		return ssoKeyGrant{}, "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	raw, err := h.db.Get(ctx, ssoKeyGrantPrefix+sid).Result()
	if errors.Is(err, redis.Nil) {
		return ssoKeyGrant{}, "", errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
	}
	if err != nil {
		return ssoKeyGrant{}, "", errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	var grant ssoKeyGrant
	if json.Unmarshal([]byte(raw), &grant) != nil || grant.ClientID != clientID || grant.ExpiresAt <= time.Now().Unix() ||
		!canonicalAPIKeyUUID(grant.UID) || !canonicalAPIKeyUUID(grant.TokenID) || !validSSOEntropy(grant.RefreshDigest) {
		return ssoKeyGrant{}, "", errors.New("invalid grant")
	}
	identity, err := h.key.resolve(ctx, grant.TokenID, grant.UID)
	if err != nil {
		return ssoKeyGrant{}, "", errors.WithStack(err)
	}
	if identity.UID != grant.UID || identity.TokenID != grant.TokenID {
		return ssoKeyGrant{}, "", errors.WithStack(blogoneapi.ErrKeyIdentityDenied)
	}
	grant.KeyName = identity.Name
	if !identity.ExpiresAt.IsZero() {
		grant.ExpiresAt = min(grant.ExpiresAt, identity.ExpiresAt.Unix())
	}
	if grant.ExpiresAt <= time.Now().Unix() {
		return ssoKeyGrant{}, "", errors.New("grant expired")
	}
	return grant, raw, nil
}

func (h ssoCodeHandler) introspectKey(c *gin.Context) {
	var req ssoKeyClientRequest
	readKeyRequest(c, &req, func(token string) {
		if !keyClientEnabled(loadSSORedirectPolicy(c), req.ClientID) {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		claims, err := jwt.ParseSSOAPIKeyToken(token, req.ClientID)
		if err != nil {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		grant, _, err := h.liveKeyGrant(c.Request.Context(), claims.SessionID, req.ClientID)
		if err != nil {
			keyAuthorityFailure(c, err)
			return
		}
		if grant.UID != claims.UID || grant.TokenID != claims.TokenID {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		expiry := minTime(claims.ExpiresAt.Time, time.Unix(grant.ExpiresAt, 0))
		response := gin.H{"active": true, ssoKeyUIDField: grant.UID, "token_id": grant.TokenID, "scope": claims.Scope, ssoExpiresInField: max(0, int64(time.Until(expiry).Seconds()))}
		if grant.KeyName != "" {
			response["key_name"] = grant.KeyName
		}
		c.JSON(http.StatusOK, response)
	})
}

// compare-and-swap the full grant atomically in a single Redis key. The losing
// concurrent refresh never creates a second valid reference or destroys the
// winner. Clients must serialize refreshes within each application session.
const rotateKeyGrant = `if redis.call('GET',KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('SET',KEYS[1],ARGV[2],'EX',ARGV[3]); return 1`

func parseRefresh(ref string) (string, bool) {
	sid, secret, ok := strings.Cut(ref, ".")
	return sid, ok && validSSOEntropy(sid) && validSSOEntropy(secret)
}

func (h ssoCodeHandler) refreshKey(c *gin.Context) {
	var req ssoKeyClientRequest
	readKeyRequest(c, &req, func(old string) {
		sid, ok := parseRefresh(old)
		if !ok || !keyClientEnabled(loadSSORedirectPolicy(c), req.ClientID) {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		grant, raw, err := h.liveKeyGrant(c.Request.Context(), sid, req.ClientID)
		if err != nil {
			keyAuthorityFailure(c, err)
			return
		}
		digest, err := jwt.DigestSSORefreshReference(old)
		if err != nil {
			keyAuthorityFailure(c, blogoneapi.ErrKeyIdentityUnavailable)
			return
		}
		if subtle.ConstantTimeCompare([]byte(grant.RefreshDigest), []byte(digest)) != 1 {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		random, err := newSSOReference()
		if err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		refresh := sid + "." + random
		grant.RefreshDigest, err = jwt.DigestSSORefreshReference(refresh)
		if err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		access, expiry, err := scopedToken(grant, sid)
		if err != nil {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		updated, err := json.Marshal(grant)
		if err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		ttl := int64(time.Until(time.Unix(grant.ExpiresAt, 0)).Seconds())
		if ttl <= 0 {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		changed, err := h.db.Eval(c.Request.Context(), rotateKeyGrant, []string{ssoKeyGrantPrefix + sid}, raw, string(updated), ttl).Int()
		if err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		if changed != 1 {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		writeKeyToken(c, access, refresh, expiry, grant.ExpiresAt)
	})
}

func (h ssoCodeHandler) revokeKey(c *gin.Context) {
	var req ssoKeyClientRequest
	readKeyRequest(c, &req, func(ref string) {
		sid, ok := parseRefresh(ref)
		if !ok || h.db == nil {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		// Revoking remains possible even if the key or client was disabled.
		raw, err := h.db.Get(c.Request.Context(), ssoKeyGrantPrefix+sid).Result()
		if errors.Is(err, redis.Nil) {
			c.Status(http.StatusNoContent)
			return
		}
		if err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		var grant ssoKeyGrant
		digest, err := jwt.DigestSSORefreshReference(ref)
		if err != nil {
			keyAuthorityFailure(c, blogoneapi.ErrKeyIdentityUnavailable)
			return
		}
		if json.Unmarshal([]byte(raw), &grant) != nil || grant.ClientID != req.ClientID || subtle.ConstantTimeCompare([]byte(grant.RefreshDigest), []byte(digest)) != 1 {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		deleted, err := h.db.Eval(c.Request.Context(), consumeSSOCode, []string{ssoKeyGrantPrefix + sid}, raw).Int()
		if err != nil {
			keyFailure(c, http.StatusServiceUnavailable)
			return
		}
		if deleted != 1 {
			keyFailure(c, http.StatusUnauthorized)
			return
		}
		c.Status(http.StatusNoContent)
	})
}
