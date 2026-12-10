package main

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit"
	riverkit "github.com/open-rails/helpers/river"
	userintelligence "github.com/open-rails/user-intelligence"
)

// initializeDatabase applies the host fleet, ContentKit's storage/avatar
// migrations, User Intelligence's CRM/inbox migrations, and the host's account
// event cursor. OpenRails and AuthKit migrate their own schemas in New.
func initializeDatabase(ctx context.Context, cfg Config, pool *pgxpool.Pool) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := riverkit.ApplyMigrations(ctx, pool, riverkit.MigrationOptions{Schema: riverSchema(cfg)}); err != nil {
		return fmt.Errorf("host River migrations: %w", err)
	}
	if ckCfg, err := contentKitConfig(cfg); err != nil {
		return fmt.Errorf("contentkit config: %w", err)
	} else if err := contentkit.MigratePostgres(ctx, pool, ckCfg); err != nil {
		return fmt.Errorf("contentkit migrations: %w", err)
	}
	// Enable pg_trgm when permitted so User Intelligence's catalog 0003 migration
	// creates the typo-safe trigram index alongside PGroonga.
	_, _ = pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_trgm")
	if err := userintelligence.Migrate(ctx, pool, crmSchema(cfg)); err != nil {
		return fmt.Errorf("user-intelligence migrations: %w", err)
	}
	jobs := pgx.Identifier{riverSchema(cfg), "river_job"}.Sanitize()
	var running bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+jobs+" WHERE kind='onlydemo_notification_poll' AND state='running')").Scan(&running); err != nil {
		return err
	}
	if running {
		return fmt.Errorf("stop the old notification worker before upgrading")
	}
	if _, err := pool.Exec(ctx, "UPDATE "+jobs+" SET state='cancelled',finalized_at=now() WHERE kind='onlydemo_notification_poll' AND state IN ('available','pending','retryable','scheduled')"); err != nil {
		return err
	}
	table := pgx.Identifier{riverSchema(cfg), "onlydemo_auth_cursor"}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+table+" (name text PRIMARY KEY, cursor text NOT NULL DEFAULT '')"); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, "INSERT INTO "+table+" (name) VALUES ('account-deletion'), ('contentkit-catalog') ON CONFLICT DO NOTHING")
	return err
}
