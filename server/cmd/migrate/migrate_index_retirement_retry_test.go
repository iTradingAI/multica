package main

import (
	"math/rand/v2"
	"testing"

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

			// A writer in this fixture blocks the concurrent rebuild after the
			// catalog entry is created. Only the builder connection times out.
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(ctx)
			if _, err := blocker.Exec(ctx, "INSERT INTO "+tc.table+" VALUES (gen_random_uuid())"); err != nil {
				t.Fatal(err)
			}
			builderConfig := pool.Config()
			builderConfig.ConnConfig.RuntimeParams["statement_timeout"] = "2s"
			builder, err := pgxpool.NewWithConfig(ctx, builderConfig)
			if err != nil {
				t.Fatal(err)
			}
			defer builder.Close()
			if err := run(builder, "down"); err == nil {
				t.Fatal("interrupted rollback unexpectedly succeeded")
			}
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
