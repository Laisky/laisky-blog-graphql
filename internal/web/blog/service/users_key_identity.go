package service

import (
	"context"

	"github.com/Laisky/errors/v2"

	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
)

// ResolveKeyIdentity delegates restricted sessions only to the authoritative
// OneAPI-backed identity repository; legacy Mongo SSO cannot authorize them.
func (s *Blog) ResolveKeyIdentity(ctx context.Context, tokenID, expectedUID string) (blogoneapi.KeyIdentity, error) {
	if s == nil || s.oneapi == nil {
		return blogoneapi.KeyIdentity{}, errors.New("key identity unavailable")
	}
	identity, err := s.oneapi.ResolveKeyIdentity(ctx, tokenID, expectedUID)
	return identity, errors.WithStack(err)
}

// ResolvePresentedKey maps a previously verified credential to the canonical
// SSO identity using the existing authoritative OneAPI-backed repository.
func (s *Blog) ResolvePresentedKey(ctx context.Context, key string) (blogoneapi.KeyIdentity, error) {
	if s == nil || s.oneapi == nil {
		return blogoneapi.KeyIdentity{}, errors.WithStack(blogoneapi.ErrKeyIdentityUnavailable)
	}
	identity, err := s.oneapi.ResolvePresentedKey(ctx, key)
	return identity, errors.WithStack(err)
}

// ListNamedKeys lists metadata for a user authenticated with ordinary SSO.
func (s *Blog) ListNamedKeys(ctx context.Context, userID int) ([]blogoneapi.NamedKey, error) {
	if s == nil || s.oneapi == nil {
		return nil, errors.New("key identity unavailable")
	}
	keys, err := s.oneapi.ListNamedKeys(ctx, userID)
	return keys, errors.WithStack(err)
}
