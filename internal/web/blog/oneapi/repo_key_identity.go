package oneapi

import (
	"context"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const tokenStatusExhausted = 4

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

// KeyIdentity is the minimal current account/key assertion. No key secret,
// password, profile details or balance may be included in this projection.
type KeyIdentity struct {
	UID       string
	TokenID   string
	ExpiresAt time.Time
}

func canonicalID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// ResolveKeyIdentity re-reads the durable key, owner and SSO link for every
// restricted-session request. At initial exchange, upstreamOwnerUUID is the
// verified assertion from OneAPI's zero-cost identity endpoint; on subsequent
// calls, expectedUID binds the already-issued session. These two modes cannot
// be confused or infer ownership from an API key digest.
func (r *Repo) ResolveKeyIdentity(ctx context.Context, tokenID, upstreamOwnerUUID, expectedUID string) (KeyIdentity, error) {
	if r == nil || r.db == nil || !canonicalID(tokenID) ||
		(upstreamOwnerUUID == "") == (expectedUID == "") ||
		(upstreamOwnerUUID != "" && !canonicalID(upstreamOwnerUUID)) ||
		(expectedUID != "" && !canonicalID(expectedUID)) {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	var token oneAPIToken
	if err := r.db.WithContext(ctx).Model(&oneAPIToken{}).Select("id,uuid,user_id,user_uuid,status,subnet,expired_time").Where("uuid = ?", tokenID).Take(&token).Error; err != nil {
		return KeyIdentity{}, keyIdentityReadError(err)
	}
	// Identity grants admit exhausted monetary quota, but cannot expand
	// disabled, expired or source-network-restricted credentials.
	now := time.Now().UTC()
	if token.ID <= 0 || token.UserID <= 0 || token.UUID != tokenID ||
		(token.Status != tokenStatusEnabled && token.Status != tokenStatusExhausted) ||
		(token.Subnet != nil && *token.Subnet != "") ||
		(token.ExpiredTime != -1 && token.ExpiredTime <= now.Unix()) {
		return KeyIdentity{}, errors.WithStack(ErrKeyIdentityDenied)
	}
	var owner User
	if err := r.db.WithContext(ctx).Model(&User{}).Select("id,uuid,status").Where("id = ?", token.UserID).Take(&owner).Error; err != nil {
		return KeyIdentity{}, keyIdentityReadError(err)
	}
	if owner.Status != StatusEnabled || !canonicalID(owner.UUID) ||
		(token.UserUUID != nil && *token.UserUUID != "" && *token.UserUUID != owner.UUID) ||
		(upstreamOwnerUUID != "" && owner.UUID != upstreamOwnerUUID) {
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
	result := KeyIdentity{UID: link.SSOUID, TokenID: token.UUID}
	if token.ExpiredTime != -1 {
		result.ExpiresAt = time.Unix(token.ExpiredTime, 0).UTC()
	}
	return result, nil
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
	if err := r.db.WithContext(ctx).Model(&oneAPIToken{}).Select("uuid,name,status,subnet,expired_time").Where("user_id = ?", userID).Order("id").Limit(1001).Find(&rows).Error; err != nil {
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
		result = append(result, NamedKey{ID: row.UUID, Name: row.Name, Available: (row.Status == tokenStatusEnabled || row.Status == tokenStatusExhausted) && (row.Subnet == nil || *row.Subnet == "") && (row.ExpiredTime == -1 || row.ExpiredTime > time.Now().Unix())})
	}
	return result, nil
}
