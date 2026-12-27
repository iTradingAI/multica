package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRunMigrationsRetriesUnlinkedActivityIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin := openTestPool(t)
	schema := "migrate_activity_retry_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+quotedSchema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	pool := openTestPoolWithSearchPath(t, schema)
	if _, err := pool.Exec(ctx, "CREATE TABLE activity_log (workspace_id uuid, issue_id uuid)"); err != nil {
		t.Fatal(err)
	}

	config := pool.Config()
	config.ConnConfig.RuntimeParams["statement_timeout"] = "2s"
	timed, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer timed.Close()

	const version = "983_activity_log_unlinked_workspace_index"
	const index = "idx_activity_log_unlinked_workspace"
	if preMigrationHooks[version] == nil {
		t.Fatalf("no production hook registered for %s", version)
	}
	opts := runOptions{
		Direction:             "up",
		Files:                 []string{filepath.Join("..", "..", "migrations", version+".up.sql")},
		SchemaMigrationsTable: schema + ".schema_migrations",
		AdvisoryLockKey:       983,
		Hooks:                 preMigrationHooks,
	}
	blockingTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blockingTx.Rollback(ctx)
	if _, err := blockingTx.Exec(ctx, "INSERT INTO activity_log (workspace_id) VALUES (gen_random_uuid())"); err != nil {
		t.Fatal(err)
	}

	expectTimeout := func(err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
			t.Fatalf("wanted a PostgreSQL statement timeout, got %v", err)
		}
	}
	ledgerCount := func(want int) {
		t.Helper()
		var got int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations WHERE version = $1", version).Scan(&got); err != nil || got != want {
			t.Fatalf("%s ledger has %d entries, want %d: %v", version, got, want, err)
		}
	}

	expectTimeout(runMigrations(ctx, timed, opts))
	assertIndexValidity(t, pool, schema, index, false)
	ledgerCount(0)
	t.Log("interrupted 983 up left an invalid index and no ledger entry")
	if err := blockingTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := runMigrations(ctx, pool, opts); err != nil {
			t.Fatal(err)
		}
		assertIndexValidity(t, pool, schema, index, true)
		ledgerCount(1)
	}
	t.Log("production 983 hook repaired the invalid index, and repeated up kept one entry")

	down := opts
	down.Direction = "down"
	down.Files = []string{filepath.Join("..", "..", "migrations", version+".down.sql")}
	down.Hooks = preRollbackHooks
	blockingTx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blockingTx.Rollback(ctx)
	if _, err := blockingTx.Exec(ctx, "LOCK TABLE activity_log IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	expectTimeout(runMigrations(ctx, timed, down))
	ledgerCount(1)
	if err := blockingTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runMigrations(ctx, pool, down); err != nil {
		t.Fatal(err)
	}
	ledgerCount(0)
	var indexAbsent bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NULL", index).Scan(&indexAbsent); err != nil || !indexAbsent {
		t.Fatalf("983 down left the index: %v", err)
	}
	if err := runMigrations(ctx, pool, opts); err != nil {
		t.Fatal(err)
	}
	assertIndexValidity(t, pool, schema, index, true)
	ledgerCount(1)
	t.Log("interrupted 983 down kept the ledger; retry removed the index and up restored it")
}
