package oneapi

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var (
	// ErrKeyIdentityDenied represents a missing, disabled, expired or differently owned credential.
	ErrKeyIdentityDenied = errors.New("key identity denied")
	// ErrKeyIdentityUnavailable represents an authoritative store failure, never a valid identity.
	ErrKeyIdentityUnavailable = errors.New("key identity unavailable")
)

func keyIdentityReadError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.WithStack(ErrKeyIdentityDenied)
	}
	return errors.WithStack(ErrKeyIdentityUnavailable)
}

// KeyIdentity is the minimal current account/key assertion and display label. No key secret,
// password, profile details or balance may be included in this projection.
type KeyIdentity struct {
	UID       string
	TokenID   string
	Name      string
	ExpiresAt time.Time
}

func canonicalID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// ResolvePresentedKey maps a key already verified by the normal OneAPI
// authority to its canonical SSO identity using the existing shared repository.
// The lookup does not return any key secret or log the credential parameter.
func (r *Repo) ResolvePresentedKey(ctx context.Context, key string) (KeyIdentity, error) {
	raw := strings.TrimPrefix(key, "sk-")
	if r == nil || r.db == nil || len(raw) != 48 || strings.IndexFunc(raw, func(c rune) bool {
		return !strings.ContainsRune(randomCharset, c)
	}) >= 0 {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	var token oneAPIToken
	if err := r.db.Session(&gorm.Session{Logger: gormlogger.Discard}).WithContext(ctx).
		Model(&oneAPIToken{}).Select(keyIdentityColumns).Where("key = ?", raw).Take(&token).Error; err != nil {
		return KeyIdentity{}, keyIdentityReadError(err)
	}
	return r.resolveKey(ctx, token, "")
}

const keyIdentityColumns = "id,uuid,user_id,user_uuid,name,status,subnet,expired_time,remain_quota,unlimited_quota"

// ResolveKeyIdentity rechecks a selected or already-issued credential against
// the signed SSO UID. A raw key is not needed for the ongoing grant.
func (r *Repo) ResolveKeyIdentity(ctx context.Context, tokenID, expectedUID string) (KeyIdentity, error) {
	if r == nil || r.db == nil || !canonicalID(tokenID) || !canonicalID(expectedUID) {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	var token oneAPIToken
	if err := r.db.WithContext(ctx).Model(&oneAPIToken{}).Select(keyIdentityColumns).Where("uuid = ?", tokenID).Take(&token).Error; err != nil {
		return KeyIdentity{}, keyIdentityReadError(err)
	}
	if token.UUID != tokenID {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	return r.resolveKey(ctx, token, expectedUID)
}

func (r *Repo) resolveKey(ctx context.Context, token oneAPIToken, expectedUID string) (KeyIdentity, error) {
	if token.ID <= 0 || token.UserID <= 0 || !canonicalID(token.UUID) || !eligibleKey(token, time.Now().UTC()) {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	var owner User
	if err := r.db.WithContext(ctx).Model(&User{}).Select("id,uuid,status").Where("id = ?", token.UserID).Take(&owner).Error; err != nil {
		return KeyIdentity{}, keyIdentityReadError(err)
	}
	if owner.Status != StatusEnabled || !canonicalID(owner.UUID) ||
		(token.UserUUID != nil && *token.UserUUID != "" && *token.UserUUID != owner.UUID) {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	var link *SSOUserLink
	if expectedUID == "" {
		var err error
		link, err = r.ensureUserLink(ctx, &owner)
		if err != nil {
			return KeyIdentity{}, keyIdentityReadError(err)
		}
	} else {
		link = &SSOUserLink{}
		if err := r.db.WithContext(ctx).Where("oneapi_user_id = ?", owner.ID).Take(link).Error; err != nil {
			return KeyIdentity{}, keyIdentityReadError(err)
		}
	}
	if link.OneAPIUserID != owner.ID || link.OneAPIUserUUID != owner.UUID ||
		!canonicalID(link.SSOUID) || (expectedUID != "" && link.SSOUID != expectedUID) {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	result := KeyIdentity{UID: link.SSOUID, TokenID: token.UUID, Name: safeKeyName(token.Name)}
	if token.ExpiredTime != -1 {
		result.ExpiresAt = time.Unix(token.ExpiredTime, 0).UTC()
	}
	return result, nil
}

// safeKeyName exposes only the existing display name, without control characters
// or credential-shaped accidental names. No key secret column is selected.
func safeKeyName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
	// Reject an accidentally pasted credential anywhere in the display label.
	run := 0
	for _, c := range name {
		if strings.ContainsRune(randomCharset, c) {
			run++
		} else {
			run = 0
		}
		if run >= 48 {
			return ""
		}
	}
	runes := []rune(name)
	if len(runes) > 128 {
		name = string(runes[:128])
	}
	return name
}

type NamedKey struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

// ListNamedKeys serves only metadata for a previously authenticated SSO
// username session. Bounding and sorting the projection avoids exposing key
// values (including via DB query logging) and keeps a large account predictable.
func (r *Repo) ListNamedKeys(ctx context.Context, userID int) ([]NamedKey, error) {
	if r == nil || r.db == nil || userID <= 0 {
		return nil, errors.New("identity unavailable")
	}
	var rows []oneAPIToken
	if err := r.db.WithContext(ctx).Model(&oneAPIToken{}).Select("uuid,name,status,subnet,expired_time,remain_quota,unlimited_quota").Where("user_id = ?", userID).Order("id").Limit(1001).Find(&rows).Error; err != nil {
		return nil, errors.New("key list unavailable")
	}
	if len(rows) > 1000 {
		return nil, errors.WithStack(ErrKeyIdentityUnavailable)
	}
	result := make([]NamedKey, 0, len(rows))
	for _, row := range rows {
		if !canonicalID(row.UUID) {
			continue
		}
		result = append(result, NamedKey{
			ID: row.UUID, Name: safeKeyName(row.Name), Available: eligibleKey(row, time.Now()),
		})
	}
	return result, nil
}

func eligibleKey(token oneAPIToken, now time.Time) bool {
	return token.Status == tokenStatusEnabled && (token.UnlimitedQuota || token.RemainQuota > 0) &&
		(token.Subnet == nil || *token.Subnet == "") &&
		(token.ExpiredTime == -1 || token.ExpiredTime > now.Unix())
}
