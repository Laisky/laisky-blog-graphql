package oneapi

import (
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
	second := oneAPIToken{UUID: uuid.NewString(), UserID: owner.ID, UserUUID: &owner.UUID, Key: "local-second-key-fixture", Name: "Second", Status: tokenStatusExhausted, ExpiredTime: -1}
	require.NoError(t, db.Create(&second).Error)
	for _, key := range []oneAPIToken{token, second} {
		proof, err := repo.ResolveKeyIdentity(t.Context(), key.UUID, owner.UUID, "")
		require.NoError(t, err)
		require.Equal(t, legacyUID, proof.UID)
		current, err := repo.ResolveKeyIdentity(t.Context(), key.UUID, "", legacyUID)
		require.NoError(t, err)
		require.Equal(t, proof, current)
		_, err = repo.ResolveKeyIdentity(t.Context(), key.UUID, "", other.UID)
		require.Error(t, err)
	}
	keys, err := repo.ListNamedKeys(t.Context(), owner.ID)
	require.NoError(t, err)
	require.Len(t, keys, 2)
	require.Equal(t, second.UUID, keys[1].ID)
	require.True(t, keys[1].Available)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Update("status", 2).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, "", legacyUID)
	require.Error(t, err)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, owner.UUID, "")
	require.Error(t, err)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Updates(map[string]any{"status": tokenStatusEnabled, "expired_time": time.Now().Add(-time.Minute).Unix()}).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, "", legacyUID)
	require.Error(t, err)
	require.NoError(t, db.Model(&oneAPIToken{}).Where("id = ?", second.ID).Updates(map[string]any{"expired_time": -1, "subnet": "127.0.0.1"}).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), second.UUID, "", legacyUID)
	require.Error(t, err)
	require.NoError(t, db.Model(&User{}).Where("id = ?", owner.ID).Update("status", StatusDisabled).Error)
	_, err = repo.ResolveKeyIdentity(t.Context(), token.UUID, "", legacyUID)
	require.Error(t, err)
}
