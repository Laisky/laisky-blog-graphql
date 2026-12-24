package cmd

import (
	"github.com/Laisky/errors/v2"

	"github.com/Laisky/laisky-blog-graphql/library/db/arweave"
)

// configuredArdrive preserves the file-based wallet contract unless an
// explicit inline credential is supplied. An invalid inline credential must
// never silently use a different wallet.
func configuredArdrive(get configGetter, getString func(string) string) (*arweave.Ardrive, error) {
	if raw := get("settings.arweave.wallet_json"); raw != nil {
		walletJSON, ok := raw.(string)
		if !ok || walletJSON == "" {
			return nil, errors.New("settings.arweave.wallet_json must be a non-empty raw JSON string")
		}
		return arweave.NewArdriveFromJSON([]byte(walletJSON))
	}
	return arweave.NewArdrive(getString("settings.arweave.wallet_file"), getString("settings.arweave.folder_id")), nil
}
