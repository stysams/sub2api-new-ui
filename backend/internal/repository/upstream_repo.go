package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type upstreamRepository struct {
	db     *sql.DB
	client *dbent.Client
}

func NewUpstreamRepository(client *dbent.Client, db *sql.DB) service.UpstreamRepository {
	return &upstreamRepository{db: db, client: client}
}

func (r *upstreamRepository) sql(ctx context.Context) sqlExecutor {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return r.db
}

func (r *upstreamRepository) withTransaction(ctx context.Context, run func(context.Context) error) error {
	if dbent.TxFromContext(ctx) != nil {
		return run(ctx)
	}
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(dbent.NewTxContext(ctx, tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *upstreamRepository) List(ctx context.Context) ([]*service.Upstream, error) {
	rows, err := r.db.QueryContext(ctx, upstreamSelect+" WHERE deleted_at IS NULL ORDER BY sort_code, id")
	if err != nil {
		return nil, fmt.Errorf("list upstreams: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []*service.Upstream
	for rows.Next() {
		item, err := scanUpstream(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (r *upstreamRepository) GetByID(ctx context.Context, id int64) (*service.Upstream, error) {
	item, err := queryUpstreamRow(ctx, r.sql(ctx), scanUpstream, upstreamSelect+" WHERE id = $1 AND deleted_at IS NULL", id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrUpstreamNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get upstream: %w", err)
	}
	return item, nil
}

func (r *upstreamRepository) Create(ctx context.Context, u *service.Upstream) error {
	return r.db.QueryRowContext(ctx, `INSERT INTO upstreams
			(name, sort_code, kind, base_url, token_encrypted, refresh_token_encrypted, password_encrypted, token_expires_at, login_identifier, remote_user_id, balance_snapshot, group_snapshot, notes, enabled, created_by)
			VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,$8,NULLIF($9,''),NULLIF($10,''),$11,$12,NULLIF($13,''),$14,$15) RETURNING id, created_at, updated_at`,
		u.Name, u.SortCode, u.Kind, u.BaseURL, u.TokenEncrypted, u.RefreshTokenEncrypted, u.PasswordEncrypted, u.TokenExpiresAt, u.LoginIdentifier,
		u.RemoteUserID, jsonValue(u.BalanceSnapshot), jsonValue(u.GroupSnapshot), u.Notes, u.Enabled, u.CreatedBy).Scan(&u.ID, &u.CreatedAt, &u.UpdatedAt)
}

func (r *upstreamRepository) Update(ctx context.Context, u *service.Upstream) error {
	result, err := r.sql(ctx).ExecContext(ctx, `UPDATE upstreams SET name=$1, sort_code=$2, kind=$3, base_url=$4, token_encrypted=$5,
			refresh_token_encrypted=NULLIF($6,''), password_encrypted=$7, token_expires_at=$8, login_identifier=NULLIF($9,''), remote_user_id=NULLIF($10,''), notes=NULLIF($11,''), enabled=$12, updated_at=NOW()
			WHERE id=$13 AND deleted_at IS NULL`, u.Name, u.SortCode, u.Kind, u.BaseURL, u.TokenEncrypted, u.RefreshTokenEncrypted, u.PasswordEncrypted, u.TokenExpiresAt, u.LoginIdentifier, u.RemoteUserID, u.Notes, u.Enabled, u.ID)
	if err != nil {
		return fmt.Errorf("update upstream: %w", err)
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return service.ErrUpstreamNotFound
	}
	return nil
}

func (r *upstreamRepository) Delete(ctx context.Context, id int64) error {
	result, err := r.db.ExecContext(ctx, `UPDATE upstreams SET deleted_at=NOW(), updated_at=NOW() WHERE id=$1 AND deleted_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("delete upstream: %w", err)
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return service.ErrUpstreamNotFound
	}
	_, _ = r.db.ExecContext(ctx, `UPDATE upstream_resources SET deleted_at=NOW(), updated_at=NOW() WHERE upstream_id=$1 AND deleted_at IS NULL`, id)
	return nil
}

func (r *upstreamRepository) ListResources(ctx context.Context, upstreamID int64) ([]*service.UpstreamResource, error) {
	rows, err := r.db.QueryContext(ctx, resourceSelect+" WHERE upstream_id=$1 AND deleted_at IS NULL ORDER BY id DESC", upstreamID)
	if err != nil {
		return nil, fmt.Errorf("list upstream resources: %w", err)
	}
	var result []*service.UpstreamResource
	ids := make([]int64, 0)
	for rows.Next() {
		item, err := scanResource(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		result = append(result, item)
		ids = append(ids, item.ID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	links, err := r.loadResourceAccounts(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, item := range result {
		item.SyncedAccounts = links[item.ID]
		if item.SyncedAccounts == nil {
			item.SyncedAccounts = []service.UpstreamSyncedAccount{}
		}
	}
	return result, nil
}

func (r *upstreamRepository) GetResource(ctx context.Context, id int64) (*service.UpstreamResource, error) {
	return r.getResource(ctx, id, false)
}

func (r *upstreamRepository) WithResourceTransaction(ctx context.Context, id int64, run func(context.Context, *service.UpstreamResource) error) error {
	return r.withTransaction(ctx, func(txCtx context.Context) error {
		resource, err := r.getResource(txCtx, id, true)
		if err != nil {
			return err
		}
		// The admin account update reads the current values before writing them back.
		if err := r.lockResourceAccounts(txCtx, resource.SyncedAccounts); err != nil {
			return err
		}
		return run(txCtx, resource)
	})
}

func (r *upstreamRepository) lockResourceAccounts(ctx context.Context, accounts []service.UpstreamSyncedAccount) error {
	if len(accounts) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(accounts))
	for _, account := range accounts {
		ids = append(ids, account.AccountID)
	}
	rows, err := r.sql(ctx).QueryContext(ctx, `SELECT id FROM accounts
		WHERE id = ANY($1) AND deleted_at IS NULL ORDER BY id FOR UPDATE`, pq.Array(ids))
	if err != nil {
		return fmt.Errorf("lock synchronized accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
	}
	return rows.Err()
}

func (r *upstreamRepository) getResource(ctx context.Context, id int64, lock bool) (*service.UpstreamResource, error) {
	query := resourceSelect + " WHERE id=$1 AND deleted_at IS NULL"
	if lock {
		query += " FOR UPDATE"
	}
	item, err := queryUpstreamRow(ctx, r.sql(ctx), scanResource, query, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrUpstreamResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get upstream resource: %w", err)
	}
	links, err := r.loadResourceAccounts(ctx, []int64{id})
	if err != nil {
		return nil, err
	}
	item.SyncedAccounts = links[id]
	if item.SyncedAccounts == nil {
		item.SyncedAccounts = []service.UpstreamSyncedAccount{}
	}
	return item, nil
}

func (r *upstreamRepository) loadResourceAccounts(ctx context.Context, resourceIDs []int64) (map[int64][]service.UpstreamSyncedAccount, error) {
	result := make(map[int64][]service.UpstreamSyncedAccount, len(resourceIDs))
	if len(resourceIDs) == 0 {
		return result, nil
	}
	rows, err := r.sql(ctx).QueryContext(ctx, `SELECT resource_id, platform, account_id, rate_multiplier, synced_at
		FROM upstream_resource_accounts WHERE resource_id = ANY($1)
		UNION ALL
		SELECT r.id, a.platform, a.id, COALESCE(r.synced_rate_multiplier, 1), COALESCE(r.synced_at, r.updated_at)
		FROM upstream_resources r JOIN accounts a ON a.id = r.synced_account_id AND a.deleted_at IS NULL
		WHERE r.id = ANY($1) AND NOT EXISTS (
			SELECT 1 FROM upstream_resource_accounts linked
			WHERE (linked.resource_id = r.id AND linked.platform = a.platform) OR linked.account_id = a.id
		)
		ORDER BY platform`, pq.Array(resourceIDs))
	if err != nil {
		return nil, fmt.Errorf("load upstream resource accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var resourceID int64
		var account service.UpstreamSyncedAccount
		if err := rows.Scan(&resourceID, &account.Platform, &account.AccountID, &account.RateMultiplier, &account.SyncedAt); err != nil {
			return nil, err
		}
		result[resourceID] = append(result[resourceID], account)
	}
	return result, rows.Err()
}

func (r *upstreamRepository) CreateResource(ctx context.Context, item *service.UpstreamResource) error {
	return r.db.QueryRowContext(ctx, `INSERT INTO upstream_resources (upstream_id, resource_type, remote_id, name, group_name, key_encrypted, models_snapshot, enabled)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,$7,$8)
		ON CONFLICT (upstream_id, resource_type, remote_id) DO UPDATE SET name=EXCLUDED.name, group_name=EXCLUDED.group_name, key_encrypted=EXCLUDED.key_encrypted, enabled=EXCLUDED.enabled, deleted_at=NULL, updated_at=NOW()
		RETURNING id, created_at, updated_at`, item.UpstreamID, item.ResourceType, item.RemoteID, item.Name, item.GroupName, item.KeyEncrypted, jsonValue(item.ModelsSnapshot), item.Enabled).Scan(&item.ID, &item.CreatedAt, &item.UpdatedAt)
}

func (r *upstreamRepository) UpdateResource(ctx context.Context, id int64, name *string, enabled *bool) error {
	result, err := r.sql(ctx).ExecContext(ctx, `UPDATE upstream_resources
		SET name=COALESCE($2, name), enabled=COALESCE($3, enabled), updated_at=NOW()
		WHERE id=$1 AND deleted_at IS NULL`, id, name, enabled)
	return upstreamResourceWriteResult(result, err)
}

func (r *upstreamRepository) DeleteResource(ctx context.Context, id int64) error {
	return r.withTransaction(ctx, func(txCtx context.Context) error {
		exec := r.sql(txCtx)
		result, err := exec.ExecContext(txCtx, `UPDATE upstream_resources
			SET enabled=FALSE, deleted_at=NOW(), updated_at=NOW(),
				synced_account_id=NULL, synced_rate_multiplier=NULL, synced_at=NULL
			WHERE id=$1 AND deleted_at IS NULL`, id)
		if err := upstreamResourceWriteResult(result, err); err != nil {
			return err
		}
		_, err = exec.ExecContext(txCtx, "DELETE FROM upstream_resource_accounts WHERE resource_id=$1", id)
		return err
	})
}

func upstreamResourceWriteResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return service.ErrUpstreamResourceNotFound
	}
	return err
}

func (r *upstreamRepository) SaveGroups(ctx context.Context, id int64, snapshot domain.UpstreamGroupSnapshot, checkedAt time.Time) error {
	_, err := r.sql(ctx).ExecContext(ctx, `UPDATE upstreams SET group_snapshot=$1, last_checked_at=$2, last_error=NULL, updated_at=NOW() WHERE id=$3 AND deleted_at IS NULL`, jsonValue(snapshot), checkedAt, id)
	return err
}

func (r *upstreamRepository) SaveBalance(ctx context.Context, id int64, snapshot domain.UpstreamBalanceSnapshot, checkedAt time.Time, probeErr error) error {
	var message any
	if probeErr != nil {
		message = probeErr.Error()
	}
	_, err := r.sql(ctx).ExecContext(ctx, `UPDATE upstreams SET balance_snapshot=$1, last_checked_at=$2, last_error=$3, updated_at=NOW() WHERE id=$4 AND deleted_at IS NULL`, jsonValue(snapshot), checkedAt, message, id)
	return err
}

func (r *upstreamRepository) SaveModels(ctx context.Context, id int64, models []string, fetchedAt time.Time) error {
	_, err := r.db.ExecContext(ctx, `UPDATE upstream_resources SET models_snapshot=$1, models_fetched_at=$2, updated_at=NOW() WHERE id=$3 AND deleted_at IS NULL`, jsonValue(models), fetchedAt, id)
	return err
}

func (r *upstreamRepository) UpdateResourceKey(ctx context.Context, id int64, keyEncrypted string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE upstream_resources SET key_encrypted=$1, updated_at=NOW() WHERE id=$2 AND deleted_at IS NULL`, keyEncrypted, id)
	return err
}

func (r *upstreamRepository) MarkResourceSynced(ctx context.Context, resourceID int64, platform string, accountID int64, rate float64, syncedAt time.Time) error {
	return r.withTransaction(ctx, func(txCtx context.Context) error {
		exec := r.sql(txCtx)
		updated, err := exec.ExecContext(txCtx, `UPDATE upstream_resources SET
			synced_rate_multiplier=CASE WHEN synced_account_id IS NULL OR synced_account_id=$1 THEN $2 ELSE synced_rate_multiplier END,
			synced_at=CASE WHEN synced_account_id IS NULL OR synced_account_id=$1 THEN $3 ELSE synced_at END,
			synced_account_id=COALESCE(synced_account_id,$1), updated_at=NOW()
			WHERE id=$4 AND deleted_at IS NULL`, accountID, rate, syncedAt, resourceID)
		if err := upstreamResourceWriteResult(updated, err); err != nil {
			return err
		}
		_, err = exec.ExecContext(txCtx, `INSERT INTO upstream_resource_accounts (resource_id, platform, account_id, rate_multiplier, synced_at)
			VALUES ($1,$2,$3,$4,$5) ON CONFLICT (resource_id, platform) DO UPDATE SET
			account_id=EXCLUDED.account_id, rate_multiplier=EXCLUDED.rate_multiplier, synced_at=EXCLUDED.synced_at`,
			resourceID, platform, accountID, rate, syncedAt)
		return err
	})
}

func (r *upstreamRepository) ListPaginated(ctx context.Context, page, pageSize int, search string) ([]*service.Upstream, int64, error) {
	whereClause := "WHERE deleted_at IS NULL"
	args := []any{}
	argIdx := 1

	if search != "" {
		whereClause += fmt.Sprintf(" AND (name ILIKE $%d OR base_url ILIKE $%d)", argIdx, argIdx)
		args = append(args, "%"+search+"%")
		argIdx++
	}

	var total int64
	countQuery := "SELECT COUNT(*) FROM upstreams " + whereClause
	if err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("upstream.listPaginated count: %w", err)
	}

	offset := (page - 1) * pageSize
	selectQuery := fmt.Sprintf("%s %s ORDER BY sort_code, id LIMIT $%d OFFSET $%d",
		upstreamListSelect, whereClause, argIdx, argIdx+1)
	selectArgs := append(args, pageSize, offset)

	rows, err := r.db.QueryContext(ctx, selectQuery, selectArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("upstream.listPaginated: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*service.Upstream
	for rows.Next() {
		item, err := scanUpstreamList(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, item)
	}
	return out, total, rows.Err()
}

func (r *upstreamRepository) CountResources(ctx context.Context) (map[int64]int, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT upstream_id, COUNT(*) FROM upstream_resources WHERE deleted_at IS NULL GROUP BY upstream_id`)
	if err != nil {
		return nil, fmt.Errorf("upstream.countResources: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[int64]int)
	for rows.Next() {
		var uid int64
		var cnt int
		if err := rows.Scan(&uid, &cnt); err != nil {
			return nil, err
		}
		result[uid] = cnt
	}
	return result, rows.Err()
}

const upstreamSelect = `SELECT id,name,sort_code,kind,base_url,token_encrypted,COALESCE(refresh_token_encrypted,''),COALESCE(password_encrypted,''),token_expires_at,COALESCE(login_identifier,''),COALESCE(remote_user_id,''),balance_snapshot,group_snapshot,COALESCE(notes,''),enabled,last_checked_at,COALESCE(last_error,''),created_by,created_at,updated_at FROM upstreams`
const upstreamListSelect = `SELECT id,name,sort_code,kind,base_url,token_encrypted,token_expires_at,COALESCE(login_identifier,''),COALESCE(remote_user_id,''),balance_snapshot,COALESCE(notes,''),enabled,last_checked_at,COALESCE(last_error,''),created_by,created_at,updated_at FROM upstreams`
const resourceSelect = `SELECT id,upstream_id,resource_type,remote_id,COALESCE(name,''),COALESCE(group_name,''),key_encrypted,models_snapshot,models_fetched_at,synced_account_id,synced_rate_multiplier,synced_at,enabled,created_at,updated_at FROM upstream_resources`

type scanner interface{ Scan(...any) error }

func queryUpstreamRow[T any](ctx context.Context, exec sqlExecutor, scan func(scanner) (*T, error), query string, args ...any) (*T, error) {
	rows, err := exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	return scan(rows)
}

func scanUpstream(s scanner) (*service.Upstream, error) {
	var item service.Upstream
	var balance, groups []byte
	var refresh, password, login, remoteUserID, notes, lastError string
	if err := s.Scan(&item.ID, &item.Name, &item.SortCode, &item.Kind, &item.BaseURL, &item.TokenEncrypted, &refresh, &password, &item.TokenExpiresAt, &login, &remoteUserID, &balance, &groups, &notes, &item.Enabled, &item.LastCheckedAt, &lastError, &item.CreatedBy, &item.CreatedAt, &item.UpdatedAt); err != nil {
		return nil, err
	}
	item.RefreshTokenEncrypted, item.PasswordEncrypted, item.LoginIdentifier, item.RemoteUserID, item.Notes, item.LastError = refresh, password, login, remoteUserID, notes, lastError
	if err := json.Unmarshal(balance, &item.BalanceSnapshot); err != nil {
		return nil, fmt.Errorf("decode upstream balance snapshot: %w", err)
	}
	if err := json.Unmarshal(groups, &item.GroupSnapshot); err != nil {
		return nil, fmt.Errorf("decode upstream group snapshot: %w", err)
	}
	return &item, nil
}

func scanUpstreamList(s scanner) (*service.Upstream, error) {
	var item service.Upstream
	var balance []byte
	var login, remoteUserID, notes, lastError string
	if err := s.Scan(&item.ID, &item.Name, &item.SortCode, &item.Kind, &item.BaseURL, &item.TokenEncrypted, &item.TokenExpiresAt, &login, &remoteUserID, &balance, &notes, &item.Enabled, &item.LastCheckedAt, &lastError, &item.CreatedBy, &item.CreatedAt, &item.UpdatedAt); err != nil {
		return nil, err
	}
	item.LoginIdentifier, item.RemoteUserID, item.Notes, item.LastError = login, remoteUserID, notes, lastError
	if err := json.Unmarshal(balance, &item.BalanceSnapshot); err != nil {
		return nil, fmt.Errorf("decode upstream balance snapshot: %w", err)
	}
	return &item, nil
}

func scanResource(s scanner) (*service.UpstreamResource, error) {
	var item service.UpstreamResource
	var group string
	var models []byte
	if err := s.Scan(&item.ID, &item.UpstreamID, &item.ResourceType, &item.RemoteID, &item.Name, &group, &item.KeyEncrypted, &models, &item.ModelsFetchedAt, &item.SyncedAccountID, &item.SyncedRateMultiplier, &item.SyncedAt, &item.Enabled, &item.CreatedAt, &item.UpdatedAt); err != nil {
		return nil, err
	}
	item.GroupName = group
	if err := json.Unmarshal(models, &item.ModelsSnapshot); err != nil {
		return nil, fmt.Errorf("decode upstream models snapshot: %w", err)
	}
	return &item, nil
}
func jsonValue(value any) []byte { data, _ := json.Marshal(value); return data }
