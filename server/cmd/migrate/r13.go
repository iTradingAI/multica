package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/migrations"
)

const firstR13Migration = 1009
const lastR13Migration = 1090

type migrationAlias struct {
	old, current string
	object       string
}

var r12Aliases = [...]migrationAlias{
	{"1009_issue_completed_unread_retry", "1087_issue_completed_unread_retry", "issue_completed_unread_retry"},
	{"1010_issue_completed_unread_retry_due_idx", "1088_issue_completed_unread_retry_due_idx", "issue_completed_unread_retry_due_idx"},
	{"1011_directed_issue_completion", "1089_directed_issue_completion", "directed_issue_completion"},
	{"1012_directed_issue_completion_due_idx", "1090_directed_issue_completion_due_idx", "directed_issue_completion_due_idx"},
}

func isR13Migration(version string) bool {
	prefix, _, ok := strings.Cut(version, "_")
	number, err := strconv.Atoi(prefix)
	return ok && err == nil && number >= firstR13Migration && number <= lastR13Migration
}

func validateR13Files(files []string, direction string) error {
	versions := make(map[string]bool)
	numbers := make(map[string]bool)
	concurrent := 0
	for _, file := range files {
		version := migrations.ExtractVersion(file)
		if !isR13Migration(version) {
			continue
		}
		number, _, _ := strings.Cut(version, "_")
		if numbers[number] {
			return fmt.Errorf("duplicate R13 migration number %s", number)
		}
		versions[version], numbers[number] = true, true
		if direction == "up" {
			sql, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			if migrations.IsConcurrentIndexSQL(string(sql)) {
				concurrent++
			}
		}
	}
	for _, alias := range r12Aliases {
		if versions[alias.old] || !versions[alias.current] {
			return fmt.Errorf("invalid migration alias files: %s → %s", alias.old, alias.current)
		}
	}
	if len(numbers) != lastR13Migration-firstR13Migration+1 || (direction == "up" && concurrent != 23) {
		return fmt.Errorf("unexpected R13 migration set: %d %s files (%d concurrent up)", len(numbers), direction, concurrent)
	}
	return nil
}

func bridgeR12Ledger(ctx context.Context, conn *pgxpool.Conn, ledger string) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		applied := make(map[string]time.Time)
		versions := make([]string, 0, 2*len(r12Aliases))
		for _, alias := range r12Aliases {
			versions = append(versions, alias.old, alias.current)
		}
		rows, err := tx.Query(ctx, "SELECT version, applied_at FROM "+ledger+" WHERE version = ANY($1)", versions)
		if err != nil {
			return err
		}
		for rows.Next() {
			var version string
			var appliedAt time.Time
			if err := rows.Scan(&version, &appliedAt); err != nil {
				rows.Close()
				return err
			}
			applied[version] = appliedAt
		}
		if err := rows.Err(); err != nil {
			return err
		}

		oldCount := 0
		for _, alias := range r12Aliases {
			if _, ok := applied[alias.old]; ok {
				oldCount++
			}
		}
		if oldCount != 0 && oldCount != len(r12Aliases) {
			return fmt.Errorf("partial R12 migration ledger (%d of %d); restore consistency before upgrading", oldCount, len(r12Aliases))
		}
		if oldCount == 0 {
			// Ordinary up runs create both tables and their ledger rows atomically.
			// A concurrent index may exist before its ledger row is written.
			for _, i := range []int{0, 2} {
				alias := r12Aliases[i]
				var exists bool
				if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", alias.object).Scan(&exists); err != nil {
					return err
				}
				_, recorded := applied[alias.current]
				if exists != recorded {
					return fmt.Errorf("object %s and its migration ledger disagree; restore consistency before upgrading", alias.object)
				}
			}
			return nil
		}

		if err := verifyR12Objects(ctx, tx); err != nil {
			return err
		}
		for _, alias := range r12Aliases {
			oldTime := applied[alias.old]
			if newTime, ok := applied[alias.current]; ok {
				if !newTime.Equal(oldTime) {
					return fmt.Errorf("migration alias %s has a different applied_at than %s", alias.current, alias.old)
				}
				continue
			}
			if _, err := tx.Exec(ctx, "INSERT INTO "+ledger+" (version, applied_at) VALUES ($1, $2)", alias.current, oldTime); err != nil {
				return fmt.Errorf("record migration alias %s: %w", alias.current, err)
			}
		}
		return nil
	})
}

func verifyR12Objects(ctx context.Context, tx pgx.Tx) error {
	for _, spec := range []struct {
		table, key, index string
		columns           []string
		partial           bool
	}{
		{"issue_completed_unread_retry", "source_id", "issue_completed_unread_retry_due_idx", []string{
			"issue_id:uuid:true:", "source_id:uuid:true:", "workspace_id:uuid:true:", "comment_id:uuid:false:",
			"agent_id:uuid:false:", "task_id:uuid:false:", "selected:boolean:true:", "target_user_ids:uuid[]:true:",
			"eligible_user_ids:uuid[]:true:", "next_attempt_at:timestamp with time zone:true:now()",
		}, false},
		{"directed_issue_completion", "completion_task_id", "directed_issue_completion_due_idx", []string{
			"issue_id:uuid:true:", "completion_task_id:uuid:true:", "workspace_id:uuid:true:", "comment_id:uuid:true:",
			"agent_id:uuid:true:", "task_id:uuid:true:", "target_user_ids:uuid[]:true:", "eligible_user_ids:uuid[]:true:",
			"approved:boolean:true:false", "next_attempt_at:timestamp with time zone:false:(now() + '00:01:00'::interval)",
		}, true},
	} {
		var valid bool
		err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_class t
				JOIN pg_index pk ON pk.indrelid = t.oid AND pk.indisprimary
				JOIN pg_index due ON due.indrelid = t.oid AND due.indexrelid = to_regclass($4)
				JOIN pg_class due_class ON due_class.oid = due.indexrelid
				JOIN pg_am am ON am.oid = due_class.relam
				WHERE t.oid = to_regclass($1) AND t.relkind = 'r'
				AND ARRAY(
					SELECT a.attname || ':' || format_type(a.atttypid, a.atttypmod)
						|| ':' || a.attnotnull::text || ':' || coalesce(pg_get_expr(d.adbin, d.adrelid), '')
					FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
					WHERE a.attrelid = t.oid AND a.attnum > 0 AND NOT a.attisdropped
					ORDER BY a.attnum
				) = $2::text[]
				AND pk.indisvalid AND pk.indisready AND pk.indnatts = 2
				AND pg_get_indexdef(pk.indexrelid, 1, false) = 'issue_id'
				AND pg_get_indexdef(pk.indexrelid, 2, false) = $3
				AND am.amname = 'btree' AND due.indisvalid AND due.indisready
				AND NOT due.indisunique AND due.indnatts = 3 AND due.indnkeyatts = 3
				AND pg_get_indexdef(due.indexrelid, 1, false) = 'next_attempt_at'
				AND pg_get_indexdef(due.indexrelid, 2, false) = 'issue_id'
				AND pg_get_indexdef(due.indexrelid, 3, false) = $3
				AND CASE WHEN $5::boolean THEN pg_get_expr(due.indpred, due.indrelid) = '(next_attempt_at IS NOT NULL)'
					ELSE due.indpred IS NULL END
			)`, spec.table, spec.columns, spec.key, spec.index, spec.partial).Scan(&valid)
		if err != nil {
			return fmt.Errorf("inspect R12 objects %s and %s: %w", spec.table, spec.index, err)
		}
		if !valid {
			return fmt.Errorf("R12 objects %s and %s do not match their ledger; restore consistency before upgrading", spec.table, spec.index)
		}
	}
	return nil
}

func guardR13Rollback(ctx context.Context, conn *pgxpool.Conn, ledger string, files []string) error {
	var versions []string
	for _, file := range files {
		if version := migrations.ExtractVersion(file); isR13Migration(version) {
			versions = append(versions, version)
		}
	}
	var applied bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+ledger+" WHERE version = ANY($1))", versions).Scan(&applied); err != nil {
		return fmt.Errorf("check R13 rollback scope: %w", err)
	}
	if applied {
		return fmt.Errorf("R13 migrations are applied; restore the pre-upgrade database snapshot with its matching program version")
	}
	return nil
}
