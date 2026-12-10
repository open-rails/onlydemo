package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	riverkit "github.com/open-rails/helpers/river"
	"github.com/riverqueue/river"
)

// Compose host contributors (AuthKit + account events + catalog sync) before
// constructing the host-owned River client. OpenRails and ContentKit each run
// their own River queues in their respective *_river schemas.
func newJobs(ctx context.Context, pool *pgxpool.Pool, cfg Config, srv *server) (*river.Client[pgx.Tx], error) {
	contributions := []riverkit.Contribution{
		srv.auth.client.RiverJobs(),
		accountEvents(srv.auth, pool, cfg),
		catalogSync(srv),
	}
	return riverkit.New(ctx, pool, &river.Config{Schema: riverSchema(cfg)}, contributions...)
}

func stopJobs(ctx context.Context, client *river.Client[pgx.Tx]) error {
	if err := client.Stop(ctx); err != nil {
		// A graceful-stop deadline does not mean workers have stopped. Cancel
		// and join them before closing service and database resources.
		return fmt.Errorf("stop application jobs: %w", errors.Join(err, client.StopAndCancel(context.Background())))
	}
	return nil
}
