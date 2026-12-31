package oneapi

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestKeyIdentityUsesLegacySSOLinkAndFreshOwner(t *testing.T) {
	repo, db := newTestRepo(t)
	u, err := repo.CreateUser(t.Context(), "key-owner@example.test", "correct-horse", "Owner")
	require.NoError(t, err)
	other, err := repo.CreateUser(t.Context(), "other-owner@example.test", "correct-horse", "Other")
	require.NoError(t, err)
	var owner User
	require.NoError(t, db.First(&owner, "id = ?", u.OneAPIID).Error)
	legacyUID := uuid.NewString()
	require.NoError(t, db.Model(&SSOUserLink{}).Where("oneapi_user_id = ?", owner.ID).Update("sso_uid", legacyUID).Error)
	var token oneAPIToken
	require.NoError(t, db.First(&token, "user_id = ?", owner.ID).Error)
	second := oneAPIToken{UUID: uuid.NewString(), UserID: owner.ID, UserUUID: &owner.UUID, Key: strings.Repeat("a", 48), Name: "Second", Status: tokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1}
	require.NoError(t, db.Create(&second).Error)
	for _, key := range []oneAPIToken{token, second} {
		proof, err := repo.ResolvePresentedKey(t.Context(), "sk-"+key.Key)
		require.NoError(t, err)
		require.Equal(t, legacyUID, proof.UID)
		require.Equal(t, safeKeyName(key.Name), proof.Name)
		current, err := repo.ResolveKeyIdentity(t.Context(), key.UUID, legacyUID)
		require.NoError(t, err)
		require.Equal(t, proof, current)
		_, err = repo.ResolveKeyIdentity(t.Context(), key.UUID, other.UID)
		require.Error(t, err)
	}
	var otherToken oneAPIToken
	require.NoError(t, db.First(&otherToken, "user_id = ?", other.OneAPIID).Error)
	otherProof, err := repo.ResolvePresentedKey(t.Context(), otherToken.Key)
	require.NoError(t, err)
	require.Equal(t, other.UID, otherProof.UID)
	require.NotEqual(t, legacyUID, otherProof.UID)
	_, err = repo.ResolvePresentedKey(t.Context(), strings.Repeat("Z", 48))
	require.ErrorIs(t, err, ErrKeyIdentityDenied)
	keys, err := repo.ListNamedKeys(t.Context(), owner.ID)
	require.NoError(t, err)
	require.Len(t, keys, 2)
	require.Equal(t, second.UUID, keys[1].ID)
	require.True(t, keys[1].Available)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Update("name", "Renamed display").Error)
	current, err := repo.ResolveKeyIdentity(t.Context(), second.UUID, legacyUID)
	require.NoError(t, err)
	require.Equal(t, "Renamed display", current.Name)
	require.Empty(t, safeKeyName("sk-"+strings.Repeat("a", 48)))
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Update("remain_quota", 0).Error)
	_, err = repo.ResolvePresentedKey(t.Context(), second.Key)
	require.ErrorIs(t, err, ErrKeyIdentityDenied)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, legacyUID)
	require.ErrorIs(t, err, ErrKeyIdentityDenied)
	keys, err = repo.ListNamedKeys(t.Context(), owner.ID)
	require.NoError(t, err)
	require.False(t, keys[1].Available)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Update("remain_quota", 1).Error)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Update("status", 2).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, legacyUID)
	require.Error(t, err)
	_, err = repo.ResolvePresentedKey(t.Context(), second.Key)
	require.Error(t, err)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Updates(map[string]any{"status": tokenStatusEnabled, "expired_time": time.Now().Add(-time.Minute).Unix()}).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, legacyUID)
	require.Error(t, err)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Updates(map[string]any{"expired_time": -1, "subnet": "127.0.0.1"}).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, legacyUID)
	require.Error(t, err)
	require.NoError(t, db.Model(&User{}).Where("id = ?", owner.ID).Update("status", StatusDisabled).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), token.UUID, legacyUID)
	require.Error(t, err)
}
