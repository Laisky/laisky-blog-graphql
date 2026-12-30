package ssoredirect

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAPIKeyLoginClientOptIn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		key    any
		legacy string
		valid  bool
	}{
		{"enabled", true, "deny", true}, {"disabled", false, "allow", true},
		{"reject legacy bearer", true, "allow", false}, {"reject nonboolean", "true", "deny", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := Parse("allow", map[string]any{"metube": map[string]any{
				"redirect_uris":         []any{"https://yt.laisky.com/auth/sso/callback"},
				"legacy_token_redirect": tc.legacy, "api_key_login": tc.key,
			}})
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			c, ok := policy.Client("metube")
			require.True(t, ok)
			require.Equal(t, tc.key, c.APIKeyLogin)
			raw, err := json.Marshal(c)
			require.NoError(t, err)
			if c.APIKeyLogin {
				require.Contains(t, string(raw), `"api_key_login":true`)
			} else {
				require.NotContains(t, string(raw), "api_key_login")
			}
		})
	}
}
