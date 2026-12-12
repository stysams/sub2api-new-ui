//go:build integration

package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUpstreamResourceTransaction(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	upstreams := NewUpstreamRepository(client, integrationDB)
	accounts := NewAccountRepository(client, integrationDB, nil)
	upstream := &service.Upstream{Name: t.Name(), Kind: domain.UpstreamKindSub2API, BaseURL: "https://example.test", Enabled: true}
	require.NoError(t, upstreams.Create(ctx, upstream))
	upstream.TokenEncrypted = "encrypted-token"
	require.NoError(t, upstreams.Update(ctx, upstream))
	savedUpstream, err := upstreams.GetByID(ctx, upstream.ID)
	require.NoError(t, err)
	require.Equal(t, upstream.TokenEncrypted, savedUpstream.TokenEncrypted)
	require.Empty(t, savedUpstream.PasswordEncrypted)
	resource := &service.UpstreamResource{
		UpstreamID: upstream.ID, ResourceType: domain.UpstreamResourceTypeKey,
		RemoteID: "1", Name: "original", ModelsSnapshot: []string{}, Enabled: true,
	}
	require.NoError(t, upstreams.CreateResource(ctx, resource))
	legacy := mustCreateAccount(t, client, &service.Account{
		Name: "legacy", Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
	})
	_, err = integrationDB.ExecContext(ctx, "UPDATE upstream_resources SET synced_account_id=$1 WHERE id=$2", legacy.ID, resource.ID)
	require.NoError(t, err)
	group := mustCreateGroup(t, client, &service.Group{Name: t.Name(), Platform: service.PlatformOpenAI})

	aborted := errors.New("upstream request failed")
	account := &service.Account{
		Name: "created during synchronization", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true,
	}
	newName := "renamed"
	disabled := false
	require.ErrorIs(t, upstreams.WithResourceTransaction(ctx, resource.ID, func(txCtx context.Context, item *service.UpstreamResource) error {
		require.Len(t, item.SyncedAccounts, 1)
		require.Equal(t, legacy.ID, item.SyncedAccounts[0].AccountID)
		require.NoError(t, accounts.Create(txCtx, account))
		require.NoError(t, accounts.BindGroups(txCtx, account.ID, []int64{group.ID}))
		linkedAccount, err := accounts.GetByID(txCtx, account.ID)
		require.NoError(t, err)
		require.Equal(t, []int64{group.ID}, linkedAccount.GroupIDs)
		require.NoError(t, upstreams.MarkResourceSynced(txCtx, resource.ID, account.Platform, account.ID, 1, time.Now()))
		require.NoError(t, upstreams.UpdateResource(txCtx, resource.ID, &newName, &disabled))
		modified, err := upstreams.GetResource(txCtx, resource.ID)
		require.NoError(t, err)
		require.Len(t, modified.SyncedAccounts, 2)
		require.Equal(t, newName, modified.Name)
		require.False(t, modified.Enabled)
		return aborted
	}), aborted)
	_, err = accounts.GetByID(ctx, account.ID)
	require.ErrorIs(t, err, service.ErrAccountNotFound)
	unchanged, err := upstreams.GetResource(ctx, resource.ID)
	require.NoError(t, err)
	require.Equal(t, resource.Name, unchanged.Name)
	require.True(t, unchanged.Enabled)
	require.Len(t, unchanged.SyncedAccounts, 1)

	require.NoError(t, upstreams.WithResourceTransaction(ctx, resource.ID, func(txCtx context.Context, item *service.UpstreamResource) error {
		require.NoError(t, accounts.Delete(txCtx, legacy.ID))
		return upstreams.DeleteResource(txCtx, item.ID)
	}))
	_, err = upstreams.GetResource(ctx, resource.ID)
	require.ErrorIs(t, err, service.ErrUpstreamResourceNotFound)
	_, err = accounts.GetByID(ctx, legacy.ID)
	require.ErrorIs(t, err, service.ErrAccountNotFound)
	var enabled, deleted, unlinked bool
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT enabled, deleted_at IS NOT NULL,
		synced_account_id IS NULL AND NOT EXISTS (SELECT 1 FROM upstream_resource_accounts WHERE resource_id=$1)
		FROM upstream_resources WHERE id=$1`, resource.ID).Scan(&enabled, &deleted, &unlinked))
	require.False(t, enabled)
	require.True(t, deleted)
	require.True(t, unlinked)
}
