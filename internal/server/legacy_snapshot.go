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
	db, err := openDB(snapshot)
	if err != nil {
		return err
	}
	_, err = requireFinalSchema(db)
	db.Close()
	if err != nil {
		return err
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
