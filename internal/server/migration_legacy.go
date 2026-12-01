package server

import (
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

var abandonedImport = regexp.MustCompile(`^\.v2-import-(?:([0-9]+)-)?[A-Za-z0-9]{6}$`)

func initializeV2Database(dest string) error {
	dir := filepath.Dir(dest)
	// The owner lock is held here. Keep copies whose creating process is still alive.
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			match := abandonedImport.FindStringSubmatch(entry.Name())
			if match == nil {
				continue
			}
			pid, _ := strconv.Atoi(match[1])
			if pid <= 0 || !processAlive(pid) {
				_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
			}
		}
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	source := filepath.Join(dir, "state.sqlite")
	if _, err := os.Stat(source); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var tmp string
	for {
		var random [5]byte
		rand.Read(random[:])
		tmp = filepath.Join(dir, fmt.Sprintf(".v2-import-%d-%s", os.Getpid(), base32.StdEncoding.EncodeToString(random[:])[:6]))
		err := os.Mkdir(tmp, 0700)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	defer os.RemoveAll(tmp)
	snapshot := filepath.Join(tmp, "snapshot.sqlite")
	if err := copyLegacySnapshot(source, snapshot); err != nil {
		return fmt.Errorf("Could not copy the V1 database at %s to %s. The V1 database has not been migrated: %w", source, dest, err)
	}
	if err := os.Link(snapshot, dest); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func copyLegacySnapshot(source, dest string) error {
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(source), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
		return err
	}
	_, err = db.Exec("VACUUM INTO ?", dest)
	return err
}

func reconcilePreview(db *sql.DB) error {
	var preview int
	if err := db.QueryRow("SELECT coalesce(min(migration_id),0) FROM effect_sql_migrations WHERE migration_id IN (53,54) AND name='OrchestrationV2'").Scan(&preview); err != nil {
		return err
	}
	if preview == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var unexpected bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM effect_sql_migrations WHERE migration_id>=53
 AND NOT (migration_id=?1 AND name='OrchestrationV2')
 AND NOT (?1=54 AND ((migration_id=53 AND name='PullRequestFilesViewed') OR (migration_id=55 AND name='RemoveRedundantProjectionIndexes'))))`, preview).Scan(&unexpected); err != nil {
		return err
	}
	if unexpected {
		return errors.New("Cannot upgrade V2 preview with unexpected later migrations.")
	}
	for id := preview; id <= 54; id++ {
		raw, err := migrationFiles.ReadFile(fmt.Sprintf("migrations/%03d_%s.sql", id, migrationNames[id]))
		if err != nil {
			return err
		}
		if err := runMigrationSQL(tx, string(raw)); err != nil {
			return err
		}
	}
	if _, err = tx.Exec("UPDATE effect_sql_migrations SET migration_id=56 WHERE migration_id=55 AND name='RemoveRedundantProjectionIndexes'"); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE effect_sql_migrations SET migration_id=55 WHERE migration_id=? AND name='OrchestrationV2'", preview); err != nil {
		return err
	}
	for id := preview; id <= 54; id++ {
		if _, err = tx.Exec("INSERT INTO effect_sql_migrations(migration_id,name) VALUES(?,?)", id, migrationNames[id]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
