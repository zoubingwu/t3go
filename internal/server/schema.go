package server

import (
	"database/sql"
	_ "embed"
	"fmt"
	"strings"
)

//go:embed schema.sql
var finalSchema string

//go:embed message-search-triggers.sql
var messageSearchTriggers string

// The official server and CLI read this ledger when opening a shared data directory.
//
//go:embed schema-history.txt
var schemaHistory string

var migrationNames = append([]string{""}, strings.Fields(schemaHistory)...)

func databaseHead(db *sql.DB) (int, error) {
	rows, err := db.Query("SELECT migration_id,name FROM effect_sql_migrations ORDER BY migration_id")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	history := map[int]string{}
	head := 0
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return 0, err
		}
		head = max(head, id)
		history[id] = name
	}
	if err := rows.Err(); err != nil {
		return 0, err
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
		return 0, fmt.Errorf("This database's migration history would skip required schema migrations: %s. The migrator skips every id up to the highest recorded id (%d), regardless of name. It was probably written by a different build. Start the build that wrote it, or report this migration history so an upgrade path can be added.", strings.Join(missing, ", "), head)
	}
	return head, nil
}

// Both the server and offline CLI hold the ownership lock during schema changes.
func initializeSchema(db *sql.DB, report func(string)) (int, error) {
	var empty bool
	if err := db.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*')").Scan(&empty); err != nil {
		return 0, err
	}
	var head int
	if empty {
		if _, err := db.Exec("PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return 0, err
		}
	} else {
		var err error
		head, err = supportedSchema(db)
		if err != nil {
			return 0, err
		}
	}
	if _, err := db.Exec("PRAGMA foreign_keys=ON; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA checkpoint_fullfsync=ON; PRAGMA temp_store=MEMORY; PRAGMA journal_size_limit=134217728"); err != nil {
		return 0, err
	}
	if !empty && head >= len(migrationNames)-1 {
		return head, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	last := len(migrationNames) - 1
	if report != nil {
		report("Running database migrations")
	}
	if empty {
		_, err = tx.Exec(finalSchema + messageSearchTriggers)
	} else {
		err = upgradeSchema(tx, head)
	}
	if err != nil {
		return 0, err
	}
	if _, err = tx.Exec("INSERT INTO effect_sql_migrations(migration_id,name) SELECT key+1,value FROM json_each(?) WHERE key+1 > ?", jsonValue(migrationNames[1:]), head); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	if report != nil {
		report("Migrations ran successfully")
	}
	return last, nil
}

func supportedSchema(db *sql.DB) (int, error) {
	head, err := databaseHead(db)
	if err != nil {
		return 0, err
	}
	if head < 119 {
		return 0, fmt.Errorf("database is at schema %d; t3go requires the T3 Code 0.1.13 schema (119) or later. Open this data directory with the official release to upgrade it", head)
	}
	return head, nil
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
