package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"modernc.org/sqlite"
)

type doctorError struct{ kind, message string }

func (e *doctorError) Error() string { return e.kind + ": " + e.message }

var (
	missingDatabase    = &doctorError{"DatabaseMissingError", "No existing T3 Code database was found in this data directory."}
	unreadableDatabase = &doctorError{"DatabaseInspectError", "Could not read the database. Check that this user can open it."}
	busyDatabase       = &doctorError{"DatabaseInUseError", "Stop the T3 Code server and desktop app, including any version before 0.1.0, before repairing the database."}
	compactionFailure  = &doctorError{"DatabaseCompactError", "Database compaction failed. Check that no other process has the database open and enough disk space is available."}
	removeFailure      = &doctorError{"LegacyDatabaseRemoveError", "Could not delete the database from before 0.1.0. Check that both databases are readable and the data directory is writable."}
)

type databaseStorage struct {
	bytes, free int64
	incremental bool
}
type legacyRecords struct{ projects, threads int }

func (r legacyRecords) missing() bool { return r.projects != 0 || r.threads != 0 }
func (r legacyRecords) message() string {
	return fmt.Sprintf("The current database is missing legacy records. Projects missing: %d. Threads missing: %d. Keep the old database for recovery.", r.projects, r.threads)
}

type doctorInspection struct {
	databaseStorage
	legacySize *int64
	legacy     *legacyRecords
}

func sqliteFileURI(path, mode string) string {
	p := filepath.ToSlash(path)
	if runtime.GOOS == "windows" && filepath.VolumeName(path) != "" && p[0] != '/' {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: "mode=" + mode}).String()
}
func withMaintenanceDB(ctx context.Context, path, mode string, fn func(*sql.Conn) error) error {
	db, err := sql.Open("sqlite", sqliteFileURI(path, mode))
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(conn)
}
func readStorage(ctx context.Context, conn rowQueryer) (databaseStorage, error) {
	var pages, free, size, mode int64
	err := conn.QueryRowContext(ctx, `SELECT page_count,freelist_count,page_size,auto_vacuum FROM pragma_page_count,pragma_freelist_count,pragma_page_size,pragma_auto_vacuum`).Scan(&pages, &free, &size, &mode)
	return databaseStorage{pages * size, free * size, mode == 2}, err
}
func legacyCounts(ctx context.Context, conn *sql.Conn, path string) (*legacyRecords, error) {
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS current_v2", sqliteFileURI(path, "ro")); err != nil {
		return nil, err
	}
	var r legacyRecords
	err := conn.QueryRowContext(ctx, `SELECT
	  (SELECT count(*) FROM main.projection_projects p WHERE deleted_at IS NULL AND NOT EXISTS
	    (SELECT 1 FROM current_v2.projection_projects c WHERE c.project_id=p.project_id)),
	  (SELECT count(*) FROM main.projection_threads t WHERE deleted_at IS NULL AND NOT EXISTS
	    (SELECT 1 FROM current_v2.orchestration_v2_projection_threads c WHERE c.thread_id=t.thread_id))`).Scan(&r.projects, &r.threads)
	if err != nil {
		return nil, err
	}
	return &r, nil
}
func inspectDatabase(ctx context.Context, path string) (status doctorInspection, err error) {
	if _, err = os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return status, missingDatabase
	}
	err = withMaintenanceDB(ctx, path, "ro", func(conn *sql.Conn) error {
		var e error
		status.databaseStorage, e = readStorage(ctx, conn)
		return e
	})
	if err != nil {
		return status, unreadableDatabase
	}
	legacy := filepath.Join(filepath.Dir(path), "state.sqlite")
	info, err := os.Stat(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return status, unreadableDatabase
	}
	size := info.Size()
	status.legacySize = &size
	_ = withMaintenanceDB(ctx, legacy, "ro", func(conn *sql.Conn) error {
		var e error
		status.legacy, e = legacyCounts(ctx, conn, path)
		return e
	})
	return status, nil
}
func lockMaintenanceDB(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0; PRAGMA main.locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE; COMMIT")
	var sq *sqlite.Error
	if errors.As(err, &sq) && sq.Code()&255 == 5 {
		return busyDatabase
	}
	return err
}
func removeLegacyDatabase(ctx context.Context, path string) error {
	legacy := filepath.Join(filepath.Dir(path), "state.sqlite")
	if _, err := os.Stat(legacy); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlink := func() error {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(legacy + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removeFailure
			}
		}
		return nil
	}
	err := withMaintenanceDB(ctx, legacy, "rw", func(conn *sql.Conn) error {
		if err := lockMaintenanceDB(ctx, conn); err != nil {
			return err
		}
		r, err := legacyCounts(ctx, conn, path)
		if err != nil {
			return err
		}
		if r.missing() {
			return &doctorError{"LegacyDatabaseHasUnmigratedRecordsError", r.message()}
		}
		if runtime.GOOS != "windows" {
			return unlink()
		}
		return nil
	})
	if err != nil {
		var e *doctorError
		if errors.As(err, &e) {
			return e
		}
		return removeFailure
	}
	if runtime.GOOS == "windows" {
		return unlink()
	}
	return nil
}
func compactDatabase(ctx context.Context, path string, step func(string)) (before, after, deleted int64, err error) {
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, 0, missingDatabase
	}
	if err != nil {
		return 0, 0, 0, compactionFailure
	}
	before = st.Size()
	err = withMaintenanceDB(ctx, path, "rw", func(conn *sql.Conn) error {
		if err := lockMaintenanceDB(ctx, conn); err != nil {
			return err
		}
		step("Removing superseded events")
		var e error
		deleted, e = pruneProjectionEvents(ctx, projectionMaintenance{conn, func() {}}, time.Now())
		if e != nil {
			return e
		}
		step("Rewriting the database file")
		if _, e = conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL; VACUUM"); e != nil {
			return e
		}
		step("Rebuilding the search index")
		if e = rebuildOfflineSearch(ctx, conn); e != nil {
			return e
		}
		step("Flushing the write-ahead log")
		_, e = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		return e
	})
	if errors.Is(err, busyDatabase) {
		return 0, 0, 0, err
	}
	if err != nil {
		return 0, 0, 0, compactionFailure
	}
	st, err = os.Stat(path)
	if err != nil {
		return 0, 0, 0, compactionFailure
	}
	return before, st.Size(), deleted, nil
}
