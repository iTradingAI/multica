package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRetiredIndexRollbackRetriesAfterInterruptedBuild(t *testing.T) {
	for _, tc := range []struct {
		name, version, table, column, index string
	}{
		{"task_usage", "876_drop_redundant_task_usage_task_id_index", "task_usage", "task_id", "idx_task_usage_task_id"},
		{"attachment", "878_drop_attachment_issue_index", "attachment", "issue_id", "idx_attachment_issue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			admin := openTestPool(t)
			schema := createScratchSchema(t, ctx, admin, "migrate_retired_index_retry_")
			pool := openTestPoolWithSearchPath(t, schema)
			exec := func(sql string) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			exec("CREATE TABLE " + tc.table + " (" + tc.column + " UUID)")
			exec("INSERT INTO " + tc.table + " VALUES (gen_random_uuid())")
			exec("CREATE INDEX " + tc.index + " ON " + tc.table + " (" + tc.column + ")")

			options := runOptions{
				SchemaMigrationsTable: schema + ".schema_migrations",
				AdvisoryLockKey:       int64(rand.Uint64()&0x7fffffffffffffff) | 1,
			}
			run := func(db *pgxpool.Pool, direction string) error {
				options.Direction = direction
				options.Files = realMigrationFiles(t, []string{tc.version}, direction)
				options.Hooks = hooksForDirection(direction)
				return runMigrations(ctx, db, options)
			}
			if err := run(pool, "up"); err != nil {
				t.Fatal(err)
			}
			assertIndexExists(t, pool, schema, tc.index, false)

			// Wait for the builder to reach the writer-held lock before
			// cancelling it, so the invalid catalog entry is actually created.
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(ctx)
			if _, err := blocker.Exec(ctx, "INSERT INTO "+tc.table+" VALUES (gen_random_uuid())"); err != nil {
				t.Fatal(err)
			}
			interrupted := options
			interrupted.Direction = "down"
			interrupted.Files = realMigrationFiles(t, []string{tc.version}, "down")
			interrupted.Hooks = hooksForDirection("down")
			cancelBlockedConcurrentMigration(t, pool, schema, interrupted)
			if err := blocker.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			assertIndexValidity(t, pool, schema, tc.index, false)
			assertMigrationVersionRecorded(t, ctx, pool, schema, tc.version, true)

			if err := run(pool, "down"); err != nil {
				t.Fatal(err)
			}
			assertIndexValidity(t, pool, schema, tc.index, true)
			assertMigrationVersionRecorded(t, ctx, pool, schema, tc.version, false)
			if err := run(pool, "up"); err != nil {
				t.Fatal(err)
			}
			assertIndexExists(t, pool, schema, tc.index, false)
			assertMigrationVersionRecorded(t, ctx, pool, schema, tc.version, true)
		})
	}
}

// cancelBlockedConcurrentMigration interrupts the fixture's own DDL session.
// The migrator lifts statement_timeout around concurrent index operations, so
// the test cancels only after PostgreSQL reports the builder blocked on a lock.
func cancelBlockedConcurrentMigration(t *testing.T, pool *pgxpool.Pool, appName string, opts runOptions) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config := pool.Config()
	config.ConnConfig.RuntimeParams["application_name"] = appName
	builder, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(builder.Close)
	result := make(chan error, 1)
	go func() { result <- runMigrations(ctx, builder, opts) }()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var cancelled bool
		err := pool.QueryRow(ctx, `
			SELECT COALESCE((SELECT pg_cancel_backend(pid) FROM pg_stat_activity
				WHERE datname = current_database() AND application_name = $1
				  AND state = 'active' AND wait_event_type = 'Lock'
				  AND query ILIKE '%INDEX CONCURRENTLY%' LIMIT 1), false)`, appName).Scan(&cancelled)
		if err != nil {
			t.Fatalf("find and cancel blocked test migration: %v", err)
		}
		if cancelled {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("migration stopped before it reached the blocking lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}

	select {
	case err := <-result:
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
			t.Fatalf("want PostgreSQL cancellation of the blocked index, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
