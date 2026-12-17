package main

import (
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestAgentNameMigrationsRestoreLegacyConstraint(t *testing.T) {
	const (
		activeVersion = "844_agent_active_name_unique_idx"
		dropVersion   = "845_agent_drop_name_unique_constraint"
		retryVersion  = "846_agent_name_unique_rollback_idx"
		indexName     = "agent_workspace_name_unique"
	)

	for _, reuseArchivedName := range []bool{false, true} {
		name := "no duplicate name"
		if reuseArchivedName {
			name = "archived name reused"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			admin := openTestPool(t)
			schema := createScratchSchema(t, ctx, admin, "migrate_agent_name_rollback_")
			pool := openTestPoolWithSearchPath(t, schema)
			exec := func(query string) {
				t.Helper()
				if _, err := pool.Exec(ctx, query); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE TABLE agent (
				id int PRIMARY KEY, workspace_id int NOT NULL, name text NOT NULL, archived_at timestamptz,
				CONSTRAINT agent_workspace_name_unique UNIQUE (workspace_id, name)
			)`)
			exec(`INSERT INTO agent VALUES (1, 1, 'original', now()), (2, 1, 'active', NULL), (3, 2, 'original', NULL)`)

			options := runOptions{
				SchemaMigrationsTable: schema + ".schema_migrations",
				AdvisoryLockKey:       int64(rand.Uint64()&0x7fffffffffffffff) | 1,
			}
			run := func(direction string, versions ...string) error {
				options.Direction = direction
				options.Files = realMigrationFiles(t, versions, direction)
				options.Hooks = hooksForDirection(direction)
				return runMigrations(ctx, pool, options)
			}
			if err := run("up", activeVersion, dropVersion, retryVersion); err != nil {
				t.Fatal(err)
			}
			if reuseArchivedName {
				exec(`UPDATE agent SET name = 'original' WHERE id = 2`)
				err := run("down", retryVersion)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
					t.Fatalf("846 down returned %v, want unique violation", err)
				}
				assertMigrationVersionRecorded(t, ctx, pool, schema, retryVersion, true)
				assertMigrationVersionRecorded(t, ctx, pool, schema, dropVersion, true)
				assertIndexValidity(t, pool, schema, indexName, false)
				exec(`UPDATE agent SET name = 'active' WHERE id = 2`)
			}
			if err := run("down", retryVersion); err != nil {
				t.Fatal(err)
			}
			assertIndexValidity(t, pool, schema, indexName, true)
			assertMigrationVersionRecorded(t, ctx, pool, schema, retryVersion, false)
			if err := run("down", dropVersion); err != nil {
				t.Fatal(err)
			}
			assertMigrationVersionRecorded(t, ctx, pool, schema, dropVersion, false)
			var kind string
			if err := pool.QueryRow(ctx, `SELECT contype::text FROM pg_constraint
				WHERE conrelid = 'agent'::regclass AND conname = $1`, indexName).Scan(&kind); err != nil || kind != "u" {
				t.Fatalf("restored constraint type = %q, err = %v", kind, err)
			}
			var preserved int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent WHERE
				(id = 1 AND workspace_id = 1 AND name = 'original' AND archived_at IS NOT NULL)
				OR (id = 2 AND workspace_id = 1 AND name = 'active' AND archived_at IS NULL)
				OR (id = 3 AND workspace_id = 2 AND name = 'original' AND archived_at IS NULL)`).Scan(&preserved); err != nil || preserved != 3 {
				t.Fatalf("preserved %d representative rows, err = %v", preserved, err)
			}
		})
	}
}
