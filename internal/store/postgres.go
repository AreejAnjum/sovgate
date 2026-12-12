package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AreejAnjum/sovgate/internal/redact"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Postgres is the Store used in real deployments.
type Postgres struct {
	pool *pgxpool.Pool
}

// OpenPostgres connects, runs pending migrations and returns the store.
func OpenPostgres(ctx context.Context, url string) (*Postgres, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.MaxConns = 20
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	p := &Postgres{pool: pool}
	if err := p.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

// Close releases the connection pool.
func (p *Postgres) Close() { p.pool.Close() }

// migrationLock is an arbitrary constant for pg_advisory_lock, so that only
// one of several replicas starting at the same time runs the migrations.
const migrationLock = 7_042_026

func (p *Postgres) migrate(ctx context.Context) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrationLock) }()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}

	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		version := strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql")
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version)
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", version, err)
		}
	}
	return nil
}

// mapErr turns constraint violations into the store's errors.
func mapErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return ErrConflict
		case "23503": // foreign_key_violation
			return ErrNotFound
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

const teamColumns = `id, name, monthly_token_limit, requests_per_minute, redaction_mode, allowed_models, created_at`

func scanTeam(row pgx.Row) (Team, error) {
	var t Team
	var mode string
	err := row.Scan(&t.ID, &t.Name, &t.MonthlyTokenLimit, &t.RequestsPerMinute, &mode, &t.AllowedModels, &t.CreatedAt)
	t.RedactionMode = redact.Mode(mode)
	if len(t.AllowedModels) == 0 {
		t.AllowedModels = nil
	}
	return t, err
}

func models(m []string) []string {
	if m == nil {
		return []string{}
	}
	return m
}

// CreateTeam implements Store.
func (p *Postgres) CreateTeam(ctx context.Context, t Team) (Team, error) {
	row := p.pool.QueryRow(ctx, `
		INSERT INTO teams (id, name, monthly_token_limit, requests_per_minute, redaction_mode, allowed_models)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+teamColumns,
		t.ID, t.Name, t.MonthlyTokenLimit, t.RequestsPerMinute, string(t.RedactionMode), models(t.AllowedModels))
	t, err := scanTeam(row)
	return t, mapErr(err)
}

// GetTeam implements Store.
func (p *Postgres) GetTeam(ctx context.Context, id string) (Team, error) {
	t, err := scanTeam(p.pool.QueryRow(ctx, `SELECT `+teamColumns+` FROM teams WHERE id = $1`, id))
	return t, mapErr(err)
}

// ListTeams implements Store.
func (p *Postgres) ListTeams(ctx context.Context) ([]Team, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+teamColumns+` FROM teams ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Team
	for rows.Next() {
		t, err := scanTeam(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UpdateTeam implements Store. Name and creation time cannot change.
func (p *Postgres) UpdateTeam(ctx context.Context, t Team) (Team, error) {
	row := p.pool.QueryRow(ctx, `
		UPDATE teams
		SET monthly_token_limit = $2, requests_per_minute = $3, redaction_mode = $4, allowed_models = $5
		WHERE id = $1
		RETURNING `+teamColumns,
		t.ID, t.MonthlyTokenLimit, t.RequestsPerMinute, string(t.RedactionMode), models(t.AllowedModels))
	t, err := scanTeam(row)
	return t, mapErr(err)
}

const keyColumns = `id, team_id, name, hash, created_at, revoked_at`

func scanKey(row pgx.Row) (Key, error) {
	var k Key
	err := row.Scan(&k.ID, &k.TeamID, &k.Name, &k.Hash, &k.CreatedAt, &k.RevokedAt)
	return k, err
}

// CreateKey implements Store.
func (p *Postgres) CreateKey(ctx context.Context, k Key) (Key, error) {
	row := p.pool.QueryRow(ctx, `
		INSERT INTO api_keys (id, team_id, name, hash) VALUES ($1, $2, $3, $4)
		RETURNING `+keyColumns, k.ID, k.TeamID, k.Name, k.Hash)
	k, err := scanKey(row)
	return k, mapErr(err)
}

// GetKey implements Store.
func (p *Postgres) GetKey(ctx context.Context, id string) (Key, error) {
	k, err := scanKey(p.pool.QueryRow(ctx, `SELECT `+keyColumns+` FROM api_keys WHERE id = $1`, id))
	return k, mapErr(err)
}

// ListKeys implements Store.
func (p *Postgres) ListKeys(ctx context.Context, teamID string) ([]Key, error) {
	if _, err := p.GetTeam(ctx, teamID); err != nil {
		return nil, err
	}
	rows, err := p.pool.Query(ctx, `SELECT `+keyColumns+` FROM api_keys WHERE team_id = $1 ORDER BY created_at`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Key
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeKey implements Store. Revoking twice keeps the first timestamp.
func (p *Postgres) RevokeKey(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `UPDATE api_keys SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ReserveTokens implements Store. The limit check and the increment happen in
// one statement, so concurrent requests on different replicas cannot both
// take the last part of a budget. A row lock serialises them per team and
// month.
func (p *Postgres) ReserveTokens(ctx context.Context, teamID, period string, n, limit int64) error {
	tag, err := p.pool.Exec(ctx, `
		INSERT INTO token_budgets AS b (team_id, period, reserved)
		SELECT $1, $2, $3::bigint
		WHERE $4::bigint = 0 OR $3::bigint <= $4::bigint
		ON CONFLICT (team_id, period) DO UPDATE
		SET reserved = b.reserved + EXCLUDED.reserved
		WHERE $4::bigint = 0 OR b.used + b.reserved + EXCLUDED.reserved <= $4::bigint`,
		teamID, period, n, limit)
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrQuotaExceeded
	}
	return nil
}

// SettleTokens implements Store.
func (p *Postgres) SettleTokens(ctx context.Context, teamID, period string, reserved, actual int64) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO token_budgets AS b (team_id, period, used) VALUES ($1, $2, $4::bigint)
		ON CONFLICT (team_id, period) DO UPDATE
		SET reserved = GREATEST(b.reserved - $3::bigint, 0), used = b.used + $4::bigint`,
		teamID, period, reserved, actual)
	return mapErr(err)
}

// RecordUsage implements Store.
func (p *Postgres) RecordUsage(ctx context.Context, e UsageEvent) error {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO usage_events (request_id, team_id, key_id, model, backend, status,
			prompt_tokens, completion_tokens, estimated, redactions, latency_ms, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		e.RequestID, e.TeamID, e.KeyID, e.Model, e.Backend, e.Status,
		e.PromptTokens, e.CompletionTokens, e.Estimated, e.Redactions, e.Latency.Milliseconds(), e.CreatedAt)
	return err
}

// UsageSummary implements Store.
func (p *Postgres) UsageSummary(ctx context.Context, teamID, period string) (Summary, error) {
	start, err := time.Parse("2006-01", period)
	if err != nil {
		return Summary{}, fmt.Errorf("bad period %q: %w", period, err)
	}
	t, err := p.GetTeam(ctx, teamID)
	if err != nil {
		return Summary{}, err
	}
	s := Summary{TeamID: teamID, Period: period, Limit: t.MonthlyTokenLimit, ByModel: map[string]ModelUsage{}}

	err = p.pool.QueryRow(ctx, `SELECT used, reserved FROM token_budgets WHERE team_id = $1 AND period = $2`, teamID, period).
		Scan(&s.Used, &s.Reserved)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Summary{}, err
	}

	rows, err := p.pool.Query(ctx, `
		SELECT model, count(*), sum(prompt_tokens), sum(completion_tokens)
		FROM usage_events
		WHERE team_id = $1 AND created_at >= $2 AND created_at < $3
		GROUP BY model`, teamID, start, start.AddDate(0, 1, 0))
	if err != nil {
		return Summary{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var mu ModelUsage
		if err := rows.Scan(&model, &mu.Requests, &mu.PromptTokens, &mu.CompletionTokens); err != nil {
			return Summary{}, err
		}
		s.ByModel[model] = mu
	}
	return s, rows.Err()
}

// Ping implements Store.
func (p *Postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }
