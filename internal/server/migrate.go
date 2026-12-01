package server

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"

	"os"
	"strconv"
	"strings"
)

//go:embed migrations
var migrationFiles embed.FS

// The first element is deliberately empty. SQLite records migration IDs starting at one.
var migrationNames = func() []string {
	raw, err := migrationFiles.ReadFile("migrations/manifest.txt")
	if err != nil {
		panic(err)
	}
	names := []string{""}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		idText, name, ok := strings.Cut(line, " ")
		id, err := strconv.Atoi(idText)
		if err != nil || !ok || id != len(names) || name == "" {
			panic("invalid migration manifest: " + line)
		}
		names = append(names, name)
	}
	return names
}()

func databaseHistory(db *sql.DB) (int, []string, error) {
	rows, err := db.Query("SELECT migration_id,name FROM effect_sql_migrations ORDER BY migration_id")
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var divergent []string
	history := map[int]string{}
	head := 0
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return 0, nil, err
		}
		head = max(head, id)
		history[id] = name
		switch {
		case id < 1 || id >= len(migrationNames):
			divergent = append(divergent, fmt.Sprintf("%d:%s (unknown to this build)", id, name))
		case name != migrationNames[id]:
			divergent = append(divergent, fmt.Sprintf("%d:%s (this build: %s)", id, name, migrationNames[id]))
		}
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	var missing []string
	for id := 55; id <= head && id < len(migrationNames); id++ {
		name, ok := history[id]
		if !ok {
			name = "nothing"
		}
		if name != migrationNames[id] {
			missing = append(missing, fmt.Sprintf("%d_%s (recorded: %s)", id, migrationNames[id], name))
		}
	}
	if len(missing) > 0 {
		return 0, nil, fmt.Errorf("This database's migration history would skip required schema migrations: %s. The migrator skips every id up to the highest recorded id (%d), regardless of name. It was probably written by a different build. Start the build that wrote it, or report this migration history so an upgrade path can be added.", strings.Join(missing, ", "), head)
	}
	return head, divergent, nil
}

func migrateStore(db *sql.DB) (int, error) {
	return migrateWithProgress(db, func(message string, first, last int) { fmt.Fprintln(os.Stderr, message) })
}

func migrateWithProgress(db *sql.DB, report func(string, int, int)) (int, error) {
	var tables int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tables); err != nil {
		return 0, err
	}
	if tables == 0 {
		if _, err := db.Exec("PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return 0, err
		}
	}
	if _, err := db.Exec("PRAGMA foreign_keys=ON; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA checkpoint_fullfsync=ON; PRAGMA temp_store=MEMORY; PRAGMA journal_size_limit=134217728"); err != nil {
		return 0, err
	}
	var hasLedger bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='effect_sql_migrations')").Scan(&hasLedger); err != nil {
		return 0, err
	}
	if !hasLedger {
		if _, err := db.Exec(`CREATE TABLE "effect_sql_migrations" (
  migration_id integer PRIMARY KEY NOT NULL,
  created_at datetime NOT NULL DEFAULT current_timestamp,
  name VARCHAR(255) NOT NULL
)`); err != nil {
			return 0, err
		}
	} else if err := reconcilePreview(db); err != nil {
		return 0, err
	}
	head, divergent, err := databaseHistory(db)
	if err != nil {
		return 0, err
	}
	if head < len(migrationNames)-1 {
		report("Running database migrations", head+1, len(migrationNames)-1)
	}
	for id := head + 1; id < len(migrationNames); id++ {
		if head > 0 {
			report(fmt.Sprintf("Upgrading database (%d of %d)", id-head, len(migrationNames)-1-head), id, len(migrationNames)-1)
		}
		name := migrationNames[id]
		script, err := migrationFiles.ReadFile(fmt.Sprintf("migrations/%03d_%s.sql", id, name))
		if err != nil {
			return 0, err
		}
		if err := applyMigration(db, id, name, string(script)); err != nil {
			return 0, fmt.Errorf("migration %d_%s: %w", id, name, err)
		}
	}
	if head < len(migrationNames)-1 {
		report("Migrations ran successfully", head+1, len(migrationNames)-1)
	}
	if len(divergent) > 0 {
		report(fmt.Sprintf("Database migration history diverges from this build; recorded migration ids are skipped, not reconciled by name. %q", divergent), 0, 0)
	}
	return max(head, len(migrationNames)-1), nil
}

func applyMigration(db *sql.DB, id int, name, script string) error {
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Taking the write lock with the ledger insert makes the SQL and its checkpoint atomic.
	if _, err = tx.Exec("INSERT INTO effect_sql_migrations(migration_id,name) VALUES(?,?)", id, name); err != nil {
		return err
	}
	switch id {
	case 23:
		for _, step := range strings.Split(script, "-- try alter") {
			statement, _, ok := strings.Cut(step, "-- end try")
			if ok {
				_, _ = tx.Exec(statement)
			}
		}
	case 50:
		err = backfillV1PullRequests(tx, script)
	case 55:
		err = baselineApplicationEvents(tx, script)
	case 64:
		err = canonicalizePullRequests(tx, script)
	case 66:
		err = repairSettlements(tx, script)
	case 69, 74, 81:
		err = migrateMessageSearch(tx, id, script)
	default:
		err = runMigrationSQL(tx, script)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// A few released builds added columns under earlier IDs. Only the guarded ALTER
// is optional. Subsequent updates still run against the historical rows.
func runMigrationSQL(tx *sql.Tx, script string) error {
	for {
		plain, rest, found := strings.Cut(script, "-- if missing ")
		if strings.TrimSpace(plain) != "" {
			if _, err := tx.Exec(plain); err != nil {
				return err
			}
		}
		if !found {
			return nil
		}
		fields, rest, ok := strings.Cut(rest, "\n")
		table, column, split := strings.Cut(fields, " ")
		guarded, remainder, end := strings.Cut(rest, "-- end if\n")
		if !ok || !split || !end {
			return errors.New("malformed guarded migration")
		}
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", table, column).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec(guarded); err != nil {
				return err
			}
		}
		script = remainder
	}
}

// Drop stale SQLite planner estimates, matching startup on databases previously analyzed by other builds.
func resetPlannerStats(db *sql.DB) error {
	var exists bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='sqlite_stat1')").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	_, err := db.Exec("DELETE FROM sqlite_stat1; ANALYZE sqlite_schema")
	return err
}
