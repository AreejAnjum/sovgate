package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/AreejAnjum/sovgate/internal/store"
	"github.com/AreejAnjum/sovgate/internal/store/storetest"
)

// Runs only when SOVGATE_TEST_DATABASE_URL points at a database that may be
// wiped, for example the one from `docker compose up postgres` or the CI
// service container.
func TestPostgresStore(t *testing.T) {
	url := os.Getenv("SOVGATE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SOVGATE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pg, err := store.OpenPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)

	// Opening twice must be safe: the second run finds every migration done.
	again, err := store.OpenPostgres(ctx, url)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	again.Close()

	storetest.Run(t, func(t *testing.T) store.Store {
		if err := store.TruncateForTests(ctx, pg); err != nil {
			t.Fatal(err)
		}
		return pg
	})
}
