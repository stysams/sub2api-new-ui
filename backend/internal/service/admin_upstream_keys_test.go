package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type upstreamKeyRepositoryStub struct {
	*upstreamSyncRepositoryStub
	deleted bool
}

func (s *upstreamKeyRepositoryStub) UpdateResource(_ context.Context, _ int64, name *string, enabled *bool) error {
	if name != nil {
		s.resource.Name = *name
	}
	if enabled != nil {
		s.resource.Enabled = *enabled
	}
	return nil
}

func (s *upstreamKeyRepositoryStub) DeleteResource(context.Context, int64) error {
	s.deleted = true
	return nil
}

func (s *upstreamSyncAdminStub) SetAccountSchedulable(ctx context.Context, id int64, enabled bool) (*Account, error) {
	account, err := s.GetAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	account.Schedulable = enabled
	return account, nil
}

func (s *upstreamSyncAdminStub) DeleteAccount(_ context.Context, id int64) error {
	delete(s.accounts, id)
	return nil
}

func TestAdminUpstreamKeyMaintenancePropagatesToEverySyncedAccount(t *testing.T) {
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, "")
	}
	requests := make(chan map[string]any, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/keys/42", r.URL.Path)
		assert.Equal(t, "Bearer access-token", r.Header.Get("Authorization"))
		switch r.Method {
		case http.MethodPut:
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			requests <- body
		case http.MethodDelete:
			requests <- map[string]any{"deleted": true}
		default:
			t.Errorf("unexpected upstream method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer upstream.Close()

	ctx := context.Background()
	svc, syncRepo, admin := newUpstreamSyncTestService()
	repo := &upstreamKeyRepositoryStub{upstreamSyncRepositoryStub: syncRepo}
	svc.repo = repo
	svc.cfg = &config.Config{}
	svc.cfg.Security.URLAllowlist.AllowPrivateHosts = true
	svc.cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	syncRepo.upstream.BaseURL = upstream.URL
	syncRepo.upstream.Kind = domain.UpstreamKindSub2API
	syncRepo.upstream.TokenEncrypted = "encrypted:access-token"
	repo.resource.RemoteID = "42"

	_, err := svc.SyncToAccount(ctx, 7, []int64{1, 2})
	require.NoError(t, err)
	require.Len(t, admin.accounts, 2)
	name := " new-key "
	view, err := svc.UpdateKey(ctx, 7, UpdateUpstreamKeyInput{Name: &name})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"name": "new-key"}, <-requests)
	require.Equal(t, "new-key", view.Name)
	require.Len(t, view.SyncedAccounts, 2)
	for _, account := range admin.accounts {
		require.Equal(t, "relay-new-key", account.Name)
		require.Equal(t, "remote-key", account.Credentials["api_key"])
	}

	enabled := false
	view, err = svc.UpdateKey(ctx, 7, UpdateUpstreamKeyInput{Enabled: &enabled})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"status": "inactive"}, <-requests)
	require.False(t, view.Enabled)
	for _, account := range admin.accounts {
		require.False(t, account.Schedulable)
	}
	_, err = svc.SyncToAccount(ctx, 7, []int64{1, 2})
	require.ErrorIs(t, err, ErrUpstreamResourceDisabled)
	_, err = svc.FetchModels(ctx, 7, true)
	require.ErrorIs(t, err, ErrUpstreamResourceDisabled)
	_, err = svc.ChatCompletion(ctx, 7, nil)
	require.ErrorIs(t, err, ErrUpstreamResourceDisabled)

	enabled = true
	view, err = svc.UpdateKey(ctx, 7, UpdateUpstreamKeyInput{Enabled: &enabled})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"status": "active"}, <-requests)
	require.True(t, view.Enabled)
	for _, account := range admin.accounts {
		require.True(t, account.Schedulable)
	}

	require.NoError(t, svc.DeleteKey(ctx, 7))
	require.Equal(t, map[string]any{"deleted": true}, <-requests)
	require.True(t, repo.deleted)
	require.Empty(t, admin.accounts)
}
