package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

func (s *adminUpstreamService) UpdateKey(ctx context.Context, resourceID int64, input UpdateUpstreamKeyInput) (*UpstreamResourceView, error) {
	if (input.Name == nil) == (input.Enabled == nil) {
		return nil, infraerrors.BadRequest("INVALID_UPSTREAM_KEY_UPDATE", "provide either name or enabled")
	}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" || utf8.RuneCountInString(name) > 200 {
			return nil, infraerrors.BadRequest("INVALID_UPSTREAM_KEY_NAME", "upstream key name must contain 1 to 200 characters")
		}
		input.Name = &name
	}

	upstream, err := s.upstreamForKey(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if input.Name != nil && upstream.Kind == domain.UpstreamKindNewAPI && len(*input.Name) > 50 {
		return nil, infraerrors.BadRequest("INVALID_UPSTREAM_KEY_NAME", "New API key names must be at most 50 bytes")
	}

	var view *UpstreamResourceView
	err = s.withUpstreamKeyTransaction(ctx, upstream, resourceID, func(ctx context.Context, resource *UpstreamResource, access *UpstreamAccess, client UpstreamClient) error {
		secret, err := s.encryptor.Decrypt(resource.KeyEncrypted)
		if err != nil {
			return err
		}
		for _, link := range resource.SyncedAccounts {
			if input.Name != nil {
				name := upstreamSyncAccountName(upstream.Name, *input.Name)
				_, err = s.admin.UpdateAccount(ctx, link.AccountID, &UpdateAccountInput{Name: name})
			} else {
				_, err = s.admin.SetAccountSchedulable(ctx, link.AccountID, *input.Enabled)
			}
			if err != nil && !errors.Is(err, ErrAccountNotFound) {
				return fmt.Errorf("update synchronized account %d: %w", link.AccountID, err)
			}
		}
		if err := s.repo.UpdateResource(ctx, resourceID, input.Name, input.Enabled); err != nil {
			return err
		}
		updated, err := s.repo.GetResource(ctx, resourceID)
		if err != nil {
			return err
		}
		view = &UpstreamResourceView{UpstreamResource: *updated, KeyMasked: maskSecret(secret)}
		if input.Name != nil {
			return client.RenameKey(ctx, access, resource.RemoteID, *input.Name)
		}
		return client.SetKeyEnabled(ctx, access, resource.RemoteID, *input.Enabled)
	})
	if err != nil {
		return nil, err
	}
	return view, nil
}

func (s *adminUpstreamService) DeleteKey(ctx context.Context, resourceID int64) error {
	upstream, err := s.upstreamForKey(ctx, resourceID)
	if err != nil {
		return err
	}
	return s.withUpstreamKeyTransaction(ctx, upstream, resourceID, func(ctx context.Context, resource *UpstreamResource, access *UpstreamAccess, client UpstreamClient) error {
		for _, link := range resource.SyncedAccounts {
			if err := s.admin.DeleteAccount(ctx, link.AccountID); err != nil && !errors.Is(err, ErrAccountNotFound) {
				return fmt.Errorf("delete synchronized account %d: %w", link.AccountID, err)
			}
		}
		if err := s.repo.DeleteResource(ctx, resourceID); err != nil {
			return err
		}
		return client.DeleteKey(ctx, access, resource.RemoteID)
	})
}

func (s *adminUpstreamService) upstreamForKey(ctx context.Context, resourceID int64) (*Upstream, error) {
	resource, err := s.repo.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	return s.repo.GetByID(ctx, resource.UpstreamID)
}

func (s *adminUpstreamService) withUpstreamKeyTransaction(ctx context.Context, upstream *Upstream, resourceID int64, run func(context.Context, *UpstreamResource, *UpstreamAccess, UpstreamClient) error) error {
	// A rotated refresh token must survive a failed key operation.
	return s.withUpstreamAccess(ctx, upstream, func(access *UpstreamAccess, client UpstreamClient) error {
		return s.repo.WithResourceTransaction(ctx, resourceID, func(ctx context.Context, resource *UpstreamResource) error {
			return run(ctx, resource, access, client)
		})
	})
}
