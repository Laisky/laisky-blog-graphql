package auth

import (
	"context"
	"strings"

	"github.com/Laisky/errors/v2"
)

// VerifyFreshKey uses the existing quota-aware authority and shared admission
// budget, but neither reads nor refreshes the MCP verdict or balance caches.
// Restricted SSO login must get a current authority verdict without changing
// the existing MCP tenant or authentication policy.
func (a *Authenticator) VerifyFreshKey(ctx context.Context, key string) error {
	candidate, err := a.parseCandidate("Bearer " + key)
	if err != nil {
		return errors.WithStack(err)
	}
	if candidate.APIKey != key {
		return errors.WithStack(ErrInvalidAuthorization)
	}
	validator, ok := a.validator.(BalanceValidator)
	if !ok || a.gate == nil || !strings.HasPrefix(a.authority, "https://") {
		return errors.WithStack(ErrValidationUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, a.opts.Timeout)
	defer cancel()
	release, err := a.gate.admit(ctx, callNewKey)
	if err != nil {
		return errors.WithStack(err)
	}
	defer release()
	if _, err := validator.FetchBalance(ctx, candidate.APIKey); err != nil {
		return errors.WithStack(err)
	}
	return nil
}
