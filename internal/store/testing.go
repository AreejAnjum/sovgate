package store

import "context"

// TruncateForTests empties every table. Only the contract tests call it.
func TruncateForTests(ctx context.Context, p *Postgres) error {
	_, err := p.pool.Exec(ctx, `TRUNCATE usage_events, token_budgets, api_keys, teams`)
	return err
}
